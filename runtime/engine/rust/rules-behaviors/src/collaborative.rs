//! Collaborative CRDT editing over named fields of a table (#697).
//!
//! Each row's named collaborative fields (text, `@jsonField` objects / maps /
//! `Generic.JSON`, and lists) form one Loro CRDT document stored in sub-tables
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

use std::collections::BTreeMap;
use std::sync::OnceLock;

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine as _;
use loro::{
    ExportMode, LoroDoc, LoroError, LoroMap, LoroMovableList, LoroText, LoroValue, ValueOrContainer,
};
use serde_json::{Map, Value};
use sha2::{Digest, Sha256};
use superschematic_rules::{
    Behavior, Change, ConfigCx, ConfigError, ConfigTarget, Cx, Declaration, FieldSpec, Hook,
    SchemaIssue, Stop, SubRow, Veto, View,
};

use crate::ajv;
use crate::declared;
use crate::paging::{page, page_request, Page};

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
        Ok(Self {
            fields,
            field_specs,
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
        declared::declaration(DECLARATION)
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
        if operation == APPLY_UPDATE {
            if let Some(obj) = params.as_object() {
                if obj.contains_key("_deferCommitReason") {
                    let mut cleaned = obj.clone();
                    cleaned.remove("_deferCommitReason");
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
            _ => Err(cx.defect(format!("{name} is not an operation of Collaborative"))),
        }
    }

    fn after_change(&self, cx: &Cx<'_, CollaborativeConfig>, change: &Change<'_>) -> Hook<()> {
        match change {
            Change::Create => {
                let own = cx.own();
                let specs = field_specs(cx)?;
                let doc = new_doc(cx, 0, "create");
                seed_doc_from_own(&doc, cx.config(), &specs, &own);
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
            Change::Update { before, .. } => {
                let own = cx.own();
                let changed = cx
                    .config()
                    .fields
                    .iter()
                    .any(|f| own.get(f) != before.get(f));
                if !changed {
                    return Ok(());
                }
                let specs = field_specs(cx)?;
                let LoadedDoc {
                    doc,
                    snap: existing_snap,
                    meta,
                    meta_exists,
                    updates,
                } = load_doc(cx, &specs)?;
                let next_seq = meta.draft_seq + 1;
                doc.set_peer_id(deterministic_peer_id(
                    cx.type_name(),
                    cx.key().unwrap_or(""),
                    next_seq,
                    &cx.caller().subject,
                    "row_update",
                ))
                .map_err(|e| cx.defect(format!("set_peer_id: {e}")))?;
                seed_doc_from_own(&doc, cx.config(), &specs, &own);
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
                            pending: false,
                            last_editor: next_editor.clone(),
                            pending_reasons: Vec::new(),
                        },
                        true,
                    )?;
                }
                cx.set(DRAFT_SEQ, Value::from(next_seq))?;
                cx.set(COMMITTED_SEQ, Value::from(next_seq))?;
                cx.set(DRAFT_PENDING, Value::Bool(false))?;
                cx.set(PENDING_REASONS, Value::Array(Vec::new()))?;
                if !next_editor.is_empty() {
                    cx.set(LAST_EDITOR, Value::String(next_editor))?;
                }
                Ok(())
            }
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

fn new_doc(cx: &View<'_, CollaborativeConfig>, seq: i64, purpose: &str) -> LoroDoc {
    let doc = LoroDoc::new();
    let peer = deterministic_peer_id(
        cx.type_name(),
        cx.key().unwrap_or(""),
        seq,
        &cx.caller().subject,
        purpose,
    );
    let _ = doc.set_peer_id(peer);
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
) {
    let nulls = doc.get_map(NULLS_CONTAINER);
    for name in &config.fields {
        let kind = container_kind(name, specs, own);
        let val = own.get(name).cloned().unwrap_or(Value::Null);
        if val.is_null() {
            let _ = nulls.insert(name, true);
            clear_container(doc, name, kind);
        } else {
            let _ = nulls.delete(name);
            write_value_to_container(doc, name, kind, &val);
        }
    }
    doc.commit();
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
    }
}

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
            let _ = map.clear();
            if let Value::Object(obj) = val {
                populate_map(&map, obj);
            }
        }
        ContainerKind::List => {
            let list: LoroMovableList = doc.get_movable_list(name);
            let _ = list.clear();
            if let Value::Array(items) = val {
                populate_list(&list, items);
            }
        }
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

fn loro_to_json(val: &LoroValue) -> Value {
    match val {
        LoroValue::Null => Value::Null,
        LoroValue::Bool(b) => Value::Bool(*b),
        LoroValue::I64(i) => Value::from(*i),
        LoroValue::Double(f) => serde_json::Number::from_f64(*f)
            .map(Value::Number)
            .unwrap_or(Value::Null),
        LoroValue::String(s) => Value::String(s.as_ref().to_owned()),
        LoroValue::Binary(b) => Value::String(BASE64.encode(b.as_slice())),
        LoroValue::List(items) => Value::Array(items.iter().map(loro_to_json).collect()),
        LoroValue::Map(entries) => {
            let mut sorted: BTreeMap<&String, &LoroValue> = BTreeMap::new();
            for (k, v) in entries.iter() {
                sorted.insert(k, v);
            }
            let mut out = Map::new();
            for (k, v) in sorted {
                out.insert(k.clone(), loro_to_json(v));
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
}

fn load_doc(
    view: &View<'_, CollaborativeConfig>,
    specs: &BTreeMap<String, FieldSpec>,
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
    let doc = new_doc(view, meta.draft_seq, "load");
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
        let own = view.own();
        seed_doc_from_own(&doc, view.config(), specs, &own);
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
    Ok(LoadedDoc {
        doc,
        snap,
        meta,
        meta_exists,
        updates,
    })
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
    for name in &cx.config().fields {
        let val = merged.get(name).unwrap_or(&Value::Null);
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
    match cx.validate_update(&Value::Object(merged.clone())) {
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

    // Check per-editor rate limit.
    let subject = cx.caller().subject.clone();
    let contrib_rows = cx.sub_rows(CONTRIBUTORS)?;
    let existing_contrib = contrib_rows.iter().find(|r| r.key == subject);
    let now = cx.now();
    let (new_window_start, new_window_count, new_updates_count) = match existing_contrib {
        Some(row) => {
            let win_start = row
                .values
                .get("windowStartAt")
                .and_then(as_i64)
                .unwrap_or(0);
            let win_count = row.values.get("windowCount").and_then(as_i64).unwrap_or(0);
            let upd_count = row.values.get("updatesCount").and_then(as_i64).unwrap_or(0);
            if now - win_start < RATE_WINDOW_MS {
                if win_count >= cx.config().max_updates_per_minute {
                    return Err(cx.veto(
                        Veto::new(format!(
                            "editor {subject} exceeded maxUpdatesPerMinute ({})",
                            cx.config().max_updates_per_minute
                        ))
                        .with_code(VETO_RATE_LIMITED),
                    ));
                }
                (win_start, win_count + 1, upd_count + 1)
            } else {
                (now, 1, upd_count + 1)
            }
        }
        None => (now, 1, 1),
    };

    let specs = field_specs(cx)?;
    let LoadedDoc {
        doc,
        snap: existing_snap,
        meta,
        meta_exists,
        updates: pending_updates,
    } = load_doc(cx, &specs)?;
    if let Err(err) = doc.import(&raw_bytes) {
        let code = if is_stale_base_error(&err) {
            VETO_STALE_BASE
        } else {
            VETO_INVALID_UPDATE
        };
        return Err(
            cx.veto(Veto::new(format!("failed to import Loro update: {err}")).with_code(code))
        );
    }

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
    let merged = read_fields_from_doc(&doc, cx.config(), &specs, &own);
    let mut reasons = validate_merged_fields(cx, &specs, &merged)?;
    let defer_reason = params
        .get("_deferCommitReason")
        .and_then(Value::as_object)
        .and_then(|obj| {
            let message = obj.get("message").and_then(Value::as_str)?.to_owned();
            let code = obj
                .get("code")
                .and_then(Value::as_str)
                .unwrap_or("db_constraint")
                .to_owned();
            let field = obj
                .get("field")
                .and_then(Value::as_str)
                .map(ToOwned::to_owned);
            Some(PendingReason {
                field,
                code,
                message,
            })
        });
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
                    _ => export_snapshot(&doc, use_shallow).map_err(|e| cx.defect(e))?,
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
                    existing_contrib.is_some(),
                    0,
                    next_seq,
                    now,
                    new_window_start,
                    new_window_count,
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
        let should_compact = pending_updates.len() + 1 >= cx.config().compact_after_updates;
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
            // Ensure a baseline snapshot exists if the row predated Collaborative.
            if existing_snap.is_none() {
                let base_doc = new_doc(cx, 0, "baseline");
                seed_doc_from_own(&base_doc, cx.config(), &specs, &own);
                let snap = export_snapshot(&base_doc, false).map_err(|e| cx.defect(e))?;
                let vv = base_doc.oplog_vv().encode();
                write_snapshot(cx, &snap, &vv, 0, false, true)?;
            }
            let mut upd = Map::new();
            upd.insert("data".into(), Value::String(update_b64.to_owned()));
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
            existing_contrib.is_some(),
            new_updates_count,
            next_seq,
            now,
            new_window_start,
            new_window_count,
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
    let pending = !committed;

    // Emit draftUpdate signal (inline update when it fits safely inside MAX_SIGNAL_DATA_BYTES).
    let mut sig = Map::new();
    sig.insert("seq".into(), Value::from(next_seq));
    sig.insert("author".into(), Value::String(subject.clone()));
    if let Some(cid) = client_id {
        sig.insert("clientId".into(), Value::String(cid.to_owned()));
    }
    sig.insert("bytes".into(), Value::from(raw_bytes.len() as i64));
    if update_b64.len() <= INLINE_SIGNAL_UPDATE_MAX_B64 {
        sig.insert("update".into(), Value::String(update_b64.to_owned()));
    }
    sig.insert("pending".into(), Value::Bool(pending));
    sig.insert("committed".into(), Value::Bool(committed));
    sig.insert("pendingReasons".into(), Value::Array(reasons_json.clone()));
    cx.signal(SIGNAL_DRAFT_UPDATE, Value::Object(sig))?;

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

    let mut out = Map::new();
    out.insert("seq".into(), Value::from(next_seq));
    out.insert("committedSeq".into(), Value::from(committed_seq));
    out.insert("committed".into(), Value::Bool(committed));
    out.insert("pending".into(), Value::Bool(pending));
    out.insert("pendingReasons".into(), Value::Array(reasons_json));
    out.insert("values".into(), Value::Object(merged));
    out.insert(
        "contributors".into(),
        Value::Array(contributors.into_iter().map(Value::String).collect()),
    );
    out.insert("lastEditor".into(), Value::String(subject));
    out.insert("compacted".into(), Value::Bool(compacted));
    Ok(Value::Object(out))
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

    let specs = field_specs(cx)?;
    let LoadedDoc {
        doc,
        snap: existing_snap,
        meta,
        meta_exists: _meta_exists,
        updates: pending_updates,
    } = load_doc(cx, &specs)?;
    let contrib_rows = cx.sub_rows(CONTRIBUTORS)?;
    let own = cx.own();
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

fn commit(cx: &Cx<'_, CollaborativeConfig>, params: &Value) -> Hook<Value> {
    let specs = field_specs(cx)?;
    let LoadedDoc {
        doc,
        snap: existing_snap,
        meta,
        meta_exists,
        updates: pending_updates,
    } = load_doc(cx, &specs)?;
    let draft_seq = meta.draft_seq;
    let committed_seq = current_committed_seq(cx);
    if let Some(expected) = params.get("expectedSeq").and_then(as_i64) {
        if expected != draft_seq {
            return Err(cx.veto(
                Veto::new(format!(
                    "draft moved: expected seq {expected}, current draftSeq is {draft_seq}"
                ))
                .with_code(VETO_SEQ_MISMATCH),
            ));
        }
    }

    let contrib_rows = cx.sub_rows(CONTRIBUTORS)?;
    let own = cx.own();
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
    let snap = export_snapshot(&doc, use_shallow).map_err(|e| cx.defect(e))?;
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
    let snaps = cx.sub_rows(SNAPSHOTS)?;
    let updates = cx.sub_rows(UPDATES)?;
    let contrib_rows = cx.sub_rows(CONTRIBUTORS)?;
    let mut existing_snap: Option<SubRow> = None;
    let mut meta_row: Option<SubRow> = None;
    for r in snaps {
        if r.key == SNAPSHOT_SLOT {
            existing_snap = Some(r);
        } else if r.key == META_SLOT {
            meta_row = Some(r);
        }
    }
    let meta_exists = meta_row.is_some();
    let meta = read_draft_meta(cx, meta_row.as_ref());

    let next_seq = meta.draft_seq + 1;
    let own = cx.own();
    let doc = new_doc(cx, next_seq, "discard");
    seed_doc_from_own(&doc, cx.config(), &specs, &own);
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
    if encoded_len > superschematic_rules::MAX_SIGNAL_DATA_BYTES {
        return Err(cx.veto(
            Veto::new(format!(
                "presence signal is {encoded_len} bytes, exceeding {}",
                superschematic_rules::MAX_SIGNAL_DATA_BYTES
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
