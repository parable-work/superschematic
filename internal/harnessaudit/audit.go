// Package harnessaudit analyzes exported Superschematic agent definitions,
// AgentRun telemetry, report_harness_issue reports, and tools/mcp-audit.json
// manifests completely offline to identify harness-hobbling configurations,
// legacy model scaffolds, resource limit bottlenecks, and recurring agent-
// reported environment issues.
package harnessaudit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// InstructionsMaxChars is the standing system-prompt length threshold
	// above which AgentDefinition.instructions triggers an oversized-prompt
	// warning.
	InstructionsMaxChars = 6000

	// ToolSurfaceSprawlThreshold is the visible tool count threshold above
	// which a flat tool surface triggers a sprawl warning.
	ToolSurfaceSprawlThreshold = 25

	// TightMaxTokensThreshold is the per-turn maxTokens floor below which
	// output truncation risk triggers a warning.
	TightMaxTokensThreshold = 1024
)

// Severity levels for harness audit findings.
const (
	SeverityError = "error"
	SeverityWarn  = "warn"
	SeverityInfo  = "info"
)

// Input holds the normalized artifacts loaded from one or more JSON/JSONL
// exports for offline harness analysis.
type Input struct {
	Definitions   []AgentDefinition `json:"definitions,omitempty"`
	Runs          []AgentRun        `json:"runs,omitempty"`
	HarnessIssues []HarnessIssue    `json:"harnessIssues,omitempty"`
	MCPAudits     []MCPAuditDoc     `json:"mcpAudits,omitempty"`
}

// AgentDefinition mirrors the @agents("definitions") table fields relevant to
// harness hygiene and telemetry correlation.
type AgentDefinition struct {
	ID            string         `json:"id,omitempty"`
	Name          string         `json:"name"`
	Purpose       string         `json:"purpose,omitempty"`
	Instructions  string         `json:"instructions,omitempty"`
	Task          string         `json:"task,omitempty"`
	Model         string         `json:"model,omitempty"`
	Effort        string         `json:"effort,omitempty"`
	Pacing        string         `json:"pacing,omitempty"`
	ExecutionMode string         `json:"executionMode,omitempty"`
	Inbound       bool           `json:"inbound,omitempty"`
	Tools         []string       `json:"tools,omitempty"`
	Limits        map[string]any `json:"limits,omitempty"`
}

// AgentRun mirrors the @agents("runs") table fields relevant to harness
// telemetry correlation.
type AgentRun struct {
	ID                string            `json:"id,omitempty"`
	Agent             string            `json:"agent,omitempty"`
	AgentName         string            `json:"agentName,omitempty"`
	DefinitionVersion int64             `json:"definitionVersion,omitempty"`
	Trigger           string            `json:"trigger,omitempty"`
	Status            string            `json:"status,omitempty"`
	Outcome           string            `json:"outcome,omitempty"`
	Detail            string            `json:"detail,omitempty"`
	Turns             int64             `json:"turns,omitempty"`
	Reads             int64             `json:"reads,omitempty"`
	Writes            int64             `json:"writes,omitempty"`
	Approvals         int64             `json:"approvals,omitempty"`
	InputTokens       int64             `json:"inputTokens,omitempty"`
	OutputTokens      int64             `json:"outputTokens,omitempty"`
	CacheReadTokens   *int64            `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens  *int64            `json:"cacheWriteTokens,omitempty"`
	UsageIntegrity    string            `json:"usageIntegrity,omitempty"`
	Input             map[string]any    `json:"input,omitempty"`
	Transcript        []TranscriptEntry `json:"transcript,omitempty"`
}

// TranscriptEntry mirrors one redacted transcript record stored on AgentRun.
type TranscriptEntry struct {
	Kind     string `json:"kind,omitempty"`
	Content  string `json:"content,omitempty"`
	Text     string `json:"text,omitempty"`
	Category string `json:"category,omitempty"`
	Summary  string `json:"summary,omitempty"`
	Tool     string `json:"tool,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	Turn     int64  `json:"turn,omitempty"`
	At       string `json:"at,omitempty"`
}

// HarnessIssue mirrors one report_harness_issue entry stored in
// run.input._harnessIssues or returned by GET <endpoint>/runs/<id>/harness-issues.
type HarnessIssue struct {
	ID         string `json:"id,omitempty"`
	RunID      string `json:"runId,omitempty"`
	AgentName  string `json:"agentName,omitempty"`
	Category   string `json:"category"`
	Summary    string `json:"summary"`
	Tool       string `json:"tool,omitempty"`
	Evidence   string `json:"evidence,omitempty"`
	ReportedAt string `json:"reportedAt,omitempty"`
	Turn       int64  `json:"turn,omitempty"`
}

// MCPAuditDoc mirrors tools/mcp-audit.json.
type MCPAuditDoc struct {
	SchemaVersion        string          `json:"schemaVersion,omitempty"`
	APIID                string          `json:"apiId,omitempty"`
	RegistryDigestInputs []MCPAuditEntry `json:"registryDigestInputs,omitempty"`
}

// MCPAuditEntry mirrors one operation entry in tools/mcp-audit.json.
type MCPAuditEntry struct {
	APIID            string           `json:"apiId,omitempty"`
	Namespace        string           `json:"namespace,omitempty"`
	OperationID      string           `json:"operationId,omitempty"`
	Handle           string           `json:"handle,omitempty"`
	Title            string           `json:"title,omitempty"`
	Description      string           `json:"description,omitempty"`
	Hidden           bool             `json:"hidden,omitempty"`
	InvocationPolicy string           `json:"invocationPolicy,omitempty"`
	Guidance         MCPAuditGuidance `json:"guidance,omitempty"`
	Replay           *MCPAuditReplay  `json:"replay,omitempty"`
}

// MCPAuditGuidance mirrors the guidance block in tools/mcp-audit.json.
type MCPAuditGuidance struct {
	UseWhen      string `json:"useWhen,omitempty"`
	DoNotUseWhen string `json:"doNotUseWhen,omitempty"`
	Success      string `json:"success,omitempty"`
}

// MCPAuditReplay mirrors the replay block in tools/mcp-audit.json.
type MCPAuditReplay struct {
	Mode string `json:"mode,omitempty"`
}

// Report is the structured output of Analyze.
type Report struct {
	Summary       Summary             `json:"summary"`
	Agents        []AgentSummary      `json:"agents,omitempty"`
	HarnessIssues []HarnessIssueGroup `json:"harnessIssues,omitempty"`
	Findings      []Finding           `json:"findings"`
}

// Summary rolls up high-level counts across all analyzed artifacts.
type Summary struct {
	Definitions          int `json:"definitions"`
	Runs                 int `json:"runs"`
	HarnessIssues        int `json:"harnessIssues"`
	MCPToolsVisible      int `json:"mcpToolsVisible"`
	Errors               int `json:"errors"`
	Warnings             int `json:"warnings"`
	Info                 int `json:"info"`
	MaxTokensTruncations int `json:"maxTokensTruncations"`
	SilentTurnWarnings   int `json:"silentTurnWarnings"`
	LimitExhaustedRuns   int `json:"limitExhaustedRuns"`
	FailedRuns           int `json:"failedRuns"`
}

// AgentSummary aggregates configuration and run telemetry for one agent.
type AgentSummary struct {
	AgentName            string  `json:"agentName"`
	Runs                 int     `json:"runs"`
	FailedRuns           int     `json:"failedRuns"`
	LimitExhaustedRuns   int     `json:"limitExhaustedRuns"`
	AvgTurns             float64 `json:"avgTurns,omitempty"`
	MaxTurnsObserved     int64   `json:"maxTurnsObserved,omitempty"`
	ConfiguredMaxTurns   int64   `json:"configuredMaxTurns,omitempty"`
	MaxTokensTruncations int     `json:"maxTokensTruncations,omitempty"`
	SilentTurnWarnings   int     `json:"silentTurnWarnings,omitempty"`
	HarnessIssues        int     `json:"harnessIssues,omitempty"`
	Effort               string  `json:"effort,omitempty"`
	Pacing               string  `json:"pacing,omitempty"`
	ErrorReflectionHint  bool    `json:"errorReflectionHint,omitempty"`
}

// HarnessIssueGroup aggregates self-reported harness issues by category and tool.
type HarnessIssueGroup struct {
	Category      string   `json:"category"`
	Tool          string   `json:"tool,omitempty"`
	Count         int      `json:"count"`
	Agents        []string `json:"agents,omitempty"`
	SampleSummary string   `json:"sampleSummary,omitempty"`
}

// Finding is one actionable audit finding.
type Finding struct {
	Code           string `json:"code"`
	Severity       string `json:"severity"`
	Scope          string `json:"scope"`
	Message        string `json:"message"`
	Recommendation string `json:"recommendation"`
}

// LoadPaths reads one or more JSON/JSONL files, directories, or "-" (stdin)
// into a combined Input. Directories are walked non-recursively in sorted
// lexical order for *.json and *.jsonl / *.ndjson files.
func LoadPaths(paths []string, stdin io.Reader) (Input, error) {
	var in Input
	for _, p := range paths {
		if p == "-" {
			raw, err := io.ReadAll(stdin)
			if err != nil {
				return Input{}, fmt.Errorf("read stdin: %w", err)
			}
			if err := decodeBytes("<stdin>", raw, &in); err != nil {
				return Input{}, err
			}
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return Input{}, fmt.Errorf("stat %s: %w", p, err)
		}
		if info.IsDir() {
			entries, err := os.ReadDir(p)
			if err != nil {
				return Input{}, fmt.Errorf("read dir %s: %w", p, err)
			}
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				ext := strings.ToLower(filepath.Ext(e.Name()))
				if ext == ".json" || ext == ".jsonl" || ext == ".ndjson" {
					names = append(names, e.Name())
				}
			}
			slices.Sort(names)
			if len(names) == 0 {
				return Input{}, fmt.Errorf("no .json, .jsonl, or .ndjson files found in %s", p)
			}
			for _, name := range names {
				full := filepath.Join(p, name)
				raw, err := os.ReadFile(full)
				if err != nil {
					return Input{}, fmt.Errorf("read %s: %w", full, err)
				}
				if err := decodeBytes(full, raw, &in); err != nil {
					return Input{}, err
				}
			}
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return Input{}, fmt.Errorf("read %s: %w", p, err)
		}
		if err := decodeBytes(p, raw, &in); err != nil {
			return Input{}, err
		}
	}
	return in, nil
}

func decodeBytes(source string, raw []byte, out *Input) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fmt.Errorf("%s is empty", source)
	}
	if trimmed[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return fmt.Errorf("parse JSON array in %s: %w", source, err)
		}
		for i, item := range items {
			if err := decodeObject(fmt.Sprintf("%s[%d]", source, i), item, out); err != nil {
				return err
			}
		}
		return nil
	}
	if err := decodeObject(source, trimmed, out); err == nil {
		return nil
	} else if !isJSONL(trimmed) {
		return err
	}

	// Fallback: JSONL / NDJSON (one JSON object per non-empty line).
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if err := decodeObject(fmt.Sprintf("%s:%d", source, lineNo), line, out); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan JSONL %s: %w", source, err)
	}
	return nil
}

func isJSONL(b []byte) bool {
	return bytes.ContainsRune(b, '\n')
}

func decodeObject(source string, raw []byte, out *Input) error {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return fmt.Errorf("parse JSON object in %s: %w", source, err)
	}

	// 1. Bundle object: { definitions?, runs?, harnessIssues?, mcpAudit?, mcpAudits?, issues?, items? }
	if hasAnyKey(probe, "definitions", "runs", "harnessIssues", "mcpAudit", "mcpAudits") {
		var bundle struct {
			Definitions   []AgentDefinition `json:"definitions"`
			Runs          []AgentRun        `json:"runs"`
			HarnessIssues []HarnessIssue    `json:"harnessIssues"`
			MCPAudit      *MCPAuditDoc      `json:"mcpAudit"`
			MCPAudits     []MCPAuditDoc     `json:"mcpAudits"`
		}
		if err := json.Unmarshal(raw, &bundle); err != nil {
			return fmt.Errorf("parse harness audit bundle in %s: %w", source, err)
		}
		out.Definitions = append(out.Definitions, bundle.Definitions...)
		out.Runs = append(out.Runs, bundle.Runs...)
		out.HarnessIssues = append(out.HarnessIssues, bundle.HarnessIssues...)
		if bundle.MCPAudit != nil {
			out.MCPAudits = append(out.MCPAudits, *bundle.MCPAudit)
		}
		out.MCPAudits = append(out.MCPAudits, bundle.MCPAudits...)
		return nil
	}

	// 2. GET <endpoint>/runs/<id>/harness-issues response: { runId, agentName?, issues: [...] }
	if _, hasIssues := probe["issues"]; hasIssues {
		var resp struct {
			RunID     string         `json:"runId"`
			AgentName string         `json:"agentName"`
			Issues    []HarnessIssue `json:"issues"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return fmt.Errorf("parse harness-issues response in %s: %w", source, err)
		}
		for _, iss := range resp.Issues {
			if iss.RunID == "" {
				iss.RunID = resp.RunID
			}
			if iss.AgentName == "" {
				iss.AgentName = resp.AgentName
			}
			out.HarnessIssues = append(out.HarnessIssues, iss)
		}
		return nil
	}

	// 3. tools/mcp-audit.json
	if _, ok := probe["registryDigestInputs"]; ok {
		var doc MCPAuditDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("parse mcp-audit.json in %s: %w", source, err)
		}
		out.MCPAudits = append(out.MCPAudits, doc)
		return nil
	}

	// 4. Standalone HarnessIssue entry
	if hasAllKeys(probe, "category", "summary") && !hasAnyKey(probe, "turns", "instructions", "role") {
		var iss HarnessIssue
		if err := json.Unmarshal(raw, &iss); err != nil {
			return fmt.Errorf("parse harness issue in %s: %w", source, err)
		}
		out.HarnessIssues = append(out.HarnessIssues, iss)
		return nil
	}

	// 5. AgentRun row
	if hasAnyKey(probe, "agentName", "turns", "transcript", "trigger", "outcome", "inputTokens", "outputTokens", "usageIntegrity") {
		var run AgentRun
		if err := json.Unmarshal(raw, &run); err != nil {
			return fmt.Errorf("parse agent run in %s: %w", source, err)
		}
		out.Runs = append(out.Runs, run)
		return nil
	}

	// 6. AgentDefinition row
	if hasAnyKey(probe, "instructions", "limits", "role", "effort", "pacing", "executionMode", "tools") && hasAnyKey(probe, "name") {
		var def AgentDefinition
		if err := json.Unmarshal(raw, &def); err != nil {
			return fmt.Errorf("parse agent definition in %s: %w", source, err)
		}
		out.Definitions = append(out.Definitions, def)
		return nil
	}

	return fmt.Errorf("unrecognized harness audit document in %s (expected bundle, AgentDefinition, AgentRun, HarnessIssue, or tools/mcp-audit.json)", source)
}

func hasAnyKey(m map[string]json.RawMessage, keys ...string) bool {
	for _, k := range keys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

func hasAllKeys(m map[string]json.RawMessage, keys ...string) bool {
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			return false
		}
	}
	return true
}

// Analyze correlates agent definitions, run telemetry, self-reported harness
// issues, and optional MCP audit documents into a deterministic Report.
func Analyze(in Input) Report {
	report := Report{
		Findings: []Finding{},
	}
	addFinding := func(code, severity, scope, msg, rec string) {
		report.Findings = append(report.Findings, Finding{
			Code:           code,
			Severity:       severity,
			Scope:          scope,
			Message:        msg,
			Recommendation: rec,
		})
		switch severity {
		case SeverityError:
			report.Summary.Errors++
		case SeverityWarn:
			report.Summary.Warnings++
		default:
			report.Summary.Info++
		}
	}

	// 1. Audit optional MCP audit manifests first so we know visible tool count.
	totalVisibleMCPTools := 0
	for _, doc := range in.MCPAudits {
		apiID := doc.APIID
		if apiID == "" {
			apiID = "unknown-api"
		}
		visible := 0
		for _, entry := range doc.RegistryDigestInputs {
			if entry.Hidden {
				continue
			}
			visible++
			handle := entry.Handle
			if handle == "" {
				handle = entry.OperationID
			}
			scope := fmt.Sprintf("mcp:%s/%s", apiID, handle)
			if entry.Replay != nil && entry.Replay.Mode == "read_only" && strings.EqualFold(entry.InvocationPolicy, "ask") {
				addFinding(
					"mcp_read_only_requires_confirmation",
					SeverityWarn,
					scope,
					fmt.Sprintf("read_only tool %q sets invocationPolicy %q", handle, entry.InvocationPolicy),
					`Change invocationPolicy to "auto" unless reading this resource itself requires human approval.`,
				)
			}
			checkTextFindings(scope, "description", entry.Description, "mcp_docs_prompt_antipattern", addFinding)
			checkTextFindings(scope, "guidance.useWhen", entry.Guidance.UseWhen, "mcp_docs_prompt_antipattern", addFinding)
			checkTextFindings(scope, "guidance.doNotUseWhen", entry.Guidance.DoNotUseWhen, "mcp_docs_prompt_antipattern", addFinding)
			checkTextFindings(scope, "guidance.success", entry.Guidance.Success, "mcp_docs_prompt_antipattern", addFinding)
		}
		totalVisibleMCPTools += visible
		if visible > ToolSurfaceSprawlThreshold {
			addFinding(
				"mcp_tool_sprawl",
				SeverityWarn,
				"mcp:"+apiID,
				fmt.Sprintf("API exposes %d visible MCP tools (> %d)", visible, ToolSurfaceSprawlThreshold),
				"Hide internal operations with @mcp({ hidden: true, reason }), scope agent definitions via definition.tools, or expose progressive discovery via VFS (/ops/).",
			)
		}
	}
	report.Summary.MCPToolsVisible = totalVisibleMCPTools

	// 2. Index definitions and audit static definition hygiene.
	defsByName := map[string]AgentDefinition{}
	defNames := make([]string, 0, len(in.Definitions))
	for _, def := range in.Definitions {
		name := strings.TrimSpace(def.Name)
		if name == "" {
			name = strings.TrimSpace(def.ID)
		}
		if name == "" {
			name = "unnamed"
		}
		if _, exists := defsByName[name]; !exists {
			defNames = append(defNames, name)
		}
		defsByName[name] = def
	}
	slices.Sort(defNames)
	report.Summary.Definitions = len(in.Definitions)

	for _, name := range defNames {
		def := defsByName[name]
		scope := "agent:" + name
		if boolLimit(def.Limits, "errorReflectionHint") {
			addFinding(
				"legacy_error_reflection_hint",
				SeverityWarn,
				scope,
				"definition enables legacy limits.errorReflectionHint",
				"Remove limits.errorReflectionHint unless targeting legacy models; frontier reasoning models recover natively from structured tool errors without extra reflection prompts.",
			)
		}
		if maxTok, ok := intLimit(def.Limits, "maxTokens"); ok && maxTok > 0 && maxTok < TightMaxTokensThreshold {
			addFinding(
				"tight_max_tokens",
				SeverityWarn,
				scope,
				fmt.Sprintf("limits.maxTokens is set to %d (< %d)", maxTok, TightMaxTokensThreshold),
				"Raise limits.maxTokens or omit it to use the provider default so structured tool calls are not truncated mid-turn.",
			)
		}
		if len(def.Tools) > ToolSurfaceSprawlThreshold {
			addFinding(
				"unbounded_tool_surface",
				SeverityWarn,
				scope,
				fmt.Sprintf("definition explicitly exposes %d tools (> %d)", len(def.Tools), ToolSurfaceSprawlThreshold),
				"Narrow definition.tools to the task's capability boundary or use VFS (/ops/) progressive discovery.",
			)
		} else if len(def.Tools) == 0 && totalVisibleMCPTools > ToolSurfaceSprawlThreshold {
			addFinding(
				"unbounded_tool_surface",
				SeverityInfo,
				scope,
				fmt.Sprintf("definition leaves tools unrestricted while %d MCP tools are visible (> %d)", totalVisibleMCPTools, ToolSurfaceSprawlThreshold),
				"Scope definition.tools or mount tools behind VFS (/ops/) so the agent's context stays focused.",
			)
		}
		if n := utf8.RuneCountInString(strings.TrimSpace(def.Instructions)); n > InstructionsMaxChars {
			addFinding(
				"instructions_oversized",
				SeverityWarn,
				scope,
				fmt.Sprintf("standing instructions are %d characters (> %d)", n, InstructionsMaxChars),
				"Keep standing instructions lean and move long reference material into on-demand skills, memory, or VFS /ops/ man-pages.",
			)
		}
		checkTextFindings(scope, "instructions", def.Instructions, "instructions_prompt_antipattern", addFinding)
		checkTextFindings(scope, "task", def.Task, "instructions_prompt_antipattern", addFinding)

		if val, set := boolLimitPresent(def.Limits, "reportHarnessIssues"); set && !val && (def.Inbound || def.ExecutionMode == "remote-body") {
			addFinding(
				"unattended_harness_issues_disabled",
				SeverityInfo,
				scope,
				"unattended agent explicitly disables limits.reportHarnessIssues",
				"Leave limits.reportHarnessIssues enabled on unattended runs so agents can surface broken tools, missing context, or undersized limits.",
			)
		}
	}

	// 3. Correlate runs + embedded harness issues per agent.
	type agentStats struct {
		name                  string
		runs                  int
		failedRuns            int
		limitExhaustedRuns    int
		totalTurns            int64
		maxTurnsObserved      int64
		maxTokensTruncations  int
		runsWithTruncation    int
		silentTurnWarnings    int
		totalApprovals        int64
		runsWithApprovals     int
		poisonedUsageRuns     int
		uncachedMultiTurnRuns int
		harnessIssues         int
	}
	statsByAgent := map[string]*agentStats{}
	getStats := func(name string) *agentStats {
		if name == "" {
			name = "unknown"
		}
		st, ok := statsByAgent[name]
		if !ok {
			st = &agentStats{name: name}
			statsByAgent[name] = st
		}
		return st
	}
	for _, name := range defNames {
		getStats(name)
	}

	// Collect all harness issues (standalone + run.input._harnessIssues + transcript harness_issue).
	allIssues := make([]HarnessIssue, 0, len(in.HarnessIssues))
	seenIssueKeys := map[string]bool{}
	addIssue := func(iss HarnessIssue) {
		iss.Category = strings.TrimSpace(iss.Category)
		if iss.Category == "" {
			iss.Category = "other"
		}
		iss.Summary = strings.TrimSpace(iss.Summary)
		iss.Tool = strings.TrimSpace(iss.Tool)
		key := fmt.Sprintf("%s|%s|%s|%s|%d|%s", iss.ID, iss.RunID, iss.Category, iss.Tool, iss.Turn, iss.Summary)
		if iss.ID != "" {
			key = "id:" + iss.ID
		}
		if seenIssueKeys[key] {
			return
		}
		seenIssueKeys[key] = true
		allIssues = append(allIssues, iss)
	}
	for _, iss := range in.HarnessIssues {
		addIssue(iss)
	}

	report.Summary.Runs = len(in.Runs)
	for _, run := range in.Runs {
		agentName := strings.TrimSpace(run.AgentName)
		if agentName == "" {
			agentName = strings.TrimSpace(run.Agent)
		}
		if agentName == "" {
			agentName = "unknown"
		}
		st := getStats(agentName)
		st.runs++
		st.totalTurns += run.Turns
		if run.Turns > st.maxTurnsObserved {
			st.maxTurnsObserved = run.Turns
		}
		st.totalApprovals += run.Approvals
		if run.Approvals > 0 {
			st.runsWithApprovals++
		}

		if isFailedRun(run) {
			st.failedRuns++
			report.Summary.FailedRuns++
		}

		def := defsByName[agentName]
		configuredMaxTurns, _ := intLimit(def.Limits, "maxTurns")
		if isLimitExhaustedRun(run, configuredMaxTurns) {
			st.limitExhaustedRuns++
			report.Summary.LimitExhaustedRuns++
		}

		runTruncations := 0
		for _, entry := range run.Transcript {
			text := entry.Content
			if text == "" {
				text = entry.Text
			}
			switch {
			case entry.Kind == "note" && strings.Contains(text, "maxTokens reached"):
				runTruncations++
				st.maxTokensTruncations++
				report.Summary.MaxTokensTruncations++
			case entry.Kind == "note" && strings.Contains(text, "silent_turn_warning"):
				st.silentTurnWarnings++
				report.Summary.SilentTurnWarnings++
			case entry.Kind == "harness_issue":
				addIssue(HarnessIssue{
					RunID:      run.ID,
					AgentName:  agentName,
					Category:   entry.Category,
					Summary:    entry.Summary,
					Tool:       entry.Tool,
					Evidence:   entry.Evidence,
					Turn:       entry.Turn,
					ReportedAt: entry.At,
				})
			}
		}
		if runTruncations == 0 && (strings.EqualFold(run.Outcome, "max_tokens") || strings.Contains(strings.ToLower(run.Detail), "maxtokens")) {
			runTruncations = 1
			st.maxTokensTruncations++
			report.Summary.MaxTokensTruncations++
		}
		if runTruncations > 0 {
			st.runsWithTruncation++
		}

		if strings.EqualFold(run.UsageIntegrity, "poisoned") {
			st.poisonedUsageRuns++
		} else if strings.EqualFold(run.UsageIntegrity, "exact") && run.Turns >= 2 && run.InputTokens >= 10000 && run.CacheReadTokens != nil && *run.CacheReadTokens == 0 {
			st.uncachedMultiTurnRuns++
		}

		for _, iss := range extractRunHarnessIssues(run, agentName) {
			addIssue(iss)
		}
	}

	// Count issues per agent and group by (category, tool).
	type issueGroupKey struct {
		category string
		tool     string
	}
	type issueGroupAcc struct {
		category string
		tool     string
		count    int
		agents   map[string]bool
		sample   string
	}
	groups := map[issueGroupKey]*issueGroupAcc{}
	for _, iss := range allIssues {
		if iss.AgentName != "" {
			getStats(iss.AgentName).harnessIssues++
		}
		gk := issueGroupKey{category: iss.Category, tool: iss.Tool}
		acc, ok := groups[gk]
		if !ok {
			acc = &issueGroupAcc{
				category: iss.Category,
				tool:     iss.Tool,
				agents:   map[string]bool{},
				sample:   iss.Summary,
			}
			groups[gk] = acc
		}
		acc.count++
		if iss.AgentName != "" {
			acc.agents[iss.AgentName] = true
		}
	}
	report.Summary.HarnessIssues = len(allIssues)

	// Emit per-agent summaries and telemetry findings in deterministic order.
	agentNames := make([]string, 0, len(statsByAgent))
	for name := range statsByAgent {
		agentNames = append(agentNames, name)
	}
	slices.Sort(agentNames)

	for _, name := range agentNames {
		st := statsByAgent[name]
		def := defsByName[name]
		configuredMaxTurns, _ := intLimit(def.Limits, "maxTurns")
		avgTurns := 0.0
		if st.runs > 0 {
			avgTurns = float64(st.totalTurns) / float64(st.runs)
		}
		report.Agents = append(report.Agents, AgentSummary{
			AgentName:            name,
			Runs:                 st.runs,
			FailedRuns:           st.failedRuns,
			LimitExhaustedRuns:   st.limitExhaustedRuns,
			AvgTurns:             avgTurns,
			MaxTurnsObserved:     st.maxTurnsObserved,
			ConfiguredMaxTurns:   configuredMaxTurns,
			MaxTokensTruncations: st.maxTokensTruncations,
			SilentTurnWarnings:   st.silentTurnWarnings,
			HarnessIssues:        st.harnessIssues,
			Effort:               def.Effort,
			Pacing:               def.Pacing,
			ErrorReflectionHint:  boolLimit(def.Limits, "errorReflectionHint"),
		})

		scope := "agent:" + name
		if st.maxTokensTruncations > 0 {
			sev := SeverityWarn
			if st.runs >= 2 && float64(st.runsWithTruncation)/float64(st.runs) >= 0.25 {
				sev = SeverityError
			}
			addFinding(
				"max_tokens_truncation",
				sev,
				scope,
				fmt.Sprintf("%d maxTokens truncation(s) across %d/%d run(s)", st.maxTokensTruncations, st.runsWithTruncation, st.runs),
				"Increase limits.maxTokens (or leave unset for provider defaults) so model responses and tool calls complete without mid-turn truncation.",
			)
		}
		if st.silentTurnWarnings > 0 {
			addFinding(
				"silent_turn_warnings",
				SeverityWarn,
				scope,
				fmt.Sprintf("%d silent_turn_warning event(s) across %d run(s)", st.silentTurnWarnings, st.runs),
				"Inspect requireReply / _Stop hooks and agent instructions; repeated empty turns often indicate over-constrained stop rules or unclear completion criteria.",
			)
		}
		if st.limitExhaustedRuns > 0 {
			sev := SeverityWarn
			if st.runs >= 2 && float64(st.limitExhaustedRuns)/float64(st.runs) >= 0.30 {
				sev = SeverityError
			}
			addFinding(
				"limit_exhaustion_pattern",
				sev,
				scope,
				fmt.Sprintf("%d/%d run(s) exhausted turn or wall-clock limits (maxTurnsObserved=%d)", st.limitExhaustedRuns, st.runs, st.maxTurnsObserved),
				"Inspect whether limits.maxTurns / limits.maxSeconds are undersized for the workload, adjust effort/pacing, or inspect transcripts for retry loops.",
			)
		}
		if st.runs > 0 && (float64(st.totalApprovals)/float64(st.runs) >= 3.0 || (st.runs >= 2 && st.runsWithApprovals*2 >= st.runs && st.failedRuns > 0)) {
			addFinding(
				"high_approval_friction",
				SeverityWarn,
				scope,
				fmt.Sprintf("high human-approval friction: %d approval(s) across %d/%d run(s)", st.totalApprovals, st.runsWithApprovals, st.runs),
				"Audit tool invocationPolicy and autonomy rules so read-only or low-risk reversible operations do not stall autonomous loops.",
			)
		}
		if st.poisonedUsageRuns > 0 {
			addFinding(
				"usage_integrity_poisoned",
				SeverityWarn,
				scope,
				fmt.Sprintf("%d/%d run(s) recorded usageIntegrity=poisoned", st.poisonedUsageRuns, st.runs),
				"Verify the model provider adapter emits consistent per-round usage metadata so budget enforcement and cache metrics remain exact.",
			)
		}
		if st.uncachedMultiTurnRuns > 0 {
			addFinding(
				"low_cache_hit_ratio",
				SeverityInfo,
				scope,
				fmt.Sprintf("%d multi-turn run(s) with >=10k input tokens reported 0 cacheReadTokens", st.uncachedMultiTurnRuns),
				"Keep standing instructions and tool declarations byte-stable across turns (and use VFS /context/budget.json for dynamic state) so prompt caches stay warm.",
			)
		}
	}

	// Sort and emit grouped self-reported harness issues.
	groupList := make([]HarnessIssueGroup, 0, len(groups))
	for _, acc := range groups {
		agents := make([]string, 0, len(acc.agents))
		for a := range acc.agents {
			agents = append(agents, a)
		}
		slices.Sort(agents)
		groupList = append(groupList, HarnessIssueGroup{
			Category:      acc.category,
			Tool:          acc.tool,
			Count:         acc.count,
			Agents:        agents,
			SampleSummary: acc.sample,
		})
	}
	slices.SortFunc(groupList, func(a, b HarnessIssueGroup) int {
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		if c := strings.Compare(a.Category, b.Category); c != 0 {
			return c
		}
		return strings.Compare(a.Tool, b.Tool)
	})
	report.HarnessIssues = groupList

	for _, grp := range groupList {
		sev := SeverityWarn
		if grp.Count >= 3 {
			sev = SeverityError
		}
		scope := "harness-issue:" + grp.Category
		if grp.Tool != "" {
			scope += "/" + grp.Tool
		}
		msg := fmt.Sprintf("%d agent-reported %q issue(s)", grp.Count, grp.Category)
		if grp.Tool != "" {
			msg += fmt.Sprintf(" on tool %q", grp.Tool)
		}
		if grp.SampleSummary != "" {
			msg += fmt.Sprintf(" (e.g. %q)", grp.SampleSummary)
		}
		addFinding("harness_issues_reported", sev, scope, msg, recommendationForIssueCategory(grp.Category, grp.Tool))
	}

	return report
}

func extractRunHarnessIssues(run AgentRun, agentName string) []HarnessIssue {
	if run.Input == nil {
		return nil
	}
	raw, ok := run.Input["_harnessIssues"]
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var issues []HarnessIssue
	if err := json.Unmarshal(b, &issues); err != nil {
		return nil
	}
	for i := range issues {
		if issues[i].RunID == "" {
			issues[i].RunID = run.ID
		}
		if issues[i].AgentName == "" {
			issues[i].AgentName = agentName
		}
	}
	return issues
}

func isFailedRun(run AgentRun) bool {
	status := strings.ToLower(strings.TrimSpace(run.Status))
	outcome := strings.ToLower(strings.TrimSpace(run.Outcome))
	if status == "failed" || status == "error" || status == "refused" || status == "cancelled" {
		return true
	}
	return outcome == "failed" || outcome == "error" || outcome == "refused" || outcome == "aborted"
}

func isLimitExhaustedRun(run AgentRun, configuredMaxTurns int64) bool {
	outcome := strings.ToLower(strings.TrimSpace(run.Outcome))
	switch outcome {
	case "max_turns", "max_seconds", "wall_seconds", "timeout", "timed_out", "limit_exceeded", "budget_exhausted":
		return true
	}
	if configuredMaxTurns > 0 && run.Turns >= configuredMaxTurns {
		return true
	}
	detail := strings.ToLower(run.Detail)
	return strings.Contains(detail, "maxturns") ||
		strings.Contains(detail, "max_turns") ||
		strings.Contains(detail, "maxseconds") ||
		strings.Contains(detail, "max_seconds") ||
		strings.Contains(detail, "wallseconds") ||
		strings.Contains(detail, "turn limit") ||
		strings.Contains(detail, "time limit")
}

func recommendationForIssueCategory(category, tool string) string {
	switch category {
	case "missing_context":
		return "Expose the missing domain context via VFS resources, @docs guidance, or initial run input rather than relying on trial-and-error calls."
	case "broken_tool":
		if tool != "" {
			return fmt.Sprintf("Inspect handler errors, input schema, and error messages for tool %q so failures are actionable and self-correctable.", tool)
		}
		return "Inspect handler errors and tool schemas so failures return structured, self-correctable error guidance."
	case "credential_error":
		return "Verify sandbox credential bindings, token scopes, and secret rotation for the affected agent definition."
	case "undersized_limit":
		return "Raise limits.maxTurns / limits.maxSeconds / limits.maxTokens or review tool rate/body limits surfaced in superschematic/limits."
	case "unclear_goal":
		return "Clarify the run's task template and completion criteria in the agent definition or caller payload."
	case "schema_mismatch":
		return "Re-check tool input/output schemas and @docs guidance against actual runtime payloads."
	default:
		return "Review the reported harness issues and remove the underlying harness bottleneck rather than adding prompt workarounds."
	}
}

func boolLimit(limits map[string]any, key string) bool {
	v, _ := boolLimitPresent(limits, key)
	return v
}

func boolLimitPresent(limits map[string]any, key string) (bool, bool) {
	if limits == nil {
		return false, false
	}
	raw, ok := limits[key]
	if !ok {
		return false, false
	}
	b, ok := raw.(bool)
	return b, ok
}

func intLimit(limits map[string]any, key string) (int64, bool) {
	if limits == nil {
		return 0, false
	}
	raw, ok := limits[key]
	if !ok || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	default:
		return 0, false
	}
}

var (
	boosterEmphaticRe = regexp.MustCompile(`\b(?:IMPORTANT|CRITICAL|MANDATORY|ALWAYS|NEVER|MUST)\s*[:!]|\b(?:YOU MUST|DO NOT EVER)\b`)
	boosterTokenRe    = regexp.MustCompile(`\b(?:IMPORTANT|CRITICAL|MANDATORY|MUST|ALWAYS|NEVER)\b`)
)

type scaffoldPattern struct {
	label string
	re    *regexp.Regexp
}

var legacyScaffoldPatterns = []scaffoldPattern{
	{label: "think step by step", re: regexp.MustCompile(`(?i)\bthink\s+step[\s-]+by[\s-]+step\b`)},
	{label: "step-by-step reasoning", re: regexp.MustCompile(`(?i)\bstep[\s-]+by[\s-]+step\s+(?:reasoning|thinking)\b`)},
	{label: "show your work", re: regexp.MustCompile(`(?i)\bshow\s+your\s+work\b`)},
	{label: "use a scratchpad", re: regexp.MustCompile(`(?i)\buse\s+a\s+scratchpad\b`)},
	{label: "write your thoughts in <thinking>", re: regexp.MustCompile(`(?i)\bwrite\s+your\s+thoughts\s+in\s+<thinking>`)},
	{label: "before answering, think", re: regexp.MustCompile(`(?i)\bbefore\s+answering,?\s+think\b`)},
	{label: "always double-check", re: regexp.MustCompile(`(?i)\balways\s+double[\s-]+check\b`)},
	{label: "always verify your work", re: regexp.MustCompile(`(?i)\balways\s+verify\s+your\s+work\b`)},
	{label: "double-check every", re: regexp.MustCompile(`(?i)\bdouble[\s-]+check\s+every\b`)},
	{label: "verify twice", re: regexp.MustCompile(`(?i)\bverify\s+twice\b`)},
	{label: "re-read every", re: regexp.MustCompile(`(?i)\bre[\s-]?read\s+every\b`)},
}

func checkTextFindings(scope, field, text, code string, addFinding func(code, severity, scope, msg, rec string)) {
	if boosters := detectBoosters(text); len(boosters) > 0 {
		addFinding(
			code,
			SeverityWarn,
			scope,
			fmt.Sprintf("%s uses prompt booster emphasis (%s)", field, strings.Join(boosters, ", ")),
			"Replace ALL-CAPS urgency shouting with plain statements of the domain constraint and its consequence.",
		)
	}
	if scaffolds := detectScaffolds(text); len(scaffolds) > 0 {
		addFinding(
			code,
			SeverityWarn,
			scope,
			fmt.Sprintf("%s contains legacy reasoning/verification scaffold (%s)", field, strings.Join(scaffolds, ", ")),
			"Remove legacy thinking/verification rituals and use agent effort/pacing alongside concrete schema invariants instead.",
		)
	}
}

func detectBoosters(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range boosterEmphaticRe.FindAllString(text, -1) {
		cue := strings.TrimSpace(m)
		if !seen[cue] {
			seen[cue] = true
			out = append(out, cue)
		}
	}
	if len(out) == 0 {
		tokens := boosterTokenRe.FindAllString(text, -1)
		if len(tokens) >= 2 {
			for _, tok := range tokens {
				if !seen[tok] {
					seen[tok] = true
					out = append(out, tok)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func detectScaffolds(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var out []string
	for _, p := range legacyScaffoldPatterns {
		if p.re.MatchString(text) {
			out = append(out, p.label)
		}
	}
	return out
}
