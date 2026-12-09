//! In-loop turn self-healing recovery and prompt semantic-boundary escaping (#940):
//! reactive context-overflow halving ladder anchored on actual rejected history bytes,
//! `maxTokens` continuation guidance, and untrusted prompt section escaping.

use std::collections::BTreeMap;

use crate::providers::{
    estimate_message_bytes, is_context_overflow_error, ModelContentBlock, ModelMessage,
    ModelProvider, ModelRole, ModelTurn,
};

/// Default maximum context-overflow compaction attempts per turn (#940).
pub const DEFAULT_MAX_CONTEXT_RECOVERIES_PER_TURN: usize = 3;
/// Default maximum `maxTokens` truncation recoveries per turn (#940).
pub const DEFAULT_MAX_TOKEN_RECOVERIES_PER_TURN: usize = 3;
/// Default floor below which context-overflow compaction halts (#940).
pub const DEFAULT_MIN_COMPACTION_BUDGET_BYTES: usize = 8192;

/// Continuation guidance injected when `stop == ModelStop::MaxTokens` (#940).
pub const MAX_TOKENS_RECOVERY_MESSAGE: &str = "Your previous response reached the output token limit and was truncated. Any partial tool calls from that response were discarded and not executed. Continue concisely from where you left off using smaller, verifiable tool steps.";

/// Optional reflection prompt appended after a failing tool result when configured (#940).
pub const ERROR_REFLECTION_HINT: &str = "A tool call just returned an error. Inspect the error details carefully, adjust your parameters or approach instead of repeating the identical call, and verify the preconditions before retrying.";

/// Escapes untrusted prompt delimiter characters (`&`, `<`, `>`) so untrusted dynamic
/// insertions cannot spoof semantic XML/tag boundaries (#940).
///
/// Standing operator-authored `definition.instructions` MUST NOT pass through this helper.
pub fn escape_semantic_text(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    for ch in text.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            other => out.push(other),
        }
    }
    out
}

fn sanitize_tag_ident(raw: &str) -> String {
    raw.chars()
        .filter(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_'))
        .collect()
}

/// Wraps `content` inside `<tag ...>...</tag>`. When `escape` is true (the standard mode
/// for untrusted data), `content` is escaped via [`escape_semantic_text`].
pub fn semantic_section(
    tag: &str,
    content: &str,
    escape: bool,
    attrs: Option<&BTreeMap<String, String>>,
) -> String {
    let mut name = sanitize_tag_ident(tag);
    if name.is_empty() {
        name = "section".to_owned();
    }
    let mut open = String::new();
    open.push('<');
    open.push_str(&name);
    if let Some(attrs) = attrs {
        for (k, v) in attrs {
            let safe_key = sanitize_tag_ident(k);
            if safe_key.is_empty() {
                continue;
            }
            open.push(' ');
            open.push_str(&safe_key);
            open.push_str("=\"");
            open.push_str(&escape_semantic_text(v).replace('"', "&quot;"));
            open.push('"');
        }
    }
    open.push('>');
    let body = if escape {
        escape_semantic_text(content)
    } else {
        content.to_owned()
    };
    format!("{open}\n{body}\n</{name}>")
}

/// Measures total context-pressure bytes across non-system history messages (#940).
pub fn measure_history_pressure_bytes(messages: &[ModelMessage]) -> usize {
    messages
        .iter()
        .filter(|m| m.role != ModelRole::System)
        .map(estimate_message_bytes)
        .sum()
}

/// Returns the largest valid UTF-8 byte index `<= max_bytes`.
pub(crate) fn floor_char_boundary(s: &str, max_bytes: usize) -> usize {
    if max_bytes >= s.len() {
        return s.len();
    }
    let mut i = max_bytes;
    while i > 0 && !s.is_char_boundary(i) {
        i -= 1;
    }
    i
}

/// Returns the smallest valid UTF-8 byte index `>= min_bytes`.
pub(crate) fn ceil_char_boundary(s: &str, min_bytes: usize) -> usize {
    if min_bytes >= s.len() {
        return s.len();
    }
    let mut i = min_bytes;
    while i < s.len() && !s.is_char_boundary(i) {
        i += 1;
    }
    i
}

fn role_label(role: ModelRole) -> &'static str {
    match role {
        ModelRole::System => "system",
        ModelRole::User => "user",
        ModelRole::Assistant => "assistant",
        ModelRole::Tool => "tool",
    }
}

fn render_message_for_compaction(m: &ModelMessage) -> String {
    let r = role_label(m.role);
    let header = match (
        m.tool_name.as_deref().filter(|s| !s.is_empty()),
        m.untrusted,
    ) {
        (Some(name), true) => format!("[{r}:{name} untrusted]"),
        (Some(name), false) => format!("[{r}:{name}]"),
        (None, true) => format!("[{r} untrusted]"),
        (None, false) => format!("[{r}]"),
    };
    let mut text = m.content.clone();
    if text.is_empty() && !m.blocks.is_empty() {
        let mut parts = Vec::new();
        for block in &m.blocks {
            match block {
                ModelContentBlock::Text { text: t } if !t.is_empty() => parts.push(t.clone()),
                ModelContentBlock::Text { .. } => {}
                ModelContentBlock::Image { media_type, .. } => {
                    parts.push(format!("[Image: {media_type}]"));
                }
                ModelContentBlock::Document { title, .. } => {
                    parts.push(format!(
                        "[PDF document: {}]",
                        title.as_deref().unwrap_or_default()
                    ));
                }
                ModelContentBlock::DocumentRef {
                    media_type,
                    name,
                    bytes,
                    ..
                } => {
                    parts.push(format!("[{media_type}: {name} ({bytes} bytes)]"));
                }
            }
        }
        text = parts.join("\n");
    }
    if !m.tool_calls.is_empty() {
        if let Ok(raw) = serde_json::to_string(&m.tool_calls) {
            text.push_str("\nTool calls: ");
            text.push_str(&raw);
        }
    }
    format!("{header} {text}")
}

/// Builds a plain-text compaction prompt fitting within `budget_bytes` (#940).
pub fn build_bounded_compaction_prompt(
    history: &[ModelMessage],
    budget_bytes: usize,
) -> Vec<ModelMessage> {
    let mut parts = Vec::new();
    let mut any_untrusted = false;
    for m in history {
        if m.role == ModelRole::System {
            continue;
        }
        if m.untrusted {
            any_untrusted = true;
        }
        parts.push(render_message_for_compaction(m));
    }
    let rendered = parts.join("\n\n");
    let budget = budget_bytes.max(512);
    let excerpt = if rendered.len() > budget {
        const MARKER: &str =
            "\n\n... [earlier/middle history elided to fit compaction budget] ...\n\n";
        let avail = budget.saturating_sub(MARKER.len()).max(128);
        let head_target = (avail * 35) / 100;
        let tail_target = avail.saturating_sub(head_target);
        let head_end = floor_char_boundary(&rendered, head_target.min(rendered.len()));
        let tail_start = ceil_char_boundary(
            &rendered,
            rendered.len().saturating_sub(tail_target).max(head_end),
        );
        format!(
            "{}{MARKER}{}",
            &rendered[..head_end],
            &rendered[tail_start..]
        )
    } else {
        rendered
    };
    let body = semantic_section("conversation-history", &excerpt, true, None);
    vec![
        ModelMessage {
            role: ModelRole::System,
            content: "Summarize the following agent conversation history into a concise, factual checkpoint preserving: (1) original task/goal, (2) completed actions and IDs/outputs, (3) pending steps or blockers, and (4) errors to avoid repeating. Keep it compact and return plain text only.".to_owned(),
            blocks: Vec::new(),
            tool_call_id: None,
            tool_name: None,
            tool_calls: Vec::new(),
            provider_state: None,
            untrusted: false,
        },
        ModelMessage {
            role: ModelRole::User,
            content: format!("Compact the following history into a brief continuation summary:\n\n{body}"),
            blocks: Vec::new(),
            tool_call_id: None,
            tool_name: None,
            tool_calls: Vec::new(),
            provider_state: None,
            untrusted: any_untrusted,
        },
    ]
}

/// Outcome of [`recover_from_context_overflow`] (#940).
#[derive(Clone, Debug)]
pub struct ContextOverflowRecoveryResult {
    pub recovered: bool,
    pub summary: String,
    pub attempt: usize,
    pub attempts: usize,
    pub budget_bytes: usize,
    pub rejected_bytes: usize,
    pub untrusted: bool,
    pub reason: String,
    pub error: Option<String>,
}

/// Runs the reactive context-overflow halving ladder anchored on actual rejected history
/// byte size (`rejected_bytes >> (attempt + 1)`) down to `min_budget_bytes` (#940).
pub async fn recover_from_context_overflow(
    provider: &dyn ModelProvider,
    model: Option<&str>,
    history: &[ModelMessage],
    max_recoveries: usize,
    min_budget_bytes: usize,
) -> ContextOverflowRecoveryResult {
    let min_budget = if min_budget_bytes == 0 {
        DEFAULT_MIN_COMPACTION_BUDGET_BYTES
    } else {
        min_budget_bytes
    };
    let rejected_bytes = measure_history_pressure_bytes(history);
    let any_untrusted = history.iter().any(|m| m.untrusted);
    if max_recoveries == 0 || rejected_bytes < min_budget {
        return ContextOverflowRecoveryResult {
            recovered: false,
            summary: String::new(),
            attempt: 0,
            attempts: 0,
            budget_bytes: 0,
            rejected_bytes,
            untrusted: any_untrusted,
            reason: "below_floor".to_owned(),
            error: None,
        };
    }
    let mut attempts = 0usize;
    for attempt in 0..max_recoveries {
        let shift = (attempt + 1).min(usize::BITS as usize - 1);
        let budget_bytes = rejected_bytes >> shift;
        if budget_bytes < min_budget {
            return ContextOverflowRecoveryResult {
                recovered: false,
                summary: String::new(),
                attempt: 0,
                attempts,
                budget_bytes: 0,
                rejected_bytes,
                untrusted: any_untrusted,
                reason: "below_floor".to_owned(),
                error: None,
            };
        }
        attempts += 1;
        let prompt = build_bounded_compaction_prompt(history, budget_bytes);
        let turn = ModelTurn {
            model: model.map(str::to_owned),
            messages: prompt,
            tools: Vec::new(),
            max_tokens: None,
            effort: None,
            resources: None,
        };
        match provider.complete(&turn).await {
            Ok(comp) => {
                let summary = comp.content.trim().to_owned();
                if !summary.is_empty() {
                    return ContextOverflowRecoveryResult {
                        recovered: true,
                        summary,
                        attempt: attempts,
                        attempts,
                        budget_bytes,
                        rejected_bytes,
                        untrusted: any_untrusted,
                        reason: String::new(),
                        error: None,
                    };
                }
            }
            Err(err) => {
                if is_context_overflow_error(err.as_ref()) {
                    continue;
                }
                return ContextOverflowRecoveryResult {
                    recovered: false,
                    summary: String::new(),
                    attempt: 0,
                    attempts,
                    budget_bytes,
                    rejected_bytes,
                    untrusted: any_untrusted,
                    reason: "summarizer_error".to_owned(),
                    error: Some(err.to_string()),
                };
            }
        }
    }
    ContextOverflowRecoveryResult {
        recovered: false,
        summary: String::new(),
        attempt: 0,
        attempts,
        budget_bytes: 0,
        rejected_bytes,
        untrusted: any_untrusted,
        reason: "exhausted".to_owned(),
        error: None,
    }
}
