package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

// Defaults for in-loop turn self-healing recovery (#940).
const (
	DefaultMaxContextRecoveriesPerTurn = 3
	DefaultMaxTokenRecoveriesPerTurn   = 3
	DefaultMinCompactionBudgetBytes    = 8192

	MaxTokensRecoveryMessage = "Your previous response reached the output token limit and was truncated. Any partial tool calls from that response were discarded and not executed. Continue concisely from where you left off using smaller, verifiable tool steps."
	ErrorReflectionHint      = "A tool call just returned an error. Inspect the error details carefully, adjust your parameters or approach instead of repeating the identical call, and verify the preconditions before retrying."
)

// EscapeSemanticText escapes untrusted prompt delimiter characters ("&", "<", ">")
// so untrusted dynamic insertions cannot spoof semantic XML/tag boundaries (#940).
// Standing operator-authored definition.instructions must NOT pass through this helper.
func EscapeSemanticText(text string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(text)
}

// SemanticSection wraps content inside <tag ...>...</tag>. When escape is true
// (the standard mode for untrusted data), content is escaped via EscapeSemanticText.
func SemanticSection(tag, content string, escape bool, attrs map[string]string) string {
	var safeTag strings.Builder
	for _, r := range tag {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			safeTag.WriteRune(r)
		}
	}
	name := safeTag.String()
	if name == "" {
		name = "section"
	}
	var open strings.Builder
	open.WriteByte('<')
	open.WriteString(name)
	for k, v := range attrs {
		var safeKey strings.Builder
		for _, r := range k {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				safeKey.WriteRune(r)
			}
		}
		if safeKey.Len() == 0 {
			continue
		}
		open.WriteByte(' ')
		open.WriteString(safeKey.String())
		open.WriteString(`="`)
		open.WriteString(strings.ReplaceAll(EscapeSemanticText(v), `"`, "&quot;"))
		open.WriteByte('"')
	}
	open.WriteByte('>')
	body := content
	if escape {
		body = EscapeSemanticText(content)
	}
	return open.String() + "\n" + body + "\n</" + name + ">"
}

// MeasureHistoryPressureBytes measures total context-pressure bytes across non-system history messages (#940).
func MeasureHistoryPressureBytes(messages []providers.ModelMessage) int {
	total := 0
	for _, m := range messages {
		if m.Role == providers.RoleSystem {
			continue
		}
		total += providers.EstimateMessageBytes(m)
	}
	return total
}

func renderMessageForCompaction(m providers.ModelMessage) string {
	var header string
	switch {
	case m.ToolName != "" && m.Untrusted:
		header = fmt.Sprintf("[%s:%s untrusted]", m.Role, m.ToolName)
	case m.ToolName != "":
		header = fmt.Sprintf("[%s:%s]", m.Role, m.ToolName)
	case m.Untrusted:
		header = fmt.Sprintf("[%s untrusted]", m.Role)
	default:
		header = fmt.Sprintf("[%s]", m.Role)
	}
	text := m.Content
	if text == "" && len(m.Blocks) > 0 {
		var parts []string
		for _, b := range m.Blocks {
			switch b.Type {
			case "text":
				if b.Text != "" {
					parts = append(parts, b.Text)
				}
			case "image":
				parts = append(parts, fmt.Sprintf("[Image: %s]", b.MediaType))
			case "document":
				parts = append(parts, fmt.Sprintf("[PDF document: %s]", b.Title))
			case "document_ref":
				parts = append(parts, fmt.Sprintf("[%s: %s (%d bytes)]", b.MediaType, b.Name, b.Bytes))
			}
		}
		text = strings.Join(parts, "\n")
	}
	if len(m.ToolCalls) > 0 {
		if raw, err := json.Marshal(m.ToolCalls); err == nil {
			text += "\nTool calls: " + string(raw)
		}
	}
	return header + " " + text
}

// BuildBoundedCompactionPrompt builds a plain-text compaction prompt fitting within budgetBytes (#940).
func BuildBoundedCompactionPrompt(history []providers.ModelMessage, budgetBytes int) []providers.ModelMessage {
	var parts []string
	anyUntrusted := false
	for _, m := range history {
		if m.Role == providers.RoleSystem {
			continue
		}
		if m.Untrusted {
			anyUntrusted = true
		}
		parts = append(parts, renderMessageForCompaction(m))
	}
	rendered := strings.Join(parts, "\n\n")
	if budgetBytes < 512 {
		budgetBytes = 512
	}
	excerpt := rendered
	if len(rendered) > budgetBytes {
		const marker = "\n\n... [earlier/middle history elided to fit compaction budget] ...\n\n"
		avail := budgetBytes - len(marker)
		if avail < 128 {
			avail = 128
		}
		head := (avail * 35) / 100
		tail := avail - head
		if head > len(rendered) {
			head = len(rendered)
		}
		if tail > len(rendered)-head {
			tail = len(rendered) - head
		}
		excerpt = rendered[:head] + marker + rendered[len(rendered)-tail:]
	}
	body := SemanticSection("conversation-history", excerpt, true, nil)
	return []providers.ModelMessage{
		{
			Role:    providers.RoleSystem,
			Content: "Summarize the following agent conversation history into a concise, factual checkpoint preserving: (1) original task/goal, (2) completed actions and IDs/outputs, (3) pending steps or blockers, and (4) errors to avoid repeating. Keep it compact and return plain text only.",
		},
		{
			Role:      providers.RoleUser,
			Content:   "Compact the following history into a brief continuation summary:\n\n" + body,
			Untrusted: anyUntrusted,
		},
	}
}

// ContextOverflowRecoveryResult describes the outcome of RecoverFromContextOverflow (#940).
type ContextOverflowRecoveryResult struct {
	Recovered     bool
	Summary       string
	Attempt       int
	Attempts      int
	BudgetBytes   int
	RejectedBytes int
	Untrusted     bool
	Reason        string
	Err           error
}

// RecoverFromContextOverflow runs the reactive context-overflow halving ladder anchored on
// actual rejected history byte size (`rejectedBytes >> (attempt + 1)`) down to minBudgetBytes (#940).
func RecoverFromContextOverflow(
	ctx context.Context,
	provider providers.ModelProvider,
	model string,
	history []providers.ModelMessage,
	maxRecoveries int,
	minBudgetBytes int,
) ContextOverflowRecoveryResult {
	if maxRecoveries < 0 {
		maxRecoveries = DefaultMaxContextRecoveriesPerTurn
	}
	if minBudgetBytes <= 0 {
		minBudgetBytes = DefaultMinCompactionBudgetBytes
	}
	rejectedBytes := MeasureHistoryPressureBytes(history)
	anyUntrusted := false
	for _, m := range history {
		if m.Untrusted {
			anyUntrusted = true
			break
		}
	}
	if maxRecoveries == 0 || rejectedBytes < minBudgetBytes {
		return ContextOverflowRecoveryResult{
			Recovered:     false,
			Reason:        "below_floor",
			RejectedBytes: rejectedBytes,
			Untrusted:     anyUntrusted,
		}
	}
	attempts := 0
	for attempt := 0; attempt < maxRecoveries; attempt++ {
		budgetBytes := rejectedBytes >> (attempt + 1)
		if budgetBytes < minBudgetBytes {
			return ContextOverflowRecoveryResult{
				Recovered:     false,
				Reason:        "below_floor",
				Attempts:      attempts,
				RejectedBytes: rejectedBytes,
				Untrusted:     anyUntrusted,
			}
		}
		attempts++
		prompt := BuildBoundedCompactionPrompt(history, budgetBytes)
		comp, err := provider.Complete(ctx, providers.ModelTurn{
			Model:    model,
			Messages: prompt,
		})
		if err != nil {
			if providers.IsContextOverflowError(err) {
				continue
			}
			return ContextOverflowRecoveryResult{
				Recovered:     false,
				Reason:        "summarizer_error",
				Attempts:      attempts,
				RejectedBytes: rejectedBytes,
				Untrusted:     anyUntrusted,
				Err:           err,
			}
		}
		if summary := strings.TrimSpace(comp.Content); summary != "" {
			return ContextOverflowRecoveryResult{
				Recovered:     true,
				Summary:       summary,
				Attempt:       attempts,
				Attempts:      attempts,
				BudgetBytes:   budgetBytes,
				RejectedBytes: rejectedBytes,
				Untrusted:     anyUntrusted,
			}
		}
	}
	return ContextOverflowRecoveryResult{
		Recovered:     false,
		Reason:        "exhausted",
		Attempts:      attempts,
		RejectedBytes: rejectedBytes,
		Untrusted:     anyUntrusted,
	}
}
