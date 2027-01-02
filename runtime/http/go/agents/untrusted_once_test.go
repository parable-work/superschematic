package agents

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

// TestAnUntrustedToolResultCountsOncePerCall holds the run's untrusted
// count to one per call (#1150): the gate counts the call it allows, an
// MCP tool the call it runs, and the completion that takes the results in
// counts only the result of a call neither counted, here one the runner ran
// without the gate.
func TestAnUntrustedToolResultCountsOncePerCall(t *testing.T) {
	host := newSQLiteAgentTestHost(t)
	step := 0
	model := &stubModelProvider{fn: func(_ context.Context, _ providers.ModelTurn) (providers.ModelCompletion, error) {
		step++
		usage := providers.ModelUsage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: providers.IntPtr(0), CacheWriteTokens: providers.IntPtr(0)}
		if step == 1 {
			return providers.ModelCompletion{Stop: providers.StopToolUse, Usage: usage, ToolCalls: []providers.ModelToolCall{
				{ID: "tc-gated", Name: "web_fetch", Input: json.RawMessage(`{"url":"https://example.test/a"}`)},
				{ID: "tc-mcp", Name: "fetch_page", Input: json.RawMessage(`{"url":"https://example.test/b"}`)},
				{ID: "tc-runner", Name: "web_fetch", Input: json.RawMessage(`{"url":"https://example.test/c"}`)},
			}}, nil
		}
		return providers.ModelCompletion{Content: "Read them.", Stop: providers.StopEnd, Usage: usage}, nil
	}}
	a, err := New(host, Options{
		Endpoint:  "http://localhost/api/agents",
		Providers: makeGoProvidersWithModel(t, model),
		ModelSlot: "default",
		Tools: map[string]Tool{
			"fetch_page": {Description: "Fetches a page.", Class: Read, Untrusted: true, Run: func(tc ToolContext) (any, error) {
				if _, ok := tc.Run["transcript"]; ok {
					t.Error("tool loaded the transcript eagerly")
				}
				entries, err := tc.ReadTranscript()
				if err != nil || len(entries) == 0 || entries[0].Content != "Read the pages" {
					t.Errorf("missing task in on-demand transcript: %v, %v", entries, err)
				}
				return "page b", nil
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runID, p := seedSQLiteRun(t, host, a, nil, "sys", []TranscriptEntry{{Kind: "task", Role: "user", Content: "Read the pages"}}, nil)
	ctx := context.Background()
	untrusted := func() int64 {
		t.Helper()
		row, err := a.run(ctx, host, runID)
		if err != nil || row == nil {
			t.Fatalf("read run: %v", err)
		}
		return row.Int("untrusted")
	}

	if status, body := a.turn(ctx, p, turnBody{}); status != 200 {
		t.Fatalf("first turn = %d: %#v", status, body)
	}
	gate, _ := json.Marshal(map[string]any{"tool": "web_fetch", "input": map[string]any{"url": "https://example.test/a"}, "phase": "post", "toolCallId": "tc-gated"})
	if status, body := a.localGate(ctx, p, gate); status != 200 {
		t.Fatalf("gate = %d: %#v", status, body)
	}
	set, err := a.MCPTools(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if outcome, err := set.Call(ctx, "fetch_page", map[string]any{"url": "https://example.test/b"}); err != nil || outcome.Problem != nil {
		t.Fatalf("fetch_page = %#v, %v", outcome, err)
	}
	if got := untrusted(); got != 2 {
		t.Fatalf("untrusted after the gate and the MCP tool = %d, want 2", got)
	}

	status, body := a.turn(ctx, p, turnBody{Messages: []providers.ModelMessage{
		{Role: providers.RoleTool, ToolCallID: "tc-gated", ToolName: "web_fetch", Content: "page a"},
		{Role: providers.RoleTool, ToolCallID: "tc-mcp", ToolName: "fetch_page", Content: "page b"},
		{Role: providers.RoleTool, ToolCallID: "tc-runner", ToolName: "web_fetch", Content: "page c", Untrusted: true},
	}})
	if status != 200 {
		t.Fatalf("second turn = %d: %#v", status, body)
	}
	if got := untrusted(); got != 3 {
		t.Fatalf("untrusted after the results came in = %d, want 3", got)
	}
}

// TestUntrustedResultsCounted holds the rule to an MCP tool's records,
// which carry no call id: each counted one result of a call to it the
// completion before them made, in order, the results taken in before
// having had theirs.
func TestUntrustedResultsCounted(t *testing.T) {
	recorded := []TranscriptEntry{
		{Kind: "completion", ToolCalls: []TranscriptCall{{ID: "c1", Name: "search"}, {ID: "c2", Name: "search"}, {ID: "c3", Name: "search"}}},
		{Kind: "call", Tool: "search", Outcome: "done"},
		{Kind: "call", Tool: "search", Outcome: "done"},
		{Kind: "call", Tool: "search", Outcome: "failed 500"},
		{Kind: "message", Role: providers.RoleTool, ToolCallID: "c1", Tool: "search"},
		{Kind: "call", Tool: "gated", Ref: "g1", Outcome: "allowed"},
		{Kind: "call", Tool: "gated", Ref: "g2", Outcome: "allowed"},
	}
	incoming := []IncomingToolResult{{CallID: "c2", Tool: "search"}, {CallID: "c3", Tool: "search"}, {CallID: "g1", Tool: "gated"}, {CallID: "g2", Tool: "gated"}}
	got := UntrustedResultsCounted(recorded, map[string]bool{"g1": true}, incoming, func(tool string) bool { return tool == "search" })
	// c1 had the first search record; c2 has the second; c3's call failed,
	// so nothing counted it. g1's gate counted it untrusted; g2's did not.
	want := map[int]bool{0: true, 2: true}
	if len(got) != len(want) || !got[0] || !got[2] {
		t.Fatalf("counted = %v, want %v", got, want)
	}
}
