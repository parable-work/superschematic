//! Ephemeral dynamic secure UI links (`@agents("actions")` / `AgentAction`).
//!
//! Agents communicating over iMessage/email/group chats can request a short,
//! mobile-friendly ephemeral link (`/a/<id>`) via `request_action` to collect
//! structured input, approvals, and one-shot sealed secrets (e.g. a credit card
//! or OTP) in one step, without raw LLM HTML/JS or exposing secrets to prompts,
//! transcripts, logs, or `bash` sandboxes.
//!
//! Sealed inputs are encrypted at rest with AES-256-GCM (`aws_lc_rs::aead::AES_256_GCM`),
//! referenced only as opaque `ephemeral://<actionId>/<blockId>` handles,
//! consumed ONCE via the isolated credential broker / sealed [`Injection`], and
//! hard-wiped immediately on consumption, cancellation, expiry, or run end.

use std::collections::{BTreeMap, BTreeSet};
use std::fmt;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use aws_lc_rs::aead::{Aad, LessSafeKey, Nonce, UnboundKey, AES_256_GCM, NONCE_LEN};
use aws_lc_rs::rand::{SecureRandom, SystemRandom};
use base64::engine::general_purpose::{STANDARD, STANDARD_NO_PAD, URL_SAFE, URL_SAFE_NO_PAD};
use base64::Engine;
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::auth::{covers, Principal};
use crate::providers::{
    CredentialListing, CredentialProvider, CredentialQuery, Injection, InjectionError,
    InjectionTarget, SecretValue,
};
use crate::BoxError;

use super::permissions;

/// Opaque credential handle prefix for one-shot sealed secrets submitted via `/a/<id>`.
pub const EPHEMERAL_CREDENTIAL_PREFIX: &str = "ephemeral://";

/// Lifecycle state constants for an ephemeral `AgentAction`.
pub const ACTION_OPEN: &str = "open";
pub const ACTION_SUBMITTED: &str = "submitted";
pub const ACTION_CANCELLED: &str = "cancelled";
pub const ACTION_EXPIRED: &str = "expired";

/// Error returned by action validation, storage, or secret handling.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ActionError {
    pub status: u16,
    pub code: String,
    pub message: String,
}

impl ActionError {
    pub fn new(status: u16, code: impl Into<String>, message: impl Into<String>) -> Self {
        Self {
            status,
            code: code.into(),
            message: message.into(),
        }
    }
}

impl fmt::Display for ActionError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for ActionError {}

/// Reference link shown in an action's context header.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActionLink {
    pub label: String,
    pub table: String,
    pub key: String,
}

/// Target record reference for `@audience` / `Grant` visibility checks.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActionTarget {
    pub table: String,
    pub key: String,
}

/// Context header explaining why the agent needs input and what record it belongs to.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActionContext {
    pub reason: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub title: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub summary: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub target: Option<ActionTarget>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub run_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub task_id: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub links: Vec<ActionLink>,
}

/// One selectable option in a `select` or `radio` block.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActionOption {
    pub value: String,
    pub label: String,
}

/// One automated verification check shown inside a `diff_preview` block.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DiffPreviewCheck {
    pub name: String,
    pub status: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub detail: Option<String>,
}

/// One typed declarative UI block inside an [`ActionSpec`]. Raw HTML/JS is forbidden.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActionBlock {
    pub id: String,
    #[serde(rename = "type")]
    pub block_type: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub label: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub permission: Option<String>,
    #[serde(default)]
    pub required: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub table: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub fields: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub approval_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub summary: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub diff: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub migration_plan: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub preview_url: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub commit_sha: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub migration_hash: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub checks: Vec<DiffPreviewCheck>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub site: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub selector: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub header: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub kind: Option<String>,
    #[serde(default)]
    pub multiline: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub placeholder: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_length: Option<u32>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub options: Vec<ActionOption>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub variant: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub min: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub accept: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_bytes: Option<u64>,
}

/// Strictly validated declarative JSON UI spec served at `/a/<id>`.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActionSpec {
    pub context: ActionContext,
    pub blocks: Vec<ActionBlock>,
}

/// Metadata of a one-shot sealed secret handle (never contains plaintext).
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EphemeralRefInfo {
    #[serde(rename = "ref")]
    pub reference: String,
    pub block_id: String,
    pub kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub site: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub selector: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub header: Option<String>,
    pub expires_at: String,
}

/// Persisted state of an ephemeral `AgentAction`.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActionRecord {
    pub id: String,
    pub run_id: String,
    pub agent_id: String,
    pub agent_name: String,
    pub state: String,
    pub spec: ActionSpec,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub target: Option<ActionTarget>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub values: BTreeMap<String, Value>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub ephemeral_refs: Vec<EphemeralRefInfo>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub approval_decisions: BTreeMap<String, String>,
    pub created_at: String,
    pub expires_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub submitted_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub submitted_by: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cancelled_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cancelled_by: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expired_at: Option<String>,
}

/// Block view returned by `GET /a/<id>` with per-block RBAC evaluated for the caller.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActionBlockView {
    #[serde(flatten)]
    pub block: ActionBlock,
    pub allowed: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub required_permission: Option<String>,
}

/// JSON view returned by `GET /a/<id>` for an authenticated, authorized caller.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ActionView {
    pub id: String,
    pub run_id: String,
    pub agent_name: String,
    pub state: String,
    pub expires_at: String,
    pub context: ActionContext,
    pub blocks: Vec<ActionBlockView>,
    pub can_submit: bool,
}

const VALID_BLOCK_TYPES: &[&str] = &[
    "record_preview",
    "diff_preview",
    "approval",
    "credential_picker",
    "account_picker",
    "file_upload",
    "text",
    "select",
    "date",
    "boolean",
    "sealed",
];

const VALID_SEALED_KINDS: &[&str] = &["card", "otp", "secret", "password", "token"];

const UNSAFE_TAGS: &[&str] = &[
    "script", "iframe", "object", "embed", "svg", "style", "link", "meta", "img", "form", "input",
    "a",
];

fn has_unsafe_html(text: &str) -> bool {
    let lower = text.to_ascii_lowercase();
    if lower.contains("javascript:") || lower.contains("vbscript:") {
        return true;
    }
    if lower.contains("data:") && lower.contains("text/html") {
        return true;
    }
    // Check for raw HTML tags such as <script>, </script>, <iframe ...>, <svg ...>
    let bytes = lower.as_bytes();
    for (idx, &b) in bytes.iter().enumerate() {
        if b == b'<' {
            let mut rest = lower[idx + 1..].trim_start();
            if let Some(after_slash) = rest.strip_prefix('/') {
                rest = after_slash.trim_start();
            }
            for tag in UNSAFE_TAGS {
                if let Some(after) = rest.strip_prefix(tag) {
                    if after.is_empty()
                        || after.starts_with(|c: char| c.is_whitespace() || c == '>' || c == '/')
                    {
                        return true;
                    }
                }
            }
        }
    }
    // Check for inline HTML event handlers such as onclick=, onerror=, onload=
    let mut rest = lower.as_str();
    while let Some(pos) = rest.find("on") {
        let before_ok = pos == 0 || !rest.as_bytes()[pos - 1].is_ascii_alphanumeric();
        let after = &rest[pos + 2..];
        let name_len = after
            .bytes()
            .take_while(|c| c.is_ascii_alphabetic())
            .count();
        if before_ok && name_len >= 2 {
            let tail = after[name_len..].trim_start();
            if tail.starts_with('=') {
                return true;
            }
        }
        rest = &rest[pos + 2..];
    }
    false
}

fn check_safe_text(field: &str, text: Option<&str>) -> Result<(), ActionError> {
    if let Some(val) = text {
        if has_unsafe_html(val) {
            return Err(ActionError::new(
                400,
                "invalid_action_spec",
                format!("{field} must not contain raw HTML, script, or event handlers"),
            ));
        }
    }
    Ok(())
}

fn valid_block_id(id: &str) -> bool {
    if id.is_empty() || id.len() > 64 {
        return false;
    }
    let mut chars = id.chars();
    let Some(first) = chars.next() else {
        return false;
    };
    if !first.is_ascii_alphanumeric() {
        return false;
    }
    chars.all(|c| c.is_ascii_alphanumeric() || matches!(c, '.' | '_' | '-'))
}

fn valid_http_site(site: &str) -> bool {
    let lower = site.to_ascii_lowercase();
    let rest = if let Some(r) = lower.strip_prefix("https://") {
        r
    } else if let Some(r) = lower.strip_prefix("http://") {
        r
    } else {
        return false;
    };
    let host = rest.split('/').next().unwrap_or_default();
    !host.is_empty() && !host.contains(char::is_whitespace)
}

/// Strictly validates a declarative [`ActionSpec`], rejecting raw HTML/JS,
/// unknown block types, duplicate IDs, and invalid fields.
pub fn validate_action_spec(spec: &ActionSpec) -> Result<(), ActionError> {
    if spec.context.reason.trim().is_empty() {
        return Err(ActionError::new(
            400,
            "invalid_action_spec",
            "spec.context.reason is required",
        ));
    }
    check_safe_text("spec.context.reason", Some(&spec.context.reason))?;
    check_safe_text("spec.context.title", spec.context.title.as_deref())?;
    check_safe_text("spec.context.summary", spec.context.summary.as_deref())?;
    for (i, link) in spec.context.links.iter().enumerate() {
        check_safe_text(&format!("spec.context.links[{i}].label"), Some(&link.label))?;
    }
    if spec.blocks.is_empty() {
        return Err(ActionError::new(
            400,
            "invalid_action_spec",
            "spec.blocks must contain at least one block",
        ));
    }
    if spec.blocks.len() > 32 {
        return Err(ActionError::new(
            400,
            "invalid_action_spec",
            "spec.blocks may contain at most 32 blocks",
        ));
    }
    let mut seen = BTreeSet::new();
    for (i, b) in spec.blocks.iter().enumerate() {
        if !valid_block_id(&b.id) {
            return Err(ActionError::new(
                400,
                "invalid_action_spec",
                format!("spec.blocks[{i}].id is invalid"),
            ));
        }
        if !seen.insert(b.id.clone()) {
            return Err(ActionError::new(
                400,
                "invalid_action_spec",
                format!("duplicate block id {:?}", b.id),
            ));
        }
        if !VALID_BLOCK_TYPES.contains(&b.block_type.as_str()) {
            return Err(ActionError::new(
                400,
                "invalid_action_spec",
                format!("unsupported block type {:?}", b.block_type),
            ));
        }
        check_safe_text(&format!("spec.blocks[{i}].label"), b.label.as_deref())?;
        check_safe_text(
            &format!("spec.blocks[{i}].description"),
            b.description.as_deref(),
        )?;
        check_safe_text(&format!("spec.blocks[{i}].summary"), b.summary.as_deref())?;
        check_safe_text(
            &format!("spec.blocks[{i}].placeholder"),
            b.placeholder.as_deref(),
        )?;
        match b.block_type.as_str() {
            "record_preview" => {
                if b.table.as_deref().unwrap_or_default().is_empty()
                    || b.key.as_deref().unwrap_or_default().is_empty()
                {
                    return Err(ActionError::new(
                        400,
                        "invalid_action_spec",
                        format!("record_preview block {:?} requires table and key", b.id),
                    ));
                }
            }
            "diff_preview" => validate_diff_preview(i, b)?,
            "approval" => {
                if b.approval_id.as_deref().unwrap_or_default().is_empty() {
                    return Err(ActionError::new(
                        400,
                        "invalid_action_spec",
                        format!("approval block {:?} requires approvalId", b.id),
                    ));
                }
            }
            "select" => {
                if b.options.is_empty() {
                    return Err(ActionError::new(
                        400,
                        "invalid_action_spec",
                        format!("select block {:?} requires at least one option", b.id),
                    ));
                }
                for (j, opt) in b.options.iter().enumerate() {
                    if opt.value.is_empty() || opt.label.is_empty() {
                        return Err(ActionError::new(
                            400,
                            "invalid_action_spec",
                            format!(
                                "select block {:?} option {j} requires value and label",
                                b.id
                            ),
                        ));
                    }
                    check_safe_text(
                        &format!("spec.blocks[{i}].options[{j}].label"),
                        Some(&opt.label),
                    )?;
                }
            }
            "sealed" => {
                let kind = b.kind.as_deref().unwrap_or("secret");
                if !VALID_SEALED_KINDS.contains(&kind) {
                    return Err(ActionError::new(
                        400,
                        "invalid_action_spec",
                        format!("sealed block {:?} has invalid kind {:?}", b.id, kind),
                    ));
                }
                if let Some(site) = b.site.as_deref() {
                    if !valid_http_site(site) {
                        return Err(ActionError::new(
                            400,
                            "invalid_action_spec",
                            format!("sealed block {:?} has invalid site URL", b.id),
                        ));
                    }
                }
            }
            _ => {}
        }
    }
    Ok(())
}

fn validate_diff_preview(i: usize, b: &ActionBlock) -> Result<(), ActionError> {
    if b.diff.as_deref().is_some_and(|d| d.len() > 65_536) {
        return Err(ActionError::new(
            400,
            "invalid_action_spec",
            format!("diff_preview block {:?} diff exceeds 65536 bytes", b.id),
        ));
    }
    if b.migration_plan
        .as_deref()
        .is_some_and(|m| m.len() > 65_536)
    {
        return Err(ActionError::new(
            400,
            "invalid_action_spec",
            format!(
                "diff_preview block {:?} migrationPlan exceeds 65536 bytes",
                b.id
            ),
        ));
    }
    if let Some(url) = b.preview_url.as_deref().filter(|u| !u.is_empty()) {
        if !valid_http_site(url) {
            return Err(ActionError::new(
                400,
                "invalid_action_spec",
                format!("diff_preview block {:?} has invalid previewUrl", b.id),
            ));
        }
    }
    check_safe_text(
        &format!("spec.blocks[{i}].commitSha"),
        b.commit_sha.as_deref(),
    )?;
    check_safe_text(
        &format!("spec.blocks[{i}].migrationHash"),
        b.migration_hash.as_deref(),
    )?;
    for (j, chk) in b.checks.iter().enumerate() {
        if chk.name.trim().is_empty() {
            return Err(ActionError::new(
                400,
                "invalid_action_spec",
                format!("diff_preview block {:?} check {j} requires name", b.id),
            ));
        }
        if !matches!(chk.status.as_str(), "passed" | "failed" | "warn") {
            return Err(ActionError::new(
                400,
                "invalid_action_spec",
                format!(
                    "diff_preview block {:?} check {j} status must be passed, failed, or warn",
                    b.id
                ),
            ));
        }
        check_safe_text(
            &format!("spec.blocks[{i}].checks[{j}].name"),
            Some(&chk.name),
        )?;
        check_safe_text(
            &format!("spec.blocks[{i}].checks[{j}].detail"),
            chk.detail.as_deref(),
        )?;
    }
    Ok(())
}

/// Default RBAC permission required for a given UI block.
pub fn default_block_permission(block: &ActionBlock) -> Option<&str> {
    if let Some(perm) = block.permission.as_deref().filter(|p| !p.is_empty()) {
        return Some(perm);
    }
    match block.block_type.as_str() {
        "approval" => Some(permissions::APPROVE),
        "credential_picker" => Some(permissions::CREDENTIALS),
        _ => None,
    }
}

/// Evaluates per-block RBAC for `principal` on `record`, by the dotted rule.
pub fn evaluate_action_view(record: &ActionRecord, principal: &Principal) -> ActionView {
    evaluate_action_view_by(record, principal, |held, need| {
        held.iter().any(|p| covers(p, need))
    })
}

/// [`evaluate_action_view`] with `holds` deciding whether permissions held
/// grant a block's permission: the agents' [`super::Agents::holds_permission`],
/// the project's matcher when it gives one (D103, #587).
pub fn evaluate_action_view_by(
    record: &ActionRecord,
    principal: &Principal,
    holds: impl Fn(&[String], &str) -> bool,
) -> ActionView {
    let mut blocks = Vec::with_capacity(record.spec.blocks.len());
    let mut can_submit = false;
    for block in &record.spec.blocks {
        let req = default_block_permission(block);
        let allowed = match req {
            None => true,
            Some(need) => holds(&principal.permissions, need),
        };
        if !matches!(block.block_type.as_str(), "record_preview" | "diff_preview") && allowed {
            can_submit = true;
        }
        blocks.push(ActionBlockView {
            block: block.clone(),
            allowed,
            required_permission: req.map(str::to_owned),
        });
    }
    ActionView {
        id: record.id.clone(),
        run_id: record.run_id.clone(),
        agent_name: record.agent_name.clone(),
        state: record.state.clone(),
        expires_at: record.expires_at.clone(),
        context: record.spec.context.clone(),
        blocks,
        can_submit,
    }
}

// ---- AES-256-GCM one-shot EphemeralSecretStore ----

/// Input encrypted at rest by [`EphemeralSecretStore::seal`].
#[derive(Clone, Debug)]
pub struct SealSecretInput {
    pub run_id: String,
    pub action_id: String,
    pub block_id: String,
    pub kind: String,
    pub value: String,
    pub site: Option<String>,
    pub selector: Option<String>,
    pub header: Option<String>,
    pub expires_at: SystemTime,
}

/// One-shot encrypted store for sealed secrets collected via `/a/<id>`.
#[async_trait]
pub trait EphemeralSecretStore: Send + Sync {
    async fn seal(&self, input: SealSecretInput) -> Result<EphemeralRefInfo, BoxError>;
    async fn consume(
        &self,
        reference: &str,
        run_id: &str,
        target: &InjectionTarget,
        now: SystemTime,
    ) -> Result<Injection, BoxError>;
    async fn has_active_for_run(&self, run_id: &str, now: SystemTime) -> Result<bool, BoxError>;
    async fn wipe_action(&self, action_id: &str) -> Result<(), BoxError>;
    async fn wipe_run(&self, run_id: &str) -> Result<(), BoxError>;
}

/// Decodes a 32-byte AES-256 key from 64 hex characters or base64/base64url.
pub fn parse_aes256_key(raw: &str) -> Result<[u8; 32], ActionError> {
    let trimmed = raw.trim();
    if trimmed.len() == 64 && trimmed.bytes().all(|b| b.is_ascii_hexdigit()) {
        let mut out = [0u8; 32];
        for i in 0..32 {
            out[i] = u8::from_str_radix(&trimmed[i * 2..i * 2 + 2], 16)
                .map_err(|_| ActionError::new(400, "invalid_key", "invalid hex AES-256 key"))?;
        }
        return Ok(out);
    }
    for engine in [&STANDARD, &STANDARD_NO_PAD, &URL_SAFE, &URL_SAFE_NO_PAD] {
        if let Ok(bytes) = engine.decode(trimmed) {
            if bytes.len() == 32 {
                let mut out = [0u8; 32];
                out.copy_from_slice(&bytes);
                return Ok(out);
            }
        }
    }
    Err(ActionError::new(
        400,
        "invalid_key",
        "AES-256 key must be 32 bytes encoded as hex or base64",
    ))
}

struct SealedEnvelope {
    run_id: String,
    action_id: String,
    site: Option<String>,
    selector: Option<String>,
    header: Option<String>,
    expires_at: SystemTime,
    nonce: [u8; NONCE_LEN],
    ciphertext: Vec<u8>,
}

impl Drop for SealedEnvelope {
    fn drop(&mut self) {
        self.ciphertext.fill(0);
        self.nonce.fill(0);
    }
}

/// In-memory AES-256-GCM one-shot secret store backed by `aws_lc_rs::aead::AES_256_GCM`.
pub struct MemoryEphemeralSecretStore {
    key: LessSafeKey,
    rng: SystemRandom,
    entries: Mutex<BTreeMap<String, SealedEnvelope>>,
}

impl MemoryEphemeralSecretStore {
    /// Builds a store with the supplied 32-byte key, or a fresh random key when `None`.
    pub fn new(raw_key: Option<[u8; 32]>) -> Result<Self, ActionError> {
        let rng = SystemRandom::new();
        let mut key_bytes = match raw_key {
            Some(k) => k,
            None => {
                let mut buf = [0u8; 32];
                rng.fill(&mut buf).map_err(|_| {
                    ActionError::new(500, "failed", "failed to generate ephemeral AES-256 key")
                })?;
                buf
            }
        };
        let unbound = UnboundKey::new(&AES_256_GCM, &key_bytes)
            .map_err(|_| ActionError::new(500, "failed", "invalid AES-256 key"))?;
        key_bytes.fill(0);
        Ok(Self {
            key: LessSafeKey::new(unbound),
            rng,
            entries: Mutex::new(BTreeMap::new()),
        })
    }
}

fn origin_of(url: &str) -> String {
    let trimmed = url.trim().trim_end_matches('/');
    if let Some((scheme, rest)) = trimmed.split_once("://") {
        let host = rest.split('/').next().unwrap_or_default();
        format!(
            "{}://{}",
            scheme.to_ascii_lowercase(),
            host.to_ascii_lowercase()
        )
    } else {
        trimmed.to_ascii_lowercase()
    }
}

fn same_site(pinned: Option<&str>, target: &str) -> bool {
    match pinned.filter(|s| !s.is_empty()) {
        None => true,
        Some(site) => origin_of(site) == origin_of(target),
    }
}

#[async_trait]
impl EphemeralSecretStore for MemoryEphemeralSecretStore {
    async fn seal(&self, input: SealSecretInput) -> Result<EphemeralRefInfo, BoxError> {
        if input.run_id.is_empty()
            || input.action_id.is_empty()
            || input.block_id.is_empty()
            || input.value.is_empty()
        {
            return Err(Box::new(ActionError::new(
                400,
                "invalid_sealed_value",
                "seal requires runId, actionId, blockId, and non-empty value",
            )));
        }
        let kind = if input.kind.is_empty() {
            "secret".to_owned()
        } else {
            input.kind
        };
        let reference = format!(
            "{EPHEMERAL_CREDENTIAL_PREFIX}{}/{}",
            input.action_id, input.block_id
        );
        let mut nonce_bytes = [0u8; NONCE_LEN];
        self.rng
            .fill(&mut nonce_bytes)
            .map_err(|_| ActionError::new(500, "failed", "random nonce generation failed"))?;
        let aad_bytes = format!("{reference}|{}", input.run_id);
        let mut buf = input.value.into_bytes();
        self.key
            .seal_in_place_append_tag(
                Nonce::assume_unique_for_key(nonce_bytes),
                Aad::from(aad_bytes.as_bytes()),
                &mut buf,
            )
            .map_err(|_| ActionError::new(500, "failed", "AES-256-GCM encryption failed"))?;
        let expires_str = crate::orm::rfc3339_millis(input.expires_at);
        let info = EphemeralRefInfo {
            reference: reference.clone(),
            block_id: input.block_id,
            kind,
            site: input.site.clone(),
            selector: input.selector.clone(),
            header: input.header.clone(),
            expires_at: expires_str,
        };
        self.entries.lock().unwrap().insert(
            reference,
            SealedEnvelope {
                run_id: input.run_id,
                action_id: input.action_id,
                site: input.site,
                selector: input.selector,
                header: input.header,
                expires_at: input.expires_at,
                nonce: nonce_bytes,
                ciphertext: buf,
            },
        );
        Ok(info)
    }

    async fn consume(
        &self,
        reference: &str,
        run_id: &str,
        target: &InjectionTarget,
        now: SystemTime,
    ) -> Result<Injection, BoxError> {
        let mut guard = self.entries.lock().unwrap();
        let Some(env) = guard.get(reference) else {
            return Err(Box::new(InjectionError(
                "ephemeral secret not found or already consumed".to_owned(),
            )));
        };
        if env.expires_at <= now {
            guard.remove(reference);
            return Err(Box::new(InjectionError(
                "ephemeral secret expired".to_owned(),
            )));
        }
        if env.run_id != run_id {
            return Err(Box::new(InjectionError(
                "ephemeral secret does not belong to this run".to_owned(),
            )));
        }
        if !same_site(env.site.as_deref(), target.site()) {
            return Err(Box::new(InjectionError(format!(
                "ephemeral secret is pinned to site {:?}, refused for {:?}",
                env.site,
                target.site()
            ))));
        }
        match target {
            InjectionTarget::Fill { selector, .. } => {
                if let Some(pinned) = env.selector.as_deref().filter(|s| !s.is_empty()) {
                    if pinned != selector {
                        return Err(Box::new(InjectionError(format!(
                            "ephemeral secret is pinned to selector {pinned:?}"
                        ))));
                    }
                }
            }
            InjectionTarget::Header { name, .. } => {
                if let Some(pinned) = env.header.as_deref().filter(|s| !s.is_empty()) {
                    if !pinned.eq_ignore_ascii_case(name) {
                        return Err(Box::new(InjectionError(format!(
                            "ephemeral secret is pinned to header {pinned:?}"
                        ))));
                    }
                }
            }
        }
        // One-shot atomic remove!
        let mut env = guard.remove(reference).unwrap();
        drop(guard);

        let aad_bytes = format!("{reference}|{run_id}");
        let mut in_out = std::mem::take(&mut env.ciphertext);
        let plain = self
            .key
            .open_in_place(
                Nonce::assume_unique_for_key(env.nonce),
                Aad::from(aad_bytes.as_bytes()),
                &mut in_out,
            )
            .map_err(|_| InjectionError("ephemeral secret decryption failed".to_owned()))?;
        let text = String::from_utf8(plain.to_vec())
            .map_err(|_| InjectionError("ephemeral secret is not valid UTF-8".to_owned()))?;
        in_out.fill(0);
        Ok(Injection::into_target(
            reference,
            target.clone(),
            SecretValue::new(text),
        ))
    }

    async fn has_active_for_run(&self, run_id: &str, now: SystemTime) -> Result<bool, BoxError> {
        let mut guard = self.entries.lock().unwrap();
        guard.retain(|_, env| env.expires_at > now);
        Ok(guard.values().any(|env| env.run_id == run_id))
    }

    async fn wipe_action(&self, action_id: &str) -> Result<(), BoxError> {
        let mut guard = self.entries.lock().unwrap();
        guard.retain(|_, env| env.action_id != action_id);
        Ok(())
    }

    async fn wipe_run(&self, run_id: &str) -> Result<(), BoxError> {
        let mut guard = self.entries.lock().unwrap();
        guard.retain(|_, env| env.run_id != run_id);
        Ok(())
    }
}

/// Exposes a run's one-shot sealed secrets as a [`CredentialProvider`] so
/// isolated browser/credential steps resolve `ephemeral://...` via `use_credential`.
pub struct RunEphemeralCredentialProvider {
    pub store: Arc<dyn EphemeralSecretStore>,
    pub run_id: String,
    pub now: Option<Arc<dyn Fn() -> SystemTime + Send + Sync>>,
}

#[async_trait]
impl CredentialProvider for RunEphemeralCredentialProvider {
    async fn list(&self, _query: &CredentialQuery) -> Result<Vec<CredentialListing>, BoxError> {
        Ok(Vec::new())
    }

    async fn resolve(
        &self,
        reference: &str,
        target: &InjectionTarget,
    ) -> Result<Injection, BoxError> {
        let now = self
            .now
            .as_ref()
            .map_or_else(SystemTime::now, |clock| clock());
        self.store
            .consume(reference, &self.run_id, target, now)
            .await
    }
}

// ---- ActionStore ----

/// Persistence store for ephemeral `AgentAction` records.
#[async_trait]
pub trait ActionStore: Send + Sync {
    async fn create(&self, record: ActionRecord) -> Result<ActionRecord, BoxError>;
    async fn get(&self, id: &str) -> Result<Option<ActionRecord>, BoxError>;
    async fn save(&self, record: ActionRecord) -> Result<ActionRecord, BoxError>;
    async fn list_by_run(&self, run_id: &str) -> Result<Vec<ActionRecord>, BoxError>;
    async fn expire_due(&self, now: SystemTime) -> Result<Vec<ActionRecord>, BoxError>;
}

/// Thread-safe in-memory [`ActionStore`].
#[derive(Default)]
pub struct MemoryActionStore {
    records: Mutex<BTreeMap<String, ActionRecord>>,
}

impl MemoryActionStore {
    pub fn new() -> Self {
        Self::default()
    }
}

#[async_trait]
impl ActionStore for MemoryActionStore {
    async fn create(&self, record: ActionRecord) -> Result<ActionRecord, BoxError> {
        self.records
            .lock()
            .unwrap()
            .insert(record.id.clone(), record.clone());
        Ok(record)
    }

    async fn get(&self, id: &str) -> Result<Option<ActionRecord>, BoxError> {
        Ok(self.records.lock().unwrap().get(id).cloned())
    }

    async fn save(&self, record: ActionRecord) -> Result<ActionRecord, BoxError> {
        self.records
            .lock()
            .unwrap()
            .insert(record.id.clone(), record.clone());
        Ok(record)
    }

    async fn list_by_run(&self, run_id: &str) -> Result<Vec<ActionRecord>, BoxError> {
        Ok(self
            .records
            .lock()
            .unwrap()
            .values()
            .filter(|r| r.run_id == run_id)
            .cloned()
            .collect())
    }

    async fn expire_due(&self, now: SystemTime) -> Result<Vec<ActionRecord>, BoxError> {
        let mut records = self.records.lock().unwrap();
        let mut expired = Vec::new();
        for rec in records.values_mut() {
            if rec.state != ACTION_OPEN {
                continue;
            }
            if let Some(exp) = crate::civil::parse_rfc3339(&rec.expires_at) {
                if exp <= now {
                    rec.state = ACTION_EXPIRED.to_owned();
                    rec.expired_at = Some(crate::orm::rfc3339_millis(now));
                    expired.push(rec.clone());
                }
            }
        }
        Ok(expired)
    }
}

/// Generates a short URL-safe action identifier (`act_...`).
pub fn generate_action_id() -> String {
    let mut buf = [0u8; 9];
    let _ = SystemRandom::new().fill(&mut buf);
    format!("act_{}", URL_SAFE_NO_PAD.encode(buf))
}

/// Helper to build a new open [`ActionRecord`] after validating `spec`.
pub fn build_action_record(
    run_id: &str,
    agent_id: &str,
    agent_name: &str,
    mut spec: ActionSpec,
    fallback_target: Option<ActionTarget>,
    ttl_seconds: u64,
    now: SystemTime,
) -> Result<ActionRecord, ActionError> {
    validate_action_spec(&spec)?;
    let ttl = ttl_seconds.clamp(30, 86_400);
    let target = spec.context.target.clone().or(fallback_target);
    spec.context.run_id = Some(run_id.to_owned());
    Ok(ActionRecord {
        id: generate_action_id(),
        run_id: run_id.to_owned(),
        agent_id: agent_id.to_owned(),
        agent_name: agent_name.to_owned(),
        state: ACTION_OPEN.to_owned(),
        spec,
        target,
        created_at: crate::orm::rfc3339_millis(now),
        expires_at: crate::orm::rfc3339_millis(now + Duration::from_secs(ttl)),
        ..ActionRecord::default()
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::providers::{use_credential, InjectionRunner, UseCredential};
    use std::time::UNIX_EPOCH;

    #[test]
    fn validate_action_spec_accepts_typed_blocks_and_rejects_html() {
        let valid = ActionSpec {
            context: ActionContext {
                reason: "Confirm 2 movie tickets ($38.50)".to_owned(),
                title: Some("Regal Cinema".to_owned()),
                target: Some(ActionTarget {
                    table: "Task".to_owned(),
                    key: "task-1".to_owned(),
                }),
                ..ActionContext::default()
            },
            blocks: vec![
                ActionBlock {
                    id: "seats".to_owned(),
                    block_type: "select".to_owned(),
                    label: Some("Row".to_owned()),
                    options: vec![ActionOption {
                        value: "F".to_owned(),
                        label: "Row F".to_owned(),
                    }],
                    required: true,
                    ..ActionBlock::default()
                },
                ActionBlock {
                    id: "card".to_owned(),
                    block_type: "sealed".to_owned(),
                    label: Some("One-shot card".to_owned()),
                    kind: Some("card".to_owned()),
                    site: Some("https://tickets.example".to_owned()),
                    selector: Some("#cc".to_owned()),
                    required: true,
                    ..ActionBlock::default()
                },
            ],
        };
        assert!(validate_action_spec(&valid).is_ok());

        for bad in [
            ActionSpec {
                context: ActionContext {
                    reason: "Click <script>alert(1)</script>".to_owned(),
                    ..ActionContext::default()
                },
                blocks: vec![ActionBlock {
                    id: "ok".to_owned(),
                    block_type: "boolean".to_owned(),
                    ..ActionBlock::default()
                }],
            },
            ActionSpec {
                context: ActionContext {
                    reason: "Normal".to_owned(),
                    ..ActionContext::default()
                },
                blocks: vec![ActionBlock {
                    id: "raw".to_owned(),
                    block_type: "html".to_owned(),
                    ..ActionBlock::default()
                }],
            },
            ActionSpec {
                context: ActionContext {
                    reason: "Normal".to_owned(),
                    ..ActionContext::default()
                },
                blocks: vec![ActionBlock {
                    id: "xss".to_owned(),
                    block_type: "text".to_owned(),
                    label: Some("Click onclick=evil()".to_owned()),
                    ..ActionBlock::default()
                }],
            },
        ] {
            assert!(validate_action_spec(&bad).is_err());
        }
    }

    #[derive(Default)]
    struct MockRunner(Mutex<Vec<(String, String)>>);

    #[async_trait]
    impl InjectionRunner for MockRunner {
        async fn fill(&self, selector: &str, value: &str) -> Result<(), BoxError> {
            self.0
                .lock()
                .unwrap()
                .push((selector.to_owned(), value.to_owned()));
            Ok(())
        }
        async fn set_header(&self, name: &str, value: &str) -> Result<(), BoxError> {
            self.0
                .lock()
                .unwrap()
                .push((name.to_owned(), value.to_owned()));
            Ok(())
        }
    }

    #[tokio::test]
    async fn aes_gcm_one_shot_secret_store_pins_and_wipes() {
        let key =
            parse_aes256_key("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
                .unwrap();
        let store = Arc::new(MemoryEphemeralSecretStore::new(Some(key)).unwrap());
        let now = UNIX_EPOCH + Duration::from_secs(1_800_000_000);
        let secret = "4242-4242-4242-1111";
        let info = store
            .seal(SealSecretInput {
                run_id: "run-1".to_owned(),
                action_id: "act-1".to_owned(),
                block_id: "card".to_owned(),
                kind: "card".to_owned(),
                value: secret.to_owned(),
                site: Some("https://tickets.example".to_owned()),
                selector: Some("#cc".to_owned()),
                header: None,
                expires_at: now + Duration::from_secs(600),
            })
            .await
            .unwrap();
        assert!(info.reference.starts_with(EPHEMERAL_CREDENTIAL_PREFIX));
        assert!(store.has_active_for_run("run-1", now).await.unwrap());

        // Wrong site is refused without wiping the secret.
        let wrong_site = InjectionTarget::Fill {
            site: "https://evil.example".to_owned(),
            selector: "#cc".to_owned(),
            frame_selector: None,
            field: None,
            authorized_site_override: None,
        };
        assert!(store
            .consume(&info.reference, "run-1", &wrong_site, now)
            .await
            .is_err());

        // Correct site & selector via use_credential succeeds once and wipes.
        let provider = RunEphemeralCredentialProvider {
            store: store.clone(),
            run_id: "run-1".to_owned(),
            now: Some(Arc::new(move || now)),
        };
        let target = InjectionTarget::Fill {
            site: "https://tickets.example".to_owned(),
            selector: "#cc".to_owned(),
            frame_selector: None,
            field: None,
            authorized_site_override: None,
        };
        let runner = MockRunner::default();
        let used = use_credential(UseCredential {
            provider: &provider,
            provider_name: "ephemeral-broker",
            reference: &info.reference,
            target: &target,
            runner: &runner,
            record: None,
            now: Some(now),
        })
        .await
        .unwrap();
        assert_eq!(used.reference, info.reference);
        assert_eq!(
            runner.0.lock().unwrap().as_slice(),
            [("#cc".to_owned(), secret.to_owned())]
        );
        assert!(!store.has_active_for_run("run-1", now).await.unwrap());
        assert!(store
            .consume(&info.reference, "run-1", &target, now)
            .await
            .is_err());
    }
}
