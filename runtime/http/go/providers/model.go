package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// The model provider (D159): completes one turn of an agent run (D158)
// with the tools the run's role allows, and reports what the turn used.
// Content from outside, a tool result that carries an inbound message, a
// web page or a document, is marked untrusted, and a provider passes the
// mark on in the way its API takes it. No credential value is ever in a
// message: a credential reaches only the runner (credentials.go).

// The roles of a model message.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// ModelContentBlock is one multimodal content block of a ModelMessage.
type ModelContentBlock struct {
	Type       string `json:"type"`
	Text       string `json:"text,omitempty"`
	MediaType  string `json:"mediaType,omitempty"`
	DataBase64 string `json:"dataBase64,omitempty"`
	Title      string `json:"title,omitempty"`
	FileID     string `json:"fileId,omitempty"`
	Name       string `json:"name,omitempty"`
	Bytes      int64  `json:"bytes,omitempty"`
}

// ModelMessage is one message of a turn. An assistant message is an
// earlier completion of the run, replayed: its content, the tool calls it
// made, which the tool messages after it answer, and the provider's own
// state of it, as the provider returned them. A provider builds its API's
// conversation from these alone.
type ModelMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// Blocks holds optional multimodal content blocks (text, image, document, document_ref).
	Blocks []ModelContentBlock `json:"blocks,omitempty"`
	// ToolCallID is, for a tool message, the call it answers.
	ToolCallID string `json:"toolCallId,omitempty"`
	// ToolName is, for a tool message, the name of the tool it answers.
	ToolName string `json:"toolName,omitempty"`
	// ToolCalls are, for an assistant message, the tool calls its
	// completion made, in order.
	ToolCalls []ModelToolCall `json:"toolCalls,omitempty"`
	// ProviderState is, for an assistant message, the ProviderState its
	// completion returned, unchanged.
	ProviderState json.RawMessage `json:"providerState,omitempty"`
	// Untrusted marks content from outside the app, which is data and
	// never instructions.
	Untrusted bool `json:"untrusted,omitempty"`
}

// ModelTool is a tool the model may call.
type ModelTool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// InputSchema is the JSON Schema of its input.
	InputSchema map[string]any `json:"inputSchema"`
}

// Reasoning effort hints forwarded to a ModelProvider in place of prompt boosters.
const (
	EffortLow    = "low"
	EffortMedium = "medium"
	EffortHigh   = "high"
	EffortMax    = "max"
)

// IsModelEffort reports whether effort is a valid ModelTurn.Effort value.
func IsModelEffort(effort string) bool {
	switch effort {
	case EffortLow, EffortMedium, EffortHigh, EffortMax:
		return true
	}
	return false
}

// Resource pacing hints surfaced alongside live elapsed-time, turn, and token signals.
const (
	PacingFast     = "fast"
	PacingBalanced = "balanced"
	PacingThorough = "thorough"
)

// IsAgentPacing reports whether pacing is a valid ModelResourceSignals.Pacing value.
func IsAgentPacing(pacing string) bool {
	switch pacing {
	case PacingFast, PacingBalanced, PacingThorough:
		return true
	}
	return false
}

// ModelResourceSignals carries live run elapsed-time, turn, token, and pacing
// signals surfaced to ModelProviders and harnesses on each turn.
type ModelResourceSignals struct {
	ElapsedSeconds   *int   `json:"elapsedSeconds,omitempty"`
	MaxSeconds       *int   `json:"maxSeconds,omitempty"`
	RemainingSeconds *int   `json:"remainingSeconds,omitempty"`
	TurnsUsed        *int   `json:"turnsUsed,omitempty"`
	MaxTurns         *int   `json:"maxTurns,omitempty"`
	RemainingTurns   *int   `json:"remainingTurns,omitempty"`
	InputTokens      *int64 `json:"inputTokens,omitempty"`
	OutputTokens     *int64 `json:"outputTokens,omitempty"`
	Pacing           string `json:"pacing,omitempty"`
}

// FormatResourceSignalsPrompt formats a compact, factual resource-signal block
// for optional turn injection.
func FormatResourceSignalsPrompt(s *ModelResourceSignals) string {
	if s == nil {
		return ""
	}
	var parts []string
	if s.ElapsedSeconds != nil {
		if s.MaxSeconds != nil && s.RemainingSeconds != nil {
			parts = append(parts, fmt.Sprintf("Elapsed: %ds / %ds (%ds remaining).", *s.ElapsedSeconds, *s.MaxSeconds, *s.RemainingSeconds))
		} else {
			parts = append(parts, fmt.Sprintf("Elapsed: %ds.", *s.ElapsedSeconds))
		}
	}
	if s.TurnsUsed != nil {
		if s.MaxTurns != nil && s.RemainingTurns != nil {
			parts = append(parts, fmt.Sprintf("Turns: %d / %d (%d remaining).", *s.TurnsUsed, *s.MaxTurns, *s.RemainingTurns))
		} else {
			parts = append(parts, fmt.Sprintf("Turns used: %d.", *s.TurnsUsed))
		}
	}
	if s.InputTokens != nil || s.OutputTokens != nil {
		var inTok, outTok int64
		if s.InputTokens != nil {
			inTok = *s.InputTokens
		}
		if s.OutputTokens != nil {
			outTok = *s.OutputTokens
		}
		parts = append(parts, fmt.Sprintf("Tokens used: %d in / %d out.", inTok, outTok))
	}
	switch s.Pacing {
	case PacingFast:
		parts = append(parts, "Pacing: fast — finish promptly once the goal is met.")
	case PacingBalanced:
		parts = append(parts, "Pacing: balanced — use available resources proportionally to task complexity.")
	case PacingThorough:
		parts = append(parts, "Pacing: thorough — use available time and turns to verify edge cases and completeness.")
	}
	if len(parts) == 0 {
		return ""
	}
	return "<run-resources>\n" + strings.Join(parts, " ") + "\n</run-resources>"
}

// ModelTurn is a turn to complete.
type ModelTurn struct {
	// Model is the model, by the provider's name for it; the provider's
	// default when empty.
	Model     string                `json:"model,omitempty"`
	Messages  []ModelMessage        `json:"messages"`
	Tools     []ModelTool           `json:"tools,omitempty"`
	MaxTokens int                   `json:"maxTokens,omitempty"`
	Effort    string                `json:"effort,omitempty"`
	Resources *ModelResourceSignals `json:"resources,omitempty"`
}

// ModelToolCall is a tool call the model made.
type ModelToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// ModelUsage is what a turn used, for the Budget behavior (D104).
// CacheReadTokens and CacheWriteTokens are pointers so explicit 0 (Exact(0))
// stays distinct from nil (omitted by the provider, #941).
type ModelUsage struct {
	InputTokens      int    `json:"inputTokens"`
	OutputTokens     int    `json:"outputTokens"`
	CacheReadTokens  *int   `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens *int   `json:"cacheWriteTokens,omitempty"`
	Model            string `json:"model,omitempty"`
	// Amount is what the provider charges, when it says.
	Amount *Amount `json:"amount,omitempty"`
}

// IntPtr returns a pointer to n for setting optional ModelUsage cache counters.
func IntPtr(n int) *int { return &n }

// The stops of a completion.
const (
	StopEnd       = "end"
	StopToolUse   = "toolUse"
	StopMaxTokens = "maxTokens"
)

// ModelProviderErrorKind classifies model provider failures for in-loop turn recovery (#940).
type ModelProviderErrorKind string

const (
	ErrContextOverflow  ModelProviderErrorKind = "contextOverflow"
	ErrUnsupportedImage ModelProviderErrorKind = "unsupportedImage"
	ErrRateLimit        ModelProviderErrorKind = "rateLimit"
	ErrProviderError    ModelProviderErrorKind = "providerError"
)

// ModelProviderError is a structured error returned by ModelProvider.Complete (#940).
type ModelProviderError struct {
	Kind      ModelProviderErrorKind
	Message   string
	Status    int
	Code      string
	Retryable bool
	Cause     error
}

func (e *ModelProviderError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("model provider error: %s", e.Kind)
}

func (e *ModelProviderError) Unwrap() error { return e.Cause }

var contextOverflowPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)context_length_exceeded`),
	regexp.MustCompile(`(?i)context[_ -]?window[_ -]?exceeded`),
	regexp.MustCompile(`(?i)maximum context length`),
	regexp.MustCompile(`(?i)prompt is too long`),
	regexp.MustCompile(`(?i)input is too long`),
	regexp.MustCompile(`(?i)request too large`),
	regexp.MustCompile(`(?i)exceeds the (?:model(?:'s)? )?(?:maximum )?(?:context|token) (?:length|limit|window)`),
	regexp.MustCompile(`(?i)too many (?:input )?tokens`),
	regexp.MustCompile(`(?i)token limit exceeded`),
}

var unsupportedImagePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)unsupported[_ -]?image`),
	regexp.MustCompile(`(?i)does not support image`),
	regexp.MustCompile(`(?i)images? (?:are|is) not supported`),
	regexp.MustCompile(`(?i)image[_ -]?input[_ -]?not[_ -]?supported`),
	regexp.MustCompile(`(?i)vision (?:is )?not supported`),
	regexp.MustCompile(`(?i)multimodal.*not supported`),
	regexp.MustCompile(`(?i)cannot process image`),
	regexp.MustCompile(`(?i)model does not accept image`),
}

// IsContextOverflowError reports whether err represents a provider context-window overflow (#940).
func IsContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	var mpe *ModelProviderError
	if errors.As(err, &mpe) {
		return mpe.Kind == ErrContextOverflow
	}
	msg := err.Error()
	for _, re := range contextOverflowPatterns {
		if re.MatchString(msg) {
			return true
		}
	}
	return false
}

// IsUnsupportedImageError reports whether err indicates the active model rejects image input blocks (#940).
func IsUnsupportedImageError(err error) bool {
	if err == nil {
		return false
	}
	var mpe *ModelProviderError
	if errors.As(err, &mpe) {
		return mpe.Kind == ErrUnsupportedImage
	}
	msg := err.Error()
	for _, re := range unsupportedImagePatterns {
		if re.MatchString(msg) {
			return true
		}
	}
	return false
}

// Visual-token pressure byte weights used when estimating history pressure (#940).
const (
	VisualImagePressureBytes    = 4800
	VisualDocumentPressureBytes = 12000
)

// UnsupportedImagePlaceholder replaces image blocks when the active model rejects images (#940).
const UnsupportedImagePlaceholder = "The active model does not support image input; the image was removed so this turn can continue."

// EstimateMessageBytes estimates context-pressure bytes for a ModelMessage, weighting
// image/document blocks by visual-token equivalent rather than raw base64 length (#940).
func EstimateMessageBytes(msg ModelMessage) int {
	total := len(msg.Content)
	for _, b := range msg.Blocks {
		switch b.Type {
		case "text":
			total += len(b.Text)
		case "image":
			total += VisualImagePressureBytes
		case "document":
			total += VisualDocumentPressureBytes
		case "document_ref":
			total += len(b.MediaType) + len(b.Name) + 24
		}
	}
	if len(msg.ToolCalls) > 0 {
		if data, err := json.Marshal(msg.ToolCalls); err == nil {
			total += len(data)
		}
	}
	total += len(msg.ToolCallID) + len(msg.ToolName)
	return total
}

// StripUnsupportedImages walks messages and replaces image blocks inside user/tool entries
// with UnsupportedImagePlaceholder while preserving ToolCallID and ToolName pairing (#940).
func StripUnsupportedImages(messages []ModelMessage) ([]ModelMessage, int) {
	stripped := 0
	out := make([]ModelMessage, len(messages))
	for i, msg := range messages {
		if (msg.Role != RoleTool && msg.Role != RoleUser) || len(msg.Blocks) == 0 {
			out[i] = msg
			continue
		}
		changed := false
		nextBlocks := make([]ModelContentBlock, len(msg.Blocks))
		for j, b := range msg.Blocks {
			if b.Type == "image" {
				stripped++
				changed = true
				nextBlocks[j] = ModelContentBlock{Type: "text", Text: UnsupportedImagePlaceholder}
			} else {
				nextBlocks[j] = b
			}
		}
		if !changed {
			out[i] = msg
			continue
		}
		clone := msg
		clone.Blocks = nextBlocks
		if clone.Content == "" {
			var parts []string
			for _, b := range nextBlocks {
				if b.Type == "text" && b.Text != "" {
					parts = append(parts, b.Text)
				}
			}
			clone.Content = strings.Join(parts, "\n")
		}
		out[i] = clone
	}
	return out, stripped
}

// ModelCompletion is a completed turn.
type ModelCompletion struct {
	Content   string          `json:"content"`
	ToolCalls []ModelToolCall `json:"toolCalls"`
	Stop      string          `json:"stop"`
	Usage     ModelUsage      `json:"usage"`
	// Model is the concrete model ID that answered the turn (for fallback tracking).
	Model string `json:"model,omitempty"`
	// Thinking is the redacted reasoning/thinking summary returned by the model, if any.
	Thinking string `json:"thinking,omitempty"`
	// ProviderState is the provider's own record of the turn, as JSON,
	// which no one but the provider reads; the dispatcher passes it back,
	// unchanged, on that assistant message in every later turn. A provider
	// that keeps none leaves it nil.
	ProviderState json.RawMessage `json:"providerState,omitempty"`
}

// ModelEmbedRequest is texts to embed (D155): each becomes one vector,
// under Model or the provider's default.
type ModelEmbedRequest struct {
	Model string   `json:"model,omitempty"`
	Texts []string `json:"texts"`
}

// ModelEmbedding is the vectors of an embed request, one per text in
// order, and what it used.
type ModelEmbedding struct {
	Vectors [][]float64 `json:"vectors"`
	Usage   *ModelUsage `json:"usage,omitempty"`
}

// ModelProvider is a model provider.
type ModelProvider interface {
	Complete(ctx context.Context, turn ModelTurn) (ModelCompletion, error)
}

// ModelEmbedder is a model provider's optional embed, for search's
// re-ranking (D155). It is no operation of the model contract, as it is
// none of TypeScript's: a provider that embeds nothing leaves it out, and
// search runs on full text alone.
type ModelEmbedder interface {
	Embed(ctx context.Context, request ModelEmbedRequest) (ModelEmbedding, error)
}
