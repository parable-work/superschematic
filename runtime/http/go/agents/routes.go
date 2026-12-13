package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

func coversPermission(held, need string) bool { return session.Covers(held, need) }

func secondsOf(n int64) time.Duration { return time.Duration(n) * time.Second }

func effortOf(definition orchestration.Row, limits map[string]any) string {
	raw := strings.ToLower(strings.TrimSpace(definition.Str("effort")))
	if raw == "" {
		raw = strings.ToLower(strings.TrimSpace(orchestration.TextOf(limits["effort"])))
	}
	if providers.IsModelEffort(raw) {
		return raw
	}
	return ""
}

func pacingOf(definition orchestration.Row, limits map[string]any) string {
	raw := strings.ToLower(strings.TrimSpace(definition.Str("pacing")))
	if raw == "" {
		raw = strings.ToLower(strings.TrimSpace(orchestration.TextOf(limits["pacing"])))
	}
	if providers.IsAgentPacing(raw) {
		return raw
	}
	return ""
}

func maxTokensOf(limits map[string]any) int {
	if v, ok := limits["maxTokens"]; ok && v != nil {
		if n := int(orchestration.IntOf(v)); n > 0 {
			return n
		}
	}
	return 0
}

func parseRunTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		if !t.IsZero() {
			return t, true
		}
	case string:
		if s := strings.TrimSpace(t); s != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
				return parsed, true
			}
			if parsed, err := time.Parse(time.RFC3339, s); err == nil {
				return parsed, true
			}
		}
	}
	return time.Time{}, false
}

func (a *Agents) resourceSignalsOf(run orchestration.Row, limits map[string]any, pacing string) *providers.ModelResourceSignals {
	sig := &providers.ModelResourceSignals{Pacing: pacing}
	start, ok := parseRunTime(run["startedAt"])
	if !ok {
		start, ok = parseRunTime(run["createdAt"])
	}
	if ok {
		elapsed := int(a.now().Sub(start) / time.Second)
		if elapsed < 0 {
			elapsed = 0
		}
		sig.ElapsedSeconds = &elapsed
	}
	var maxSecVal int64
	if v, has := limits["maxSeconds"]; has && v != nil {
		maxSecVal = orchestration.IntOf(v)
	} else if v, has := limits["wallSeconds"]; has && v != nil {
		maxSecVal = orchestration.IntOf(v)
	}
	if maxSecVal > 0 {
		m := int(maxSecVal)
		sig.MaxSeconds = &m
		if sig.ElapsedSeconds != nil {
			rem := m - *sig.ElapsedSeconds
			if rem < 0 {
				rem = 0
			}
			sig.RemainingSeconds = &rem
		}
	}
	turnsUsed := int(run.Int("turns"))
	if turnsUsed < 0 {
		turnsUsed = 0
	}
	sig.TurnsUsed = &turnsUsed
	if v, has := limits["maxTurns"]; has && v != nil {
		if mt := int(orchestration.IntOf(v)); mt >= 0 {
			sig.MaxTurns = &mt
			rem := mt - turnsUsed
			if rem < 0 {
				rem = 0
			}
			sig.RemainingTurns = &rem
		}
	}
	inTok := run.Int("inputTokens")
	if inTok < 0 {
		inTok = 0
	}
	outTok := run.Int("outputTokens")
	if outTok < 0 {
		outTok = 0
	}
	sig.InputTokens = &inTok
	sig.OutputTokens = &outTok
	return sig
}

// pathOf is the path of endpoint, without a trailing slash.
func pathOf(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return strings.TrimRight(u.Path, "/")
}

// modelTools are the tools offered to the model: the run's MCP tools and
// the sandbox's own, and which of them are untrusted (never `_`-prefixed hooks, #941).
func (a *Agents) modelTools(ctx context.Context, principal RunPrincipal, definition orchestration.Row) ([]providers.ModelTool, map[string]bool, *ToolSet, error) {
	set, err := a.MCPTools(ctx, principal)
	if err != nil {
		return nil, nil, nil, err
	}
	untrusted := map[string]bool{}
	var list []providers.ModelTool
	for _, t := range set.List() {
		if IsHiddenLifecycleHookName(t.Name) {
			continue
		}
		if u, _ := t.Meta["untrusted"].(bool); u {
			untrusted[t.Name] = true
		}
		description := t.Description
		if description == "" {
			description = t.Name
		}
		list = append(list, providers.ModelTool{Name: t.Name, Description: description, InputSchema: t.InputSchema})
	}
	for _, tool := range a.opts.SandboxTools {
		if IsHiddenLifecycleHookName(tool.Name) || !allowed(definition, tool.Name) {
			continue
		}
		if tool.Untrusted {
			untrusted[tool.Name] = true
		}
		list = append(list, providers.ModelTool{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema})
	}
	return list, untrusted, set, nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	response.JSON(w, status, body)
}

// refusal writes a problem titled by its code, in application/json, as
// Rust's refusal_body and TypeScript's agents routes write it.
func refusal(w http.ResponseWriter, status int, code, detail string) {
	response.WriteProblem(w, status, "application/json", code, map[string]any{"type": "about:blank", "title": code, "status": status, "code": code, "detail": detail})
}

// turnBody is what an instance posts to <endpoint>/turn: the tool results
// and messages it has since its last turn, plus optional SSE stream flag
// and Pi compaction metadata.
type turnBody struct {
	Messages   []providers.ModelMessage `json:"messages"`
	Stream     *bool                    `json:"stream,omitempty"`
	Compaction map[string]any           `json:"compaction,omitempty"`
}

// wantsStream reports whether a /turn request asks for SSE streaming,
// matching TypeScript's wantsStream: explicit body.stream wins; otherwise
// text/event-stream in Accept streams only when application/json is absent
// (RunAgentInstance sends "application/json, text/event-stream" for MCP).
func wantsStream(accept string, stream *bool) bool {
	if stream != nil {
		return *stream
	}
	var hasSSE, hasJSON bool
	for _, part := range strings.Split(strings.ToLower(accept), ",") {
		media := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		switch media {
		case "text/event-stream":
			hasSSE = true
		case "application/json":
			hasJSON = true
		}
	}
	return hasSSE && !hasJSON
}

func (a *Agents) turn(ctx context.Context, principal RunPrincipal, body turnBody) (int, any) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return a.failure(err)
	}
	if status := run.Str("status"); status != "running" && status != "waiting" {
		return refusalBody(409, "run_ended", "the run has ended")
	}
	runID := run.Str("id")
	agent := run.Str("agent")
	stand, err := a.standingOf(ctx, agent)
	if err != nil {
		return a.failure(err)
	}
	if stand.paused {
		if err := a.Cancel(ctx, runID, "paused", "the agent is paused ("+stand.reason+")"); err != nil {
			return a.failure(err)
		}
		return refusalBody(409, "agent_paused", "the agent is paused")
	}
	if stand.agentCapped {
		if err := a.setPaused(ctx, agent, true, "budget", "budget"); err != nil {
			return a.failure(err)
		}
		return refusalBody(409, "agent_paused", "the agent reached its budget's cap")
	}
	definition, err := a.definitionByID(ctx, agent)
	if err != nil || definition == nil {
		return a.failure(errors.Join(err, errors.New("the run's agent is gone")))
	}
	limits := definition.Object("limits")
	if v, ok := limits["maxTurns"]; ok && v != nil && run.Int("turns") >= orchestration.IntOf(v) {
		return refusalBody(409, "max_turns", "the run took its turns")
	}
	tools, untrusted, toolSet, err := a.modelTools(ctx, principal, definition)
	if err != nil {
		return a.failure(err)
	}

	hookProviders := append([]LifecycleHookProvider(nil), a.opts.LifecycleHooks...)
	if toolSet != nil && len(toolSet.hooks) > 0 {
		hookProviders = append(hookProviders, toolSet)
	}
	warnHook := func(msg string) {
		a.log.Warn(msg)
	}

	recorded := entriesOf(run["transcript"])
	toolNamesByID := map[string]string{}
	for _, e := range recorded {
		if e.Kind != "completion" {
			continue
		}
		for _, tc := range e.ToolCalls {
			toolNamesByID[tc.ID] = tc.Name
		}
	}
	untrustedCalls := map[string]bool{}
	for _, id := range run.Strings("untrustedCalls") {
		untrustedCalls[id] = true
	}

	replyToolsSet := replyToolNamesOf(definition)
	replyToolsList := replyToolListOf(definition)
	registeredTools := map[string]bool{}
	for _, t := range tools {
		if !IsHiddenLifecycleHookName(t.Name) {
			registeredTools[t.Name] = true
		}
	}

	var compactionEntries []TranscriptEntry
	if body.Compaction != nil {
		summary := orchestration.TextOf(body.Compaction["summary"])
		compactionEntries = append(compactionEntries, TranscriptEntry{Kind: "compaction", Content: summary, Compaction: body.Compaction})
	}

	var results []IncomingToolResult
	incomingDisarmedReply := false
	incomingHasToolError := false
	type incomingPair struct {
		entry TranscriptEntry
		live  providers.ModelMessage
	}
	var pairs []incomingPair
	for _, m := range body.Messages {
		if m.Role != providers.RoleTool && m.Role != providers.RoleUser {
			continue
		}
		resolvedTool := m.ToolName
		if m.Role == providers.RoleTool && m.ToolCallID != "" {
			if prevName, ok := toolNamesByID[m.ToolCallID]; ok {
				resolvedTool = prevName
			}
		}
		if m.Role == providers.RoleTool && resolvedTool != "" && registeredTools[resolvedTool] && replyToolsSet[resolvedTool] {
			incomingDisarmedReply = true
		}
		isUntrusted := (m.ToolCallID != "" && untrustedCalls[m.ToolCallID]) || m.Role == providers.RoleUser || m.Untrusted || (resolvedTool != "" && untrusted[resolvedTool])
		if isUntrusted && m.Role == providers.RoleTool {
			results = append(results, IncomingToolResult{CallID: m.ToolCallID, Tool: resolvedTool})
		}
		if m.Role == providers.RoleTool {
			lower := strings.ToLower(m.Content)
			if strings.Contains(lower, `"iserror":true`) || strings.Contains(lower, `"error":`) || strings.HasPrefix(lower, "error:") {
				incomingHasToolError = true
			}
		}
		entry := TranscriptEntry{Kind: "message", Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID, Tool: resolvedTool, Untrusted: isUntrusted}
		liveContent := a.redactText(m.Content)
		if isUntrusted {
			liveContent = EscapeSemanticText(liveContent)
		}
		liveMsg := providers.ModelMessage{
			Role:       m.Role,
			Content:    liveContent,
			Blocks:     m.Blocks,
			ToolCallID: m.ToolCallID,
			ToolName:   resolvedTool,
			Untrusted:  isUntrusted,
		}
		pairs = append(pairs, incomingPair{entry: entry, live: liveMsg})
	}

	// An untrusted result counts once: not again when the gate or the MCP
	// tool that ran its call counted it (#1150).
	countedBefore := UntrustedResultsCounted(recorded, untrustedCalls, results, func(tool string) bool {
		if untrusted[tool] {
			return true
		}
		_, local := classifyLocalTool(tool, nil)
		return local
	})
	outside := int64(len(results) - len(countedBefore))

	var explicitPostCompact *providers.ModelMessage
	var postCompactEntries []TranscriptEntry
	if len(compactionEntries) > 0 && len(hookProviders) > 0 {
		postText := CallLifecycleHooks(ctx, hookProviders, HookPostCompact, map[string]any{"runId": runID, "agent": definition.Str("name")}, DefaultHookTimeout, DefaultMaxHookResultBytes, warnHook)
		if postText != "" {
			framed := SemanticSection("post-compact-context", postText, true, nil)
			explicitPostCompact = &providers.ModelMessage{Role: providers.RoleUser, Content: framed, Untrusted: true}
			postCompactEntries = append(postCompactEntries, TranscriptEntry{Kind: "message", Role: providers.RoleUser, Content: framed, Untrusted: true})
		}
	}

	var toAppend []TranscriptEntry
	toAppend = append(toAppend, compactionEntries...)
	toAppend = append(toAppend, postCompactEntries...)
	for _, p := range pairs {
		toAppend = append(toAppend, p.entry)
	}
	if len(toAppend) > 0 {
		if err := a.appendEntries(ctx, runID, toAppend...); err != nil {
			return a.failure(err)
		}
	}
	if outside > 0 {
		if err := a.write(a.self(ctx), a.host, a.runs, runID, map[string]any{"untrusted": run.Int("untrusted") + outside}); err != nil {
			return a.failure(err)
		}
	}
	if incomingDisarmedReply {
		_ = a.inTransaction(ctx, func(h orchestration.Host) error {
			cur, err := a.run(ctx, h, runID)
			if err != nil || cur == nil {
				return err
			}
			inMap := cur.Object("input")
			next := map[string]any{}
			for k, v := range inMap {
				next[k] = v
			}
			next["_replyAttempted"] = true
			return a.write(a.self(ctx), h, a.runs, runID, map[string]any{"input": next})
		})
	}

	// Fail-closed core memory hydration (#942).
	var coreMemoryMsg *providers.ModelMessage
	if a.memoryStore != nil {
		scope := a.memoryScopeOf(run, principal)
		hydration := HydrateCoreMemory(ctx, a.memoryStore, scope)
		fence := MemoryFenceNone
		if hydration.Status == "failed" {
			fence = MemoryFenceCoreUnavailable
			a.log.Warn("agent core memory hydration failed; omitting memory section and fencing core writes")
		}
		_ = a.inTransaction(ctx, func(h orchestration.Host) error {
			cur, err := a.run(ctx, h, runID)
			if err != nil || cur == nil {
				return err
			}
			inMap := cur.Object("input")
			next := map[string]any{}
			for k, v := range inMap {
				next[k] = v
			}
			next["_memoryWriteFence"] = fence
			next["_memoryHydration"] = hydration
			return a.write(a.self(ctx), h, a.runs, runID, map[string]any{"input": next})
		})
		nudge := true
		if a.opts.Memory != nil && a.opts.Memory.OnboardingNudge != nil {
			nudge = *a.opts.Memory.OnboardingNudge
		}
		coreMemoryMsg = FormatCoreMemoryMessage(hydration, nudge)
	}

	replayEntries := append([]TranscriptEntry{}, recorded...)
	for _, ce := range compactionEntries {
		var redacted TranscriptEntry
		if json.Unmarshal(a.redactJSON(ce), &redacted) == nil {
			ce = redacted
		}
		replayEntries = append(replayEntries, ce)
	}

	var messages []providers.ModelMessage
	// Standing definition.instructions stays byte-for-byte verbatim (#940).
	if instructions := definition.Str("instructions"); instructions != "" {
		messages = append(messages, providers.ModelMessage{Role: providers.RoleSystem, Content: instructions})
	}
	if coreMemoryMsg != nil {
		messages = append(messages, *coreMemoryMsg)
	}

	// Compaction replay: slice after the last compaction entry and preserve untrusted taint (#940).
	lastCompactionIdx := -1
	for i := len(replayEntries) - 1; i >= 0; i-- {
		if replayEntries[i].Kind == "compaction" {
			lastCompactionIdx = i
			break
		}
	}
	activeHistory := replayEntries
	if lastCompactionIdx >= 0 {
		compactedEntry := replayEntries[lastCompactionIdx]
		compactedUntrusted := compactedEntry.Untrusted
		for i := 0; i < lastCompactionIdx; i++ {
			if replayEntries[i].Untrusted {
				compactedUntrusted = true
				break
			}
		}
		summary := compactedEntry.Content
		if summary == "" && compactedEntry.Compaction != nil {
			summary = orchestration.TextOf(compactedEntry.Compaction["summary"])
		}
		if compactedUntrusted {
			summary = SemanticSection("compacted-summary", summary, true, nil)
		}
		messages = append(messages, providers.ModelMessage{
			Role:      providers.RoleUser,
			Content:   "[Compacted earlier conversation summary]\n" + summary,
			Untrusted: compactedUntrusted,
		})
		if explicitPostCompact != nil {
			messages = append(messages, *explicitPostCompact)
		}
		activeHistory = replayEntries[lastCompactionIdx+1:]
	}

	for _, entry := range activeHistory {
		switch entry.Kind {
		case "task":
			content := entry.Content
			if entry.Untrusted {
				content = EscapeSemanticText(content)
			}
			messages = append(messages, providers.ModelMessage{Role: providers.RoleUser, Content: content, Untrusted: entry.Untrusted})
		case "message":
			role := entry.Role
			if role == "" {
				role = providers.RoleTool
			}
			content := entry.Content
			if entry.Untrusted {
				content = EscapeSemanticText(content)
			}
			messages = append(messages, providers.ModelMessage{Role: role, Content: content, ToolCallID: entry.ToolCallID, ToolName: entry.Tool, Untrusted: entry.Untrusted})
		case "completion":
			message := providers.ModelMessage{Role: providers.RoleAssistant, Content: entry.Content, ProviderState: entry.ProviderState}
			for _, c := range entry.ToolCalls {
				message.ToolCalls = append(message.ToolCalls, providers.ModelToolCall{ID: c.ID, Name: c.Name, Input: c.Input})
			}
			messages = append(messages, message)
		}
	}
	for _, p := range pairs {
		messages = append(messages, p.live)
	}
	if errHint, _ := limits["errorReflectionHint"].(bool); errHint && incomingHasToolError {
		messages = append(messages, providers.ModelMessage{Role: providers.RoleUser, Content: ErrorReflectionHint})
	}

	turnEffort := effortOf(definition, limits)
	turnMaxTokens := maxTokensOf(limits)
	turnResources := a.resourceSignalsOf(run, limits, pacingOf(definition, limits))
	injectRes, hasInjectFlag := limits["resourceSignalPrompt"].(bool)
	if (hasInjectFlag && injectRes) || (!hasInjectFlag && turnResources != nil && turnResources.Pacing != "") {
		if text := providers.FormatResourceSignalsPrompt(turnResources); text != "" {
			messages = append(messages, providers.ModelMessage{Role: providers.RoleUser, Content: text})
		}
	}

	slot, provider, err := a.modelOf(ctx, definition)
	if err != nil {
		return a.failure(err)
	}

	limitInt := func(key string, fallback int) int {
		if v, ok := limits[key]; ok && v != nil {
			n := int(orchestration.IntOf(v))
			if n >= 0 {
				return n
			}
		}
		return fallback
	}
	maxContextRecoveries := limitInt("maxContextRecoveriesPerTurn", DefaultMaxContextRecoveriesPerTurn)
	maxTokenRecoveries := limitInt("maxTokenRecoveriesPerTurn", DefaultMaxTokenRecoveriesPerTurn)
	minCompactionBudget := limitInt("minCompactionBudgetBytes", DefaultMinCompactionBudgetBytes)
	stopMaxRejections := limitInt("stopMaxRejections", DefaultStopMaxRejections)
	maxReplyReminders := limitInt("maxReplyReminders", DefaultMaxReplyReminders)
	requireReply, _ := limits["requireReply"].(bool)

	recordCompletion := func(completion providers.ModelCompletion) (map[string]any, error) {
		for _, call := range completion.ToolCalls {
			if untrusted[call.Name] {
				untrustedCalls[call.ID] = true
			}
		}
		calls := make([]string, 0, len(untrustedCalls))
		for id := range untrustedCalls {
			calls = append(calls, id)
		}
		answeredModel := completion.Model
		if answeredModel == "" {
			answeredModel = completion.Usage.Model
		}
		if answeredModel == "" {
			answeredModel = definition.Str("model")
		}
		spent := a.opts.CostOf(completion.Usage)
		isUsageBearing := completion.Usage.InputTokens > 0 || completion.Usage.OutputTokens > 0 || completion.Usage.CacheReadTokens != nil || completion.Usage.CacheWriteTokens != nil

		if err := a.inTransaction(ctx, func(h orchestration.Host) error {
			current, err := a.run(ctx, h, runID)
			if err != nil || current == nil {
				return err
			}
			prevTri := ReadStoredTriStateUsage(current)
			nextRead := FoldTriStateCount(prevTri.CacheReadTokens, completion.Usage.CacheReadTokens, isUsageBearing)
			nextWrite := FoldTriStateCount(prevTri.CacheWriteTokens, completion.Usage.CacheWriteTokens, isUsageBearing)
			nextPricing := FoldPricingIdentity(prevTri.PricingIdentity, slot, answeredModel, isUsageBearing)
			nextIntegrity := ComputeUsageIntegrity(nextRead, nextWrite, nextPricing)
			prevIn := current.Object("input")
			nextIn := map[string]any{}
			for k, v := range prevIn {
				nextIn[k] = v
			}
			nextIn["_usageTriState"] = RunTriStateUsage{
				CacheReadTokens:  nextRead,
				CacheWriteTokens: nextWrite,
				PricingIdentity:  nextPricing,
				UsageIntegrity:   nextIntegrity,
			}
			patch := map[string]any{
				"turns":          current.Int("turns") + 1,
				"inputTokens":    current.Int("inputTokens") + int64(completion.Usage.InputTokens),
				"outputTokens":   current.Int("outputTokens") + int64(completion.Usage.OutputTokens),
				"cost":           current.Int("cost") + spent,
				"untrustedCalls": calls,
				"modelSlot":      slot,
				"input":          nextIn,
			}
			if _, ok := a.runs.Columns["cacheReadTokens"]; ok {
				patch["cacheReadTokens"] = ExactCountOrNil(nextRead)
			}
			if _, ok := a.runs.Columns["cacheWriteTokens"]; ok {
				patch["cacheWriteTokens"] = ExactCountOrNil(nextWrite)
			}
			if _, ok := a.runs.Columns["usageIntegrity"]; ok {
				patch["usageIntegrity"] = nextIntegrity
			}
			if _, ok := a.runs.Columns["pricingIdentity"]; ok {
				patch["pricingIdentity"] = nextPricing
			}
			return a.write(a.self(ctx), h, a.runs, runID, patch)
		}); err != nil {
			return nil, err
		}
		usageCopy := completion.Usage
		if usageCopy.Model == "" {
			usageCopy.Model = answeredModel
		}
		entry := TranscriptEntry{
			Kind:          "completion",
			Role:          providers.RoleAssistant,
			Content:       completion.Content,
			Thinking:      completion.Thinking,
			Model:         answeredModel,
			Usage:         &usageCopy,
			ToolCalls:     []TranscriptCall{},
			ProviderState: completion.ProviderState,
		}
		for _, c := range completion.ToolCalls {
			entry.ToolCalls = append(entry.ToolCalls, TranscriptCall{ID: c.ID, Name: c.Name, Input: c.Input})
		}
		if err := a.appendEntries(ctx, runID, entry); err != nil {
			return nil, err
		}
		if err := a.meterUsage(ctx, agent, spent); err != nil {
			return nil, err
		}
		toolCalls := completion.ToolCalls
		if toolCalls == nil {
			toolCalls = []providers.ModelToolCall{}
		}
		latestRun, _ := a.run(ctx, a.host, runID)
		if latestRun == nil {
			latestRun = run
		}
		resp := map[string]any{
			"content":   a.redactText(completion.Content),
			"toolCalls": json.RawMessage(a.redactJSON(toolCalls)),
			"stop":      completion.Stop,
			"usage":     usageCopy,
			"resources": a.resourceSignalsOf(latestRun, limits, pacingOf(definition, limits)),
		}
		if answeredModel != "" {
			resp["model"] = answeredModel
		}
		if completion.Thinking != "" {
			resp["thinking"] = a.redactText(completion.Thinking)
		}
		return resp, nil
	}

	contextRecoveriesUsed := 0
	tokenRecoveriesUsed := 0
	stopRejectionsUsed := 0
	replyRemindersUsed := 0
	imagesStripped := false

	for {
		completion, err := provider.Complete(ctx, providers.ModelTurn{
			Model:     definition.Str("model"),
			Messages:  messages,
			Tools:     tools,
			MaxTokens: turnMaxTokens,
			Effort:    turnEffort,
			Resources: turnResources,
		})
		if err != nil {
			// 1. Unsupported-image graceful stripping (#940).
			if !imagesStripped && providers.IsUnsupportedImageError(err) {
				if strippedMsgs, count := providers.StripUnsupportedImages(messages); count > 0 {
					imagesStripped = true
					messages = strippedMsgs
					_ = a.appendEntries(ctx, runID, TranscriptEntry{Kind: "note", Content: fmt.Sprintf("stripped %d unsupported image block(s) and retried turn", count)})
					continue
				}
			}
			// 2. Reactive context-overflow halving ladder (#940) + _PostCompact hook (#941).
			if providers.IsContextOverflowError(err) && contextRecoveriesUsed < maxContextRecoveries {
				rec := RecoverFromContextOverflow(ctx, provider, definition.Str("model"), messages, maxContextRecoveries-contextRecoveriesUsed, minCompactionBudget)
				if rec.Attempts > 0 {
					contextRecoveriesUsed += rec.Attempts
				} else {
					contextRecoveriesUsed++
				}
				if rec.Recovered {
					compUntrusted := rec.Untrusted
					for _, e := range recorded {
						if e.Untrusted {
							compUntrusted = true
							break
						}
					}
					for _, p := range pairs {
						if p.entry.Untrusted {
							compUntrusted = true
							break
						}
					}
					newEntries := []TranscriptEntry{{
						Kind:      "compaction",
						Content:   rec.Summary,
						Untrusted: compUntrusted,
						Compaction: map[string]any{
							"summary":       rec.Summary,
							"reactive":      true,
							"attempt":       rec.Attempt,
							"budgetBytes":   rec.BudgetBytes,
							"rejectedBytes": rec.RejectedBytes,
						},
					}}
					var nextMessages []providers.ModelMessage
					if instructions := definition.Str("instructions"); instructions != "" {
						nextMessages = append(nextMessages, providers.ModelMessage{Role: providers.RoleSystem, Content: instructions})
					}
					if coreMemoryMsg != nil {
						nextMessages = append(nextMessages, *coreMemoryMsg)
					}
					summaryBody := rec.Summary
					if compUntrusted {
						summaryBody = SemanticSection("compacted-summary", rec.Summary, true, nil)
					}
					nextMessages = append(nextMessages, providers.ModelMessage{
						Role:      providers.RoleUser,
						Content:   "[Compacted earlier conversation summary]\n" + summaryBody,
						Untrusted: compUntrusted,
					})
					if len(hookProviders) > 0 {
						postText := CallLifecycleHooks(ctx, hookProviders, HookPostCompact, map[string]any{"runId": runID, "agent": definition.Str("name"), "reactive": true}, DefaultHookTimeout, DefaultMaxHookResultBytes, warnHook)
						if postText != "" {
							framed := SemanticSection("post-compact-context", postText, true, nil)
							newEntries = append(newEntries, TranscriptEntry{Kind: "message", Role: providers.RoleUser, Content: framed, Untrusted: true})
							nextMessages = append(nextMessages, providers.ModelMessage{Role: providers.RoleUser, Content: framed, Untrusted: true})
						}
					}
					_ = a.appendEntries(ctx, runID, newEntries...)
					messages = nextMessages
					continue
				}
			}
			detail := a.redactText(err.Error())
			_ = a.appendEntries(ctx, runID, TranscriptEntry{Kind: "note", Content: "model_failed: " + detail})
			short := detail
			if len(short) > 2000 {
				short = short[:2000]
			}
			_ = a.write(a.self(ctx), a.host, a.runs, runID, map[string]any{"detail": "model_failed: " + short})
			return refusalBody(502, "model_failed", detail)
		}

		// 3. stop === "maxTokens" truncation recovery (#940): drop partial toolCalls, keep text, inject continuation prompt.
		if completion.Stop == providers.StopMaxTokens {
			dropped := len(completion.ToolCalls)
			safe := completion
			safe.ToolCalls = []providers.ModelToolCall{}
			resp, err := recordCompletion(safe)
			if err != nil {
				return a.failure(err)
			}
			if dropped > 0 {
				_ = a.appendEntries(ctx, runID, TranscriptEntry{Kind: "note", Content: fmt.Sprintf("maxTokens reached: discarded %d partial tool call(s)", dropped)})
			}
			if tokenRecoveriesUsed < maxTokenRecoveries {
				tokenRecoveriesUsed++
				_ = a.appendEntries(ctx, runID, TranscriptEntry{Kind: "message", Role: providers.RoleUser, Content: MaxTokensRecoveryMessage})
				messages = append(messages,
					providers.ModelMessage{Role: providers.RoleAssistant, Content: safe.Content},
					providers.ModelMessage{Role: providers.RoleUser, Content: MaxTokensRecoveryMessage},
				)
				continue
			}
			return 200, resp
		}

		// 4. Hidden _Stop lifecycle hook + advisory requireReply guard (#941).
		if completion.Stop == providers.StopEnd && len(completion.ToolCalls) == 0 {
			latestRun, _ := a.run(ctx, a.host, runID)
			replyAttempted := incomingDisarmedReply
			if latestRun != nil && latestRun.Object("input")["_replyAttempted"] == true {
				replyAttempted = true
			}
			if stopRejectionsUsed < stopMaxRejections {
				hookObj := ""
				if len(hookProviders) > 0 {
					hookObj = CallLifecycleHooks(ctx, hookProviders, HookStop, map[string]any{
						"runId":          runID,
						"agent":          definition.Str("name"),
						"content":        completion.Content,
						"replyAttempted": replyAttempted,
					}, DefaultHookTimeout, DefaultMaxHookResultBytes, warnHook)
				}
				replyRem := ""
				if requireReply && !replyAttempted && replyRemindersUsed < maxReplyReminders {
					replyRem = BuildReplyGuardReminder(replyToolsList)
				}
				if combined := CombineStopFeedback(hookObj, replyRem); combined != "" {
					stopRejectionsUsed++
					if replyRem != "" {
						replyRemindersUsed++
					}
					if _, err := recordCompletion(completion); err != nil {
						return a.failure(err)
					}
					_ = a.appendEntries(ctx, runID, TranscriptEntry{Kind: "message", Role: providers.RoleUser, Content: combined, Untrusted: true})
					messages = append(messages,
						providers.ModelMessage{Role: providers.RoleAssistant, Content: completion.Content},
						providers.ModelMessage{Role: providers.RoleUser, Content: combined, Untrusted: true},
					)
					continue
				}
			}
			if IsSilentTurn(replyAttempted, completion.Content, completion.Usage.OutputTokens) {
				turnNum := run.Int("turns") + 1
				if latestRun != nil {
					turnNum = latestRun.Int("turns") + 1
				}
				a.log.Warn("silent_turn_warning")
				if a.opts.OnSilentTurn != nil {
					a.opts.OnSilentTurn(SilentTurnWarning{
						RunID:        runID,
						Agent:        definition.Str("name"),
						OutputTokens: completion.Usage.OutputTokens,
						Turn:         turnNum,
					})
				}
				_ = a.appendEntries(ctx, runID, TranscriptEntry{Kind: "note", Content: fmt.Sprintf("silent_turn_warning: outputTokens=%d", completion.Usage.OutputTokens)})
			}
		}

		resp, err := recordCompletion(completion)
		if err != nil {
			return a.failure(err)
		}
		return 200, resp
	}
}

func writeTurnSSE(w http.ResponseWriter, status int, answer any) {
	if status != 200 {
		writeJSON(w, status, answer)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	emit := func(event string, payload any) {
		data, err := json.Marshal(payload)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, string(data))
		if flusher != nil {
			flusher.Flush()
		}
	}
	m, _ := answer.(map[string]any)
	if thinking, ok := m["thinking"].(string); ok && thinking != "" {
		emit("thinking_delta", map[string]any{"delta": thinking})
	}
	if content, ok := m["content"].(string); ok && content != "" {
		emit("text_delta", map[string]any{"delta": content})
	}
	if rawCalls, ok := m["toolCalls"].(json.RawMessage); ok {
		var calls []map[string]any
		if json.Unmarshal(rawCalls, &calls) == nil {
			for _, tc := range calls {
				emit("tool_call", tc)
			}
		}
	}
	emit("done", answer)
}

func refusalBody(status int, code, detail string) (int, any) {
	return status, map[string]any{"type": "about:blank", "title": code, "status": status, "code": code, "detail": detail}
}

func (a *Agents) failure(err error) (int, any) {
	var refused *Error
	if errors.As(err, &refused) {
		return refusalBody(refused.Status, refused.Code, refused.Message)
	}
	a.log.Error("an agent route failed")
	return refusalBody(500, "failed", a.redactText(err.Error()))
}

// RoutesOptions are what Routes takes: how a caller of the approval routes
// is established, which serve only with one.
type RoutesOptions struct {
	Authenticate func(r *http.Request) (*orchestration.Principal, error)
}

// Owns reports whether path is under the agent routes' path.
func (a *Agents) Owns(path string) bool { return strings.HasPrefix(path, a.base+"/") }

// Routes are the agent routes under the endpoint's path: POST /turn,
// /mcp, /credential and /finish with the run's token, and with
// Authenticate, /approvals/<id>/approve and /deny; any other path answers
// 404. Each call's work runs to its end whether or not its caller stays,
// so a run a call cancels (a pause, a budget's cap), whose instance's
// connection the cancel closes, is not left half done (D193).
func (a *Agents) Routes(opts RoutesOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.Owns(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		ctx := context.WithoutCancel(r.Context())
		rest := strings.TrimPrefix(r.URL.Path, a.base+"/")
		if parts := strings.Split(rest, "/"); len(parts) == 3 && parts[0] == "approvals" && (parts[2] == "approve" || parts[2] == "deny") {
			if r.Method != http.MethodPost {
				refusal(w, 405, "method_not_allowed", "a decision is a POST")
				return
			}
			var who *orchestration.Principal
			if opts.Authenticate != nil {
				var err error
				if who, err = opts.Authenticate(r); err != nil {
					status, body := a.failure(err)
					writeJSON(w, status, body)
					return
				}
			}
			if who == nil {
				refusal(w, 401, "unauthorized", "Authentication required")
				return
			}
			id, _ := url.PathUnescape(parts[1])
			state := "approved"
			if parts[2] == "deny" {
				state = "denied"
			}
			if err := a.decide(ctx, a.host, *who, id, state, "api"); err != nil {
				status, body := a.failure(err)
				writeJSON(w, status, body)
				return
			}
			writeJSON(w, 200, map[string]any{"state": state})
			return
		}
		if parts := strings.Split(rest, "/"); len(parts) == 3 && parts[0] == "runs" && parts[2] == "harness-issues" {
			if r.Method != http.MethodGet {
				refusal(w, 405, "method_not_allowed", "reading harness issues is a GET")
				return
			}
			var who *orchestration.Principal
			if opts.Authenticate != nil {
				var err error
				if who, err = opts.Authenticate(r); err != nil {
					status, body := a.failure(err)
					writeJSON(w, status, body)
					return
				}
			}
			if who == nil {
				refusal(w, 401, "unauthorized", "Authentication required")
				return
			}
			runID, _ := url.PathUnescape(parts[1])
			issues, err := a.HarnessIssuesForViewer(ctx, *who, runID)
			if err != nil {
				status, body := a.failure(err)
				writeJSON(w, status, body)
				return
			}
			writeJSON(w, 200, map[string]any{"runId": runID, "issues": issues})
			return
		}
		if parts := strings.Split(rest, "/"); len(parts) == 3 && parts[0] == "runs" && parts[2] == "activity" {
			if r.Method != http.MethodGet {
				refusal(w, 405, "method_not_allowed", "reading run activity is a GET")
				return
			}
			var who *orchestration.Principal
			if opts.Authenticate != nil {
				var err error
				if who, err = opts.Authenticate(r); err != nil {
					status, body := a.failure(err)
					writeJSON(w, status, body)
					return
				}
			}
			if who == nil {
				refusal(w, 401, "unauthorized", "Authentication required")
				return
			}
			runID, _ := url.PathUnescape(parts[1])
			q := r.URL.Query()
			limit, _ := strconv.Atoi(q.Get("limit"))
			projected, err := a.Activity(ctx, *who, runID, ActivityQueryOptions{
				IncludeSuppressed: q.Get("includeSuppressed") == "true",
				Raw:               q.Get("raw") == "true",
				Limit:             limit,
				Before:            q.Get("before"),
			})
			if err != nil {
				status, body := a.failure(err)
				writeJSON(w, status, body)
				return
			}
			if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") || q.Get("stream") == "1" {
				writeActivitySSE(w, projected)
				return
			}
			writeJSON(w, 200, projected)
			return
		}
		if parts := strings.Split(rest, "/"); len(parts) == 3 && parts[0] == "runs" && parts[2] == "steer" {
			if r.Method != http.MethodPost {
				refusal(w, 405, "method_not_allowed", "steering a run is a POST")
				return
			}
			var who *orchestration.Principal
			if opts.Authenticate != nil {
				var err error
				if who, err = opts.Authenticate(r); err != nil {
					status, body := a.failure(err)
					writeJSON(w, status, body)
					return
				}
			}
			if who == nil {
				refusal(w, 401, "unauthorized", "Authentication required")
				return
			}
			runID, _ := url.PathUnescape(parts[1])
			data, err := requestctx.ReadBody(r, 1<<20)
			if errors.Is(err, requestctx.ErrBodyTooLarge) {
				refusal(w, 413, "payload_too_large", err.Error())
				return
			}
			if err != nil {
				refusal(w, 400, "invalid_body", "the body could not be read")
				return
			}
			var body struct {
				Message  string `json:"message"`
				Channel  string `json:"channel"`
				From     string `json:"from"`
				ThreadID string `json:"threadId"`
			}
			_ = json.Unmarshal(data, &body)
			saved, err := a.Steer(ctx, *who, runID, body.Message, body.Channel, body.From, body.ThreadID)
			if err != nil {
				status, body := a.failure(err)
				writeJSON(w, status, body)
				return
			}
			writeJSON(w, 200, saved)
			return
		}
		switch rest {
		case "task", "steer":
			if r.Method != http.MethodGet {
				refusal(w, 405, "method_not_allowed", rest+" is a GET")
				return
			}
		case "turn", "mcp", "credential", "credential-fill", "finish", "gate", "suspend":
			if r.Method != http.MethodPost {
				refusal(w, 405, "method_not_allowed", rest+" is a POST")
				return
			}
		default:
			http.NotFound(w, r)
			return
		}
		token, _ := session.BearerToken(r.Header)
		principal, err := a.PrincipalOf(ctx, token)
		if err != nil {
			status, body := a.failure(err)
			writeJSON(w, status, body)
			return
		}
		if principal == nil {
			refusal(w, 401, "unauthorized", "no running run holds this token")
			return
		}
		if rest == "task" {
			status, answer := a.taskInfo(ctx, *principal)
			writeJSON(w, status, answer)
			return
		}
		if rest == "steer" {
			after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
			status, answer := a.steerPoll(ctx, *principal, after)
			if status == 200 && (strings.Contains(r.Header.Get("Accept"), "text/event-stream") || r.URL.Query().Get("stream") == "1") {
				writeSteerSSE(w, answer)
				return
			}
			writeJSON(w, status, answer)
			return
		}
		data, err := requestctx.ReadBody(r, 4<<20)
		if errors.Is(err, requestctx.ErrBodyTooLarge) {
			refusal(w, 413, "payload_too_large", err.Error())
			return
		}
		if err != nil {
			refusal(w, 400, "invalid_body", "the body could not be read")
			return
		}
		if rest == "mcp" {
			a.serveMCP(ctx, w, *principal, data)
			return
		}
		switch rest {
		case "turn":
			var body turnBody
			_ = json.Unmarshal(data, &body)
			status, answer := a.turn(ctx, *principal, body)
			if wantsStream(r.Header.Get("Accept"), body.Stream) {
				writeTurnSSE(w, status, answer)
				return
			}
			writeJSON(w, status, answer)
		case "gate":
			status, answer := a.localGate(ctx, *principal, data)
			writeJSON(w, status, answer)
		case "suspend":
			status, answer := a.suspendRun(ctx, *principal, data)
			writeJSON(w, status, answer)
		case "credential":
			status, answer := a.credential(ctx, *principal, data)
			writeJSON(w, status, answer)
		case "credential-fill":
			status, answer := a.credentialFill(ctx, *principal, data)
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, status, answer)
		case "finish":
			status, answer := a.finishReport(ctx, *principal, data)
			writeJSON(w, status, answer)
		}
	})
}

func (a *Agents) taskInfo(ctx context.Context, principal RunPrincipal) (int, any) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return a.failure(err)
	}
	definition, err := a.definitionByID(ctx, run.Str("agent"))
	if err != nil || definition == nil {
		return a.failure(errors.Join(err, errors.New("the run's agent is gone")))
	}
	limits := definition.Object("limits")
	profile := strings.TrimSpace(orchestration.TextOf(limits["capabilityProfile"]))
	if profile == "" {
		profile = providers.ProfileAppOnly
	}
	enableInternet := providers.DefaultInternetForProfile(profile)
	if v, ok := limits["enableInternet"].(bool); ok {
		enableInternet = v
	}
	out := map[string]any{
		"runId":             run.Str("id"),
		"agent":             definition.Str("name"),
		"definitionVersion": run.Int("definitionVersion"),
		"task":              taskOf(run, definition),
		"instructions":      definition.Str("instructions"),
		"untrusted":         run.Str("trigger") == TriggerInbound,
		"capabilities": map[string]any{
			"profile":        profile,
			"enableInternet": enableInternet,
			"size":           orchestration.TextOf(limits["sandboxSize"]),
		},
		"steering": steeringOf(run),
	}
	if cp := a.readCheckpoint(ctx, run); cp != nil {
		out["checkpoint"] = cp
	}
	return 200, out
}

func (a *Agents) steerPoll(ctx context.Context, principal RunPrincipal, after int64) (int, any) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return a.failure(err)
	}
	var messages []SteeringMessage
	latest := after
	for _, m := range steeringOf(run) {
		if m.Seq > after {
			messages = append(messages, m)
		}
		if m.Seq > latest {
			latest = m.Seq
		}
	}
	if messages == nil {
		messages = []SteeringMessage{}
	}
	return 200, map[string]any{"messages": messages, "latestSeq": latest}
}

func writeSteerSSE(w http.ResponseWriter, answer any) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	emit := func(event string, payload any) {
		data, err := json.Marshal(payload)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, string(data))
		if flusher != nil {
			flusher.Flush()
		}
	}
	m, _ := answer.(map[string]any)
	if msgs, ok := m["messages"].([]SteeringMessage); ok {
		for _, msg := range msgs {
			emit("steer", msg)
		}
	}
	emit("sync", map[string]any{"latestSeq": m["latestSeq"]})
}

func classifyLocalTool(tool string, input map[string]any) (class string, untrusted bool) {
	lower := strings.ToLower(strings.TrimSpace(tool))
	ref := strings.TrimSpace(orchestration.TextOf(input["ref"]))
	if ref == "" {
		ref = strings.TrimSpace(orchestration.TextOf(input["credentialRef"]))
	}
	if ref == "" {
		ref = strings.TrimSpace(orchestration.TextOf(input["credential"]))
	}
	usesEphemeral := strings.HasPrefix(ref, EphemeralCredentialPrefix)
	switch lower {
	case "read", "glob", "grep", "ls", "find", "view_file":
		return Read, false
	case "fetch", "web_fetch", "web_search", "http_fetch":
		if usesEphemeral {
			return MoneyMovement, true
		}
		method := strings.ToUpper(strings.TrimSpace(orchestration.TextOf(input["method"])))
		if method == "" || method == "GET" || method == "HEAD" {
			return Read, true
		}
		return InternalWrite, true
	case "http_request":
		if usesEphemeral {
			return MoneyMovement, true
		}
		return InternalWrite, true
	case "browser", "playwright", "web_browse":
		action := strings.ToLower(strings.TrimSpace(orchestration.TextOf(input["action"])))
		if action == "submit" || action == "checkout" {
			return MoneyMovement, true
		}
		if action == "" || action == "navigate" || action == "extract_text" || action == "read" || action == "snapshot" || action == "screenshot" || action == "get_text" {
			return Read, true
		}
		return InternalWrite, true
	case "credential_fetch", "credential_use":
		if usesEphemeral {
			return MoneyMovement, true
		}
		return InternalWrite, true
	case "bash", "shell", "write", "edit":
		return InternalWrite, false
	default:
		if strings.HasPrefix(lower, "browser_") || strings.HasPrefix(lower, "playwright_") {
			_, suffix, _ := strings.Cut(lower, "_")
			if suffix == "submit" || suffix == "checkout" {
				return MoneyMovement, true
			}
			if suffix == "navigate" || suffix == "extract_text" || suffix == "read" || suffix == "snapshot" || suffix == "screenshot" || suffix == "get_text" {
				return Read, true
			}
			return InternalWrite, true
		}
		// Fail closed: unknown local tool defaults to internalWrite.
		return InternalWrite, false
	}
}

func (a *Agents) localGate(ctx context.Context, principal RunPrincipal, data []byte) (int, any) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return a.failure(err)
	}
	definition, err := a.definitionByID(ctx, run.Str("agent"))
	if err != nil || definition == nil {
		return a.failure(errors.Join(err, errors.New("the run's agent is gone")))
	}
	var body struct {
		Tool   string         `json:"tool"`
		Input  map[string]any `json:"input"`
		Phase  string         `json:"phase"`
		CallID string         `json:"toolCallId"`
	}
	if err := json.Unmarshal(data, &body); err != nil || strings.TrimSpace(body.Tool) == "" {
		return refusalBody(400, "invalid_request", "gate requires a tool name")
	}
	if body.Input == nil {
		body.Input = map[string]any{}
	}
	if !allowed(definition, body.Tool) {
		_ = a.record(ctx, run.Str("id"), body.Tool, body.Input, "tool_not_allowed", nil)
		return refusalBody(403, "tool_not_allowed", fmt.Sprintf("tool %q is not allowed for agent %s", body.Tool, definition.Str("name")))
	}
	// Hard bash lockout while any one-shot ephemeral secret (card/OTP) is active for this run.
	lowerTool := strings.ToLower(strings.TrimSpace(body.Tool))
	if (lowerTool == "bash" || lowerTool == "shell") && a.actionSecrets != nil {
		if active, err := a.actionSecrets.HasActiveForRun(ctx, run.Str("id"), a.now()); err == nil && active {
			_ = a.record(ctx, run.Str("id"), body.Tool, body.Input, "bash_locked_during_credential_step", nil)
			return refusalBody(403, "bash_locked_during_credential_step", "bash is disabled while an active one-shot ephemeral secret exists for this run")
		}
	}
	class, untrusted := classifyLocalTool(body.Tool, body.Input)
	if body.Phase == "post" {
		counts := map[string]int64{counter(class): 1}
		if untrusted {
			counts["untrusted"] = 1
		}
		_ = a.recordCall(ctx, run.Str("id"), body.Tool, body.Input, "done", body.CallID, counts, untrusted)
		return 200, map[string]any{"allowed": true, "untrusted": untrusted}
	}
	gated, err := a.Gate(ctx, principal, body.Tool, body.Input, GateOptions{Class: class})
	if err != nil {
		return a.failure(err)
	}
	if !gated.Run {
		_ = a.record(ctx, run.Str("id"), body.Tool, body.Input, gated.Code, nil)
		out := map[string]any{"type": "about:blank", "title": gated.Code, "status": gated.Status, "code": gated.Code, "detail": gated.Detail}
		if gated.Approval != "" {
			out["approval"] = gated.Approval
		}
		return gated.Status, out
	}
	return 200, map[string]any{"allowed": true, "mode": gated.Mode, "untrusted": untrusted}
}

func (a *Agents) suspendRun(ctx context.Context, principal RunPrincipal, data []byte) (int, any) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return a.failure(err)
	}
	var body struct {
		ApprovalID       string            `json:"approvalId"`
		ActionID         string            `json:"actionId"`
		PendingToolCalls []PendingToolCall `json:"pendingToolCalls"`
		SessionEntries   []any             `json:"sessionEntries"`
	}
	_ = json.Unmarshal(data, &body)
	// Race check: if the approval or action was already decided while the container was suspending,
	// do not stall the run — return alreadyDecided: true so the runner continues immediately.
	if body.ApprovalID != "" {
		if app, err := orchestration.ByID(ctx, a.host, a.approvals, body.ApprovalID); err == nil && app != nil {
			if st := app.Str("state"); st != "pending" {
				return 200, map[string]any{"suspended": false, "alreadyDecided": true, "state": st}
			}
		}
	}
	if body.ActionID != "" && a.actionStore != nil {
		if act, err := a.actionStore.Get(ctx, body.ActionID); err == nil && act != nil && act.State != ActionOpen {
			return 200, map[string]any{"suspended": false, "alreadyDecided": true, "state": act.State}
		}
	}
	cp := RunCheckpoint{
		Version:          1,
		ApprovalID:       body.ApprovalID,
		ActionID:         body.ActionID,
		Suspended:        true,
		SuspendedAt:      a.now().UTC().Format(time.RFC3339Nano),
		PendingToolCalls: body.PendingToolCalls,
		SessionEntries:   body.SessionEntries,
	}
	if _, err := a.writeCheckpoint(ctx, run.Str("id"), run, cp); err != nil {
		return a.failure(err)
	}
	if run.Str("status") == "running" {
		if err := a.moveRun(ctx, run.Str("id"), "waiting", nil); err != nil {
			return a.failure(err)
		}
	}
	a.leaseCall(ctx, run.Str("id"), "release")
	return 200, map[string]any{"suspended": true, "approvalId": body.ApprovalID, "actionId": body.ActionID}
}

func (a *Agents) credential(ctx context.Context, principal RunPrincipal, data []byte) (int, any) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return a.failure(err)
	}
	var body struct {
		Ref      string `json:"ref"`
		Provider string `json:"provider"`
		Target   any    `json:"target"`
		UsedAt   string `json:"usedAt"`
	}
	_ = json.Unmarshal(data, &body)
	if body.UsedAt == "" {
		body.UsedAt = a.now().UTC().Format(time.RFC3339Nano)
	}
	// What the sandbox reports of a credential it used: its reference and
	// target, never its value.
	use := map[string]any{"ref": body.Ref, "provider": body.Provider, "target": a.redactJSON(body.Target), "usedAt": body.UsedAt}
	if err := a.inTransaction(ctx, func(h orchestration.Host) error {
		current, err := a.run(ctx, h, run.Str("id"))
		if err != nil || current == nil {
			return err
		}
		uses, _ := current["credentialUses"].([]any)
		return a.write(a.self(ctx), h, a.runs, run.Str("id"), map[string]any{"credentialUses": append(uses, use)})
	}); err != nil {
		return a.failure(err)
	}
	target, _ := json.Marshal(use["target"])
	if err := a.appendEntries(ctx, run.Str("id"), TranscriptEntry{Kind: "credential", Ref: body.Ref, Content: "used " + body.Ref + " on " + string(target)}); err != nil {
		return a.failure(err)
	}
	return 200, map[string]any{"recorded": true}
}

type fillCaptureRunner struct {
	value string
}

func (f *fillCaptureRunner) Fill(_ context.Context, _ string, value string) error {
	f.value = value
	return nil
}

func (f *fillCaptureRunner) SetHeader(_ context.Context, _, _ string) error { return nil }

// credentialFill resolves a site- and selector-pinned one-shot ephemeral secret
// for browser.fill_secret running inside an external non-bash browser container.
// Bash-capable profiles are unconditionally rejected with 403 bash_secret_wall.
func (a *Agents) credentialFill(ctx context.Context, principal RunPrincipal, data []byte) (int, any) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return a.failure(err)
	}
	runID := run.Str("id")
	if status := run.Str("status"); status != "running" && status != "waiting" {
		return refusalBody(409, "run_ended", "the run has ended")
	}
	definition, err := a.definitionByID(ctx, run.Str("agent"))
	if err != nil || definition == nil {
		return refusalBody(404, "not_found", "the run's agent is gone")
	}
	limits, _ := definition["limits"].(map[string]any)
	profile := strings.TrimSpace(orchestration.TextOf(limits["capabilityProfile"]))
	if profile == "" {
		profile = providers.ProfileAppOnly
	}
	var body struct {
		Ref      string `json:"ref"`
		Site     string `json:"site"`
		Selector string `json:"selector"`
		CallID   string `json:"toolCallId"`
	}
	_ = json.Unmarshal(data, &body)
	body.Ref = strings.TrimSpace(body.Ref)
	body.Site = strings.TrimSpace(body.Site)
	body.Selector = strings.TrimSpace(body.Selector)
	if providers.ProfileAllowsBash(profile) || (allowed(definition, "bash") && !definition.IsNull("tools") && slices.Contains(definition.Strings("tools"), "bash")) {
		_ = a.record(ctx, runID, "credential_fill", map[string]any{"ref": body.Ref, "site": body.Site, "selector": body.Selector}, "bash_secret_wall", nil)
		return refusalBody(403, "bash_secret_wall", "credential-fill is forbidden for bash-capable agents; use a non-bash browser profile or an out-of-process browser sidecar")
	}
	if body.Ref == "" || body.Site == "" || body.Selector == "" {
		return refusalBody(400, "invalid_request", "credential-fill requires ref, site, and selector")
	}
	parsedSite, err := url.Parse(body.Site)
	if err != nil || (parsedSite.Scheme != "http" && parsedSite.Scheme != "https") || parsedSite.Host == "" {
		return refusalBody(400, "invalid_url", "site must be a valid absolute HTTP(S) URL or origin")
	}
	origin := parsedSite.Scheme + "://" + parsedSite.Host
	if !strings.HasPrefix(body.Ref, EphemeralCredentialPrefix) {
		return refusalBody(501, "broker_not_configured", "credential-fill supports ephemeral:// one-shot secrets unless a credential broker is configured")
	}
	gated, err := a.Gate(ctx, principal, "credential_fill", map[string]any{"ref": body.Ref, "site": origin, "selector": body.Selector}, GateOptions{Class: InternalWrite})
	if err != nil {
		return a.failure(err)
	}
	if !gated.Run {
		_ = a.record(ctx, runID, "credential_fill", map[string]any{"ref": body.Ref, "site": origin, "selector": body.Selector}, gated.Code, nil)
		return refusalBody(gated.Status, gated.Code, gated.Detail)
	}
	if a.actionSecrets == nil {
		return refusalBody(410, "ephemeral_credential_gone", "ephemeral secret store is not configured")
	}
	target := providers.FillTarget(origin, body.Selector)
	injection, err := a.actionSecrets.Consume(ctx, body.Ref, runID, target, a.now())
	if err != nil {
		_ = a.record(ctx, runID, "credential_fill", map[string]any{"ref": body.Ref, "site": origin, "selector": body.Selector}, "ephemeral_credential_gone", nil)
		return refusalBody(410, "ephemeral_credential_gone", err.Error())
	}
	capture := &fillCaptureRunner{}
	if err := providers.ApplyInjection(ctx, injection, capture); err != nil {
		return refusalBody(502, "credential_failed", err.Error())
	}
	targetMap := map[string]any{"kind": "fill", "site": origin, "selector": body.Selector}
	use := map[string]any{"ref": body.Ref, "provider": "ephemeral", "target": a.redactJSON(targetMap), "usedAt": a.now().UTC().Format(time.RFC3339Nano)}
	_ = a.inTransaction(ctx, func(h orchestration.Host) error {
		current, err := a.run(ctx, h, runID)
		if err != nil || current == nil {
			return err
		}
		uses, _ := current["credentialUses"].([]any)
		return a.write(a.self(ctx), h, a.runs, runID, map[string]any{"credentialUses": append(uses, use)})
	})
	targetJSON, _ := json.Marshal(targetMap)
	_ = a.appendEntries(ctx, runID, TranscriptEntry{Kind: "credential", Ref: body.Ref, Content: "used " + body.Ref + " on " + string(targetJSON) + " (fill)"})
	_ = a.recordCall(ctx, runID, "credential_fill", map[string]any{"ref": body.Ref, "site": origin, "selector": body.Selector}, "done", strings.TrimSpace(body.CallID), map[string]int64{"writes": 1, "untrusted": 1}, true)
	return 200, map[string]any{"ref": body.Ref, "provider": "ephemeral", "value": capture.value}
}

// finishReport keeps the outcome the instance reports, for the watch that
// ends the run.
func (a *Agents) finishReport(ctx context.Context, principal RunPrincipal, data []byte) (int, any) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return a.failure(err)
	}
	var body struct {
		Outcome string `json:"outcome"`
		Summary string `json:"summary"`
	}
	_ = json.Unmarshal(data, &body)
	outcome := "done"
	if body.Outcome == "failed" {
		outcome = "failed"
	}
	values := map[string]any{"outcome": outcome}
	if body.Summary != "" {
		detail := a.redactText(body.Summary)
		if len(detail) > 2000 {
			detail = detail[:2000]
		}
		values["detail"] = detail
	}
	if err := a.write(a.self(ctx), a.host, a.runs, run.Str("id"), values); err != nil {
		return a.failure(err)
	}
	if body.Summary != "" {
		if err := a.appendEntries(ctx, run.Str("id"), TranscriptEntry{Kind: "note", Content: body.Summary}); err != nil {
			return a.failure(err)
		}
	}
	return 200, map[string]any{"recorded": true}
}

// ---- the run's MCP endpoint ----

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func rpcError(id json.RawMessage, code int, message string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}}
}

// serveMCP answers the run's MCP endpoint: initialize, ping, tools/list and
// tools/call, alone or in a batch, each answered as one JSON body; a call
// a route refuses is a tool error whose structured content is its problem
// document, as TypeScript's serveMcp answers.
func (a *Agents) serveMCP(ctx context.Context, w http.ResponseWriter, principal RunPrincipal, data []byte) {
	trimmed := bytes.TrimSpace(data)
	var messages []rpcMessage
	batch := len(trimmed) > 0 && trimmed[0] == '['
	if batch {
		if err := json.Unmarshal(trimmed, &messages); err != nil {
			writeJSON(w, 400, rpcError(nil, -32700, "Parse error: Invalid JSON"))
			return
		}
	} else {
		var one rpcMessage
		if err := json.Unmarshal(trimmed, &one); err != nil {
			writeJSON(w, 400, rpcError(nil, -32700, "Parse error: Invalid JSON"))
			return
		}
		messages = []rpcMessage{one}
	}
	var set *ToolSet
	tools := func() (*ToolSet, error) {
		if set != nil {
			return set, nil
		}
		var err error
		set, err = a.MCPTools(ctx, principal)
		return set, err
	}
	var replies []any
	for _, m := range messages {
		if len(m.ID) == 0 {
			// A notification answers nothing.
			continue
		}
		replies = append(replies, a.dispatchMCP(ctx, m, tools))
	}
	switch {
	case len(replies) == 0:
		w.WriteHeader(http.StatusAccepted)
	case batch:
		writeJSON(w, 200, replies)
	default:
		writeJSON(w, 200, replies[0])
	}
}

func (a *Agents) dispatchMCP(ctx context.Context, m rpcMessage, tools func() (*ToolSet, error)) any {
	result := func(v any) map[string]any { return map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": v} }
	switch m.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &params)
		// The revisions every MCP endpoint negotiates, as TypeScript's
		// and Rust's run endpoints, which serve through the shared server,
		// negotiate them.
		version := mcp.InitializeVersions[0]
		if slices.Contains(mcp.InitializeVersions, params.ProtocolVersion) {
			version = params.ProtocolVersion
		}
		return result(map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}}, "serverInfo": map[string]any{"name": "agent-run", "version": "1"}})
	case "ping":
		return result(map[string]any{})
	case "tools/list":
		set, err := tools()
		if err != nil {
			return rpcError(m.ID, -32603, a.redactText(err.Error()))
		}
		listed := set.List()
		if listed == nil {
			listed = []MCPTool{}
		}
		return result(map[string]any{"tools": listed})
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &params); err != nil || params.Name == "" {
			return rpcError(m.ID, -32602, "Invalid params for tools/call: name must be a string")
		}
		if params.Arguments == nil {
			params.Arguments = map[string]any{}
		}
		set, err := tools()
		if err != nil {
			return rpcError(m.ID, -32603, a.redactText(err.Error()))
		}
		outcome, err := set.Call(ctx, params.Name, params.Arguments)
		if err != nil {
			status, body := a.failure(err)
			problem, _ := body.(map[string]any)
			problem["status"] = status
			text, _ := json.Marshal(problem)
			return result(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}, "structuredContent": problem, "isError": true})
		}
		if outcome.Problem != nil {
			text, _ := json.Marshal(outcome.Problem)
			return result(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}, "structuredContent": outcome.Problem, "isError": true})
		}
		text, _ := json.Marshal(outcome.Result)
		var object map[string]any
		if json.Unmarshal(text, &object) == nil && object != nil {
			return result(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}, "structuredContent": object})
		}
		return result(map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}})
	}
	return rpcError(m.ID, -32601, "Method not found")
}

// countedCallOutcomes are the outcomes of a call entry whose counters the
// gate, a credential route or an MCP tool moved: the call was allowed, or
// ran.
var countedCallOutcomes = map[string]bool{"allowed": true, "done": true, "ok": true}

// IncomingToolResult is a tool result a completion takes in: its call's id
// and the tool the call named.
type IncomingToolResult struct {
	CallID string
	Tool   string
}

// UntrustedResultsCounted says which of a completion's incoming untrusted
// tool results the run already counted, by index in incoming, so each
// untrusted call counts once (#1150). The gate and the credential routes
// count a call as they allow or run it and record it under its id (ref): a
// record under the call's id counted it when the call is among
// untrustedCalls, which the gate fills for an untrusted call. An MCP tool
// counts the call it runs too, but its record holds no call id: it counted
// the result of a call to it that the completion which made the call
// issued, a record after that completion to a result, in order, the results
// already taken in having had theirs. toolUntrusted says whether a tool is
// untrusted of itself, as the MCP tool that counted it was.
func UntrustedResultsCounted(recorded []TranscriptEntry, untrustedCalls map[string]bool, incoming []IncomingToolResult, toolUntrusted func(string) bool) map[int]bool {
	counted := map[int]bool{}
	refs := map[string]bool{}
	for _, e := range recorded {
		if e.Kind == "call" && e.Ref != "" && countedCallOutcomes[e.Outcome] {
			refs[e.Ref] = true
		}
	}
	type issuedTool struct {
		issued int
		tool   string
	}
	left := map[issuedTool][]int{}
	recordsAfter := func(issued int, tool string) []int {
		key := issuedTool{issued, tool}
		if records, ok := left[key]; ok {
			return records
		}
		calls := map[string]bool{}
		for _, c := range recorded[issued].ToolCalls {
			if c.Name == tool {
				calls[c.ID] = true
			}
		}
		records := []int{}
		for i := issued + 1; i < len(recorded); i++ {
			e := recorded[i]
			if e.Kind == "call" && e.Ref == "" && e.Tool == tool && countedCallOutcomes[e.Outcome] {
				records = append(records, i)
			}
		}
		// The results of the completion's calls already taken in had a record each.
		for i := issued + 1; i < len(recorded) && len(records) > 0; i++ {
			e := recorded[i]
			if e.Kind == "message" && e.Role == providers.RoleTool && e.ToolCallID != "" && calls[e.ToolCallID] && !refs[e.ToolCallID] {
				records = records[1:]
			}
		}
		left[key] = records
		return records
	}
	for at, result := range incoming {
		if result.CallID == "" {
			continue
		}
		if refs[result.CallID] {
			if untrustedCalls[result.CallID] {
				counted[at] = true
			}
			continue
		}
		if result.Tool == "" || !toolUntrusted(result.Tool) {
			continue
		}
		issued := -1
		for i, e := range recorded {
			if e.Kind != "completion" {
				continue
			}
			for _, c := range e.ToolCalls {
				if c.ID == result.CallID && c.Name == result.Tool {
					issued = i
					break
				}
			}
			if issued >= 0 {
				break
			}
		}
		if issued < 0 {
			continue
		}
		if records := recordsAfter(issued, result.Tool); len(records) > 0 {
			left[issuedTool{issued, result.Tool}] = records[1:]
			counted[at] = true
		}
	}
	return counted
}
