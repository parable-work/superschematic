package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// Fixed 11-class presentation taxonomy for semantic activity feeds (#943).
const (
	ActivityClassMessage    = "message"
	ActivityClassAPIOp      = "api_op"
	ActivityClassFileEdit   = "file_edit"
	ActivityClassBash       = "bash"
	ActivityClassApproval   = "approval"
	ActivityClassError      = "error"
	ActivityClassPlan       = "plan"
	ActivityClassThought    = "thought"
	ActivityClassLifecycle  = "lifecycle"
	ActivityClassGeneric    = "generic"
	ActivityClassSuppressed = "suppressed"

	SalienceLoud       = "loud"
	SalienceNormal     = "normal"
	SalienceQuiet      = "quiet"
	SalienceSuppressed = "suppressed"

	ActivityStatusPending   = "pending"
	ActivityStatusRunning   = "running"
	ActivityStatusWaiting   = "waiting"
	ActivityStatusSucceeded = "succeeded"
	ActivityStatusFailed    = "failed"
	ActivityStatusDenied    = "denied"

	DefaultMaxActivityDetailBytes = 8192
)

// ActivityObject describes the domain object an ActivityItem acted upon.
type ActivityObject struct {
	Label string `json:"label"`
	Table string `json:"table,omitempty"`
	Key   string `json:"key,omitempty"`
}

// ActivityItem is one projected `Verb -> Object -> Outcome` card correlated in place by ID (#943).
type ActivityItem struct {
	ID         string         `json:"id"`
	Class      string         `json:"class"`
	Salience   string         `json:"salience"`
	Status     string         `json:"status"`
	Headline   string         `json:"headline"`
	Verb       string         `json:"verb"`
	Object     ActivityObject `json:"object"`
	Outcome    string         `json:"outcome,omitempty"`
	StartedAt  string         `json:"startedAt"`
	FinishedAt string         `json:"finishedAt,omitempty"`
	DurationMs *int64         `json:"durationMs,omitempty"`
	Detail     map[string]any `json:"detail,omitempty"`
}

// ActivityLiveState represents explicit "never go dark" run status (#943).
type ActivityLiveState struct {
	State          string   `json:"state"`
	Label          string   `json:"label"`
	Since          string   `json:"since,omitempty"`
	ApprovalID     string   `json:"approvalId,omitempty"`
	ActionID       string   `json:"actionId,omitempty"`
	SubagentRunIDs []string `json:"subagentRunIds,omitempty"`
}

// ActivityOperationMeta carries schema display metadata for an operation handle.
type ActivityOperationMeta struct {
	Handle   string
	Title    string
	Verb     string
	Table    string
	ReadOnly bool
}

// ActivitySchemaDisplay provides viewer-scoped labels and operation metadata.
type ActivitySchemaDisplay struct {
	Operations     map[string]ActivityOperationMeta
	Tables         map[string]string
	ResolvedLabels map[string]*string // nil pointer => viewer lacks @audience access ("restricted record")
}

// ActivityVfsAPICallRecord mirrors VfsApiCallRecord for lifting `./vfs` `api <handle>` calls.
type ActivityVfsAPICallRecord struct {
	Tool       string         `json:"tool"`
	Args       map[string]any `json:"args,omitempty"`
	DurationMs int64          `json:"durationMs,omitempty"`
	OK         bool           `json:"ok"`
	Status     int            `json:"status,omitempty"`
}

// ActivityVfsMetrics holds optional VFS session metrics correlated into activity cards.
type ActivityVfsMetrics struct {
	APICalls []ActivityVfsAPICallRecord `json:"apiCalls,omitempty"`
}

// ActivityApprovalRow is a normalized approval row for projection.
type ActivityApprovalRow struct {
	ID             string `json:"id"`
	Operation      string `json:"operation"`
	OperationClass string `json:"operationClass,omitempty"`
	Params         any    `json:"params,omitempty"`
	Summary        string `json:"summary,omitempty"`
	State          string `json:"state"`
	RequestedAt    string `json:"requestedAt,omitempty"`
	DecidedBy      string `json:"decidedBy,omitempty"`
	DecidedVia     string `json:"decidedVia,omitempty"`
	DecidedAt      string `json:"decidedAt,omitempty"`
}

// ActivityRunRecord is a normalized run row for projection.
type ActivityRunRecord struct {
	ID               string         `json:"id"`
	Status           string         `json:"status"`
	Outcome          string         `json:"outcome,omitempty"`
	Detail           string         `json:"detail,omitempty"`
	AgentName        string         `json:"agentName,omitempty"`
	WaitingFor       string         `json:"waitingFor,omitempty"`
	Input            map[string]any `json:"input,omitempty"`
	CreatedAt        string         `json:"createdAt,omitempty"`
	StartedAt        string         `json:"startedAt,omitempty"`
	EndedAt          string         `json:"endedAt,omitempty"`
	LeaseHeartbeatAt string         `json:"leaseHeartbeatAt,omitempty"`
	LeaseExpiresAt   string         `json:"leaseExpiresAt,omitempty"`
}

// ProjectRunActivityInput holds inputs for the pure ProjectRunActivity engine (#943).
type ProjectRunActivityInput struct {
	Run               ActivityRunRecord
	Transcript        []TranscriptEntry
	Approvals         []ActivityApprovalRow
	VfsMetrics        *ActivityVfsMetrics
	SchemaDisplay     *ActivitySchemaDisplay
	VisibleRecords    map[string]bool
	IncludeSuppressed bool
	Raw               bool
	Limit             int
	Before            string
	MaxDetailBytes    int
	RedactText        func(string) string
	Now               time.Time
}

// ProjectRunActivityResult is the output of ProjectRunActivity (#943).
type ProjectRunActivityResult struct {
	RunID         string            `json:"runId"`
	Items         []ActivityItem    `json:"items"`
	LiveState     ActivityLiveState `json:"liveState"`
	NextBefore    string            `json:"nextBefore,omitempty"`
	Total         int               `json:"total"`
	RawTranscript []TranscriptEntry `json:"rawTranscript,omitempty"`
}

// ActivityOptions configures activity projection metadata on Agents.
type ActivityOptions struct {
	SchemaDisplay *ActivitySchemaDisplay
	VfsMetricsOf  func(runID string) *ActivityVfsMetrics
	// ResolveTarget optionally resolves a target row's human-readable title strictly as viewer.
	// Return ("", false) when the viewer lacks @audience access so it renders as "restricted record".
	ResolveTarget func(ctx context.Context, viewer orchestration.Principal, table, key string) (string, bool)
}

var (
	activityMessageTools = map[string]bool{
		"message_party": true, "message_user": true, "comments_post": true, "reply": true, "ask_principal": true, "report_to_coordinator": true,
	}
	activityFileEditTools = map[string]bool{
		"file_attachment": true, "write": true, "edit": true, "write_file": true, "edit_file": true, "memory_set": true, "memory_patch": true, "memory_delete": true,
	}
	activityBashTools = map[string]bool{
		"bash": true, "shell": true, "exec": true, "terminal": true,
	}
	activityPlanTools = map[string]bool{
		"todo": true, "todo_write": true, "update_plan": true, "checklist": true,
	}
	activityReadOnlyBuiltins = map[string]bool{
		"search": true, "web_search": true, "places_search": true, "list_attachments": true, "read_attachment": true, "memory_list": true, "memory_get": true, "search_tools": true, "discover_tools": true, "link_reference": true,
	}
	activityKnownAPIOpRE = regexp.MustCompile(`(?i)^(?:get|list|create|update|delete|patch|cancel|approve|deny|refund|archive|submit|send|post)_[a-z0-9_]+$|^[a-z0-9]+_(?:get|list|create|update|delete|patch|cancel|approve|deny|refund|archive|submit|send|post)$`)
	activityCompoundRE   = regexp.MustCompile(`[|;&<>` + "`" + `$()]|\n`)
	activityTokenRE      = regexp.MustCompile(`(?:[^\s"']+|"[^"]*"|'[^']*')+`)
	activityChildAPIRE   = regexp.MustCompile(`(?:^|[|;&\n]\s*)api\s+(?:call\s+)?([a-zA-Z0-9_.-]+)`)
	activityGrantRE      = regexp.MustCompile(`grant_[A-Za-z0-9._-]+`)
	activityBearerRE     = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/=-]+`)
)

func activityDefaultRedact(s string) string {
	s = activityGrantRE.ReplaceAllString(s, "[REDACTED]")
	s = activityBearerRE.ReplaceAllString(s, "Bearer [REDACTED]")
	return s
}

func activityRedactAny(v any, redact func(string) string) any {
	switch x := v.(type) {
	case string:
		return redact(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = activityRedactAny(item, redact)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			switch k {
			case "providerState", "authorization", "token", "secret", "password":
				out[k] = "[REDACTED]"
			default:
				out[k] = activityRedactAny(val, redact)
			}
		}
		return out
	default:
		return v
	}
}

func capActivityDetail(detail map[string]any, maxBytes int) map[string]any {
	if len(detail) == 0 {
		return nil
	}
	raw, err := json.Marshal(detail)
	if err == nil && len(raw) <= maxBytes {
		return detail
	}
	copyMap := make(map[string]any, len(detail)+1)
	for k, v := range detail {
		if s, ok := v.(string); ok && len(s) > 512 {
			copyMap[k] = s[:512] + "... [truncated]"
		} else {
			copyMap[k] = v
		}
	}
	copyMap["_truncated"] = true
	if raw2, err := json.Marshal(copyMap); err == nil && len(raw2) <= maxBytes {
		return copyMap
	}
	limit := (maxBytes * 3) / 4
	if limit < 128 {
		limit = 128
	}
	preview := string(raw)
	if len(preview) > limit {
		preview = preview[:limit]
	}
	return map[string]any{"_truncated": true, "preview": preview + "..."}
}

func camelFlag(s string) string {
	parts := strings.Split(s, "-")
	for i := 1; i < len(parts); i++ {
		if len(parts[i]) > 0 {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

func trimQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func parseSimpleAPICommand(cmd string) (string, map[string]any, bool) {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" || activityCompoundRE.MatchString(trimmed) {
		return "", nil, false
	}
	tokens := activityTokenRE.FindAllString(trimmed, -1)
	if len(tokens) < 2 || tokens[0] != "api" {
		return "", nil, false
	}
	idx := 1
	if idx < len(tokens) && tokens[idx] == "call" {
		idx++
	}
	if idx >= len(tokens) {
		return "", nil, false
	}
	handle := tokens[idx]
	if handle == "" || handle == "list" || handle == "help" || strings.HasPrefix(handle, "-") {
		return "", nil, false
	}
	args := map[string]any{}
	for i := idx + 1; i < len(tokens); i++ {
		tok := tokens[i]
		if strings.HasPrefix(tok, "{") || strings.HasPrefix(tok, "'{") || strings.HasPrefix(tok, `"{`) {
			var parsed map[string]any
			if json.Unmarshal([]byte(trimQuotes(tok)), &parsed) == nil {
				for k, v := range parsed {
					args[k] = v
				}
			}
			continue
		}
		if strings.HasPrefix(tok, "--") {
			flag := tok[2:]
			if eq := strings.IndexByte(flag, '='); eq > 0 {
				args[camelFlag(flag[:eq])] = trimQuotes(flag[eq+1:])
			} else if strings.HasPrefix(flag, "no-") {
				args[camelFlag(flag[3:])] = false
			} else if i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1], "--") {
				args[camelFlag(flag)] = trimQuotes(tokens[i+1])
				i++
			} else {
				args[camelFlag(flag)] = true
			}
		}
	}
	return handle, args, true
}

func humanizeActivityHandle(handle string) (verb, target string, readOnly bool) {
	clean := strings.NewReplacer(".", "_", "-", "_").Replace(handle)
	raw := strings.Split(clean, "_")
	var parts []string
	for _, p := range raw {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "Called", handle, false
	}
	verbs := map[string]struct {
		v  string
		ro bool
	}{
		"get": {"Read", true}, "list": {"Listed", true}, "find": {"Searched", true}, "search": {"Searched", true}, "read": {"Read", true}, "fetch": {"Fetched", true},
		"create": {"Created", false}, "add": {"Added", false}, "update": {"Updated", false}, "edit": {"Edited", false}, "patch": {"Patched", false},
		"delete": {"Deleted", false}, "remove": {"Removed", false}, "cancel": {"Cancelled", false}, "approve": {"Approved", false}, "deny": {"Denied", false},
		"send": {"Sent", false}, "post": {"Posted", false}, "submit": {"Submitted", false}, "refund": {"Refunded", false}, "archive": {"Archived", false},
	}
	if m, ok := verbs[strings.ToLower(parts[0])]; ok {
		rest := strings.Join(parts[1:], " ")
		if rest == "" {
			rest = handle
		}
		return m.v, rest, m.ro
	}
	if m, ok := verbs[strings.ToLower(parts[len(parts)-1])]; ok {
		rest := strings.Join(parts[:len(parts)-1], " ")
		if rest == "" {
			rest = handle
		}
		return m.v, rest, m.ro
	}
	return "Ran", handle, false
}

func singularWord(w string) string {
	w = strings.TrimSpace(w)
	if strings.HasSuffix(w, "ies") && len(w) > 4 {
		return w[:len(w)-3] + "y"
	}
	if strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && len(w) > 3 {
		return w[:len(w)-1]
	}
	return w
}

func extractActivityTargetKey(args map[string]any) string {
	for _, k := range []string{"id", "key", "orderId", "slug", "recordId", "targetKey"} {
		if v, ok := args[k]; ok && v != nil {
			s := strings.TrimSpace(fmt.Sprintf("%v", v))
			if s != "" {
				return s
			}
		}
	}
	return ""
}

func resolveActivityObject(baseLabel, table, key string, display *ActivitySchemaDisplay, visible map[string]bool) ActivityObject {
	if table != "" && key != "" {
		refKey := table + ":" + key
		if visible != nil && !visible[refKey] {
			return ActivityObject{Label: "restricted record", Table: table}
		}
		if display != nil && display.ResolvedLabels != nil {
			if ptr, present := display.ResolvedLabels[refKey]; present {
				if ptr == nil {
					return ActivityObject{Label: "restricted record", Table: table}
				}
				return ActivityObject{Label: *ptr, Table: table, Key: key}
			}
		}
		tblLabel := singularWord(table)
		if display != nil && display.Tables != nil && display.Tables[table] != "" {
			tblLabel = display.Tables[table]
		}
		return ActivityObject{Label: fmt.Sprintf("%s #%s", tblLabel, key), Table: table, Key: key}
	}
	if key != "" {
		return ActivityObject{Label: fmt.Sprintf("%s #%s", singularWord(baseLabel), key), Table: table, Key: key}
	}
	return ActivityObject{Label: baseLabel, Table: table}
}

func buildAPIOpPresentation(handle string, args map[string]any, display *ActivitySchemaDisplay, visible map[string]bool) (string, ActivityObject, bool) {
	verb, target, readOnly := humanizeActivityHandle(handle)
	table := ""
	if target != handle {
		table = strings.ReplaceAll(target, " ", "_")
	}
	baseLabel := target
	if display != nil && display.Operations != nil {
		if meta, ok := display.Operations[handle]; ok {
			if meta.Verb != "" {
				verb = meta.Verb
			}
			if meta.Table != "" {
				table = meta.Table
			}
			if meta.Title != "" {
				baseLabel = meta.Title
			}
			if meta.ReadOnly {
				readOnly = true
			}
		}
	}
	key := extractActivityTargetKey(args)
	return verb, resolveActivityObject(baseLabel, table, key, display, visible), readOnly
}

func formatActivityHeadline(verb, objLabel, outcome string) string {
	left := strings.TrimSpace(verb + " " + objLabel)
	if outcome != "" {
		return left + " -> " + outcome
	}
	return left
}

func durationMsBetween(start, end string) *int64 {
	s, err1 := time.Parse(time.RFC3339Nano, start)
	e, err2 := time.Parse(time.RFC3339Nano, end)
	if err1 != nil || err2 != nil || e.Before(s) {
		return nil
	}
	d := e.Sub(s).Milliseconds()
	return &d
}

func parseActivityToolResult(raw string) (isErr, denied bool, summary string, parsed map[string]any) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false, false, "succeeded", nil
	}
	if json.Unmarshal([]byte(trimmed), &parsed) == nil && parsed != nil {
		status := 0
		if f, ok := parsed["status"].(float64); ok {
			status = int(f)
		}
		isErrorFlag := parsed["isError"] == true || parsed["error"] != nil || status >= 400
		if status == 403 || status == 409 || status == 422 || status == 428 {
			code := fmt.Sprintf("HTTP %d", status)
			if c, ok := parsed["code"].(string); ok && c != "" {
				code = c
			} else if t, ok := parsed["title"].(string); ok && t != "" {
				code = t
			}
			return true, status == 403 || status == 428, fmt.Sprintf("refused (%d %s)", status, code), parsed
		}
		if isErrorFlag {
			msg := "failed"
			for _, k := range []string{"detail", "error", "message"} {
				if s, ok := parsed[k].(string); ok && s != "" {
					msg = s
					break
				}
			}
			if len(msg) > 120 {
				msg = msg[:120]
			}
			return true, false, msg, parsed
		}
		if rows, ok := parsed["rows"].([]any); ok {
			return false, false, fmt.Sprintf("%d rows", len(rows)), parsed
		}
		if items, ok := parsed["items"].([]any); ok {
			return false, false, fmt.Sprintf("%d items", len(items)), parsed
		}
		if s, ok := parsed["status"].(string); ok && s != "" {
			return false, false, s, parsed
		}
		if s, ok := parsed["state"].(string); ok && s != "" {
			return false, false, s, parsed
		}
		return false, false, "succeeded", parsed
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "error") || strings.HasPrefix(lower, "failed") || strings.HasPrefix(lower, "forbidden") || strings.HasPrefix(lower, "refused") || strings.HasPrefix(lower, "denied") {
		msg := trimmed
		if len(msg) > 120 {
			msg = msg[:120]
		}
		return true, strings.Contains(lower, "forbidden") || strings.Contains(lower, "denied"), msg, nil
	}
	lines := strings.Count(trimmed, "\n") + 1
	if lines > 1 {
		return false, false, fmt.Sprintf("%d lines", lines), nil
	}
	if len(trimmed) > 80 {
		trimmed = trimmed[:80]
	}
	return false, false, trimmed, nil
}

func synthesizeActivityLiveState(run ActivityRunRecord, approvals []ActivityApprovalRow, now time.Time) ActivityLiveState {
	since := run.StartedAt
	if since == "" {
		since = run.CreatedAt
	}
	if since == "" {
		since = now.UTC().Format(time.RFC3339)
	}
	if run.Status == "done" || run.Status == "failed" || run.Status == "cancelled" {
		outcome := run.Outcome
		if outcome == "" {
			outcome = run.Status
		}
		end := run.EndedAt
		if end == "" {
			end = since
		}
		return ActivityLiveState{State: "done", Label: fmt.Sprintf("Run finished (%s)", outcome), Since: end}
	}
	waitingFor := run.WaitingFor
	var cp map[string]any
	if run.Input != nil {
		cp, _ = run.Input["_checkpoint"].(map[string]any)
		if waitingFor == "" && cp != nil {
			waitingFor, _ = cp["waitingFor"].(string)
		}
	}
	for _, a := range approvals {
		if a.State == "pending" {
			lbl := "Waiting for approval"
			if strings.TrimSpace(a.Summary) != "" {
				lbl = "Waiting for approval: " + strings.TrimSpace(a.Summary)
			}
			at := a.RequestedAt
			if at == "" {
				at = since
			}
			return ActivityLiveState{State: "waiting_for_approval", Label: lbl, Since: at, ApprovalID: a.ID}
		}
	}
	switch waitingFor {
	case "approval":
		apprID, _ := cp["approvalId"].(string)
		return ActivityLiveState{State: "waiting_for_approval", Label: "Waiting for approval", Since: since, ApprovalID: apprID}
	case "subagents":
		return ActivityLiveState{State: "waiting_for_subagent", Label: "Waiting for sub-agent", Since: since}
	case "action":
		actID, _ := cp["actionId"].(string)
		return ActivityLiveState{State: "waiting_for_action", Label: "Waiting for user action submission", Since: since, ActionID: actID}
	case "reply":
		return ActivityLiveState{State: "waiting_for_reply", Label: "Waiting for reply", Since: since}
	}
	if run.LeaseExpiresAt != "" {
		if exp, err := time.Parse(time.RFC3339Nano, run.LeaseExpiresAt); err == nil && exp.Before(now) {
			return ActivityLiveState{State: "timed_out", Label: "Run lease expired; awaiting recovery", Since: run.LeaseExpiresAt}
		}
	}
	if run.Status == "running" {
		hb := run.LeaseHeartbeatAt
		if hb == "" {
			hb = since
		}
		return ActivityLiveState{State: "waiting_for_model", Label: "Waiting for model response", Since: hb}
	}
	lbl := "Idle"
	if run.Status == "queued" {
		lbl = "Queued to start"
	}
	return ActivityLiveState{State: "idle", Label: lbl, Since: since}
}

// ProjectRunActivity is a pure, deterministic projection of an AgentRun transcript,
// approvals, and optional VFS metrics into the 11-class semantic activity feed (#943).
func ProjectRunActivity(in ProjectRunActivityInput) ProjectRunActivityResult {
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	fallbackAt := in.Run.StartedAt
	if fallbackAt == "" {
		fallbackAt = in.Run.CreatedAt
	}
	if fallbackAt == "" {
		fallbackAt = now.UTC().Format(time.RFC3339)
	}
	redact := in.RedactText
	if redact == nil {
		redact = activityDefaultRedact
	}
	maxDetail := in.MaxDetailBytes
	if maxDetail < 256 {
		maxDetail = DefaultMaxActivityDetailBytes
	}

	var orderedIDs []string
	byID := map[string]ActivityItem{}
	upsert := func(it ActivityItem) {
		if _, ok := byID[it.ID]; !ok {
			orderedIDs = append(orderedIDs, it.ID)
		}
		byID[it.ID] = it
	}

	var vfsCalls []ActivityVfsAPICallRecord
	if in.VfsMetrics != nil {
		vfsCalls = in.VfsMetrics.APICalls
	}
	vfsCursor := 0
	round := 0

	for idx, entry := range in.Transcript {
		at := entry.At
		if at == "" {
			at = fallbackAt
		}
		switch entry.Kind {
		case "task":
			text := strings.TrimSpace(redact(entry.Content))
			if text == "" {
				upsert(ActivityItem{ID: fmt.Sprintf("seq:%d", idx), Class: ActivityClassSuppressed, Salience: SalienceSuppressed, Status: ActivityStatusSucceeded, Headline: "Empty task", Verb: "Started", Object: ActivityObject{Label: "run"}, StartedAt: at, FinishedAt: at})
			} else {
				short := text
				if len(short) > 100 {
					short = short[:100]
				}
				agentLabel := in.Run.AgentName
				if agentLabel == "" {
					agentLabel = "agent run"
				}
				upsert(ActivityItem{ID: fmt.Sprintf("seq:%d", idx), Class: ActivityClassLifecycle, Salience: SalienceNormal, Status: ActivityStatusSucceeded, Headline: "Started run -> " + short, Verb: "Started", Object: ActivityObject{Label: agentLabel}, Outcome: short, StartedAt: at, FinishedAt: at, Detail: capActivityDetail(map[string]any{"task": text}, maxDetail)})
			}
		case "compaction":
			upsert(ActivityItem{ID: fmt.Sprintf("seq:%d", idx), Class: ActivityClassLifecycle, Salience: SalienceQuiet, Status: ActivityStatusSucceeded, Headline: "Compacted conversation history -> succeeded", Verb: "Compacted", Object: ActivityObject{Label: "conversation history"}, Outcome: "succeeded", StartedAt: at, FinishedAt: at, Detail: capActivityDetail(map[string]any{"summary": redact(entry.Content)}, maxDetail)})
		case "note":
			text := strings.TrimSpace(redact(entry.Content))
			lower := strings.ToLower(text)
			switch {
			case text == "" || strings.HasPrefix(lower, "keepalive") || strings.HasPrefix(lower, "heartbeat"):
				upsert(ActivityItem{ID: fmt.Sprintf("seq:%d", idx), Class: ActivityClassSuppressed, Salience: SalienceSuppressed, Status: ActivityStatusSucceeded, Headline: text, Verb: "Tick", Object: ActivityObject{Label: "keepalive"}, StartedAt: at, FinishedAt: at})
			case strings.HasPrefix(lower, "model_failed:") || strings.HasPrefix(lower, "error:") || strings.Contains(lower, "budget") || strings.Contains(lower, "timed out"):
				short := text
				if len(short) > 120 {
					short = short[:120]
				}
				upsert(ActivityItem{ID: fmt.Sprintf("seq:%d", idx), Class: ActivityClassError, Salience: SalienceLoud, Status: ActivityStatusFailed, Headline: "Run error -> " + short, Verb: "Failed", Object: ActivityObject{Label: "run"}, Outcome: short, StartedAt: at, FinishedAt: at, Detail: capActivityDetail(map[string]any{"message": text}, maxDetail)})
			case strings.HasPrefix(lower, "[steer") || strings.Contains(lower, "steered"):
				short := text
				if len(short) > 100 {
					short = short[:100]
				}
				upsert(ActivityItem{ID: fmt.Sprintf("seq:%d", idx), Class: ActivityClassLifecycle, Salience: SalienceNormal, Status: ActivityStatusSucceeded, Headline: "Steered run -> " + short, Verb: "Steered", Object: ActivityObject{Label: "run"}, Outcome: short, StartedAt: at, FinishedAt: at, Detail: capActivityDetail(map[string]any{"note": text}, maxDetail)})
			default:
				short := text
				if len(short) > 120 {
					short = short[:120]
				}
				upsert(ActivityItem{ID: fmt.Sprintf("seq:%d", idx), Class: ActivityClassLifecycle, Salience: SalienceQuiet, Status: ActivityStatusSucceeded, Headline: short, Verb: "Noted", Object: ActivityObject{Label: "run"}, Outcome: short, StartedAt: at, FinishedAt: at, Detail: capActivityDetail(map[string]any{"note": text}, maxDetail)})
			}
		case "credential":
			ref := entry.Ref
			if ref == "" {
				ref = "credential"
			}
			upsert(ActivityItem{ID: fmt.Sprintf("seq:%d", idx), Class: ActivityClassSuppressed, Salience: SalienceSuppressed, Status: ActivityStatusSucceeded, Headline: "Used credential " + ref, Verb: "Used", Object: ActivityObject{Label: ref}, StartedAt: at, FinishedAt: at})
		case "completion":
			round++
			if thought := strings.TrimSpace(redact(entry.Thinking)); thought != "" {
				tid := fmt.Sprintf("thought:%d", round)
				prev, hasPrev := byID[tid]
				merged := thought
				if hasPrev {
					if pt, ok := prev.Detail["thinking"].(string); ok && pt != "" {
						merged = pt + "\n" + thought
					}
				}
				short := merged
				if len(short) > 100 {
					short = short[:100]
				}
				start := at
				if hasPrev {
					start = prev.StartedAt
				}
				upsert(ActivityItem{ID: tid, Class: ActivityClassThought, Salience: SalienceQuiet, Status: ActivityStatusSucceeded, Headline: "Thought -> " + short, Verb: "Thought", Object: ActivityObject{Label: "reasoning"}, Outcome: short, StartedAt: start, FinishedAt: at, Detail: capActivityDetail(map[string]any{"thinking": merged}, maxDetail)})
			}
			content := strings.TrimSpace(redact(entry.Content))
			if content != "" && len(entry.ToolCalls) == 0 {
				mid := fmt.Sprintf("assistant:%d", round)
				short := content
				if len(short) > 120 {
					short = short[:120]
				}
				upsert(ActivityItem{ID: mid, Class: ActivityClassMessage, Salience: SalienceNormal, Status: ActivityStatusSucceeded, Headline: "Responded -> " + short, Verb: "Responded", Object: ActivityObject{Label: "response"}, Outcome: short, StartedAt: at, FinishedAt: at, Detail: capActivityDetail(map[string]any{"text": content}, maxDetail)})
			}
			for _, call := range entry.ToolCalls {
				var inputObj map[string]any
				if len(call.Input) > 0 {
					_ = json.Unmarshal(call.Input, &inputObj)
				}
				redactedArgs, _ := activityRedactAny(inputObj, redact).(map[string]any)
				if redactedArgs == nil {
					redactedArgs = map[string]any{}
				}
				if activityBashTools[call.Name] {
					cmd, _ := redactedArgs["command"].(string)
					if handle, parsedArgs, ok := parseSimpleAPICommand(cmd); ok {
						mergedArgs := map[string]any{}
						for k, v := range parsedArgs {
							mergedArgs[k] = v
						}
						if vfsCursor < len(vfsCalls) && vfsCalls[vfsCursor].Tool == handle {
							for k, v := range vfsCalls[vfsCursor].Args {
								mergedArgs[k] = v
							}
							vfsCursor++
						}
						verb, obj, ro := buildAPIOpPresentation(handle, mergedArgs, in.SchemaDisplay, in.VisibleRecords)
						sal := SalienceNormal
						if ro {
							sal = SalienceQuiet
						}
						upsert(ActivityItem{ID: call.ID, Class: ActivityClassAPIOp, Salience: sal, Status: ActivityStatusRunning, Headline: formatActivityHeadline(verb, obj.Label, "running"), Verb: verb, Object: obj, Outcome: "running", StartedAt: at, Detail: capActivityDetail(map[string]any{"tool": handle, "args": activityRedactAny(mergedArgs, redact), "transport": "vfs"}, maxDetail)})
						continue
					}
					if strings.HasPrefix(strings.TrimSpace(cmd), "todo") {
						upsert(ActivityItem{ID: call.ID, Class: ActivityClassPlan, Salience: SalienceQuiet, Status: ActivityStatusRunning, Headline: "Updated checklist -> running", Verb: "Updated", Object: ActivityObject{Label: "checklist"}, Outcome: "running", StartedAt: at, Detail: capActivityDetail(map[string]any{"command": cmd}, maxDetail)})
						continue
					}
					var childOps []map[string]any
					for _, m := range activityChildAPIRE.FindAllStringSubmatch(cmd, -1) {
						if len(m) > 1 && m[1] != "list" && m[1] != "help" {
							childOps = append(childOps, map[string]any{"handle": m[1]})
						}
					}
					short := strings.TrimSpace(cmd)
					if len(short) > 64 {
						short = short[:64]
					}
					if short == "" {
						short = call.Name
					}
					det := map[string]any{"command": cmd}
					if len(childOps) > 0 {
						det["childApiOps"] = childOps
					}
					upsert(ActivityItem{ID: call.ID, Class: ActivityClassBash, Salience: SalienceNormal, Status: ActivityStatusRunning, Headline: formatActivityHeadline("Ran", short, "running"), Verb: "Ran", Object: ActivityObject{Label: short}, Outcome: "running", StartedAt: at, Detail: capActivityDetail(det, maxDetail)})
					continue
				}
				if activityMessageTools[call.Name] {
					target := "recipient"
					if s, ok := redactedArgs["to"].(string); ok && s != "" {
						target = s
					}
					upsert(ActivityItem{ID: call.ID, Class: ActivityClassMessage, Salience: SalienceNormal, Status: ActivityStatusRunning, Headline: formatActivityHeadline("Messaged", target, "running"), Verb: "Messaged", Object: ActivityObject{Label: target}, Outcome: "running", StartedAt: at, Detail: capActivityDetail(map[string]any{"tool": call.Name, "args": redactedArgs}, maxDetail)})
					continue
				}
				if activityFileEditTools[call.Name] {
					target := "file"
					for _, k := range []string{"slug", "path", "filename", "name"} {
						if s, ok := redactedArgs[k].(string); ok && s != "" {
							target = s
							break
						}
					}
					verb := "Edited"
					if call.Name == "memory_delete" {
						verb = "Deleted"
					}
					upsert(ActivityItem{ID: call.ID, Class: ActivityClassFileEdit, Salience: SalienceNormal, Status: ActivityStatusRunning, Headline: formatActivityHeadline(verb, target, "running"), Verb: verb, Object: ActivityObject{Label: target}, Outcome: "running", StartedAt: at, Detail: capActivityDetail(map[string]any{"tool": call.Name, "args": redactedArgs}, maxDetail)})
					continue
				}
				if activityPlanTools[call.Name] {
					upsert(ActivityItem{ID: call.ID, Class: ActivityClassPlan, Salience: SalienceQuiet, Status: ActivityStatusRunning, Headline: "Updated plan -> running", Verb: "Updated", Object: ActivityObject{Label: "plan"}, Outcome: "running", StartedAt: at, Detail: capActivityDetail(map[string]any{"tool": call.Name, "args": redactedArgs}, maxDetail)})
					continue
				}
				isDisplayOp := in.SchemaDisplay != nil && in.SchemaDisplay.Operations != nil
				if isDisplayOp {
					_, isDisplayOp = in.SchemaDisplay.Operations[call.Name]
				}
				if isDisplayOp || activityKnownAPIOpRE.MatchString(call.Name) || activityReadOnlyBuiltins[call.Name] {
					verb, obj, ro := buildAPIOpPresentation(call.Name, redactedArgs, in.SchemaDisplay, in.VisibleRecords)
					if activityReadOnlyBuiltins[call.Name] {
						ro = true
					}
					sal := SalienceNormal
					if ro {
						sal = SalienceQuiet
					}
					upsert(ActivityItem{ID: call.ID, Class: ActivityClassAPIOp, Salience: sal, Status: ActivityStatusRunning, Headline: formatActivityHeadline(verb, obj.Label, "running"), Verb: verb, Object: obj, Outcome: "running", StartedAt: at, Detail: capActivityDetail(map[string]any{"tool": call.Name, "args": redactedArgs, "transport": "mcp"}, maxDetail)})
					continue
				}
				// Unrecognized tool -> honest fallback to "generic" with zero fabricated semantics!
				upsert(ActivityItem{ID: call.ID, Class: ActivityClassGeneric, Salience: SalienceNormal, Status: ActivityStatusRunning, Headline: formatActivityHeadline("Called", call.Name, "running"), Verb: "Called", Object: ActivityObject{Label: call.Name}, Outcome: "running", StartedAt: at, Detail: capActivityDetail(map[string]any{"tool": call.Name, "args": redactedArgs}, maxDetail)})
			}
		case "message":
			if entry.Role == "tool" && entry.ToolCallID != "" {
				resText := redact(entry.Content)
				isErr, denied, summary, parsed := parseActivityToolResult(resText)
				nextStatus := ActivityStatusSucceeded
				if denied {
					nextStatus = ActivityStatusDenied
				} else if isErr {
					nextStatus = ActivityStatusFailed
				}
				if prev, ok := byID[entry.ToolCallID]; ok {
					nextClass := prev.Class
					if isErr && prev.Class != ActivityClassApproval {
						nextClass = ActivityClassError
					}
					nextSal := prev.Salience
					if isErr || denied {
						nextSal = SalienceLoud
					}
					det := map[string]any{}
					for k, v := range prev.Detail {
						det[k] = v
					}
					if parsed != nil {
						det["result"] = activityRedactAny(parsed, redact)
					} else {
						det["result"] = resText
					}
					prev.Class = nextClass
					prev.Salience = nextSal
					prev.Status = nextStatus
					prev.Outcome = summary
					prev.Headline = formatActivityHeadline(prev.Verb, prev.Object.Label, summary)
					prev.FinishedAt = at
					prev.DurationMs = durationMsBetween(prev.StartedAt, at)
					prev.Detail = capActivityDetail(det, maxDetail)
					upsert(prev)
				} else {
					toolName := entry.Tool
					if toolName == "" {
						toolName = "tool"
					}
					cls := ActivityClassGeneric
					sal := SalienceNormal
					if isErr {
						cls = ActivityClassError
						sal = SalienceLoud
					}
					upsert(ActivityItem{ID: entry.ToolCallID, Class: cls, Salience: sal, Status: nextStatus, Verb: "Called", Object: ActivityObject{Label: toolName}, Outcome: summary, Headline: formatActivityHeadline("Called", toolName, summary), StartedAt: at, FinishedAt: at, Detail: capActivityDetail(map[string]any{"tool": toolName, "result": resText}, maxDetail)})
				}
			}
		case "call":
			toolName := entry.Tool
			if toolName == "" {
				toolName = "tool"
			}
			outcome := entry.Outcome
			if outcome == "" {
				outcome = "done"
			}
			switch outcome {
			case "done":
				upsert(ActivityItem{ID: fmt.Sprintf("call-audit:%d", idx), Class: ActivityClassSuppressed, Salience: SalienceSuppressed, Status: ActivityStatusSucceeded, Headline: "Audit " + toolName + " -> done", Verb: "Audited", Object: ActivityObject{Label: toolName}, Outcome: outcome, StartedAt: at, FinishedAt: at})
			case "approval_required":
				upsert(ActivityItem{ID: fmt.Sprintf("call-audit:%d", idx), Class: ActivityClassApproval, Salience: SalienceLoud, Status: ActivityStatusWaiting, Headline: formatActivityHeadline("Awaiting approval for", toolName, "pending"), Verb: "Awaiting approval for", Object: ActivityObject{Label: toolName}, Outcome: "pending", StartedAt: at})
			default:
				st := ActivityStatusFailed
				if outcome == "tool_not_allowed" || outcome == "refused" {
					st = ActivityStatusDenied
				}
				upsert(ActivityItem{ID: fmt.Sprintf("call-audit:%d", idx), Class: ActivityClassError, Salience: SalienceLoud, Status: st, Headline: formatActivityHeadline("Refused", toolName, outcome), Verb: "Refused", Object: ActivityObject{Label: toolName}, Outcome: outcome, StartedAt: at})
			}
		}
	}

	for _, a := range in.Approvals {
		st := ActivityStatusWaiting
		switch a.State {
		case "approved", "used":
			st = ActivityStatusSucceeded
		case "denied":
			st = ActivityStatusDenied
		case "superseded":
			st = ActivityStatusFailed
		}
		start := a.RequestedAt
		if start == "" {
			start = fallbackAt
		}
		lbl := strings.TrimSpace(a.Summary)
		if lbl == "" {
			lbl = a.Operation
		}
		verb := "Approval for"
		if st == ActivityStatusWaiting {
			verb = "Awaiting approval for"
		}
		upsert(ActivityItem{
			ID:         "approval:" + a.ID,
			Class:      ActivityClassApproval,
			Salience:   SalienceLoud,
			Status:     st,
			Verb:       verb,
			Object:     ActivityObject{Label: lbl},
			Outcome:    a.State,
			Headline:   formatActivityHeadline(verb, lbl, a.State),
			StartedAt:  start,
			FinishedAt: a.DecidedAt,
			DurationMs: durationMsBetween(start, a.DecidedAt),
			Detail: capActivityDetail(map[string]any{
				"approvalId":     a.ID,
				"operation":      a.Operation,
				"operationClass": a.OperationClass,
				"state":          a.State,
				"params":         activityRedactAny(a.Params, redact),
				"decidedBy":      a.DecidedBy,
				"decidedVia":     a.DecidedVia,
			}, maxDetail),
		})
	}

	if in.Run.Status == "failed" || in.Run.Status == "cancelled" {
		endAt := in.Run.EndedAt
		if endAt == "" {
			endAt = fallbackAt
		}
		for _, id := range orderedIDs {
			it := byID[id]
			if it.Status == ActivityStatusRunning || it.Status == ActivityStatusPending {
				it.Status = ActivityStatusFailed
				it.Salience = SalienceLoud
				it.Outcome = "interrupted"
				it.Headline = formatActivityHeadline(it.Verb, it.Object.Label, "interrupted")
				it.FinishedAt = endAt
				it.DurationMs = durationMsBetween(it.StartedAt, endAt)
				byID[id] = it
			}
		}
	}

	liveState := synthesizeActivityLiveState(in.Run, in.Approvals, now)
	if liveState.State != "done" {
		sal := SalienceNormal
		st := ActivityStatusWaiting
		if liveState.State == "waiting_for_approval" || liveState.State == "timed_out" {
			sal = SalienceLoud
		}
		if liveState.State == "timed_out" {
			st = ActivityStatusFailed
		}
		since := liveState.Since
		if since == "" {
			since = fallbackAt
		}
		upsert(ActivityItem{
			ID:        "lifecycle:live",
			Class:     ActivityClassLifecycle,
			Salience:  sal,
			Status:    st,
			Verb:      "State",
			Object:    ActivityObject{Label: liveState.State},
			Outcome:   liveState.Label,
			Headline:  liveState.Label,
			StartedAt: since,
			Detail:    capActivityDetail(map[string]any{"liveState": liveState.State, "approvalId": liveState.ApprovalID, "actionId": liveState.ActionID}, maxDetail),
		})
	}

	items := make([]ActivityItem, 0, len(orderedIDs))
	for _, id := range orderedIDs {
		it := byID[id]
		if !in.IncludeSuppressed && (it.Class == ActivityClassSuppressed || it.Salience == SalienceSuppressed) {
			continue
		}
		items = append(items, it)
	}
	total := len(items)

	if in.Before != "" {
		for i, it := range items {
			if it.ID == in.Before {
				items = items[:i]
				break
			}
		}
	}
	nextBefore := ""
	if in.Limit > 0 && len(items) > in.Limit {
		items = items[len(items)-in.Limit:]
		nextBefore = items[0].ID
	}

	var rawTranscript []TranscriptEntry
	if in.Raw {
		rawTranscript = make([]TranscriptEntry, len(in.Transcript))
		for i, e := range in.Transcript {
			cp := e
			cp.Content = redact(e.Content)
			cp.Thinking = redact(e.Thinking)
			cp.ProviderState = nil
			rawTranscript[i] = cp
		}
	}

	return ProjectRunActivityResult{
		RunID:         in.Run.ID,
		Items:         items,
		LiveState:     liveState,
		NextBefore:    nextBefore,
		Total:         total,
		RawTranscript: rawTranscript,
	}
}
