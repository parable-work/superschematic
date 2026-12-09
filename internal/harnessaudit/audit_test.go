package harnessaudit

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAnalyzeCleanHarness(t *testing.T) {
	cacheHits := int64(8000)
	rep := Analyze(Input{
		Definitions: []AgentDefinition{
			{
				Name:         "triage",
				Instructions: "Triage incoming support tickets and assign an owner.",
				Effort:       "medium",
				Pacing:       "balanced",
				Tools:        []string{"list_tickets", "update_ticket"},
				Limits: map[string]any{
					"maxTurns":   float64(12),
					"maxSeconds": float64(120),
				},
			},
		},
		Runs: []AgentRun{
			{
				ID:              "run_1",
				AgentName:       "triage",
				Trigger:         "route",
				Status:          "done",
				Outcome:         "done",
				Turns:           4,
				Reads:           3,
				Writes:          1,
				InputTokens:     12000,
				OutputTokens:    800,
				CacheReadTokens: &cacheHits,
				UsageIntegrity:  "exact",
			},
		},
	})

	if rep.Summary.Errors != 0 || rep.Summary.Warnings != 0 || rep.Summary.Info != 0 {
		t.Fatalf("expected zero findings on clean harness, got summary=%+v findings=%+v", rep.Summary, rep.Findings)
	}
	if len(rep.Agents) != 1 || rep.Agents[0].AgentName != "triage" || rep.Agents[0].AvgTurns != 4 {
		t.Fatalf("unexpected agent summary: %+v", rep.Agents)
	}
}

func TestAnalyzeCorrelatesScaffoldsTelemetryAndHarnessIssues(t *testing.T) {
	zeroCache := int64(0)
	reportDisabled := false
	rep := Analyze(Input{
		Definitions: []AgentDefinition{
			{
				Name:          "billing",
				Instructions:  "IMPORTANT: YOU MUST think step by step and always double-check every invoice. " + strings.Repeat("x", InstructionsMaxChars),
				ExecutionMode: "remote-body",
				Effort:        "high",
				Pacing:        "thorough",
				Limits: map[string]any{
					"maxTurns":            float64(8),
					"maxTokens":           float64(512),
					"errorReflectionHint": true,
					"reportHarnessIssues": reportDisabled,
				},
			},
		},
		Runs: []AgentRun{
			{
				ID:              "run_1",
				AgentName:       "billing",
				Trigger:         "schedule",
				Status:          "failed",
				Outcome:         "max_turns",
				Turns:           8,
				Approvals:       4,
				InputTokens:     15000,
				OutputTokens:    1024,
				CacheReadTokens: &zeroCache,
				UsageIntegrity:  "exact",
				Transcript: []TranscriptEntry{
					{Kind: "note", Content: "maxTokens reached: discarded 1 partial tool call(s)"},
					{Kind: "note", Content: "silent_turn_warning: outputTokens=0"},
				},
				Input: map[string]any{
					"_harnessIssues": []map[string]any{
						{
							"id":       "iss_1",
							"category": "broken_tool",
							"tool":     "create_invoice",
							"summary":  "create_invoice rejects valid ISO currency codes",
							"turn":     3,
						},
					},
				},
			},
			{
				ID:             "run_2",
				AgentName:      "billing",
				Trigger:        "schedule",
				Status:         "done",
				Outcome:        "done",
				Turns:          5,
				Approvals:      2,
				UsageIntegrity: "poisoned",
				Transcript: []TranscriptEntry{
					{Kind: "note", Content: "maxTokens reached: discarded 2 partial tool call(s)"},
					{Kind: "harness_issue", Category: "broken_tool", Tool: "create_invoice", Summary: "create_invoice fails with 500 on zero tax"},
				},
			},
		},
		HarnessIssues: []HarnessIssue{
			{
				ID:        "iss_1", // duplicate of run_1._harnessIssues; must deduplicate
				RunID:     "run_1",
				AgentName: "billing",
				Category:  "broken_tool",
				Tool:      "create_invoice",
				Summary:   "create_invoice rejects valid ISO currency codes",
			},
			{
				ID:        "iss_3",
				RunID:     "run_3",
				AgentName: "billing",
				Category:  "broken_tool",
				Tool:      "create_invoice",
				Summary:   "create_invoice returns empty error body",
			},
		},
		MCPAudits: []MCPAuditDoc{
			{
				APIID: "billing-api",
				RegistryDigestInputs: append(
					[]MCPAuditEntry{
						{
							Handle:           "get_invoice",
							Description:      "CRITICAL: Always verify your work.",
							InvocationPolicy: "ask",
							Replay:           &MCPAuditReplay{Mode: "read_only"},
						},
					},
					makeVisibleMCPTools(ToolSurfaceSprawlThreshold)...,
				),
			},
		},
	})

	codes := map[string]string{}
	for _, f := range rep.Findings {
		codes[f.Code] = f.Severity
	}

	wantSeverities := map[string]string{
		"legacy_error_reflection_hint":        SeverityWarn,
		"tight_max_tokens":                    SeverityWarn,
		"unbounded_tool_surface":              SeverityInfo,
		"instructions_oversized":              SeverityWarn,
		"instructions_prompt_antipattern":     SeverityWarn,
		"unattended_harness_issues_disabled":  SeverityInfo,
		"max_tokens_truncation":               SeverityError, // 2/2 runs >= 25%
		"silent_turn_warnings":                SeverityWarn,
		"limit_exhaustion_pattern":            SeverityError, // 1/2 runs >= 30%
		"high_approval_friction":              SeverityWarn,
		"usage_integrity_poisoned":            SeverityWarn,
		"low_cache_hit_ratio":                 SeverityInfo,
		"harness_issues_reported":             SeverityError, // 3 deduplicated issues on broken_tool/create_invoice
		"mcp_read_only_requires_confirmation": SeverityWarn,
		"mcp_tool_sprawl":                     SeverityWarn,
		"mcp_docs_prompt_antipattern":         SeverityWarn,
	}
	for code, wantSev := range wantSeverities {
		gotSev, ok := codes[code]
		if !ok {
			t.Errorf("missing expected finding %q; got codes=%v", code, codes)
			continue
		}
		if gotSev != wantSev {
			t.Errorf("finding %q severity = %q, want %q", code, gotSev, wantSev)
		}
	}

	if rep.Summary.HarnessIssues != 3 {
		t.Errorf("Summary.HarnessIssues = %d, want 3 (deduplicated)", rep.Summary.HarnessIssues)
	}
	if rep.Summary.MaxTokensTruncations != 2 {
		t.Errorf("Summary.MaxTokensTruncations = %d, want 2", rep.Summary.MaxTokensTruncations)
	}
	if rep.Summary.SilentTurnWarnings != 1 {
		t.Errorf("Summary.SilentTurnWarnings = %d, want 1", rep.Summary.SilentTurnWarnings)
	}
	if len(rep.HarnessIssues) != 1 || rep.HarnessIssues[0].Count != 3 || !slices.Equal(rep.HarnessIssues[0].Agents, []string{"billing"}) {
		t.Errorf("unexpected grouped harness issues: %+v", rep.HarnessIssues)
	}
}

func TestLoadPathsAutoDetectsShapesAndJSONL(t *testing.T) {
	dir := t.TempDir()

	// 1. JSONL stream of runs
	jsonl := `{"id":"run_a","agentName":"ops","turns":3,"status":"done","outcome":"done"}
{"id":"run_b","agentName":"ops","turns":10,"status":"failed","outcome":"max_turns"}
`
	if err := os.WriteFile(filepath.Join(dir, "01-runs.jsonl"), []byte(jsonl), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. GET /runs/<id>/harness-issues payload
	issuesResp := `{"runId":"run_b","agentName":"ops","issues":[{"id":"hi_1","category":"undersized_limit","summary":"hit maxTurns investigating incident"}]}`
	if err := os.WriteFile(filepath.Join(dir, "02-issues.json"), []byte(issuesResp), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Array of definitions
	defs := `[{"name":"ops","role":"ops_agent","limits":{"maxTurns":10,"errorReflectionHint":true}}]`
	if err := os.WriteFile(filepath.Join(dir, "03-defs.json"), []byte(defs), 0o600); err != nil {
		t.Fatal(err)
	}

	in, err := LoadPaths([]string{dir}, strings.NewReader(""))
	if err != nil {
		t.Fatalf("LoadPaths(dir): %v", err)
	}
	if len(in.Definitions) != 1 || len(in.Runs) != 2 || len(in.HarnessIssues) != 1 {
		t.Fatalf("unexpected loaded counts: defs=%d runs=%d issues=%d", len(in.Definitions), len(in.Runs), len(in.HarnessIssues))
	}
	if in.HarnessIssues[0].RunID != "run_b" || in.HarnessIssues[0].AgentName != "ops" {
		t.Fatalf("expected runId/agentName propagated from envelope, got %+v", in.HarnessIssues[0])
	}
}

func makeVisibleMCPTools(n int) []MCPAuditEntry {
	entries := make([]MCPAuditEntry, 0, n)
	for i := range n {
		entries = append(entries, MCPAuditEntry{
			Handle:           fmt.Sprintf("tool_%d", i),
			Description:      "Performs a read.",
			InvocationPolicy: "auto",
			Replay:           &MCPAuditReplay{Mode: "read_only"},
		})
	}
	return entries
}
