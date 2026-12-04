package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// Defaults for hidden lifecycle hooks (_Stop, _PostCompact), advisory reply guard,
// and tri-state usage accounting (#941).
const (
	DefaultStopMaxRejections  = 2
	DefaultMaxReplyReminders  = 2
	DefaultHookTimeout        = 5 * time.Second
	DefaultMaxHookResultBytes = 16 * 1024
	SilentTurnMaxOutputTokens = 12
	HookStop                  = "_Stop"
	HookPostCompact           = "_PostCompact"
)

// DefaultReplyToolNames are the default outbound tools that disarm requireReply (#941).
var DefaultReplyToolNames = []string{"message_party", "reply", "comments_post", "message_user"}

// TriStateCount tracks an optional token counter across usage-bearing rounds (#941).
// State is "unseen", "exact", or "poisoned".
type TriStateCount struct {
	State  string `json:"state"`
	Value  int64  `json:"value,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// PricingIdentityState tracks billing/pricing model consistency across rounds (#941).
// State is "unseen", "proven", or "poisoned".
type PricingIdentityState struct {
	State    string `json:"state"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// RunTriStateUsage bundles tri-state cache counters, pricing identity, and derived integrity.
type RunTriStateUsage struct {
	CacheReadTokens  TriStateCount        `json:"cacheReadTokens"`
	CacheWriteTokens TriStateCount        `json:"cacheWriteTokens"`
	PricingIdentity  PricingIdentityState `json:"pricingIdentity"`
	UsageIntegrity   string               `json:"usageIntegrity"`
}

// UnseenCount returns an initialized unseen TriStateCount.
func UnseenCount() TriStateCount { return TriStateCount{State: "unseen"} }

// UnseenPricing returns an initialized unseen PricingIdentityState.
func UnseenPricing() PricingIdentityState { return PricingIdentityState{State: "unseen"} }

// FoldTriStateCount folds one round's optional count into current (#941).
// Explicit 0 (*int pointing to 0) folds as Exact(0), distinct from nil (absent -> Poisoned on usage round).
func FoldTriStateCount(current TriStateCount, reported *int, isUsageBearingRound bool) TriStateCount {
	if current.State == "" {
		current.State = "unseen"
	}
	if !isUsageBearingRound || current.State == "poisoned" {
		return current
	}
	if reported == nil || *reported < 0 {
		return TriStateCount{State: "poisoned", Reason: "missing_on_usage_round"}
	}
	base := int64(0)
	if current.State == "exact" {
		base = current.Value
	}
	add := int64(*reported)
	if base > math.MaxInt64-add {
		return TriStateCount{State: "poisoned", Reason: "overflow"}
	}
	return TriStateCount{State: "exact", Value: base + add}
}

// FoldPricingIdentity folds one round's (provider, model) billing identity (#941).
func FoldPricingIdentity(current PricingIdentityState, provider, model string, isUsageBearingRound bool) PricingIdentityState {
	if current.State == "" {
		current.State = "unseen"
	}
	if !isUsageBearingRound || current.State == "poisoned" {
		return current
	}
	p := strings.TrimSpace(provider)
	m := strings.TrimSpace(model)
	if p == "" || m == "" {
		return PricingIdentityState{State: "poisoned", Reason: "unproven_model"}
	}
	if current.State == "unseen" {
		return PricingIdentityState{State: "proven", Provider: p, Model: m}
	}
	if current.Provider != p || current.Model != m {
		return PricingIdentityState{State: "poisoned", Reason: "mixed_models"}
	}
	return current
}

// ComputeUsageIntegrity returns "exact", "partial", or "poisoned" (#941).
func ComputeUsageIntegrity(cacheRead, cacheWrite TriStateCount, pricing PricingIdentityState) string {
	if cacheRead.State == "poisoned" || cacheWrite.State == "poisoned" || pricing.State == "poisoned" {
		return "poisoned"
	}
	if cacheRead.State == "exact" && cacheWrite.State == "exact" && pricing.State == "proven" {
		return "exact"
	}
	return "partial"
}

// ExactCountOrNil returns the integer value when Exact, or nil when Unseen/Poisoned.
func ExactCountOrNil(c TriStateCount) any {
	if c.State == "exact" {
		return c.Value
	}
	return nil
}

// ReadStoredTriStateUsage rehydrates persisted tri-state accumulators from a run row.
func ReadStoredTriStateUsage(run orchestration.Row) RunTriStateUsage {
	out := RunTriStateUsage{
		CacheReadTokens:  UnseenCount(),
		CacheWriteTokens: UnseenCount(),
		PricingIdentity:  UnseenPricing(),
	}
	input := run.Object("input")
	if raw, ok := input["_usageTriState"]; ok && raw != nil {
		if data, err := json.Marshal(raw); err == nil {
			var saved RunTriStateUsage
			if json.Unmarshal(data, &saved) == nil {
				if saved.CacheReadTokens.State != "" {
					out.CacheReadTokens = saved.CacheReadTokens
				}
				if saved.CacheWriteTokens.State != "" {
					out.CacheWriteTokens = saved.CacheWriteTokens
				}
				if saved.PricingIdentity.State != "" {
					out.PricingIdentity = saved.PricingIdentity
				}
			}
		}
	}
	if out.CacheReadTokens.State == "unseen" && !run.IsNull("cacheReadTokens") {
		out.CacheReadTokens = TriStateCount{State: "exact", Value: run.Int("cacheReadTokens")}
	}
	if out.CacheWriteTokens.State == "unseen" && !run.IsNull("cacheWriteTokens") {
		out.CacheWriteTokens = TriStateCount{State: "exact", Value: run.Int("cacheWriteTokens")}
	}
	if out.PricingIdentity.State == "unseen" && !run.IsNull("pricingIdentity") {
		if data, err := json.Marshal(run["pricingIdentity"]); err == nil {
			var p PricingIdentityState
			if json.Unmarshal(data, &p) == nil && p.State != "" {
				out.PricingIdentity = p
			}
		}
	}
	out.UsageIntegrity = ComputeUsageIntegrity(out.CacheReadTokens, out.CacheWriteTokens, out.PricingIdentity)
	return out
}

// LifecycleHookProvider serves hidden `_Stop` and `_PostCompact` protocol hooks (#941).
type LifecycleHookProvider interface {
	CallHook(ctx context.Context, hookName string, payload map[string]any) (string, error)
}

// LifecycleHookFunc adapts a function to LifecycleHookProvider.
type LifecycleHookFunc func(ctx context.Context, hookName string, payload map[string]any) (string, error)

// CallHook invokes f.
func (f LifecycleHookFunc) CallHook(ctx context.Context, hookName string, payload map[string]any) (string, error) {
	return f(ctx, hookName, payload)
}

// SilentTurnWarning is emitted when a conversational turn ends silently with minimal tokens (#941).
type SilentTurnWarning struct {
	RunID        string
	Agent        string
	OutputTokens int
	Turn         int64
}

func truncateBytesUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes]
}

// CallLifecycleHooks runs every registered hook provider with strict per-hook timeout and byte cap (#941).
// Hook errors are reported via onWarn and never crash a turn.
func CallLifecycleHooks(
	ctx context.Context,
	providers []LifecycleHookProvider,
	hookName string,
	payload map[string]any,
	timeout time.Duration,
	maxResultBytes int,
	onWarn func(msg string),
) string {
	if len(providers) == 0 {
		return ""
	}
	if timeout <= 0 {
		timeout = DefaultHookTimeout
	}
	if maxResultBytes <= 0 {
		maxResultBytes = DefaultMaxHookResultBytes
	}
	var parts []string
	for i, p := range providers {
		if p == nil {
			continue
		}
		hctx, cancel := context.WithTimeout(ctx, timeout)
		type res struct {
			text string
			err  error
		}
		ch := make(chan res, 1)
		go func(hp LifecycleHookProvider) {
			t, err := hp.CallHook(hctx, hookName, payload)
			ch <- res{text: t, err: err}
		}(p)
		select {
		case r := <-ch:
			cancel()
			if r.err != nil {
				if onWarn != nil {
					onWarn(fmt.Sprintf("lifecycle hook[%d] %s failed: %v", i, hookName, r.err))
				}
				continue
			}
			if trimmed := strings.TrimSpace(r.text); trimmed != "" {
				parts = append(parts, truncateBytesUTF8(trimmed, maxResultBytes))
			}
		case <-hctx.Done():
			cancel()
			if onWarn != nil {
				onWarn(fmt.Sprintf("lifecycle hook[%d] %s timed out after %s", i, hookName, timeout))
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.TrimSpace(truncateBytesUTF8(strings.Join(parts, "\n\n"), maxResultBytes))
}

// BuildReplyGuardReminder builds the advisory reminder explicitly licensing deliberate silence (#941).
func BuildReplyGuardReminder(replyToolNames []string) string {
	names := replyToolNames
	if len(names) == 0 {
		names = DefaultReplyToolNames
	}
	return fmt.Sprintf(
		"You are about to end this turn without having called an outbound reply tool (%s). "+
			"Your plain assistant text is internal and not delivered to the user/party unless you call one of those tools. "+
			"If a response is needed, call the appropriate reply tool now. "+
			"If deliberate silence is genuinely the right action (for example, no reply is expected or appropriate), you may finish without calling a reply tool.",
		strings.Join(names, ", "),
	)
}

// IsSilentTurn detects a silent-death turn: no reply attempted, empty content, <= 12 output tokens (#941).
func IsSilentTurn(replyAttempted bool, content string, outputTokens int) bool {
	return !replyAttempted && strings.TrimSpace(content) == "" && outputTokens <= SilentTurnMaxOutputTokens
}

// CombineStopFeedback merges _Stop hook objections and requireReply reminders into one round (#941).
func CombineStopFeedback(hookObjection, replyReminder string) string {
	var parts []string
	if t := strings.TrimSpace(hookObjection); t != "" {
		parts = append(parts, t)
	}
	if t := strings.TrimSpace(replyReminder); t != "" {
		parts = append(parts, t)
	}
	return strings.Join(parts, "\n\n")
}

// IsHiddenLifecycleHookName re-exports mcp.IsHiddenLifecycleHookName for agent packages.
func IsHiddenLifecycleHookName(name string) bool {
	return mcp.IsHiddenLifecycleHookName(name)
}
