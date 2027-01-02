package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// MaxHarnessIssuesPerRun caps diagnostic reports recorded per agent run.
const MaxHarnessIssuesPerRun = 20

// HarnessIssueCategories lists valid categories accepted by report_harness_issue.
var HarnessIssueCategories = []string{
	"missing_context",
	"broken_tool",
	"credential_error",
	"undersized_limit",
	"unclear_goal",
	"schema_mismatch",
	"other",
}

// IsHarnessIssueCategory reports whether category is a valid report_harness_issue category.
func IsHarnessIssueCategory(category string) bool {
	for _, c := range HarnessIssueCategories {
		if c == category {
			return true
		}
	}
	return false
}

// HarnessIssueReport is a redacted diagnostic issue reported by an agent run.
type HarnessIssueReport struct {
	ID         string `json:"id"`
	RunID      string `json:"runId"`
	Agent      string `json:"agent"`
	Category   string `json:"category"`
	Summary    string `json:"summary"`
	Tool       string `json:"tool,omitempty"`
	Evidence   string `json:"evidence,omitempty"`
	ReportedAt string `json:"reportedAt"`
}

func shouldOfferHarnessIssueTool(run, definition orchestration.Row) bool {
	limits := definition.Object("limits")
	if v, ok := limits["reportHarnessIssues"].(bool); ok {
		return v
	}
	switch strings.ToLower(strings.TrimSpace(run.Str("trigger"))) {
	case TriggerRoute, TriggerSchedule, TriggerAssigned, TriggerInbound:
		return true
	}
	mode := strings.ToLower(strings.TrimSpace(run.Str("executionMode")))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(definition.Str("executionMode")))
	}
	return mode == ExecutionModeRemoteBody
}

func harnessIssueToolDefinition() MCPTool {
	return MCPTool{
		Name:        "report_harness_issue",
		Description: "Reports a problem with the task, environment, credentials, limits, or tools (such as a missing file, a failing credential, or a tool that fails without a clear error) so operators can diagnose and improve the harness. Does not block on approval.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"category", "summary"},
			"properties": map[string]any{
				"category": map[string]any{"type": "string", "enum": HarnessIssueCategories},
				"summary":  map[string]any{"type": "string", "minLength": 1, "maxLength": 500},
				"tool":     map[string]any{"type": "string", "maxLength": 128},
				"evidence": map[string]any{"type": "string", "maxLength": 4000},
			},
		},
	}
}

func clipText(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func (a *Agents) reportHarnessIssue(ctx context.Context, run, definition orchestration.Row, args map[string]any) (CallOutcome, error) {
	category := strings.TrimSpace(orchestration.TextOf(args["category"]))
	rawSummary := strings.TrimSpace(orchestration.TextOf(args["summary"]))
	if !IsHarnessIssueCategory(category) || rawSummary == "" {
		return problem(400, "invalid_request", fmt.Sprintf("report_harness_issue requires category (%s) and a non-empty summary", strings.Join(HarnessIssueCategories, " | ")), ""), nil
	}
	summary := a.redactText(clipText(rawSummary, 500))
	tool := ""
	if rawTool := strings.TrimSpace(orchestration.TextOf(args["tool"])); rawTool != "" {
		tool = a.redactText(clipText(rawTool, 128))
	}
	evidence := ""
	if rawEvidence := strings.TrimSpace(orchestration.TextOf(args["evidence"])); rawEvidence != "" {
		evidence = a.redactText(clipText(rawEvidence, 4000))
	}

	runID := run.Str("id")
	agentName := definition.Str("name")
	if agentName == "" {
		agentName = run.Str("agentName")
	}
	if agentName == "" {
		agentName = run.Str("agent")
	}

	var created *HarnessIssueReport
	var count int
	if err := a.inTransaction(ctx, func(h orchestration.Host) error {
		latest, err := orchestration.ByIDForUpdate(ctx, h, a.runs, runID, "input")
		if err != nil || latest == nil {
			return err
		}
		prevIn := latest.Object("input")
		nextIn := map[string]any{}
		for k, v := range prevIn {
			nextIn[k] = v
		}
		prev := decodeHarnessIssues(prevIn["_harnessIssues"])
		if len(prev) >= MaxHarnessIssuesPerRun {
			count = len(prev)
			return nil
		}
		rep := HarnessIssueReport{
			ID:         fmt.Sprintf("hi-%d", len(prev)+1),
			RunID:      runID,
			Agent:      agentName,
			Category:   category,
			Summary:    summary,
			Tool:       tool,
			Evidence:   evidence,
			ReportedAt: a.now().UTC().Format(time.RFC3339Nano),
		}
		next := append(prev, rep)
		nextIn["_harnessIssues"] = next
		if err := a.write(a.self(ctx), h, a.runs, runID, map[string]any{"input": nextIn}); err != nil {
			return err
		}
		created = &rep
		count = len(next)
		return nil
	}); err != nil {
		return CallOutcome{}, err
	}
	if created == nil {
		return problem(429, "harness_issue_limit", fmt.Sprintf("at most %d harness issues may be reported per run", MaxHarnessIssuesPerRun), ""), nil
	}

	recArgs := map[string]any{"category": created.Category, "summary": created.Summary}
	if created.Tool != "" {
		recArgs["tool"] = created.Tool
	}
	_ = a.record(ctx, runID, "report_harness_issue", recArgs, "recorded", nil)
	if a.log != nil {
		a.log.Warn("harness_issue_reported",
			zap.String("runId", created.RunID),
			zap.String("agent", created.Agent),
			zap.String("id", created.ID),
			zap.String("category", created.Category),
			zap.String("tool", created.Tool),
			zap.String("summary", created.Summary),
		)
	}
	if a.opts.OnHarnessIssue != nil {
		a.opts.OnHarnessIssue(*created)
	}
	return CallOutcome{Result: map[string]any{
		"recorded": true,
		"id":       created.ID,
		"category": created.Category,
		"count":    count,
	}}, nil
}

func decodeHarnessIssues(raw any) []HarnessIssueReport {
	if raw == nil {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []HarnessIssueReport
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	return out
}

// HarnessIssues returns the redacted harness issues recorded for runID.
func (a *Agents) HarnessIssues(ctx context.Context, runID string) ([]HarnessIssueReport, error) {
	run, err := a.run(ctx, a.host, runID, "input")
	if err != nil || run == nil {
		return []HarnessIssueReport{}, err
	}
	raw := decodeHarnessIssues(run.Object("input")["_harnessIssues"])
	if len(raw) == 0 {
		return []HarnessIssueReport{}, nil
	}
	out := make([]HarnessIssueReport, 0, len(raw))
	for _, r := range raw {
		r.Summary = a.redactText(r.Summary)
		if r.Tool != "" {
			r.Tool = a.redactText(r.Tool)
		}
		if r.Evidence != "" {
			r.Evidence = a.redactText(r.Evidence)
		}
		out = append(out, r)
	}
	return out, nil
}

// HarnessIssuesForViewer enforces viewer permissions before returning run harness issues.
func (a *Agents) HarnessIssuesForViewer(ctx context.Context, viewer orchestration.Principal, runID string) ([]HarnessIssueReport, error) {
	if viewer.Kind == access.KindAgent {
		return nil, &Error{Status: 403, Code: "forbidden", Message: "an agent run may not read harness issues"}
	}
	run, err := a.run(ctx, a.host, runID, "requestedBy")
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, &Error{Status: 404, Code: "not_found", Message: fmt.Sprintf("run %s not found", runID)}
	}
	hasAdmin := a.holdsPermission(viewer.Permissions, PermissionApprove) ||
		a.holdsPermission(viewer.Permissions, PermissionDefine) ||
		a.holdsPermission(viewer.Permissions, PermissionPause) ||
		a.holdsPermission(viewer.Permissions, PermissionAutonomy) ||
		a.holdsPermission(viewer.Permissions, PermissionBudgets)
	isRequester := run.Str("requestedBy") != "" && run.Str("requestedBy") == viewer.Subject
	if !hasAdmin && !isRequester {
		return nil, &Error{Status: 403, Code: "forbidden", Message: "insufficient permissions to read harness issues for this run"}
	}
	return a.HarnessIssues(ctx, runID)
}
