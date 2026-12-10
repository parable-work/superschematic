//! Hidden lifecycle hooks (`_Stop`, `_PostCompact`), advisory reply guard,
//! and tri-state usage / pricing-identity accumulators (#941).

use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

pub use crate::mcp::is_hidden_lifecycle_hook_name;
use crate::BoxError;

/// Default maximum number of `_Stop` + `requireReply` rejections per turn (#941).
pub const DEFAULT_STOP_MAX_REJECTIONS: usize = 2;
/// Default maximum advisory reply reminders per turn (#941).
pub const DEFAULT_MAX_REPLY_REMINDERS: usize = 2;
/// Default per-hook execution timeout in milliseconds (#941).
pub const DEFAULT_HOOK_TIMEOUT_MS: u64 = 5_000;
/// Default maximum UTF-8 bytes accepted from a hidden lifecycle hook (#941).
pub const DEFAULT_MAX_HOOK_RESULT_BYTES: usize = 16 * 1024;
/// Maximum output tokens threshold for detecting a silent-death turn (#941).
pub const SILENT_TURN_MAX_OUTPUT_TOKENS: u64 = 12;

/// Hidden lifecycle hook fired before accepting `ModelStop::End` with zero tool calls (#941).
pub const HOOK_STOP: &str = "_Stop";
/// Hidden lifecycle hook fired immediately after context compaction (#941).
pub const HOOK_POST_COMPACT: &str = "_PostCompact";

/// Default outbound reply tool names that disarm `requireReply` (#941).
pub const DEFAULT_REPLY_TOOL_NAMES: &[&str] =
    &["message_party", "reply", "comments_post", "message_user"];

/// Maximum harness issue reports accepted per run.
pub const MAX_HARNESS_ISSUES_PER_RUN: usize = 20;

/// Valid categories for `report_harness_issue`.
pub const HARNESS_ISSUE_CATEGORIES: &[&str] = &[
    "missing_context",
    "broken_tool",
    "credential_error",
    "undersized_limit",
    "unclear_goal",
    "schema_mismatch",
    "other",
];

/// Returns true when `category` is a supported `report_harness_issue` category.
pub fn is_harness_issue_category(category: &str) -> bool {
    HARNESS_ISSUE_CATEGORIES.contains(&category)
}

/// Redacted diagnostic issue reported by an agent via `report_harness_issue`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct HarnessIssueReport {
    pub id: String,
    pub run_id: String,
    pub agent: String,
    pub category: String,
    pub summary: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub evidence: Option<String>,
    pub reported_at: String,
}

/// Callback invoked when an agent records a `report_harness_issue` entry.
pub type OnHarnessIssue = Arc<dyn Fn(HarnessIssueReport) + Send + Sync>;

/// Tracks an optional token counter across usage-bearing rounds (#941).
///
/// `state` is `"unseen"`, `"exact"`, or `"poisoned"`.
/// Explicit `Some(0)` folds as `exact` with `value: Some(0)`, distinct from `None`
/// (absent -> `"poisoned"` on a usage-bearing round).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TriStateCount {
    pub state: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub value: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
}

impl Default for TriStateCount {
    fn default() -> Self {
        Self::unseen()
    }
}

impl TriStateCount {
    pub fn unseen() -> Self {
        Self {
            state: "unseen".to_owned(),
            value: None,
            reason: None,
        }
    }

    pub fn exact(value: u64) -> Self {
        Self {
            state: "exact".to_owned(),
            value: Some(value),
            reason: None,
        }
    }

    pub fn poisoned(reason: impl Into<String>) -> Self {
        Self {
            state: "poisoned".to_owned(),
            value: None,
            reason: Some(reason.into()),
        }
    }
}

/// Tracks billing/pricing model consistency across usage-bearing rounds (#941).
///
/// `state` is `"unseen"`, `"proven"`, or `"poisoned"`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PricingIdentityState {
    pub state: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub provider: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
}

impl Default for PricingIdentityState {
    fn default() -> Self {
        Self::unseen()
    }
}

impl PricingIdentityState {
    pub fn unseen() -> Self {
        Self {
            state: "unseen".to_owned(),
            provider: None,
            model: None,
            reason: None,
        }
    }

    pub fn proven(provider: impl Into<String>, model: impl Into<String>) -> Self {
        Self {
            state: "proven".to_owned(),
            provider: Some(provider.into()),
            model: Some(model.into()),
            reason: None,
        }
    }

    pub fn poisoned(reason: impl Into<String>) -> Self {
        Self {
            state: "poisoned".to_owned(),
            provider: None,
            model: None,
            reason: Some(reason.into()),
        }
    }
}

/// Bundled tri-state cache counters, pricing identity, and derived `usageIntegrity` (#941).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct RunTriStateUsage {
    pub cache_read_tokens: TriStateCount,
    pub cache_write_tokens: TriStateCount,
    pub pricing_identity: PricingIdentityState,
    pub usage_integrity: String,
}

impl Default for RunTriStateUsage {
    fn default() -> Self {
        Self {
            cache_read_tokens: TriStateCount::unseen(),
            cache_write_tokens: TriStateCount::unseen(),
            pricing_identity: PricingIdentityState::unseen(),
            usage_integrity: "partial".to_owned(),
        }
    }
}

/// Folds one round's optional count into `current` (#941).
///
/// `Some(0)` folds as `Exact(0)`; `None` on a usage-bearing round transitions to `Poisoned`.
pub fn fold_tri_state_count(
    current: &TriStateCount,
    reported: Option<u64>,
    is_usage_bearing_round: bool,
) -> TriStateCount {
    let state = if current.state.is_empty() {
        "unseen"
    } else {
        current.state.as_str()
    };
    if !is_usage_bearing_round || state == "poisoned" {
        return if current.state.is_empty() {
            TriStateCount::unseen()
        } else {
            current.clone()
        };
    }
    let Some(add) = reported else {
        return TriStateCount::poisoned("missing_on_usage_round");
    };
    let base = if state == "exact" {
        current.value.unwrap_or(0)
    } else {
        0
    };
    match base.checked_add(add) {
        Some(total) => TriStateCount::exact(total),
        None => TriStateCount::poisoned("overflow"),
    }
}

/// Folds one round's `(provider, model)` billing identity into `current` (#941).
pub fn fold_pricing_identity(
    current: &PricingIdentityState,
    provider: Option<&str>,
    model: Option<&str>,
    is_usage_bearing_round: bool,
) -> PricingIdentityState {
    let state = if current.state.is_empty() {
        "unseen"
    } else {
        current.state.as_str()
    };
    if !is_usage_bearing_round || state == "poisoned" {
        return if current.state.is_empty() {
            PricingIdentityState::unseen()
        } else {
            current.clone()
        };
    }
    let p = provider.map(str::trim).unwrap_or_default();
    let m = model.map(str::trim).unwrap_or_default();
    if p.is_empty() || m.is_empty() {
        return PricingIdentityState::poisoned("unproven_model");
    }
    if state == "unseen" {
        return PricingIdentityState::proven(p, m);
    }
    if current.provider.as_deref() != Some(p) || current.model.as_deref() != Some(m) {
        return PricingIdentityState::poisoned("mixed_models");
    }
    current.clone()
}

/// Computes `"exact"`, `"partial"`, or `"poisoned"` from the tri-state accumulators (#941).
pub fn compute_usage_integrity(
    cache_read: &TriStateCount,
    cache_write: &TriStateCount,
    pricing: &PricingIdentityState,
) -> &'static str {
    if cache_read.state == "poisoned"
        || cache_write.state == "poisoned"
        || pricing.state == "poisoned"
    {
        return "poisoned";
    }
    if cache_read.state == "exact" && cache_write.state == "exact" && pricing.state == "proven" {
        return "exact";
    }
    "partial"
}

/// Returns `Some(value)` when `count` is exact, or `None` when unseen or poisoned.
pub fn exact_count_or_none(count: &TriStateCount) -> Option<u64> {
    if count.state == "exact" {
        count.value
    } else {
        None
    }
}

/// Rehydrates persisted tri-state accumulators from a run row (`input._usageTriState` or columns).
pub fn read_stored_tri_state_usage(run: &Map<String, Value>) -> RunTriStateUsage {
    let mut out = RunTriStateUsage::default();
    if let Some(saved_val) = run
        .get("input")
        .and_then(Value::as_object)
        .and_then(|input| input.get("_usageTriState"))
        .filter(|v| !v.is_null())
    {
        if let Ok(saved) = serde_json::from_value::<RunTriStateUsage>(saved_val.clone()) {
            if !saved.cache_read_tokens.state.is_empty() {
                out.cache_read_tokens = saved.cache_read_tokens;
            }
            if !saved.cache_write_tokens.state.is_empty() {
                out.cache_write_tokens = saved.cache_write_tokens;
            }
            if !saved.pricing_identity.state.is_empty() {
                out.pricing_identity = saved.pricing_identity;
            }
        }
    }
    if out.cache_read_tokens.state == "unseen" {
        if let Some(v) = run.get("cacheReadTokens").and_then(Value::as_u64) {
            out.cache_read_tokens = TriStateCount::exact(v);
        }
    }
    if out.cache_write_tokens.state == "unseen" {
        if let Some(v) = run.get("cacheWriteTokens").and_then(Value::as_u64) {
            out.cache_write_tokens = TriStateCount::exact(v);
        }
    }
    if out.pricing_identity.state == "unseen" {
        if let Some(val) = run.get("pricingIdentity").filter(|v| !v.is_null()) {
            if let Ok(p) = serde_json::from_value::<PricingIdentityState>(val.clone()) {
                if !p.state.is_empty() {
                    out.pricing_identity = p;
                }
            }
        }
    }
    out.usage_integrity = compute_usage_integrity(
        &out.cache_read_tokens,
        &out.cache_write_tokens,
        &out.pricing_identity,
    )
    .to_owned();
    out
}

/// Emitted when a conversational turn ends silently with minimal tokens (#941).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SilentTurnWarning {
    pub run_id: String,
    pub agent: String,
    pub output_tokens: u64,
    pub turn: i64,
}

/// Callback invoked when a silent-death turn is detected (#941).
pub type OnSilentTurn = Arc<dyn Fn(SilentTurnWarning) + Send + Sync>;

/// Provider serving hidden `_Stop` and `_PostCompact` protocol hooks (#941).
#[async_trait]
pub trait LifecycleHookProvider: Send + Sync {
    async fn call_hook(
        &self,
        hook_name: &str,
        payload: &Map<String, Value>,
    ) -> Result<Option<String>, BoxError>;
}

/// Runs registered lifecycle hook providers with strict per-hook timeout and byte cap (#941).
///
/// Hook failures and timeouts log warnings via `tracing::warn` and never crash a turn.
#[cfg(any(feature = "server", feature = "postgres", feature = "sqlite"))]
pub async fn call_lifecycle_hooks(
    providers: &[Arc<dyn LifecycleHookProvider>],
    hook_name: &str,
    payload: &Map<String, Value>,
    timeout: Duration,
    max_result_bytes: usize,
) -> Option<String> {
    if providers.is_empty() {
        return None;
    }
    let timeout = if timeout.is_zero() {
        Duration::from_millis(DEFAULT_HOOK_TIMEOUT_MS)
    } else {
        timeout
    };
    let cap = if max_result_bytes == 0 {
        DEFAULT_MAX_HOOK_RESULT_BYTES
    } else {
        max_result_bytes
    };
    let mut parts = Vec::new();
    for (idx, provider) in providers.iter().enumerate() {
        match tokio::time::timeout(timeout, provider.call_hook(hook_name, payload)).await {
            Ok(Ok(Some(text))) => {
                let trimmed = text.trim();
                if !trimmed.is_empty() {
                    let end = super::recovery::floor_char_boundary(trimmed, cap);
                    parts.push(trimmed[..end].to_owned());
                }
            }
            Ok(Ok(None)) => {}
            Ok(Err(err)) => {
                tracing::warn!(hook = hook_name, provider_index = idx, error = %err, "lifecycle hook failed");
            }
            Err(_) => {
                tracing::warn!(
                    hook = hook_name,
                    provider_index = idx,
                    timeout_ms = timeout.as_millis() as u64,
                    "lifecycle hook timed out"
                );
            }
        }
    }
    if parts.is_empty() {
        return None;
    }
    let joined = parts.join("\n\n");
    let end = super::recovery::floor_char_boundary(&joined, cap);
    let trimmed = joined[..end].trim();
    (!trimmed.is_empty()).then(|| trimmed.to_owned())
}

/// Builds the advisory reminder explicitly licensing deliberate silence (#941).
pub fn build_reply_guard_reminder(reply_tool_names: &[String]) -> String {
    let names = if reply_tool_names.is_empty() {
        DEFAULT_REPLY_TOOL_NAMES.join(", ")
    } else {
        reply_tool_names.join(", ")
    };
    format!(
        "You are about to end this turn without having called an outbound reply tool ({names}). \
Your plain assistant text is internal and not delivered to the user/party unless you call one of those tools. \
If a response is needed, call the appropriate reply tool now. \
If deliberate silence is genuinely the right action (for example, no reply is expected or appropriate), you may finish without calling a reply tool."
    )
}

/// Detects a silent-death turn: no reply attempted, empty content, and `<= 12` output tokens (#941).
pub fn is_silent_turn(reply_attempted: bool, content: &str, output_tokens: u64) -> bool {
    !reply_attempted && content.trim().is_empty() && output_tokens <= SILENT_TURN_MAX_OUTPUT_TOKENS
}

/// Merges `_Stop` hook objections and `requireReply` reminders into one feedback round (#941).
pub fn combine_stop_feedback(
    hook_objection: Option<&str>,
    reply_reminder: Option<&str>,
) -> Option<String> {
    let mut parts = Vec::new();
    if let Some(t) = hook_objection.map(str::trim).filter(|s| !s.is_empty()) {
        parts.push(t);
    }
    if let Some(t) = reply_reminder.map(str::trim).filter(|s| !s.is_empty()) {
        parts.push(t);
    }
    (!parts.is_empty()).then(|| parts.join("\n\n"))
}
