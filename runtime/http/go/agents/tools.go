package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/runtime/http/go/inbound"
	"github.com/parable-work/superschematic/runtime/http/go/notify"
	"github.com/parable-work/superschematic/runtime/schema/go/crosstable"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// ReplyTool is the tool an interpreting agent run answers its reply with
// (notify.Options.InterpretAgent, #602): pass it in Options.Tools as
// "reply": agents.ReplyTool(notifier) and list "reply" in the interpreter
// agent's definition.
func ReplyTool(n *notify.Notifier) Tool {
	return Tool{
		Description: "Answers the reply this run interprets with one verb its notice takes: ack, or one of the verbs the task lists. It runs on that notice alone, as the reply's sender, and is repeated back on the reply's channel with its undo. A reply is answered once.",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"verb"},
			"properties": map[string]any{
				"verb": map[string]any{"type": "string", "description": "ack, or a verb the notice takes."},
				"args": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "The words the verb takes after it."},
			},
		},
		Class: InternalWrite,
		Run: func(tc ToolContext) (any, error) {
			if n == nil {
				return nil, refuse(400, "invalid_argument", "the reply tool has no notifier")
			}
			input := tc.Run.Object("input")
			replyID, _ := input["reply"].(string)
			verb := orchestration.TextOf(tc.Args["verb"])
			var args []string
			switch raw := tc.Args["args"].(type) {
			case []any:
				args = make([]string, len(raw))
				for i, item := range raw {
					args[i] = orchestration.TextOf(item)
				}
			case []string:
				args = append([]string{}, raw...)
			}
			return n.ExecuteReplyTool(notify.ReplyToolInput{
				Ctx:         tc.Ctx,
				Tx:          tc.Tx,
				Host:        tc.Host,
				Principal:   tc.Principal.Principal.Principal,
				Permissions: tc.Principal.Permissions,
				ReplyID:     replyID,
				Verb:        verb,
				Args:        args,
			})
		},
	}
}

// MCPTool is a tool as tools/list answers it.
type MCPTool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

// Problem is a refusal a tool call answers as a tool error, the problem
// document its route would.
type Problem struct {
	Type     string `json:"type"`
	Title    string `json:"title"`
	Status   int    `json:"status"`
	Detail   string `json:"detail"`
	Code     string `json:"code"`
	Approval string `json:"approval,omitempty"`
}

// CallOutcome is what a tool call answers: its result, or its problem.
type CallOutcome struct {
	Result  any
	Problem *Problem
}

func problem(status int, code, detail string, approval string) CallOutcome {
	return CallOutcome{Problem: &Problem{Type: "about:blank", Title: code, Status: status, Detail: detail, Code: code, Approval: approval}}
}

// ToolSet is the MCP tool set a run's principal is served.
type ToolSet struct {
	plane      string
	tools      []MCPTool
	calls      map[string]func(ctx context.Context, args map[string]any) (CallOutcome, error)
	hooks      map[string]func(ctx context.Context, args map[string]any) (CallOutcome, error)
	onToolDone func(ctx context.Context, name string)
}

// List is the model-visible tools offered (never includes `_`-prefixed hidden hooks, #941).
func (s *ToolSet) List() []MCPTool { return s.tools }

// Call runs the tool named name with args (refusing `_`-prefixed hidden hooks, #941).
func (s *ToolSet) Call(ctx context.Context, name string, args map[string]any) (CallOutcome, error) {
	if IsHiddenLifecycleHookName(name) {
		return problem(404, "not_found", "no tool "+name, ""), nil
	}
	if s.plane == PlaneProduct && IsPlatformToolName(name) {
		return problem(403, "plane_escalation_forbidden", "Plane 1 product agent cannot invoke Plane 2 tool "+name, ""), nil
	}
	call, ok := s.calls[name]
	if !ok {
		return problem(404, "not_found", "no tool "+name, ""), nil
	}
	out, err := call(ctx, args)
	if err == nil && out.Problem == nil && s.onToolDone != nil {
		s.onToolDone(ctx, name)
	}
	return out, err
}

// CallHook invokes a registered `_`-prefixed hidden lifecycle hook exclusively from the dispatcher (#941).
func (s *ToolSet) CallHook(ctx context.Context, hookName string, payload map[string]any) (string, error) {
	if !IsHiddenLifecycleHookName(hookName) || s.hooks == nil {
		return "", nil
	}
	fn, ok := s.hooks[hookName]
	if !ok {
		return "", nil
	}
	out, err := fn(ctx, payload)
	if err != nil || out.Problem != nil || out.Result == nil {
		return "", err
	}
	if str, ok := out.Result.(string); ok {
		return str, nil
	}
	if m, ok := out.Result.(map[string]any); ok {
		for _, k := range []string{"text", "message", "objection", "content"} {
			if s, ok := m[k].(string); ok {
				return s, nil
			}
		}
	}
	raw, err := json.Marshal(out.Result)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (s *ToolSet) add(tool MCPTool, call func(ctx context.Context, args map[string]any) (CallOutcome, error)) {
	if s.plane == PlaneProduct && IsPlatformToolName(tool.Name) {
		return
	}
	if IsHiddenLifecycleHookName(tool.Name) {
		if s.hooks == nil {
			s.hooks = map[string]func(ctx context.Context, args map[string]any) (CallOutcome, error){}
		}
		if _, exists := s.hooks[tool.Name]; !exists {
			s.hooks[tool.Name] = call
		}
		return
	}
	s.tools = append(s.tools, tool)
	s.calls[tool.Name] = call
}

// allowed reports whether definition lets the run use the tool name: every
// tool for a definition that lists none, or area wildcards / !exclusions via IsToolAllowed.
func allowed(definition orchestration.Row, name string) bool {
	if definition.IsNull("tools") {
		return true
	}
	return IsToolAllowed(definition.Strings("tools"), name)
}

func counter(class string) string {
	switch class {
	case Read:
		return "reads"
	case MessageParty:
		return "messagesSent"
	}
	return "writes"
}

// record counts a call on the run and writes it to the transcript.
// Consecutive duplicate approval_required polls for the same tool & args are deduplicated
// so polling does not flood the run's JSONB transcript column.
func (a *Agents) record(ctx context.Context, runID, name string, args any, outcome string, counts map[string]int64) error {
	return a.recordCall(ctx, runID, name, args, outcome, "", counts, false)
}

// recordCall is record of a call the runner named by its id, callID, which
// the call's transcript entry holds as its ref; untrustedCall adds the id
// to the run's untrustedCalls, so the completion that takes the call's
// result in marks it untrusted and counts it no second time (#1150).
func (a *Agents) recordCall(ctx context.Context, runID, name string, args any, outcome, callID string, counts map[string]int64, untrustedCall bool) error {
	untrustedCall = untrustedCall && callID != ""
	if len(counts) > 0 || untrustedCall {
		if err := a.inTransaction(ctx, func(h orchestration.Host) error {
			current, err := a.run(ctx, h, runID)
			if err != nil || current == nil {
				return err
			}
			update := map[string]any{}
			for field, by := range counts {
				update[field] = current.Int(field) + by
			}
			if untrustedCall {
				calls := current.Strings("untrustedCalls")
				if !slicesContains(calls, callID) {
					update["untrustedCalls"] = append(append([]string(nil), calls...), callID)
				}
			}
			if len(update) == 0 {
				return nil
			}
			return a.write(a.self(ctx), h, a.runs, runID, update)
		}); err != nil {
			return err
		}
	}
	if outcome == "approval_required" {
		if row, err := a.run(ctx, a.host, runID); err == nil && row != nil {
			existing := entriesOf(row["transcript"])
			if len(existing) > 0 {
				last := existing[len(existing)-1]
				if last.Kind == "call" && last.Tool == name && last.Outcome == "approval_required" && CanonicalJSON(last.Args) == CanonicalJSON(args) {
					return nil
				}
			}
		}
	}
	return a.appendEntries(ctx, runID, TranscriptEntry{Kind: "call", Tool: name, Args: args, Outcome: outcome, Ref: callID})
}

// runChannel returns the channel kind recorded on an inbound run's input,
// or "" when absent.
func runChannel(run orchestration.Row) string {
	input := run.Object("input")
	if input == nil {
		switch raw := run["input"].(type) {
		case string:
			_ = json.Unmarshal([]byte(raw), &input)
		case []byte:
			_ = json.Unmarshal(raw, &input)
		}
	}
	channel, _ := input["channel"].(string)
	return channel
}

// acting runs fn in a transaction as the run's principal, whose behaviors'
// commands run as it (carrying the run's inbound channel when set, #713).
func (a *Agents) acting(ctx context.Context, principal RunPrincipal, run orchestration.Row, fn func(ctx context.Context, h orchestration.Host) error) error {
	if channel := runChannel(run); channel != "" {
		ctx = notifications.WithChannel(ctx, channel)
	}
	as := a.host.Acting(ctx, principal.Principal.Principal, principal.Permissions)
	return a.host.Transaction(as, func(nh notifications.Host) error {
		h, err := orchestration.Of(nh)
		if err != nil {
			return err
		}
		return fn(as, h)
	})
}

// statusOf is the HTTP status of a tool's error: its own, the
// repositories' 404 and 403, else 500.
func (a *Agents) statusOf(err error) int {
	var refusal *Error
	if errors.As(err, &refusal) {
		return refusal.Status
	}
	var status interface{ HTTPStatus() int }
	if errors.As(err, &status) {
		return status.HTTPStatus()
	}
	if s := a.host.ErrorStatus(err); s != 0 {
		return s
	}
	var in *inbound.Error
	if errors.As(err, &in) {
		return 403
	}
	return 500
}

func codeOf(status int) string {
	switch status {
	case 404:
		return "not_found"
	case 403:
		return "forbidden"
	}
	return "failed"
}

// MCPTools is the MCP tool set a run's principal is served: the app's
// tools its definition allows and its permissions reach, search,
// message_party and ask_principal.
func (a *Agents) MCPTools(ctx context.Context, principal RunPrincipal) (*ToolSet, error) {
	if a.Plane() == PlanePlatform {
		if err := RequirePlane2Caller(principal.Principal, principal.Plane, PermissionPlatformDevelop); err != nil {
			return nil, err
		}
	}
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return nil, err
	}
	definition, err := a.definitionByID(ctx, run.Str("agent"))
	if err != nil {
		return nil, err
	}
	if definition == nil {
		return nil, refuse(404, "not_found", "the run's agent is gone")
	}
	runID := run.Str("id")
	set := &ToolSet{plane: a.Plane(), calls: map[string]func(context.Context, map[string]any) (CallOutcome, error){}}
	names := make([]string, 0, len(a.opts.Tools))
	for name := range a.opts.Tools {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		tool := a.opts.Tools[name]
		if !allowed(definition, name) {
			continue
		}
		if tool.Permission != "" && !holds(principal.Permissions, tool.Permission) {
			continue
		}
		listed := MCPTool{Name: name, Description: tool.Description, InputSchema: tool.InputSchema}
		if tool.Untrusted {
			listed.Meta = map[string]any{"untrusted": true}
		}
		set.add(listed, func(ctx context.Context, args map[string]any) (CallOutcome, error) {
			if tool.Class == ExternalEgress || tool.Class == MessageParty {
				egress, err := a.CheckEgress(ctx, principal, CheckEgressInput{
					Operation:      name,
					OperationClass: tool.Class,
					Params:         args,
				})
				if err != nil {
					return CallOutcome{}, err
				}
				if !egress.Allowed {
					if err := a.record(ctx, runID, name, args, egress.Code, nil); err != nil {
						return CallOutcome{}, err
					}
					return problem(egress.Status, egress.Code, egress.Detail, egress.Approval), nil
				}
			}
			gated, err := a.Gate(ctx, principal, name, args, GateOptions{Class: tool.Class, Mode: tool.Mode})
			if err != nil {
				return CallOutcome{}, err
			}
			if !gated.Run {
				if err := a.record(ctx, runID, name, args, gated.Code, nil); err != nil {
					return CallOutcome{}, err
				}
				return problem(gated.Status, gated.Code, gated.Detail, gated.Approval), nil
			}
			var result any
			runErr := a.acting(ctx, principal, run, func(ctx context.Context, h orchestration.Host) error {
				var err error
				result, err = tool.Run(ToolContext{Ctx: ctx, Tx: h.Tx(), Host: h, Principal: principal, Run: run, Args: args})
				return err
			})
			if runErr != nil {
				status := a.statusOf(runErr)
				if err := a.record(ctx, runID, name, args, fmt.Sprintf("failed %d", status), nil); err != nil {
					return CallOutcome{}, err
				}
				return problem(status, codeOf(status), a.redactText(runErr.Error()), ""), nil
			}
			counts := map[string]int64{counter(tool.Class): 1}
			if tool.Untrusted {
				counts["untrusted"] = 1
			}
			if err := a.record(ctx, runID, name, args, "done", counts); err != nil {
				return CallOutcome{}, err
			}
			if gated.Mode == Tell {
				if err := a.inTransaction(ctx, func(h orchestration.Host) error {
					return a.raise(ctx, h, a.runs.Type, runID, "agent.acted", map[string]any{"tool": name}, "")
				}); err != nil {
					return CallOutcome{}, err
				}
			}
			if tool.Untrusted {
				return CallOutcome{Result: map[string]any{"untrusted": true, "content": result}}, nil
			}
			return CallOutcome{Result: result}, nil
		})
	}
	if a.opts.Search != nil && allowed(definition, "search") && a.host.CrossTables() != nil {
		spec := crosstable.SearchMCPTool()
		listed := MCPTool{Name: fmt.Sprint(spec["name"]), Title: fmt.Sprint(spec["title"]), Description: fmt.Sprint(spec["description"])}
		listed.InputSchema, _ = spec["inputSchema"].(map[string]any)
		listed.Annotations, _ = spec["annotations"].(map[string]any)
		options := *a.opts.Search
		set.add(listed, func(ctx context.Context, args map[string]any) (CallOutcome, error) {
			result, refusal, err := crosstable.CallSearchTool(ctx, a.host.CrossTables(), crosstable.Caller{Principal: principal.Principal.Principal, Permissions: principal.Permissions}, args, options)
			if err != nil {
				return CallOutcome{}, err
			}
			if refusal != nil {
				if err := a.record(ctx, runID, "search", args, "refused", nil); err != nil {
					return CallOutcome{}, err
				}
				return problem(refusal.Status, refusal.Title, refusal.Detail, ""), nil
			}
			if err := a.record(ctx, runID, "search", args, "done", map[string]int64{"reads": 1}); err != nil {
				return CallOutcome{}, err
			}
			return CallOutcome{Result: result}, nil
		})
	}
	if a.inboundOf() != nil && allowed(definition, "message_party") {
		set.add(MCPTool{
			Name:        "message_party",
			Description: "Sends a message to a party on a channel: the party the run acts for unless another is named. It is held for approval as the autonomy policy says.",
			InputSchema: map[string]any{
				"type": "object", "additionalProperties": false, "required": []string{"channel", "body"},
				"properties": map[string]any{"channel": map[string]any{"type": "string"}, "body": map[string]any{"type": "string", "minLength": 1}, "subject": map[string]any{"type": "string"}, "party": map[string]any{"type": "object", "properties": map[string]any{"table": map[string]any{"type": "string"}, "key": map[string]any{"type": "string"}}}},
			},
		}, func(ctx context.Context, args map[string]any) (CallOutcome, error) {
			return a.messageParty(ctx, principal, run, args)
		})
	}
	if allowed(definition, "ask_principal") {
		set.add(MCPTool{
			Name:        "ask_principal",
			Description: "Asks a principal a question in a target row's thread; if nobody answers by the deadline, a follow-up row is made.",
			InputSchema: map[string]any{
				"type": "object", "additionalProperties": false, "required": []string{"table", "key", "question"},
				"properties": map[string]any{"table": map[string]any{"type": "string"}, "key": map[string]any{"type": "string"}, "question": map[string]any{"type": "string", "minLength": 1}, "principal": map[string]any{"type": "string"}, "deadlineSeconds": map[string]any{"type": "integer", "minimum": 1}},
			},
		}, func(ctx context.Context, args map[string]any) (CallOutcome, error) {
			return a.askPrincipal(ctx, principal, run, args)
		})
	}
	if shouldOfferHarnessIssueTool(run, definition) && allowed(definition, "report_harness_issue") {
		set.add(harnessIssueToolDefinition(), func(ctx context.Context, args map[string]any) (CallOutcome, error) {
			return a.reportHarnessIssue(ctx, run, definition, args)
		})
	}
	if allowed(definition, "request_action") {
		set.add(MCPTool{
			Name:        "request_action",
			Description: "Generates a short ephemeral secure UI link (/a/<id>) to collect structured input, approvals, and one-shot sealed secrets (card/OTP) from an authenticated user.",
			InputSchema: map[string]any{
				"type": "object", "additionalProperties": false, "required": []string{"spec"},
				"properties": map[string]any{
					"spec":              map[string]any{"type": "object"},
					"ttlSeconds":        map[string]any{"type": "integer", "minimum": 30, "maximum": 86400},
					"waitForSubmission": map[string]any{"type": "boolean"},
				},
			},
		}, func(ctx context.Context, args map[string]any) (CallOutcome, error) {
			rawSpec, err := json.Marshal(args["spec"])
			if err != nil {
				return problem(400, "invalid_action_spec", "spec must be a valid JSON object", ""), nil
			}
			var spec ActionSpec
			if err := json.Unmarshal(rawSpec, &spec); err != nil {
				return problem(400, "invalid_action_spec", "spec is malformed: "+err.Error(), ""), nil
			}
			ttl := 0
			if v, ok := args["ttlSeconds"]; ok && v != nil {
				ttl = int(orchestration.IntOf(v))
			}
			rec, actionURL, err := a.RequestAction(ctx, run, spec, ttl)
			if err != nil {
				var refusal *Error
				if errors.As(err, &refusal) {
					return problem(refusal.Status, refusal.Code, refusal.Message, ""), nil
				}
				return CallOutcome{}, err
			}
			_ = a.record(ctx, runID, "request_action", map[string]any{"actionId": rec.ID, "blocks": len(spec.Blocks)}, "created", map[string]int64{"writes": 1})
			waitForSubmission, _ := args["waitForSubmission"].(bool)
			return CallOutcome{Result: map[string]any{
				"actionId":          rec.ID,
				"url":               actionURL,
				"state":             rec.State,
				"expiresAt":         rec.ExpiresAt,
				"waitForSubmission": waitForSubmission,
			}}, nil
		})
	}
	// Merge attached generated API MCP CRUD catalog tools, filtered by per-agent allowlists and AutonomyPolicy.
	if bridge := a.mcpOf(); bridge != nil {
		bridged, err := bridge(ctx, principal)
		if err != nil {
			return nil, err
		}
		if bridged != nil {
			for _, tool := range bridged.List() {
				if _, exists := set.calls[tool.Name]; exists {
					continue
				}
				if !allowed(definition, tool.Name) {
					continue
				}
				t := tool
				set.add(t, func(ctx context.Context, args map[string]any) (CallOutcome, error) {
					class := InternalWrite
					mode := ""
					if autoMap, ok := t.Meta["autonomy"].(map[string]any); ok {
						if c := orchestration.TextOf(autoMap["class"]); c != "" {
							class = c
						}
						mode = orchestration.TextOf(autoMap["mode"])
					} else if method := strings.ToUpper(orchestration.TextOf(t.Meta["method"])); method == "GET" || method == "HEAD" || method == "OPTIONS" {
						class = Read
					}
					gated, err := a.Gate(ctx, principal, t.Name, args, GateOptions{Class: class, Mode: mode})
					if err != nil {
						return CallOutcome{}, err
					}
					if !gated.Run {
						_ = a.record(ctx, runID, t.Name, args, gated.Code, nil)
						return problem(gated.Status, gated.Code, gated.Detail, gated.Approval), nil
					}
					outcome, err := bridged.Call(ctx, t.Name, args)
					if err != nil {
						return CallOutcome{}, err
					}
					if outcome.Problem != nil {
						_ = a.record(ctx, runID, t.Name, args, outcome.Problem.Code, nil)
						return outcome, nil
					}
					_ = a.record(ctx, runID, t.Name, args, "done", map[string]int64{counter(class): 1})
					return outcome, nil
				})
			}
		}
	}
	// Lazy tool discovery when catalog exceeds threshold: expose search_tools so generalist agents
	// avoid bloating every prompt with 300+ tool schemas while still being able to invoke any allowed tool.
	threshold := a.opts.LazyToolThreshold
	if threshold == 0 {
		threshold = 30
	}
	// Register built-in two-tier agent memory tools when @agents("memory") or Options.Memory.Store is configured (#942).
	if a.memoryStore != nil {
		a.registerMemoryTools(set, principal, run, definition)
	}

	replyTools := replyToolNamesOf(definition)
	set.onToolDone = func(callCtx context.Context, name string) {
		if !replyTools[name] {
			return
		}
		_ = a.inTransaction(callCtx, func(h orchestration.Host) error {
			cur, err := a.run(callCtx, h, runID)
			if err != nil || cur == nil {
				return err
			}
			inMap := cur.Object("input")
			if inMap == nil {
				inMap = map[string]any{}
			}
			if inMap["_replyAttempted"] == true {
				return nil
			}
			next := map[string]any{}
			for k, v := range inMap {
				next[k] = v
			}
			next["_replyAttempted"] = true
			return a.write(a.self(callCtx), h, a.runs, runID, map[string]any{"input": next})
		})
	}

	if threshold > 0 && len(set.tools) > threshold {
		allTools := append([]MCPTool{}, set.tools...)
		searchTool := MCPTool{
			Name:        "search_tools",
			Description: "Searches the full catalog of allowed platform tools by keyword or area prefix and returns their full input schemas for immediate calling.",
			InputSchema: map[string]any{
				"type": "object", "additionalProperties": false,
				"properties": map[string]any{
					"query": map[string]any{"type": "string"},
					"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
				},
			},
		}
		searchCall := func(_ context.Context, args map[string]any) (CallOutcome, error) {
			q := strings.ToLower(strings.TrimSpace(orchestration.TextOf(args["query"])))
			limit := 20
			if v, ok := args["limit"]; ok && v != nil {
				if n := int(orchestration.IntOf(v)); n > 0 && n <= 50 {
					limit = n
				}
			}
			var matches []MCPTool
			for _, t := range allTools {
				if q == "" || strings.Contains(strings.ToLower(t.Name), q) || strings.Contains(strings.ToLower(t.Description), q) {
					matches = append(matches, t)
					if len(matches) >= limit {
						break
					}
				}
			}
			return CallOutcome{Result: map[string]any{"total": len(allTools), "matches": matches, "activated": matches}}, nil
		}
		set.calls[searchTool.Name] = searchCall
		set.calls["discover_tools"] = searchCall
		core := make([]MCPTool, 0, 8)
		coreNames := map[string]bool{"search": true, "message_party": true, "ask_principal": true, "request_action": true, "report_harness_issue": true}
		for _, t := range allTools {
			if coreNames[t.Name] {
				core = append(core, t)
			}
		}
		core = append(core, searchTool)
		set.tools = core
	}
	return set, nil
}

func holds(held []string, permission string) bool {
	for _, p := range held {
		if coversPermission(p, permission) {
			return true
		}
	}
	return false
}

func (a *Agents) messageParty(ctx context.Context, principal RunPrincipal, run orchestration.Row, args map[string]any) (CallOutcome, error) {
	runID := run.Str("id")
	var party *orchestration.PartyRef
	if named, ok := args["party"].(map[string]any); ok && orchestration.TextOf(named["table"]) != "" && orchestration.TextOf(named["key"]) != "" {
		party = &orchestration.PartyRef{Table: orchestration.TextOf(named["table"]), Key: orchestration.TextOf(named["key"])}
	} else if run.Str("actingForKind") == "party" && run.Str("actingForTable") != "" {
		party = &orchestration.PartyRef{Table: run.Str("actingForTable"), Key: run.Str("actingFor")}
	}
	if party == nil {
		return problem(400, "invalid_argument", "the run acts for no party; name one", ""), nil
	}
	subject, _ := args["subject"].(string)
	channel := orchestration.TextOf(args["channel"])
	body := orchestration.TextOf(args["body"])
	egressParams := map[string]any{"party": map[string]any{"table": party.Table, "key": party.Key}, "channel": channel, "body": body}
	if subject != "" {
		egressParams["subject"] = subject
	}
	ifcEgress, err := a.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:      "message_party",
		OperationClass: MessageParty,
		Params:         egressParams,
	})
	if err != nil {
		return CallOutcome{}, err
	}
	if !ifcEgress.Allowed {
		if err := a.record(ctx, runID, "message_party", args, ifcEgress.Code, nil); err != nil {
			return CallOutcome{}, err
		}
		return problem(ifcEgress.Status, ifcEgress.Code, ifcEgress.Detail, ifcEgress.Approval), nil
	}
	// The send's own approval hook is this run's policy (ApproveSend), so
	// the call is not gated twice.
	sent, err := a.inboundOf().Send(ctx, inbound.SendInput{As: principal.Principal, Party: *party, Channel: channel, Body: body, Subject: subject, About: targetsOf(run)})
	if err != nil {
		var refusal *inbound.Error
		if errors.As(err, &refusal) {
			if err := a.record(ctx, runID, "message_party", args, "refused", nil); err != nil {
				return CallOutcome{}, err
			}
			return problem(403, "refused", refusal.Error(), ""), nil
		}
		return CallOutcome{}, err
	}
	if sent.Outcome == inbound.AwaitingApproval && sent.Message != "" {
		params := map[string]any{"party": map[string]any{"table": party.Table, "key": party.Key}, "channel": channel, "body": body}
		if subject != "" {
			params["subject"] = subject
		}
		hash := ParamsHash("send_message", params)
		open, err := orchestration.FindOne(ctx, a.host, a.approvals.Where().Eq("run", runID).Eq("operation", "send_message").Eq("paramsHash", hash).Eq("state", "pending"), "")
		if err != nil {
			return CallOutcome{}, err
		}
		if open != nil {
			if _, err := orchestration.UpdateID(ctx, a.host, a.approvals, open.Str("id"), map[string]any{"holds": sent.Message}); err != nil {
				return CallOutcome{}, err
			}
		}
	}
	counts := map[string]int64{}
	if sent.Outcome == inbound.Sent {
		counts["messagesSent"] = 1
	}
	if err := a.record(ctx, runID, "message_party", args, sent.Outcome, counts); err != nil {
		return CallOutcome{}, err
	}
	switch sent.Outcome {
	case inbound.Refused:
		return problem(403, inbound.Refused, orDefault(sent.Detail, sent.Outcome), ""), nil
	case inbound.Failed:
		return problem(502, inbound.Failed, orDefault(sent.Detail, sent.Outcome), ""), nil
	}
	return CallOutcome{Result: sent}, nil
}

func orDefault(s, or string) string {
	if s == "" {
		return or
	}
	return s
}

func (a *Agents) askPrincipal(ctx context.Context, principal RunPrincipal, run orchestration.Row, args map[string]any) (CallOutcome, error) {
	runID := run.Str("id")
	row := rowrefs.RowRef{Table: orchestration.TextOf(args["table"]), Key: orchestration.TextOf(args["key"])}
	inScope := false
	for _, t := range targetsOf(run) {
		if t.Table == row.Table && (t.Key == row.Key || orchestration.SameUUID(t.Key, row.Key)) {
			inScope = true
		}
	}
	if !inScope {
		if err := a.record(ctx, runID, "ask_principal", args, "forbidden", nil); err != nil {
			return CallOutcome{}, err
		}
		return problem(403, "forbidden", "a run asks only in the thread of one of its target rows", ""), nil
	}
	// Posting in a thread is an internal write: an entered sender's run
	// asks first (D183).
	askEgressIn := CheckEgressInput{
		Operation:      "ask_principal",
		OperationClass: InternalWrite,
		Params:         args,
	}
	if rec, found, err := a.host.Record(a.host.System(ctx), row.Table, row.Key); err == nil && found && rec != nil {
		askEgressIn.DestinationTable = row.Table
		askEgressIn.DestinationRow = rec
	}
	ifcEgress, err := a.CheckEgress(ctx, principal, askEgressIn)
	if err != nil {
		return CallOutcome{}, err
	}
	if !ifcEgress.Allowed {
		if err := a.record(ctx, runID, "ask_principal", args, ifcEgress.Code, nil); err != nil {
			return CallOutcome{}, err
		}
		return problem(ifcEgress.Status, ifcEgress.Code, ifcEgress.Detail, ifcEgress.Approval), nil
	}
	gated, err := a.Gate(ctx, principal, "ask_principal", args, GateOptions{Class: InternalWrite})
	if err != nil {
		return CallOutcome{}, err
	}
	if !gated.Run {
		if err := a.record(ctx, runID, "ask_principal", args, gated.Code, nil); err != nil {
			return CallOutcome{}, err
		}
		return problem(gated.Status, gated.Code, gated.Detail, gated.Approval), nil
	}
	question := orchestration.TextOf(args["question"])
	asked, _ := args["principal"].(string)
	var message string
	if err := a.acting(ctx, principal, run, func(ctx context.Context, h orchestration.Host) error {
		var err error
		message, err = a.thread().Post(ctx, h, row, question, asked)
		return err
	}); err != nil {
		status := a.statusOf(err)
		if err := a.record(ctx, runID, "ask_principal", args, fmt.Sprintf("failed %d", status), nil); err != nil {
			return CallOutcome{}, err
		}
		return problem(status, codeOf(status), a.redactText(err.Error()), ""), nil
	}
	delay := int64(a.opts.AskSeconds)
	if d, ok := args["deadlineSeconds"]; ok && d != nil {
		delay = orchestration.IntOf(d)
	}
	if err := a.enqueue(ctx, a.host, Request{Step: "followUp", Run: runID, Ask: &AskDeadline{Table: row.Table, Key: row.Key, Message: message, Question: question}}, secondsOf(delay)); err != nil {
		return CallOutcome{}, err
	}
	if err := a.record(ctx, runID, "ask_principal", args, "asked", map[string]int64{"messagesSent": 1}); err != nil {
		return CallOutcome{}, err
	}
	return CallOutcome{Result: map[string]any{"asked": true, "message": message, "deadlineSeconds": delay}}, nil
}

// thread is how a principal is asked: the app's, or the row's Comments.
func (a *Agents) thread() AskThread {
	if a.opts.Thread != nil {
		return a.opts.Thread
	}
	return commentsThread{a: a}
}

// commentsThread asks in a row's Comments, through the core's post and
// listMessages of the row's table.
type commentsThread struct{ a *Agents }

func (t commentsThread) Post(ctx context.Context, h orchestration.Host, row rowrefs.RowRef, question, principal string) (string, error) {
	use, ok := h.Orchestration().UseOf(row.Table, "comments")
	if !ok {
		return "", refuse(400, "no_thread", "%s keeps no Comments to ask in", row.Table)
	}
	params := map[string]any{"body": question}
	if principal != "" {
		params["mentions"] = []string{principal}
	}
	data, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	raw, err := h.Operation(ctx, row.Table, row.Key, use, "post", data)
	if err != nil {
		return "", err
	}
	var posted struct {
		ID      json.Number `json:"id"`
		Message json.Number `json:"message"`
	}
	if err := json.Unmarshal(raw, &posted); err != nil {
		return "", err
	}
	if posted.ID != "" {
		return posted.ID.String(), nil
	}
	return posted.Message.String(), nil
}

func (t commentsThread) Answered(ctx context.Context, h orchestration.Host, row rowrefs.RowRef, message, run string) (bool, error) {
	use, ok := h.Orchestration().UseOf(row.Table, "comments")
	if !ok {
		return false, nil
	}
	thread, err := strconv.ParseInt(message, 10, 64)
	if err != nil {
		return false, nil
	}
	data, err := json.Marshal(map[string]any{"thread": thread, "limit": 100})
	if err != nil {
		return false, err
	}
	raw, err := h.Operation(ctx, row.Table, row.Key, use, "listMessages", data)
	if err != nil {
		return false, err
	}
	var listed struct {
		Items []struct {
			ID     int64  `json:"id"`
			Author string `json:"author"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		return false, err
	}
	for _, m := range listed.Items {
		if m.ID != thread && !orchestration.SameUUID(m.Author, run) {
			return true, nil
		}
	}
	return false, nil
}
