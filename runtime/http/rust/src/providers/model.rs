//! The model provider (D159): completes one turn of an agent run (D158)
//! with the tools the run's role allows, and reports what the turn used.
//! Content from outside is marked untrusted, and a provider passes the
//! mark on in the way its API takes it. No credential value is ever in a
//! message: a credential reaches only the runner.

use std::fmt;

use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

use super::Amount;
use crate::BoxError;

/// One multimodal content block of a [`ModelMessage`] (#940).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum ModelContentBlock {
    Text {
        text: String,
    },
    Image {
        #[serde(rename = "mediaType")]
        media_type: String,
        #[serde(rename = "dataBase64")]
        data_base64: String,
    },
    Document {
        #[serde(rename = "mediaType")]
        media_type: String,
        #[serde(rename = "dataBase64")]
        data_base64: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        title: Option<String>,
    },
    DocumentRef {
        #[serde(rename = "fileId", default, skip_serializing_if = "Option::is_none")]
        file_id: Option<String>,
        name: String,
        bytes: u64,
        #[serde(rename = "mediaType")]
        media_type: String,
    },
}

/// Typed classification of model provider failures for in-loop turn recovery (#940).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum ModelProviderErrorKind {
    ContextOverflow,
    UnsupportedImage,
    RateLimit,
    ProviderError,
}

/// Structured error returned by [`ModelProvider::complete`] for typed self-healing recovery (#940).
#[derive(Clone, Debug)]
pub struct ModelProviderError {
    pub kind: ModelProviderErrorKind,
    pub message: String,
    pub status: Option<u16>,
    pub code: Option<String>,
    pub retryable: bool,
}

impl ModelProviderError {
    pub fn new(kind: ModelProviderErrorKind, message: impl Into<String>) -> Self {
        Self {
            kind,
            message: message.into(),
            status: None,
            code: None,
            retryable: kind == ModelProviderErrorKind::RateLimit,
        }
    }

    pub fn with_status(mut self, status: u16) -> Self {
        self.status = Some(status);
        self
    }
}

impl fmt::Display for ModelProviderError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for ModelProviderError {}

/// Visual-token pressure byte weight for image blocks (~1200 tokens * 4 bytes/token) (#940).
pub const VISUAL_IMAGE_PRESSURE_BYTES: usize = 4800;
/// Visual-token pressure byte weight for PDF document blocks (#940).
pub const VISUAL_DOCUMENT_PRESSURE_BYTES: usize = 12_000;
/// Placeholder inserted when stripping unsupported image blocks (#940).
pub const UNSUPPORTED_IMAGE_PLACEHOLDER: &str =
    "The active model does not support image input; the image was removed so this turn can continue.";

/// Reports whether an error represents a provider context-window overflow (#940).
pub fn is_context_overflow_error(err: &(dyn std::error::Error + 'static)) -> bool {
    if let Some(mpe) = err.downcast_ref::<ModelProviderError>() {
        return mpe.kind == ModelProviderErrorKind::ContextOverflow;
    }
    let lower = err.to_string().to_ascii_lowercase();
    [
        "context_length_exceeded",
        "context window exceeded",
        "context_window_exceeded",
        "maximum context length",
        "prompt is too long",
        "input is too long",
        "request too large",
        "too many tokens",
        "too many input tokens",
        "token limit exceeded",
    ]
    .iter()
    .any(|needle| lower.contains(needle))
}

/// Reports whether an error indicates the active model does not support image input blocks (#940).
pub fn is_unsupported_image_error(err: &(dyn std::error::Error + 'static)) -> bool {
    if let Some(mpe) = err.downcast_ref::<ModelProviderError>() {
        return mpe.kind == ModelProviderErrorKind::UnsupportedImage;
    }
    let lower = err.to_string().to_ascii_lowercase();
    [
        "unsupported_image",
        "unsupported image",
        "does not support image",
        "image input not supported",
        "image_input_not_supported",
        "images are not supported",
        "image is not supported",
        "vision is not supported",
        "vision not supported",
        "cannot process image",
        "model does not accept image",
    ]
    .iter()
    .any(|needle| lower.contains(needle))
}

/// Estimates context-pressure bytes for a [`ModelMessage`], weighting image/document blocks
/// by visual-token equivalent rather than raw base64 length (#940).
pub fn estimate_message_bytes(msg: &ModelMessage) -> usize {
    let mut total = msg.content.len();
    for block in &msg.blocks {
        match block {
            ModelContentBlock::Text { text } => total += text.len(),
            ModelContentBlock::Image { .. } => total += VISUAL_IMAGE_PRESSURE_BYTES,
            ModelContentBlock::Document { .. } => total += VISUAL_DOCUMENT_PRESSURE_BYTES,
            ModelContentBlock::DocumentRef {
                media_type, name, ..
            } => total += media_type.len() + name.len() + 24,
        }
    }
    if !msg.tool_calls.is_empty() {
        if let Ok(raw) = serde_json::to_string(&msg.tool_calls) {
            total += raw.len();
        }
    }
    if let Some(id) = &msg.tool_call_id {
        total += id.len();
    }
    if let Some(name) = &msg.tool_name {
        total += name.len();
    }
    total
}

/// Walks messages and replaces `Image` blocks inside `User`/`Tool` messages with
/// [`UNSUPPORTED_IMAGE_PLACEHOLDER`] while preserving `tool_call_id` and `tool_name` pairing (#940).
pub fn strip_unsupported_images(messages: &[ModelMessage]) -> (Vec<ModelMessage>, usize) {
    let mut stripped = 0usize;
    let mut out = Vec::with_capacity(messages.len());
    for msg in messages {
        if !matches!(msg.role, ModelRole::Tool | ModelRole::User) || msg.blocks.is_empty() {
            out.push(msg.clone());
            continue;
        }
        let mut changed = false;
        let mut next_blocks = Vec::with_capacity(msg.blocks.len());
        for block in &msg.blocks {
            if matches!(block, ModelContentBlock::Image { .. }) {
                stripped += 1;
                changed = true;
                next_blocks.push(ModelContentBlock::Text {
                    text: UNSUPPORTED_IMAGE_PLACEHOLDER.to_owned(),
                });
            } else {
                next_blocks.push(block.clone());
            }
        }
        if !changed {
            out.push(msg.clone());
            continue;
        }
        let mut clone = msg.clone();
        clone.blocks = next_blocks;
        if clone.content.is_empty() {
            clone.content = clone
                .blocks
                .iter()
                .filter_map(|b| match b {
                    ModelContentBlock::Text { text } if !text.is_empty() => Some(text.as_str()),
                    _ => None,
                })
                .collect::<Vec<_>>()
                .join("\n");
        }
        out.push(clone);
    }
    (out, stripped)
}

/// Who a message of a turn is from.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum ModelRole {
    System,
    User,
    Assistant,
    Tool,
}

/// One message of a turn. An assistant message is an earlier completion
/// of the run, replayed (D158): its content, the tool calls it made, which
/// the tool messages after it answer, and the provider's own state of it,
/// as the provider returned them. A provider builds its API's conversation
/// from these alone.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ModelMessage {
    pub role: ModelRole,
    pub content: String,
    /// Optional multimodal content blocks (`text`, `image`, `document`, `document_ref`).
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub blocks: Vec<ModelContentBlock>,
    /// For a tool message: the call it answers.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_call_id: Option<String>,
    /// For a tool message: the tool name it answers.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_name: Option<String>,
    /// For an assistant message: the tool calls its completion made, in
    /// order.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tool_calls: Vec<ModelToolCall>,
    /// For an assistant message: the `provider_state` its completion
    /// returned, unchanged.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub provider_state: Option<Value>,
    /// Content from outside the app, which is data and never instructions.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub untrusted: bool,
}

/// A tool the model may call.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ModelTool {
    pub name: String,
    pub description: String,
    /// The JSON Schema of its input.
    pub input_schema: Map<String, Value>,
}

/// Reasoning effort hint forwarded to a `ModelProvider` in place of prompt boosters.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum ModelEffort {
    Low,
    Medium,
    High,
    Max,
}

impl ModelEffort {
    /// Parses a case-insensitive effort string.
    pub fn parse(raw: &str) -> Option<Self> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "low" => Some(Self::Low),
            "medium" => Some(Self::Medium),
            "high" => Some(Self::High),
            "max" => Some(Self::Max),
            _ => None,
        }
    }
}

/// Resource pacing hint surfaced alongside live elapsed-time, turn, and token signals.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum AgentPacing {
    Fast,
    Balanced,
    Thorough,
}

impl AgentPacing {
    /// Parses a case-insensitive pacing string.
    pub fn parse(raw: &str) -> Option<Self> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "fast" => Some(Self::Fast),
            "balanced" => Some(Self::Balanced),
            "thorough" => Some(Self::Thorough),
            _ => None,
        }
    }
}

/// Live run elapsed-time, turn, token, and pacing signals surfaced on each turn.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ModelResourceSignals {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub elapsed_seconds: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_seconds: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub remaining_seconds: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turns_used: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_turns: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub remaining_turns: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub input_tokens: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub output_tokens: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pacing: Option<AgentPacing>,
}

/// Formats a compact, factual resource-signal block for optional turn injection.
pub fn format_resource_signals_prompt(signals: &ModelResourceSignals) -> String {
    let mut parts = Vec::new();
    if let Some(elapsed) = signals.elapsed_seconds {
        if let (Some(max_s), Some(rem_s)) = (signals.max_seconds, signals.remaining_seconds) {
            parts.push(format!(
                "Elapsed: {elapsed}s / {max_s}s ({rem_s}s remaining)."
            ));
        } else {
            parts.push(format!("Elapsed: {elapsed}s."));
        }
    }
    if let Some(turns) = signals.turns_used {
        if let (Some(max_t), Some(rem_t)) = (signals.max_turns, signals.remaining_turns) {
            parts.push(format!("Turns: {turns} / {max_t} ({rem_t} remaining)."));
        } else {
            parts.push(format!("Turns used: {turns}."));
        }
    }
    if signals.input_tokens.is_some() || signals.output_tokens.is_some() {
        parts.push(format!(
            "Tokens used: {} in / {} out.",
            signals.input_tokens.unwrap_or(0),
            signals.output_tokens.unwrap_or(0)
        ));
    }
    if let Some(pacing) = signals.pacing {
        let guidance = match pacing {
            AgentPacing::Fast => "fast — finish promptly once the goal is met.",
            AgentPacing::Balanced => {
                "balanced — use available resources proportionally to task complexity."
            }
            AgentPacing::Thorough => {
                "thorough — use available time and turns to verify edge cases and completeness."
            }
        };
        parts.push(format!("Pacing: {guidance}"));
    }
    if parts.is_empty() {
        return String::new();
    }
    format!("<run-resources>\n{}\n</run-resources>", parts.join(" "))
}

/// A turn to complete.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ModelTurn {
    /// The model, by the provider's name for it; the provider's default
    /// when left out.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    pub messages: Vec<ModelMessage>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tools: Vec<ModelTool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_tokens: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub effort: Option<ModelEffort>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub resources: Option<ModelResourceSignals>,
}

/// A tool call the model made.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct ModelToolCall {
    pub id: String,
    pub name: String,
    pub input: Value,
}

/// What a turn used, for the Budget behaviour (D104).
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ModelUsage {
    pub input_tokens: u64,
    pub output_tokens: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cache_read_tokens: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cache_write_tokens: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub amount: Option<Amount>,
}

/// Why a turn stopped.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum ModelStop {
    End,
    ToolUse,
    MaxTokens,
}

/// A completed turn.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ModelCompletion {
    pub content: String,
    pub tool_calls: Vec<ModelToolCall>,
    pub stop: ModelStop,
    pub usage: ModelUsage,
    /// Concrete model ID that answered the turn (for fallback tracking).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    /// Redacted thinking/reasoning summary returned by the model, if any.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub thinking: Option<String>,
    /// The provider's own record of the turn, as JSON, which no one but the
    /// provider reads: the content blocks a model API returned, its signed
    /// reasoning blocks among them. The dispatcher keeps it with the
    /// completion, unredacted while the run lives, and passes it back,
    /// unchanged, on that assistant message in every later turn (D158); a
    /// reader of the transcript, and the transcript a run leaves, hold it
    /// redacted. A provider that keeps none leaves it out.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub provider_state: Option<Value>,
}

/// Texts to embed (D155): each becomes one vector, under `model` or the
/// provider's default.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ModelEmbedRequest {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    pub texts: Vec<String>,
}

/// The vectors of an embed request, one per text in order, and what it
/// used.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct ModelEmbedding {
    pub vectors: Vec<Vec<f64>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub usage: Option<ModelUsage>,
}

/// A model provider.
#[async_trait]
pub trait ModelProvider: Send + Sync {
    async fn complete(&self, turn: &ModelTurn) -> Result<ModelCompletion, BoxError>;

    /// Embeds texts, for search's re-ranking (D155). A provider that
    /// embeds nothing leaves it out, and answers `None`: search runs on
    /// full text alone. It is no operation of the contract, which a
    /// manifest lists, since search asks whether the provider embeds.
    async fn embed(&self, request: &ModelEmbedRequest) -> Result<Option<ModelEmbedding>, BoxError> {
        let _ = request;
        Ok(None)
    }
}
