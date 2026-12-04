//! Semantic activity-feed projection (`Verb -> Object -> Outcome`) over
//! `AgentRun` transcripts, approvals, and optional `./vfs` metrics (#943).

use std::collections::BTreeMap;
use std::time::{SystemTime, UNIX_EPOCH};

use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};

use crate::civil::{from_days, parse_rfc3339};

fn floor_char_boundary(s: &str, max_bytes: usize) -> usize {
    if max_bytes >= s.len() {
        return s.len();
    }
    let mut i = max_bytes;
    while i > 0 && !s.is_char_boundary(i) {
        i -= 1;
    }
    i
}

fn rfc3339_millis(time: SystemTime) -> String {
    let millis = time
        .duration_since(UNIX_EPOCH)
        .map_or(0i128, |d| d.as_millis() as i128);
    let secs = millis.div_euclid(1000);
    let ms = millis.rem_euclid(1000);
    let days = secs.div_euclid(86_400) as i64;
    let rem = secs.rem_euclid(86_400);
    let (year, month, day) = from_days(days);
    let hour = rem / 3600;
    let minute = (rem % 3600) / 60;
    let second = rem % 60;
    format!("{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}.{ms:03}Z")
}

fn redact_text(text: &str, secrets: &[String]) -> String {
    const REDACTED: &str = "[redacted]";
    let mut out = text.to_owned();
    for secret in secrets.iter().filter(|s| !s.is_empty()) {
        out = out.replace(secret.as_str(), REDACTED);
    }
    // Redact grant_ tokens (>= 16 token chars) and Bearer credentials.
    let mut grants_out = String::with_capacity(out.len());
    let mut rest = out.as_str();
    while let Some(at) = rest.find("grant_") {
        let after = &rest[at + "grant_".len()..];
        let run: usize = after
            .chars()
            .take_while(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '-'))
            .map(char::len_utf8)
            .sum();
        grants_out.push_str(&rest[..at]);
        if after[..run].chars().count() >= 16 {
            grants_out.push_str(REDACTED);
            rest = &after[run..];
        } else {
            grants_out.push_str("grant_");
            rest = after;
        }
    }
    grants_out.push_str(rest);
    let mut bearer_out = String::with_capacity(grants_out.len());
    let mut rest = grants_out.as_str();
    while let Some(at) = rest.find("Bearer") {
        let after = &rest[at + "Bearer".len()..];
        let space: usize = after
            .chars()
            .take_while(|c| c.is_whitespace())
            .map(char::len_utf8)
            .sum();
        let token: usize = after[space..]
            .chars()
            .take_while(|c| {
                c.is_ascii_alphanumeric() || matches!(c, '.' | '_' | '~' | '+' | '/' | '=' | '-')
            })
            .map(char::len_utf8)
            .sum();
        bearer_out.push_str(&rest[..at]);
        if space > 0 && token > 0 {
            bearer_out.push_str(REDACTED);
            rest = &after[space + token..];
        } else {
            bearer_out.push_str("Bearer");
            rest = after;
        }
    }
    bearer_out.push_str(rest);
    bearer_out
}

/// Fixed 11-class presentation taxonomy for semantic activity feeds (#943).
pub const ACTIVITY_CLASS_MESSAGE: &str = "message";
pub const ACTIVITY_CLASS_API_OP: &str = "api_op";
pub const ACTIVITY_CLASS_FILE_EDIT: &str = "file_edit";
pub const ACTIVITY_CLASS_BASH: &str = "bash";
pub const ACTIVITY_CLASS_APPROVAL: &str = "approval";
pub const ACTIVITY_CLASS_ERROR: &str = "error";
pub const ACTIVITY_CLASS_PLAN: &str = "plan";
pub const ACTIVITY_CLASS_THOUGHT: &str = "thought";
pub const ACTIVITY_CLASS_LIFECYCLE: &str = "lifecycle";
pub const ACTIVITY_CLASS_GENERIC: &str = "generic";
pub const ACTIVITY_CLASS_SUPPRESSED: &str = "suppressed";

pub const SALIENCE_LOUD: &str = "loud";
pub const SALIENCE_NORMAL: &str = "normal";
pub const SALIENCE_QUIET: &str = "quiet";
pub const SALIENCE_SUPPRESSED: &str = "suppressed";

pub const ACTIVITY_STATUS_PENDING: &str = "pending";
pub const ACTIVITY_STATUS_RUNNING: &str = "running";
pub const ACTIVITY_STATUS_WAITING: &str = "waiting";
pub const ACTIVITY_STATUS_SUCCEEDED: &str = "succeeded";
pub const ACTIVITY_STATUS_FAILED: &str = "failed";
pub const ACTIVITY_STATUS_DENIED: &str = "denied";

/// Default maximum UTF-8 bytes kept in an [`ActivityItem::detail`] payload (#943).
pub const DEFAULT_MAX_ACTIVITY_DETAIL_BYTES: usize = 8192;

/// Domain object acted upon by an [`ActivityItem`].
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActivityObject {
    pub label: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub table: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key: Option<String>,
}

/// One projected `Verb -> Object -> Outcome` card correlated in place by `id` (#943).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActivityItem {
    pub id: String,
    pub class: String,
    pub salience: String,
    pub status: String,
    pub headline: String,
    pub verb: String,
    pub object: ActivityObject,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub outcome: Option<String>,
    pub started_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub finished_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub duration_ms: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub detail: Option<Map<String, Value>>,
}

/// Explicit "never go dark" live run state (#943).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActivityLiveState {
    pub state: String,
    pub label: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub since: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub approval_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub action_id: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub subagent_run_ids: Vec<String>,
}

/// Schema display metadata for an operation handle.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ActivityOperationMeta {
    pub handle: String,
    pub title: Option<String>,
    pub verb: Option<String>,
    pub table: Option<String>,
    pub read_only: bool,
}

/// Viewer-scoped schema display hints and pre-resolved record labels (#943).
///
/// An entry in `resolved_labels` mapped to `None` means the viewing principal lacks
/// `@audience` visibility and MUST render as `"restricted record"`.
#[derive(Clone, Debug, Default)]
pub struct ActivitySchemaDisplay {
    pub operations: BTreeMap<String, ActivityOperationMeta>,
    pub tables: BTreeMap<String, String>,
    pub resolved_labels: BTreeMap<String, Option<String>>,
}

/// Mirrors `VfsApiCallRecord` for lifting `./vfs` `api <handle>` calls (#943).
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActivityVfsApiCallRecord {
    pub tool: String,
    #[serde(default)]
    pub args: Map<String, Value>,
    #[serde(default)]
    pub duration_ms: i64,
    #[serde(default)]
    pub ok: bool,
    #[serde(default)]
    pub status: u16,
}

/// Optional `./vfs` session metrics correlated into projected activity cards.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActivityVfsMetrics {
    #[serde(default)]
    pub api_calls: Vec<ActivityVfsApiCallRecord>,
}

/// Normalized approval row for activity projection.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActivityApprovalRow {
    pub id: String,
    pub operation: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub operation_class: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub params: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub summary: Option<String>,
    pub state: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub requested_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub decided_by: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub decided_via: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub decided_at: Option<String>,
}

/// Normalized transcript entry consumed by [`project_run_activity`].
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActivityTranscriptEntry {
    #[serde(default)]
    pub at: String,
    pub kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub role: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub content: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub thinking: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub usage: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub compaction: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_call_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_calls: Option<Vec<Value>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub provider_state: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub args: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub outcome: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub untrusted: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub r#ref: Option<String>,
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
impl From<&crate::orm::agents::TranscriptEntry> for ActivityTranscriptEntry {
    fn from(e: &crate::orm::agents::TranscriptEntry) -> Self {
        Self {
            at: e.at.clone(),
            kind: e.kind.clone(),
            role: e.role.clone(),
            content: e.content.clone(),
            thinking: e.thinking.clone(),
            model: e.model.clone(),
            usage: e.usage.as_ref().and_then(|u| serde_json::to_value(u).ok()),
            compaction: e.compaction.clone(),
            tool_call_id: e.tool_call_id.clone(),
            tool_calls: e.tool_calls.clone(),
            provider_state: e.provider_state.clone(),
            tool: e.tool.clone(),
            args: e.args.clone(),
            outcome: e.outcome.clone(),
            untrusted: e.untrusted,
            r#ref: e.r#ref.clone(),
        }
    }
}

/// Normalized run row consumed by [`project_run_activity`].
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActivityRunRecord {
    pub id: String,
    pub status: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub outcome: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub detail: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent_name: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub waiting_for: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub input: Option<Map<String, Value>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub created_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub started_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ended_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub lease_heartbeat_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub lease_expires_at: Option<String>,
}

/// Query options for `GET /api/agents/runs/{id}/activity` (#943).
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ActivityQueryOptions {
    pub include_suppressed: bool,
    pub raw: bool,
    pub limit: Option<usize>,
    pub before: Option<String>,
}

/// Input bundle for the pure [`project_run_activity`] engine (#943).
pub struct ProjectRunActivityInput {
    pub run: ActivityRunRecord,
    pub transcript: Vec<ActivityTranscriptEntry>,
    pub approvals: Vec<ActivityApprovalRow>,
    pub vfs_metrics: Option<ActivityVfsMetrics>,
    pub schema_display: Option<ActivitySchemaDisplay>,
    pub visible_records: Option<BTreeMap<String, bool>>,
    pub include_suppressed: bool,
    pub raw: bool,
    pub limit: Option<usize>,
    pub before: Option<String>,
    pub max_detail_bytes: Option<usize>,
    pub redact_secrets: Vec<String>,
    pub now: Option<SystemTime>,
}

/// Output of [`project_run_activity`] (#943).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ProjectRunActivityResult {
    pub run_id: String,
    pub items: Vec<ActivityItem>,
    pub live_state: ActivityLiveState,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub next_before: Option<String>,
    pub total: usize,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub raw_transcript: Option<Vec<ActivityTranscriptEntry>>,
}

fn is_message_tool(name: &str) -> bool {
    matches!(
        name,
        "message_party"
            | "message_user"
            | "comments_post"
            | "reply"
            | "ask_principal"
            | "report_to_coordinator"
    )
}

fn is_file_edit_tool(name: &str) -> bool {
    matches!(
        name,
        "file_attachment"
            | "write"
            | "edit"
            | "write_file"
            | "edit_file"
            | "memory_set"
            | "memory_patch"
            | "memory_delete"
    )
}

fn is_bash_tool(name: &str) -> bool {
    matches!(name, "bash" | "shell" | "exec" | "terminal")
}

fn is_plan_tool(name: &str) -> bool {
    matches!(name, "todo" | "todo_write" | "update_plan" | "checklist")
}

fn is_read_only_builtin(name: &str) -> bool {
    matches!(
        name,
        "search"
            | "web_search"
            | "places_search"
            | "list_attachments"
            | "read_attachment"
            | "memory_list"
            | "memory_get"
            | "search_tools"
            | "discover_tools"
            | "link_reference"
    )
}

fn is_known_api_verb(word: &str) -> bool {
    matches!(
        word,
        "get"
            | "list"
            | "create"
            | "update"
            | "delete"
            | "patch"
            | "cancel"
            | "approve"
            | "deny"
            | "refund"
            | "archive"
            | "submit"
            | "send"
            | "post"
    )
}

fn is_known_api_op_name(name: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    if !lower.contains('_') {
        return false;
    }
    if !lower
        .bytes()
        .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_')
    {
        return false;
    }
    let parts: Vec<&str> = lower.split('_').collect();
    if parts.len() < 2 || parts.iter().any(|p| p.is_empty()) {
        return false;
    }
    is_known_api_verb(parts[0]) || is_known_api_verb(parts[parts.len() - 1])
}

fn redact_value(val: &Value, secrets: &[String]) -> Value {
    match val {
        Value::String(s) => Value::String(redact_text(s, secrets)),
        Value::Array(items) => {
            Value::Array(items.iter().map(|v| redact_value(v, secrets)).collect())
        }
        Value::Object(map) => {
            let mut out = Map::new();
            for (k, v) in map {
                if matches!(
                    k.as_str(),
                    "providerState" | "authorization" | "token" | "secret" | "password"
                ) {
                    out.insert(k.clone(), json!("[REDACTED]"));
                } else {
                    out.insert(k.clone(), redact_value(v, secrets));
                }
            }
            Value::Object(out)
        }
        other => other.clone(),
    }
}

fn truncate_str(s: &str, max_bytes: usize) -> &str {
    let end = floor_char_boundary(s, max_bytes);
    &s[..end]
}

fn cap_activity_detail(detail: Map<String, Value>, max_bytes: usize) -> Option<Map<String, Value>> {
    if detail.is_empty() {
        return None;
    }
    let raw = serde_json::to_string(&detail).unwrap_or_default();
    if raw.len() <= max_bytes {
        return Some(detail);
    }
    let mut trimmed = Map::new();
    for (k, v) in detail {
        match v {
            Value::String(s) if s.len() > 512 => {
                trimmed.insert(
                    k,
                    json!(format!("{}... [truncated]", truncate_str(&s, 512))),
                );
            }
            other => {
                trimmed.insert(k, other);
            }
        }
    }
    trimmed.insert("_truncated".to_owned(), json!(true));
    if serde_json::to_string(&trimmed)
        .map(|s| s.len() <= max_bytes)
        .unwrap_or(false)
    {
        return Some(trimmed);
    }
    let limit = ((max_bytes * 3) / 4).max(128);
    let mut fallback = Map::new();
    fallback.insert("_truncated".to_owned(), json!(true));
    fallback.insert(
        "preview".to_owned(),
        json!(format!("{}...", truncate_str(&raw, limit))),
    );
    Some(fallback)
}

fn camel_flag(s: &str) -> String {
    let mut out = String::new();
    for (i, part) in s.split('-').enumerate() {
        if i == 0 {
            out.push_str(part);
        } else {
            let mut chars = part.chars();
            if let Some(first) = chars.next() {
                for up in first.to_uppercase() {
                    out.push(up);
                }
                out.push_str(chars.as_str());
            }
        }
    }
    out
}

fn trim_quotes(s: &str) -> &str {
    if s.len() >= 2
        && ((s.starts_with('"') && s.ends_with('"')) || (s.starts_with('\'') && s.ends_with('\'')))
    {
        &s[1..s.len() - 1]
    } else {
        s
    }
}

fn has_compound_shell_ops(cmd: &str) -> bool {
    cmd.chars().any(|c| {
        matches!(
            c,
            '|' | ';' | '&' | '<' | '>' | '`' | '$' | '(' | ')' | '\n'
        )
    })
}

fn split_shell_tokens(cmd: &str) -> Vec<String> {
    let mut tokens = Vec::new();
    let mut cur = String::new();
    let mut quote: Option<char> = None;
    for ch in cmd.chars() {
        match quote {
            Some(q) => {
                cur.push(ch);
                if ch == q {
                    quote = None;
                }
            }
            None => {
                if ch.is_whitespace() {
                    if !cur.is_empty() {
                        tokens.push(std::mem::take(&mut cur));
                    }
                } else {
                    if ch == '"' || ch == '\'' {
                        quote = Some(ch);
                    }
                    cur.push(ch);
                }
            }
        }
    }
    if !cur.is_empty() {
        tokens.push(cur);
    }
    tokens
}

fn parse_simple_api_command(cmd: &str) -> Option<(String, Map<String, Value>)> {
    let trimmed = cmd.trim();
    if trimmed.is_empty() || has_compound_shell_ops(trimmed) {
        return None;
    }
    let tokens = split_shell_tokens(trimmed);
    if tokens.len() < 2 || tokens[0] != "api" {
        return None;
    }
    let mut idx = 1usize;
    if tokens.get(idx).map(String::as_str) == Some("call") {
        idx += 1;
    }
    let handle = tokens.get(idx)?.as_str();
    if handle.is_empty() || handle == "list" || handle == "help" || handle.starts_with('-') {
        return None;
    }
    let mut args = Map::new();
    let mut i = idx + 1;
    while i < tokens.len() {
        let tok = &tokens[i];
        if tok.starts_with('{') || tok.starts_with("'{") || tok.starts_with("\"{") {
            if let Ok(Value::Object(parsed)) = serde_json::from_str::<Value>(trim_quotes(tok)) {
                for (k, v) in parsed {
                    args.insert(k, v);
                }
            }
            i += 1;
            continue;
        }
        if let Some(flag) = tok.strip_prefix("--") {
            if let Some((k, v)) = flag.split_once('=') {
                args.insert(camel_flag(k), json!(trim_quotes(v)));
            } else if let Some(neg) = flag.strip_prefix("no-") {
                args.insert(camel_flag(neg), json!(false));
            } else if i + 1 < tokens.len() && !tokens[i + 1].starts_with("--") {
                args.insert(camel_flag(flag), json!(trim_quotes(&tokens[i + 1])));
                i += 1;
            } else {
                args.insert(camel_flag(flag), json!(true));
            }
        }
        i += 1;
    }
    Some((handle.to_owned(), args))
}

fn extract_child_api_ops(cmd: &str) -> Vec<Value> {
    let mut out = Vec::new();
    for segment in cmd.split(['|', ';', '&', '\n']) {
        let tokens = split_shell_tokens(segment.trim());
        if tokens.first().map(String::as_str) != Some("api") {
            continue;
        }
        let mut idx = 1usize;
        if tokens.get(idx).map(String::as_str) == Some("call") {
            idx += 1;
        }
        if let Some(handle) = tokens.get(idx) {
            if !handle.is_empty()
                && handle != "list"
                && handle != "help"
                && !handle.starts_with('-')
            {
                out.push(json!({ "handle": handle }));
            }
        }
    }
    out
}

fn verb_lookup(word: &str) -> Option<(&'static str, bool)> {
    match word {
        "get" | "read" => Some(("Read", true)),
        "list" => Some(("Listed", true)),
        "find" | "search" => Some(("Searched", true)),
        "fetch" => Some(("Fetched", true)),
        "create" => Some(("Created", false)),
        "add" => Some(("Added", false)),
        "update" => Some(("Updated", false)),
        "edit" => Some(("Edited", false)),
        "patch" => Some(("Patched", false)),
        "delete" => Some(("Deleted", false)),
        "remove" => Some(("Removed", false)),
        "cancel" => Some(("Cancelled", false)),
        "approve" => Some(("Approved", false)),
        "deny" => Some(("Denied", false)),
        "send" => Some(("Sent", false)),
        "post" => Some(("Posted", false)),
        "submit" => Some(("Submitted", false)),
        "refund" => Some(("Refunded", false)),
        "archive" => Some(("Archived", false)),
        _ => None,
    }
}

fn humanize_activity_handle(handle: &str) -> (String, String, bool) {
    let clean = handle.replace(['.', '-'], "_");
    let parts: Vec<&str> = clean.split('_').filter(|p| !p.is_empty()).collect();
    if parts.is_empty() {
        return ("Called".to_owned(), handle.to_owned(), false);
    }
    if let Some((verb, ro)) = verb_lookup(&parts[0].to_ascii_lowercase()) {
        let rest = parts[1..].join(" ");
        return (
            verb.to_owned(),
            if rest.is_empty() {
                handle.to_owned()
            } else {
                rest
            },
            ro,
        );
    }
    if let Some((verb, ro)) = verb_lookup(&parts[parts.len() - 1].to_ascii_lowercase()) {
        let rest = parts[..parts.len() - 1].join(" ");
        return (
            verb.to_owned(),
            if rest.is_empty() {
                handle.to_owned()
            } else {
                rest
            },
            ro,
        );
    }
    ("Ran".to_owned(), handle.to_owned(), false)
}

fn singular_word(w: &str) -> String {
    let trimmed = w.trim();
    if trimmed.ends_with("ies") && trimmed.len() > 4 {
        return format!("{}y", &trimmed[..trimmed.len() - 3]);
    }
    if trimmed.ends_with('s') && !trimmed.ends_with("ss") && trimmed.len() > 3 {
        return trimmed[..trimmed.len() - 1].to_owned();
    }
    trimmed.to_owned()
}

fn extract_target_key(args: &Map<String, Value>) -> Option<String> {
    for k in ["id", "key", "orderId", "slug", "recordId", "targetKey"] {
        if let Some(val) = args.get(k).filter(|v| !v.is_null()) {
            let text = match val {
                Value::String(s) => s.trim().to_owned(),
                other => other.to_string(),
            };
            if !text.is_empty() {
                return Some(text);
            }
        }
    }
    None
}

fn lookup_table_key<'a, T>(map: &'a BTreeMap<String, T>, tbl: &str, k: &str) -> Option<&'a T> {
    let ref_key = format!("{tbl}:{k}");
    if let Some(v) = map.get(&ref_key) {
        return Some(v);
    }
    let want_tbl = singular_word(&tbl.to_ascii_lowercase());
    for (entry_key, val) in map {
        if let Some((etbl, ek)) = entry_key.split_once(':') {
            if ek == k && singular_word(&etbl.to_ascii_lowercase()) == want_tbl {
                return Some(val);
            }
        }
    }
    None
}

fn resolve_activity_object(
    base_label: &str,
    table: Option<&str>,
    key: Option<&str>,
    display: Option<&ActivitySchemaDisplay>,
    visible: Option<&BTreeMap<String, bool>>,
) -> ActivityObject {
    if let (Some(tbl), Some(k)) = (
        table.filter(|t| !t.is_empty()),
        key.filter(|k| !k.is_empty()),
    ) {
        if let Some(vis) = visible {
            if !lookup_table_key(vis, tbl, k).copied().unwrap_or(false) {
                return ActivityObject {
                    label: "restricted record".to_owned(),
                    table: Some(tbl.to_owned()),
                    key: None,
                };
            }
        }
        if let Some(disp) = display {
            if let Some(resolved) = lookup_table_key(&disp.resolved_labels, tbl, k) {
                return match resolved {
                    None => ActivityObject {
                        label: "restricted record".to_owned(),
                        table: Some(tbl.to_owned()),
                        key: None,
                    },
                    Some(lbl) => ActivityObject {
                        label: lbl.clone(),
                        table: Some(tbl.to_owned()),
                        key: Some(k.to_owned()),
                    },
                };
            }
        }
        let tbl_label = display
            .and_then(|d| d.tables.get(tbl))
            .filter(|s| !s.is_empty())
            .cloned()
            .unwrap_or_else(|| singular_word(tbl));
        return ActivityObject {
            label: format!("{tbl_label} #{k}"),
            table: Some(tbl.to_owned()),
            key: Some(k.to_owned()),
        };
    }
    if let Some(k) = key.filter(|k| !k.is_empty()) {
        return ActivityObject {
            label: format!("{} #{k}", singular_word(base_label)),
            table: table.filter(|t| !t.is_empty()).map(str::to_owned),
            key: Some(k.to_owned()),
        };
    }
    ActivityObject {
        label: base_label.to_owned(),
        table: table.filter(|t| !t.is_empty()).map(str::to_owned),
        key: None,
    }
}

fn build_api_op_presentation(
    handle: &str,
    args: &Map<String, Value>,
    display: Option<&ActivitySchemaDisplay>,
    visible: Option<&BTreeMap<String, bool>>,
) -> (String, ActivityObject, bool) {
    let (mut verb, target, mut read_only) = humanize_activity_handle(handle);
    let mut table = (target != handle).then(|| target.replace(' ', "_"));
    let mut base_label = target;
    if let Some(meta) = display.and_then(|d| d.operations.get(handle)) {
        if let Some(v) = meta.verb.as_deref().filter(|s| !s.is_empty()) {
            verb = v.to_owned();
        }
        if let Some(t) = meta.table.as_deref().filter(|s| !s.is_empty()) {
            table = Some(t.to_owned());
        }
        if let Some(title) = meta.title.as_deref().filter(|s| !s.is_empty()) {
            base_label = title.to_owned();
        }
        if meta.read_only {
            read_only = true;
        }
    }
    let key = extract_target_key(args);
    let obj = resolve_activity_object(
        &base_label,
        table.as_deref(),
        key.as_deref(),
        display,
        visible,
    );
    (verb, obj, read_only)
}

fn format_headline(verb: &str, obj_label: &str, outcome: Option<&str>) -> String {
    let left = format!("{verb} {obj_label}").trim().to_owned();
    match outcome.filter(|o| !o.is_empty()) {
        Some(o) => format!("{left} -> {o}"),
        None => left,
    }
}

fn duration_ms_between(start: &str, end: &str) -> Option<i64> {
    let s = parse_rfc3339(start)?;
    let e = parse_rfc3339(end)?;
    let diff = e.duration_since(s).ok()?;
    i64::try_from(diff.as_millis()).ok()
}

fn parse_tool_result(raw: &str) -> (bool, bool, String, Option<Map<String, Value>>) {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return (false, false, "succeeded".to_owned(), None);
    }
    if let Ok(Value::Object(parsed)) = serde_json::from_str::<Value>(trimmed) {
        let status = parsed.get("status").and_then(Value::as_u64).unwrap_or(0) as u16;
        let is_error_flag = parsed
            .get("isError")
            .and_then(Value::as_bool)
            .unwrap_or(false)
            || parsed.get("error").is_some_and(|v| !v.is_null())
            || status >= 400;
        if matches!(status, 403 | 409 | 422 | 428) {
            let code = parsed
                .get("code")
                .or_else(|| parsed.get("title"))
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
                .map(str::to_owned)
                .unwrap_or_else(|| format!("HTTP {status}"));
            return (
                true,
                matches!(status, 403 | 428),
                format!("refused ({status} {code})"),
                Some(parsed),
            );
        }
        if is_error_flag {
            let msg = ["detail", "error", "message"]
                .iter()
                .find_map(|k| {
                    parsed
                        .get(*k)
                        .and_then(Value::as_str)
                        .filter(|s| !s.is_empty())
                })
                .unwrap_or("failed");
            return (true, false, truncate_str(msg, 120).to_owned(), Some(parsed));
        }
        if let Some(rows) = parsed.get("rows").and_then(Value::as_array) {
            return (false, false, format!("{} rows", rows.len()), Some(parsed));
        }
        if let Some(items) = parsed.get("items").and_then(Value::as_array) {
            return (false, false, format!("{} items", items.len()), Some(parsed));
        }
        for key in ["status", "state"] {
            if let Some(s) = parsed
                .get(key)
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
            {
                return (false, false, s.to_owned(), Some(parsed));
            }
        }
        return (false, false, "succeeded".to_owned(), Some(parsed));
    }
    let lower = trimmed.to_ascii_lowercase();
    if lower.starts_with("error")
        || lower.starts_with("failed")
        || lower.starts_with("forbidden")
        || lower.starts_with("refused")
        || lower.starts_with("denied")
    {
        return (
            true,
            lower.contains("forbidden") || lower.contains("denied"),
            truncate_str(trimmed, 120).to_owned(),
            None,
        );
    }
    let lines = trimmed.bytes().filter(|&b| b == b'\n').count() + 1;
    if lines > 1 {
        return (false, false, format!("{lines} lines"), None);
    }
    (false, false, truncate_str(trimmed, 80).to_owned(), None)
}

fn synthesize_live_state(
    run: &ActivityRunRecord,
    approvals: &[ActivityApprovalRow],
    now: SystemTime,
) -> ActivityLiveState {
    let since = run
        .started_at
        .as_deref()
        .filter(|s| !s.is_empty())
        .or_else(|| run.created_at.as_deref().filter(|s| !s.is_empty()))
        .map(str::to_owned)
        .unwrap_or_else(|| rfc3339_millis(now));
    if matches!(run.status.as_str(), "done" | "failed" | "cancelled") {
        let outcome = run
            .outcome
            .as_deref()
            .filter(|s| !s.is_empty())
            .unwrap_or(run.status.as_str());
        let end = run
            .ended_at
            .as_deref()
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .unwrap_or(since);
        return ActivityLiveState {
            state: "done".to_owned(),
            label: format!("Run finished ({outcome})"),
            since: Some(end),
            approval_id: None,
            action_id: None,
            subagent_run_ids: Vec::new(),
        };
    }
    let cp = run
        .input
        .as_ref()
        .and_then(|m| m.get("_checkpoint"))
        .and_then(Value::as_object);
    let waiting_for = run
        .waiting_for
        .as_deref()
        .filter(|s| !s.is_empty())
        .or_else(|| cp.and_then(|c| c.get("waitingFor")).and_then(Value::as_str));
    for a in approvals {
        if a.state == "pending" {
            let label = match a
                .summary
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
            {
                Some(sum) => format!("Waiting for approval: {sum}"),
                None => "Waiting for approval".to_owned(),
            };
            let at = a
                .requested_at
                .as_deref()
                .filter(|s| !s.is_empty())
                .map(str::to_owned)
                .unwrap_or(since);
            return ActivityLiveState {
                state: "waiting_for_approval".to_owned(),
                label,
                since: Some(at),
                approval_id: Some(a.id.clone()),
                action_id: None,
                subagent_run_ids: Vec::new(),
            };
        }
    }
    match waiting_for {
        Some("approval") => {
            return ActivityLiveState {
                state: "waiting_for_approval".to_owned(),
                label: "Waiting for approval".to_owned(),
                since: Some(since),
                approval_id: cp
                    .and_then(|c| c.get("approvalId"))
                    .and_then(Value::as_str)
                    .map(str::to_owned),
                action_id: None,
                subagent_run_ids: Vec::new(),
            };
        }
        Some("subagents") => {
            return ActivityLiveState {
                state: "waiting_for_subagent".to_owned(),
                label: "Waiting for sub-agent".to_owned(),
                since: Some(since),
                approval_id: None,
                action_id: None,
                subagent_run_ids: Vec::new(),
            };
        }
        Some("action") => {
            return ActivityLiveState {
                state: "waiting_for_action".to_owned(),
                label: "Waiting for user action submission".to_owned(),
                since: Some(since),
                approval_id: None,
                action_id: cp
                    .and_then(|c| c.get("actionId"))
                    .and_then(Value::as_str)
                    .map(str::to_owned),
                subagent_run_ids: Vec::new(),
            };
        }
        Some("reply") => {
            return ActivityLiveState {
                state: "waiting_for_reply".to_owned(),
                label: "Waiting for reply".to_owned(),
                since: Some(since),
                approval_id: None,
                action_id: None,
                subagent_run_ids: Vec::new(),
            };
        }
        _ => {}
    }
    if let Some(exp_str) = run.lease_expires_at.as_deref().filter(|s| !s.is_empty()) {
        if let Some(exp) = parse_rfc3339(exp_str) {
            if exp < now {
                return ActivityLiveState {
                    state: "timed_out".to_owned(),
                    label: "Run lease expired; awaiting recovery".to_owned(),
                    since: Some(exp_str.to_owned()),
                    approval_id: None,
                    action_id: None,
                    subagent_run_ids: Vec::new(),
                };
            }
        }
    }
    if run.status == "running" {
        let hb = run
            .lease_heartbeat_at
            .as_deref()
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .unwrap_or(since);
        return ActivityLiveState {
            state: "waiting_for_model".to_owned(),
            label: "Waiting for model response".to_owned(),
            since: Some(hb),
            approval_id: None,
            action_id: None,
            subagent_run_ids: Vec::new(),
        };
    }
    let label = if run.status == "queued" {
        "Queued to start"
    } else {
        "Idle"
    };
    ActivityLiveState {
        state: "idle".to_owned(),
        label: label.to_owned(),
        since: Some(since),
        approval_id: None,
        action_id: None,
        subagent_run_ids: Vec::new(),
    }
}

struct Projector<'a> {
    input: &'a ProjectRunActivityInput,
    fallback_at: String,
    max_detail: usize,
    ordered_ids: Vec<String>,
    by_id: BTreeMap<String, ActivityItem>,
    vfs_cursor: usize,
    round: usize,
}

impl<'a> Projector<'a> {
    fn upsert(&mut self, item: ActivityItem) {
        if !self.by_id.contains_key(&item.id) {
            self.ordered_ids.push(item.id.clone());
        }
        self.by_id.insert(item.id.clone(), item);
    }

    fn redact(&self, text: &str) -> String {
        redact_text(text, &self.input.redact_secrets)
    }

    fn cap(&self, detail: Map<String, Value>) -> Option<Map<String, Value>> {
        cap_activity_detail(detail, self.max_detail)
    }

    fn project_tool_call(&mut self, call: &Value, at: &str) {
        let call_id = call
            .get("id")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned();
        let name = call.get("name").and_then(Value::as_str).unwrap_or_default();
        if call_id.is_empty() || name.is_empty() {
            return;
        }
        let redacted_input = call
            .get("input")
            .map(|v| redact_value(v, &self.input.redact_secrets))
            .unwrap_or_else(|| json!({}));
        let args = redacted_input.as_object().cloned().unwrap_or_default();
        if is_bash_tool(name) {
            self.project_bash_call(&call_id, name, &args, at);
            return;
        }
        if is_message_tool(name) {
            let target = args
                .get("to")
                .and_then(Value::as_str)
                .filter(|s| !s.is_empty())
                .unwrap_or("recipient")
                .to_owned();
            let mut det = Map::new();
            det.insert("tool".to_owned(), json!(name));
            det.insert("args".to_owned(), Value::Object(args));
            self.upsert(ActivityItem {
                id: call_id,
                class: ACTIVITY_CLASS_MESSAGE.to_owned(),
                salience: SALIENCE_NORMAL.to_owned(),
                status: ACTIVITY_STATUS_RUNNING.to_owned(),
                headline: format_headline("Messaged", &target, Some("running")),
                verb: "Messaged".to_owned(),
                object: ActivityObject {
                    label: target,
                    table: None,
                    key: None,
                },
                outcome: Some("running".to_owned()),
                started_at: at.to_owned(),
                finished_at: None,
                duration_ms: None,
                detail: self.cap(det),
            });
            return;
        }
        if is_file_edit_tool(name) {
            let target = ["slug", "path", "filename", "name"]
                .iter()
                .find_map(|k| {
                    args.get(*k)
                        .and_then(Value::as_str)
                        .filter(|s| !s.is_empty())
                })
                .unwrap_or("file")
                .to_owned();
            let verb = if name == "memory_delete" {
                "Deleted"
            } else {
                "Edited"
            };
            let mut det = Map::new();
            det.insert("tool".to_owned(), json!(name));
            det.insert("args".to_owned(), Value::Object(args));
            self.upsert(ActivityItem {
                id: call_id,
                class: ACTIVITY_CLASS_FILE_EDIT.to_owned(),
                salience: SALIENCE_NORMAL.to_owned(),
                status: ACTIVITY_STATUS_RUNNING.to_owned(),
                headline: format_headline(verb, &target, Some("running")),
                verb: verb.to_owned(),
                object: ActivityObject {
                    label: target,
                    table: None,
                    key: None,
                },
                outcome: Some("running".to_owned()),
                started_at: at.to_owned(),
                finished_at: None,
                duration_ms: None,
                detail: self.cap(det),
            });
            return;
        }
        if is_plan_tool(name) {
            let mut det = Map::new();
            det.insert("tool".to_owned(), json!(name));
            det.insert("args".to_owned(), Value::Object(args));
            self.upsert(ActivityItem {
                id: call_id,
                class: ACTIVITY_CLASS_PLAN.to_owned(),
                salience: SALIENCE_QUIET.to_owned(),
                status: ACTIVITY_STATUS_RUNNING.to_owned(),
                headline: "Updated plan -> running".to_owned(),
                verb: "Updated".to_owned(),
                object: ActivityObject {
                    label: "plan".to_owned(),
                    table: None,
                    key: None,
                },
                outcome: Some("running".to_owned()),
                started_at: at.to_owned(),
                finished_at: None,
                duration_ms: None,
                detail: self.cap(det),
            });
            return;
        }
        let is_display_op = self
            .input
            .schema_display
            .as_ref()
            .is_some_and(|d| d.operations.contains_key(name));
        if is_display_op || is_known_api_op_name(name) || is_read_only_builtin(name) {
            let (verb, obj, mut ro) = build_api_op_presentation(
                name,
                &args,
                self.input.schema_display.as_ref(),
                self.input.visible_records.as_ref(),
            );
            if is_read_only_builtin(name) {
                ro = true;
            }
            let sal = if ro { SALIENCE_QUIET } else { SALIENCE_NORMAL };
            let mut det = Map::new();
            det.insert("tool".to_owned(), json!(name));
            det.insert("args".to_owned(), Value::Object(args));
            det.insert("transport".to_owned(), json!("mcp"));
            self.upsert(ActivityItem {
                id: call_id,
                class: ACTIVITY_CLASS_API_OP.to_owned(),
                salience: sal.to_owned(),
                status: ACTIVITY_STATUS_RUNNING.to_owned(),
                headline: format_headline(&verb, &obj.label, Some("running")),
                verb,
                object: obj,
                outcome: Some("running".to_owned()),
                started_at: at.to_owned(),
                finished_at: None,
                duration_ms: None,
                detail: self.cap(det),
            });
            return;
        }
        // Unrecognized tool -> honest fallback to "generic" with zero fabricated semantics!
        let mut det = Map::new();
        det.insert("tool".to_owned(), json!(name));
        det.insert("args".to_owned(), Value::Object(args));
        self.upsert(ActivityItem {
            id: call_id,
            class: ACTIVITY_CLASS_GENERIC.to_owned(),
            salience: SALIENCE_NORMAL.to_owned(),
            status: ACTIVITY_STATUS_RUNNING.to_owned(),
            headline: format_headline("Called", name, Some("running")),
            verb: "Called".to_owned(),
            object: ActivityObject {
                label: name.to_owned(),
                table: None,
                key: None,
            },
            outcome: Some("running".to_owned()),
            started_at: at.to_owned(),
            finished_at: None,
            duration_ms: None,
            detail: self.cap(det),
        });
    }

    fn project_bash_call(
        &mut self,
        call_id: &str,
        tool_name: &str,
        args: &Map<String, Value>,
        at: &str,
    ) {
        let cmd = args
            .get("command")
            .and_then(Value::as_str)
            .unwrap_or_default();
        if let Some((handle, mut merged_args)) = parse_simple_api_command(cmd) {
            if let Some(vfs) = &self.input.vfs_metrics {
                if let Some(rec) = vfs.api_calls.get(self.vfs_cursor) {
                    if rec.tool == handle {
                        for (k, v) in &rec.args {
                            merged_args.insert(k.clone(), v.clone());
                        }
                        self.vfs_cursor += 1;
                    }
                }
            }
            let (verb, obj, ro) = build_api_op_presentation(
                &handle,
                &merged_args,
                self.input.schema_display.as_ref(),
                self.input.visible_records.as_ref(),
            );
            let sal = if ro { SALIENCE_QUIET } else { SALIENCE_NORMAL };
            let redacted_args =
                redact_value(&Value::Object(merged_args), &self.input.redact_secrets);
            let mut det = Map::new();
            det.insert("tool".to_owned(), json!(handle));
            det.insert("args".to_owned(), redacted_args);
            det.insert("transport".to_owned(), json!("vfs"));
            self.upsert(ActivityItem {
                id: call_id.to_owned(),
                class: ACTIVITY_CLASS_API_OP.to_owned(),
                salience: sal.to_owned(),
                status: ACTIVITY_STATUS_RUNNING.to_owned(),
                headline: format_headline(&verb, &obj.label, Some("running")),
                verb,
                object: obj,
                outcome: Some("running".to_owned()),
                started_at: at.to_owned(),
                finished_at: None,
                duration_ms: None,
                detail: self.cap(det),
            });
            return;
        }
        if cmd.trim().starts_with("todo") {
            let mut det = Map::new();
            det.insert("command".to_owned(), json!(cmd));
            self.upsert(ActivityItem {
                id: call_id.to_owned(),
                class: ACTIVITY_CLASS_PLAN.to_owned(),
                salience: SALIENCE_QUIET.to_owned(),
                status: ACTIVITY_STATUS_RUNNING.to_owned(),
                headline: "Updated checklist -> running".to_owned(),
                verb: "Updated".to_owned(),
                object: ActivityObject {
                    label: "checklist".to_owned(),
                    table: None,
                    key: None,
                },
                outcome: Some("running".to_owned()),
                started_at: at.to_owned(),
                finished_at: None,
                duration_ms: None,
                detail: self.cap(det),
            });
            return;
        }
        let child_ops = extract_child_api_ops(cmd);
        let short = {
            let trimmed = cmd.trim();
            if trimmed.is_empty() {
                tool_name.to_owned()
            } else {
                truncate_str(trimmed, 64).to_owned()
            }
        };
        let mut det = Map::new();
        det.insert("command".to_owned(), json!(cmd));
        if !child_ops.is_empty() {
            det.insert("childApiOps".to_owned(), Value::Array(child_ops));
        }
        self.upsert(ActivityItem {
            id: call_id.to_owned(),
            class: ACTIVITY_CLASS_BASH.to_owned(),
            salience: SALIENCE_NORMAL.to_owned(),
            status: ACTIVITY_STATUS_RUNNING.to_owned(),
            headline: format_headline("Ran", &short, Some("running")),
            verb: "Ran".to_owned(),
            object: ActivityObject {
                label: short,
                table: None,
                key: None,
            },
            outcome: Some("running".to_owned()),
            started_at: at.to_owned(),
            finished_at: None,
            duration_ms: None,
            detail: self.cap(det),
        });
    }

    fn project_entry(&mut self, idx: usize, entry: &ActivityTranscriptEntry) {
        let at = if entry.at.is_empty() {
            self.fallback_at.clone()
        } else {
            entry.at.clone()
        };
        match entry.kind.as_str() {
            "task" => {
                let text = self
                    .redact(entry.content.as_deref().unwrap_or_default())
                    .trim()
                    .to_owned();
                if text.is_empty() {
                    self.upsert(ActivityItem {
                        id: format!("seq:{idx}"),
                        class: ACTIVITY_CLASS_SUPPRESSED.to_owned(),
                        salience: SALIENCE_SUPPRESSED.to_owned(),
                        status: ACTIVITY_STATUS_SUCCEEDED.to_owned(),
                        headline: "Empty task".to_owned(),
                        verb: "Started".to_owned(),
                        object: ActivityObject {
                            label: "run".to_owned(),
                            table: None,
                            key: None,
                        },
                        outcome: None,
                        started_at: at.clone(),
                        finished_at: Some(at),
                        duration_ms: None,
                        detail: None,
                    });
                } else {
                    let short = truncate_str(&text, 100).to_owned();
                    let agent_label = self
                        .input
                        .run
                        .agent_name
                        .as_deref()
                        .filter(|s| !s.is_empty())
                        .unwrap_or("agent run")
                        .to_owned();
                    let mut det = Map::new();
                    det.insert("task".to_owned(), json!(text));
                    self.upsert(ActivityItem {
                        id: format!("seq:{idx}"),
                        class: ACTIVITY_CLASS_LIFECYCLE.to_owned(),
                        salience: SALIENCE_NORMAL.to_owned(),
                        status: ACTIVITY_STATUS_SUCCEEDED.to_owned(),
                        headline: format!("Started run -> {short}"),
                        verb: "Started".to_owned(),
                        object: ActivityObject {
                            label: agent_label,
                            table: None,
                            key: None,
                        },
                        outcome: Some(short),
                        started_at: at.clone(),
                        finished_at: Some(at),
                        duration_ms: None,
                        detail: self.cap(det),
                    });
                }
            }
            "compaction" => {
                let mut det = Map::new();
                det.insert(
                    "summary".to_owned(),
                    json!(self.redact(entry.content.as_deref().unwrap_or_default())),
                );
                self.upsert(ActivityItem {
                    id: format!("seq:{idx}"),
                    class: ACTIVITY_CLASS_LIFECYCLE.to_owned(),
                    salience: SALIENCE_QUIET.to_owned(),
                    status: ACTIVITY_STATUS_SUCCEEDED.to_owned(),
                    headline: "Compacted conversation history -> succeeded".to_owned(),
                    verb: "Compacted".to_owned(),
                    object: ActivityObject {
                        label: "conversation history".to_owned(),
                        table: None,
                        key: None,
                    },
                    outcome: Some("succeeded".to_owned()),
                    started_at: at.clone(),
                    finished_at: Some(at),
                    duration_ms: None,
                    detail: self.cap(det),
                });
            }
            "note" => self.project_note(idx, entry, &at),
            "credential" => {
                let r = entry
                    .r#ref
                    .as_deref()
                    .filter(|s| !s.is_empty())
                    .unwrap_or("credential");
                self.upsert(ActivityItem {
                    id: format!("seq:{idx}"),
                    class: ACTIVITY_CLASS_SUPPRESSED.to_owned(),
                    salience: SALIENCE_SUPPRESSED.to_owned(),
                    status: ACTIVITY_STATUS_SUCCEEDED.to_owned(),
                    headline: format!("Used credential {r}"),
                    verb: "Used".to_owned(),
                    object: ActivityObject {
                        label: r.to_owned(),
                        table: None,
                        key: None,
                    },
                    outcome: None,
                    started_at: at.clone(),
                    finished_at: Some(at),
                    duration_ms: None,
                    detail: None,
                });
            }
            "completion" => self.project_completion(entry, &at),
            "message" => self.project_tool_result(entry, &at),
            "call" => self.project_call_audit(idx, entry, &at),
            _ => {}
        }
    }

    fn project_note(&mut self, idx: usize, entry: &ActivityTranscriptEntry, at: &str) {
        let text = self
            .redact(entry.content.as_deref().unwrap_or_default())
            .trim()
            .to_owned();
        let lower = text.to_ascii_lowercase();
        if text.is_empty() || lower.starts_with("keepalive") || lower.starts_with("heartbeat") {
            self.upsert(ActivityItem {
                id: format!("seq:{idx}"),
                class: ACTIVITY_CLASS_SUPPRESSED.to_owned(),
                salience: SALIENCE_SUPPRESSED.to_owned(),
                status: ACTIVITY_STATUS_SUCCEEDED.to_owned(),
                headline: text,
                verb: "Tick".to_owned(),
                object: ActivityObject {
                    label: "keepalive".to_owned(),
                    table: None,
                    key: None,
                },
                outcome: None,
                started_at: at.to_owned(),
                finished_at: Some(at.to_owned()),
                duration_ms: None,
                detail: None,
            });
        } else if lower.starts_with("model_failed:")
            || lower.starts_with("error:")
            || lower.contains("budget")
            || lower.contains("timed out")
        {
            let short = truncate_str(&text, 120).to_owned();
            let mut det = Map::new();
            det.insert("message".to_owned(), json!(text));
            self.upsert(ActivityItem {
                id: format!("seq:{idx}"),
                class: ACTIVITY_CLASS_ERROR.to_owned(),
                salience: SALIENCE_LOUD.to_owned(),
                status: ACTIVITY_STATUS_FAILED.to_owned(),
                headline: format!("Run error -> {short}"),
                verb: "Failed".to_owned(),
                object: ActivityObject {
                    label: "run".to_owned(),
                    table: None,
                    key: None,
                },
                outcome: Some(short),
                started_at: at.to_owned(),
                finished_at: Some(at.to_owned()),
                duration_ms: None,
                detail: self.cap(det),
            });
        } else if lower.starts_with("[steer") || lower.contains("steered") {
            let short = truncate_str(&text, 100).to_owned();
            let mut det = Map::new();
            det.insert("note".to_owned(), json!(text));
            self.upsert(ActivityItem {
                id: format!("seq:{idx}"),
                class: ACTIVITY_CLASS_LIFECYCLE.to_owned(),
                salience: SALIENCE_NORMAL.to_owned(),
                status: ACTIVITY_STATUS_SUCCEEDED.to_owned(),
                headline: format!("Steered run -> {short}"),
                verb: "Steered".to_owned(),
                object: ActivityObject {
                    label: "run".to_owned(),
                    table: None,
                    key: None,
                },
                outcome: Some(short),
                started_at: at.to_owned(),
                finished_at: Some(at.to_owned()),
                duration_ms: None,
                detail: self.cap(det),
            });
        } else {
            let short = truncate_str(&text, 120).to_owned();
            let mut det = Map::new();
            det.insert("note".to_owned(), json!(text));
            self.upsert(ActivityItem {
                id: format!("seq:{idx}"),
                class: ACTIVITY_CLASS_LIFECYCLE.to_owned(),
                salience: SALIENCE_QUIET.to_owned(),
                status: ACTIVITY_STATUS_SUCCEEDED.to_owned(),
                headline: short.clone(),
                verb: "Noted".to_owned(),
                object: ActivityObject {
                    label: "run".to_owned(),
                    table: None,
                    key: None,
                },
                outcome: Some(short),
                started_at: at.to_owned(),
                finished_at: Some(at.to_owned()),
                duration_ms: None,
                detail: self.cap(det),
            });
        }
    }

    fn project_completion(&mut self, entry: &ActivityTranscriptEntry, at: &str) {
        self.round += 1;
        if let Some(thinking) = entry.thinking.as_deref() {
            let thought = self.redact(thinking).trim().to_owned();
            if !thought.is_empty() {
                let tid = format!("thought:{}", self.round);
                let (merged, start) = match self.by_id.get(&tid) {
                    Some(prev) => {
                        let prev_text = prev
                            .detail
                            .as_ref()
                            .and_then(|d| d.get("thinking"))
                            .and_then(Value::as_str)
                            .unwrap_or_default();
                        let next = if prev_text.is_empty() {
                            thought
                        } else {
                            format!("{prev_text}\n{thought}")
                        };
                        (next, prev.started_at.clone())
                    }
                    None => (thought, at.to_owned()),
                };
                let short = truncate_str(&merged, 100).to_owned();
                let mut det = Map::new();
                det.insert("thinking".to_owned(), json!(merged));
                self.upsert(ActivityItem {
                    id: tid,
                    class: ACTIVITY_CLASS_THOUGHT.to_owned(),
                    salience: SALIENCE_QUIET.to_owned(),
                    status: ACTIVITY_STATUS_SUCCEEDED.to_owned(),
                    headline: format!("Thought -> {short}"),
                    verb: "Thought".to_owned(),
                    object: ActivityObject {
                        label: "reasoning".to_owned(),
                        table: None,
                        key: None,
                    },
                    outcome: Some(short),
                    started_at: start,
                    finished_at: Some(at.to_owned()),
                    duration_ms: None,
                    detail: self.cap(det),
                });
            }
        }
        let tool_calls = entry.tool_calls.as_deref().unwrap_or(&[]);
        let content = self
            .redact(entry.content.as_deref().unwrap_or_default())
            .trim()
            .to_owned();
        if !content.is_empty() && tool_calls.is_empty() {
            let short = truncate_str(&content, 120).to_owned();
            let mut det = Map::new();
            det.insert("text".to_owned(), json!(content));
            self.upsert(ActivityItem {
                id: format!("assistant:{}", self.round),
                class: ACTIVITY_CLASS_MESSAGE.to_owned(),
                salience: SALIENCE_NORMAL.to_owned(),
                status: ACTIVITY_STATUS_SUCCEEDED.to_owned(),
                headline: format!("Responded -> {short}"),
                verb: "Responded".to_owned(),
                object: ActivityObject {
                    label: "response".to_owned(),
                    table: None,
                    key: None,
                },
                outcome: Some(short),
                started_at: at.to_owned(),
                finished_at: Some(at.to_owned()),
                duration_ms: None,
                detail: self.cap(det),
            });
        }
        for call in tool_calls {
            self.project_tool_call(call, at);
        }
    }

    fn project_tool_result(&mut self, entry: &ActivityTranscriptEntry, at: &str) {
        if entry.role.as_deref() != Some("tool") {
            return;
        }
        let Some(call_id) = entry.tool_call_id.as_deref().filter(|s| !s.is_empty()) else {
            return;
        };
        let res_text = self.redact(entry.content.as_deref().unwrap_or_default());
        let (is_err, denied, summary, parsed) = parse_tool_result(&res_text);
        let next_status = if denied {
            ACTIVITY_STATUS_DENIED
        } else if is_err {
            ACTIVITY_STATUS_FAILED
        } else {
            ACTIVITY_STATUS_SUCCEEDED
        };
        if let Some(mut prev) = self.by_id.get(call_id).cloned() {
            let next_class = if is_err && prev.class != ACTIVITY_CLASS_APPROVAL {
                ACTIVITY_CLASS_ERROR.to_owned()
            } else {
                prev.class.clone()
            };
            let next_sal = if is_err || denied {
                SALIENCE_LOUD.to_owned()
            } else {
                prev.salience.clone()
            };
            let mut det = prev.detail.unwrap_or_default();
            if let Some(obj) = parsed {
                det.insert(
                    "result".to_owned(),
                    redact_value(&Value::Object(obj), &self.input.redact_secrets),
                );
            } else {
                det.insert("result".to_owned(), json!(res_text));
            }
            prev.class = next_class;
            prev.salience = next_sal;
            prev.status = next_status.to_owned();
            prev.headline = format_headline(&prev.verb, &prev.object.label, Some(&summary));
            prev.outcome = Some(summary);
            prev.finished_at = Some(at.to_owned());
            prev.duration_ms = duration_ms_between(&prev.started_at, at);
            prev.detail = self.cap(det);
            self.upsert(prev);
        } else {
            let tool_name = entry
                .tool
                .as_deref()
                .filter(|s| !s.is_empty())
                .unwrap_or("tool");
            let (cls, sal) = if is_err {
                (ACTIVITY_CLASS_ERROR, SALIENCE_LOUD)
            } else {
                (ACTIVITY_CLASS_GENERIC, SALIENCE_NORMAL)
            };
            let mut det = Map::new();
            det.insert("tool".to_owned(), json!(tool_name));
            det.insert("result".to_owned(), json!(res_text));
            self.upsert(ActivityItem {
                id: call_id.to_owned(),
                class: cls.to_owned(),
                salience: sal.to_owned(),
                status: next_status.to_owned(),
                headline: format_headline("Called", tool_name, Some(&summary)),
                verb: "Called".to_owned(),
                object: ActivityObject {
                    label: tool_name.to_owned(),
                    table: None,
                    key: None,
                },
                outcome: Some(summary),
                started_at: at.to_owned(),
                finished_at: Some(at.to_owned()),
                duration_ms: None,
                detail: self.cap(det),
            });
        }
    }

    fn project_call_audit(&mut self, idx: usize, entry: &ActivityTranscriptEntry, at: &str) {
        let tool_name = entry
            .tool
            .as_deref()
            .filter(|s| !s.is_empty())
            .unwrap_or("tool");
        let outcome = entry
            .outcome
            .as_deref()
            .filter(|s| !s.is_empty())
            .unwrap_or("done");
        match outcome {
            "done" => self.upsert(ActivityItem {
                id: format!("call-audit:{idx}"),
                class: ACTIVITY_CLASS_SUPPRESSED.to_owned(),
                salience: SALIENCE_SUPPRESSED.to_owned(),
                status: ACTIVITY_STATUS_SUCCEEDED.to_owned(),
                headline: format!("Audit {tool_name} -> done"),
                verb: "Audited".to_owned(),
                object: ActivityObject {
                    label: tool_name.to_owned(),
                    table: None,
                    key: None,
                },
                outcome: Some(outcome.to_owned()),
                started_at: at.to_owned(),
                finished_at: Some(at.to_owned()),
                duration_ms: None,
                detail: None,
            }),
            "approval_required" => self.upsert(ActivityItem {
                id: format!("call-audit:{idx}"),
                class: ACTIVITY_CLASS_APPROVAL.to_owned(),
                salience: SALIENCE_LOUD.to_owned(),
                status: ACTIVITY_STATUS_WAITING.to_owned(),
                headline: format_headline("Awaiting approval for", tool_name, Some("pending")),
                verb: "Awaiting approval for".to_owned(),
                object: ActivityObject {
                    label: tool_name.to_owned(),
                    table: None,
                    key: None,
                },
                outcome: Some("pending".to_owned()),
                started_at: at.to_owned(),
                finished_at: None,
                duration_ms: None,
                detail: None,
            }),
            _ => {
                let st = if matches!(outcome, "tool_not_allowed" | "refused") {
                    ACTIVITY_STATUS_DENIED
                } else {
                    ACTIVITY_STATUS_FAILED
                };
                self.upsert(ActivityItem {
                    id: format!("call-audit:{idx}"),
                    class: ACTIVITY_CLASS_ERROR.to_owned(),
                    salience: SALIENCE_LOUD.to_owned(),
                    status: st.to_owned(),
                    headline: format_headline("Refused", tool_name, Some(outcome)),
                    verb: "Refused".to_owned(),
                    object: ActivityObject {
                        label: tool_name.to_owned(),
                        table: None,
                        key: None,
                    },
                    outcome: Some(outcome.to_owned()),
                    started_at: at.to_owned(),
                    finished_at: None,
                    duration_ms: None,
                    detail: None,
                });
            }
        }
    }
}

/// Pure, deterministic projection of an `AgentRun` transcript, approvals, and optional `./vfs`
/// metrics into the 11-class semantic activity feed (#943).
pub fn project_run_activity(input: ProjectRunActivityInput) -> ProjectRunActivityResult {
    let now = input.now.unwrap_or_else(SystemTime::now);
    let fallback_at = input
        .run
        .started_at
        .as_deref()
        .filter(|s| !s.is_empty())
        .or_else(|| input.run.created_at.as_deref().filter(|s| !s.is_empty()))
        .map(str::to_owned)
        .unwrap_or_else(|| rfc3339_millis(now));
    let max_detail = input
        .max_detail_bytes
        .filter(|&n| n >= 256)
        .unwrap_or(DEFAULT_MAX_ACTIVITY_DETAIL_BYTES);

    let mut proj = Projector {
        input: &input,
        fallback_at: fallback_at.clone(),
        max_detail,
        ordered_ids: Vec::new(),
        by_id: BTreeMap::new(),
        vfs_cursor: 0,
        round: 0,
    };

    for (idx, entry) in input.transcript.iter().enumerate() {
        proj.project_entry(idx, entry);
    }

    for a in &input.approvals {
        let st = match a.state.as_str() {
            "approved" | "used" => ACTIVITY_STATUS_SUCCEEDED,
            "denied" => ACTIVITY_STATUS_DENIED,
            "superseded" => ACTIVITY_STATUS_FAILED,
            _ => ACTIVITY_STATUS_WAITING,
        };
        let start = a
            .requested_at
            .as_deref()
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .unwrap_or_else(|| fallback_at.clone());
        let lbl = a
            .summary
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(a.operation.as_str());
        let verb = if st == ACTIVITY_STATUS_WAITING {
            "Awaiting approval for"
        } else {
            "Approval for"
        };
        let mut det = Map::new();
        det.insert("approvalId".to_owned(), json!(a.id));
        det.insert("operation".to_owned(), json!(a.operation));
        if let Some(oc) = &a.operation_class {
            det.insert("operationClass".to_owned(), json!(oc));
        }
        det.insert("state".to_owned(), json!(a.state));
        if let Some(p) = &a.params {
            det.insert("params".to_owned(), redact_value(p, &input.redact_secrets));
        }
        if let Some(by) = &a.decided_by {
            det.insert("decidedBy".to_owned(), json!(by));
        }
        if let Some(via) = &a.decided_via {
            det.insert("decidedVia".to_owned(), json!(via));
        }
        let dur = a
            .decided_at
            .as_deref()
            .and_then(|end| duration_ms_between(&start, end));
        proj.upsert(ActivityItem {
            id: format!("approval:{}", a.id),
            class: ACTIVITY_CLASS_APPROVAL.to_owned(),
            salience: SALIENCE_LOUD.to_owned(),
            status: st.to_owned(),
            headline: format_headline(verb, lbl, Some(&a.state)),
            verb: verb.to_owned(),
            object: ActivityObject {
                label: lbl.to_owned(),
                table: None,
                key: None,
            },
            outcome: Some(a.state.clone()),
            started_at: start,
            finished_at: a.decided_at.clone(),
            duration_ms: dur,
            detail: proj.cap(det),
        });
    }

    if matches!(input.run.status.as_str(), "failed" | "cancelled") {
        let end_at = input
            .run
            .ended_at
            .as_deref()
            .filter(|s| !s.is_empty())
            .unwrap_or(&fallback_at)
            .to_owned();
        for id in &proj.ordered_ids {
            if let Some(it) = proj.by_id.get_mut(id) {
                if matches!(
                    it.status.as_str(),
                    ACTIVITY_STATUS_RUNNING | ACTIVITY_STATUS_PENDING
                ) {
                    it.status = ACTIVITY_STATUS_FAILED.to_owned();
                    it.salience = SALIENCE_LOUD.to_owned();
                    it.outcome = Some("interrupted".to_owned());
                    it.headline = format_headline(&it.verb, &it.object.label, Some("interrupted"));
                    it.finished_at = Some(end_at.clone());
                    it.duration_ms = duration_ms_between(&it.started_at, &end_at);
                }
            }
        }
    }

    let live_state = synthesize_live_state(&input.run, &input.approvals, now);
    if live_state.state != "done" {
        let sal = if matches!(
            live_state.state.as_str(),
            "waiting_for_approval" | "timed_out"
        ) {
            SALIENCE_LOUD
        } else {
            SALIENCE_NORMAL
        };
        let st = if live_state.state == "timed_out" {
            ACTIVITY_STATUS_FAILED
        } else {
            ACTIVITY_STATUS_WAITING
        };
        let since = live_state
            .since
            .clone()
            .unwrap_or_else(|| fallback_at.clone());
        let mut det = Map::new();
        det.insert("liveState".to_owned(), json!(live_state.state));
        if let Some(aid) = &live_state.approval_id {
            det.insert("approvalId".to_owned(), json!(aid));
        }
        if let Some(act) = &live_state.action_id {
            det.insert("actionId".to_owned(), json!(act));
        }
        proj.upsert(ActivityItem {
            id: "lifecycle:live".to_owned(),
            class: ACTIVITY_CLASS_LIFECYCLE.to_owned(),
            salience: sal.to_owned(),
            status: st.to_owned(),
            headline: live_state.label.clone(),
            verb: "State".to_owned(),
            object: ActivityObject {
                label: live_state.state.clone(),
                table: None,
                key: None,
            },
            outcome: Some(live_state.label.clone()),
            started_at: since,
            finished_at: None,
            duration_ms: None,
            detail: proj.cap(det),
        });
    }

    let mut items: Vec<ActivityItem> = proj
        .ordered_ids
        .iter()
        .filter_map(|id| proj.by_id.get(id).cloned())
        .filter(|it| {
            input.include_suppressed
                || (it.class != ACTIVITY_CLASS_SUPPRESSED && it.salience != SALIENCE_SUPPRESSED)
        })
        .collect();
    let total = items.len();

    if let Some(before) = input.before.as_deref().filter(|s| !s.is_empty()) {
        if let Some(pos) = items.iter().position(|it| it.id == before) {
            items.truncate(pos);
        }
    }
    let mut next_before = None;
    if let Some(limit) = input.limit.filter(|&l| l > 0) {
        if items.len() > limit {
            let start = items.len() - limit;
            items = items.split_off(start);
            next_before = items.first().map(|it| it.id.clone());
        }
    }

    let raw_transcript = input.raw.then(|| {
        input
            .transcript
            .iter()
            .map(|e| {
                let mut cp = e.clone();
                if let Some(c) = &cp.content {
                    cp.content = Some(redact_text(c, &input.redact_secrets));
                }
                if let Some(t) = &cp.thinking {
                    cp.thinking = Some(redact_text(t, &input.redact_secrets));
                }
                cp.provider_state = None;
                cp
            })
            .collect()
    });

    ProjectRunActivityResult {
        run_id: input.run.id,
        items,
        live_state,
        next_before,
        total,
        raw_transcript,
    }
}
