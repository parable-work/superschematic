package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// MemoryStore returns the configured durable agent memory store (nil if none).
func (a *Agents) MemoryStore() MemoryStore { return a.memoryStore }

func (a *Agents) memoryScopeOf(run orchestration.Row, principal RunPrincipal) MemoryScope {
	inMap := run.Object("input")
	var scopeKey string
	if a.opts.Memory != nil && a.opts.Memory.ScopeKey != nil {
		scopeKey = a.opts.Memory.ScopeKey(run, principal)
	}
	if scopeKey == "" && inMap != nil {
		scopeKey = orchestration.TextOf(inMap["scopeKey"])
	}
	if scopeKey == "" {
		scopeKey = "global"
	}
	return MemoryScope{AgentID: run.Str("agent"), ScopeKey: scopeKey}
}

func (a *Agents) memoryLimitsOf(definition orchestration.Row) MemorySizeLimits {
	limits := definition.Object("limits")
	out := MemorySizeLimits{CoreMaxBytes: DefaultCoreMaxBytes, ColdMaxBytes: DefaultColdMaxBytes}
	if a.opts.Memory != nil {
		if a.opts.Memory.CoreMaxBytes > 0 {
			out.CoreMaxBytes = a.opts.Memory.CoreMaxBytes
		}
		if a.opts.Memory.ColdMaxBytes > 0 {
			out.ColdMaxBytes = a.opts.Memory.ColdMaxBytes
		}
	}
	if v, ok := limits["coreMaxBytes"]; ok && v != nil {
		if n := int(orchestration.IntOf(v)); n > 0 {
			out.CoreMaxBytes = n
		}
	}
	if v, ok := limits["coldMaxBytes"]; ok && v != nil {
		if n := int(orchestration.IntOf(v)); n > 0 {
			out.ColdMaxBytes = n
		}
	}
	return out
}

func replyToolNamesOf(definition orchestration.Row) map[string]bool {
	limits := definition.Object("limits")
	out := map[string]bool{}
	if raw, ok := limits["replyToolNames"].([]any); ok && len(raw) > 0 {
		for _, v := range raw {
			if name := strings.TrimSpace(orchestration.TextOf(v)); name != "" {
				out[name] = true
			}
		}
	}
	if len(out) == 0 {
		for _, name := range DefaultReplyToolNames {
			out[name] = true
		}
	}
	return out
}

func replyToolListOf(definition orchestration.Row) []string {
	limits := definition.Object("limits")
	var out []string
	if raw, ok := limits["replyToolNames"].([]any); ok && len(raw) > 0 {
		for _, v := range raw {
			if name := strings.TrimSpace(orchestration.TextOf(v)); name != "" {
				out = append(out, name)
			}
		}
	}
	if len(out) == 0 {
		return DefaultReplyToolNames
	}
	return out
}

func (a *Agents) registerMemoryTools(set *ToolSet, principal RunPrincipal, run orchestration.Row, definition orchestration.Row) {
	runID := run.Str("id")
	scope := a.memoryScopeOf(run, principal)
	memLimits := a.memoryLimitsOf(definition)

	checkFence := func(ctx context.Context, slug string) *Error {
		if slug != "core" {
			return nil
		}
		cur, err := a.run(ctx, a.host, runID, "input")
		if err != nil || cur == nil {
			return nil
		}
		if orchestration.TextOf(cur.Object("input")["_memoryWriteFence"]) == MemoryFenceCoreUnavailable {
			return &Error{
				Status:  409,
				Code:    "core_memory_unavailable",
				Message: "core memory hydration failed for this run; overwriting core is fenced to prevent data loss",
			}
		}
		return nil
	}

	wrap := func(name, class, mode string, fn func(ctx context.Context, args map[string]any) (any, error)) func(context.Context, map[string]any) (CallOutcome, error) {
		return func(ctx context.Context, args map[string]any) (CallOutcome, error) {
			gated, err := a.Gate(ctx, principal, name, args, GateOptions{Class: class, Mode: mode})
			if err != nil {
				return CallOutcome{}, err
			}
			if !gated.Run {
				_ = a.record(ctx, runID, name, args, gated.Code, nil)
				return problem(gated.Status, gated.Code, gated.Detail, gated.Approval), nil
			}
			res, err := fn(ctx, args)
			if err != nil {
				var ae *Error
				if errors.As(err, &ae) {
					_ = a.record(ctx, runID, name, args, fmt.Sprintf("failed %d", ae.Status), nil)
					return problem(ae.Status, ae.Code, a.redactText(ae.Message), ""), nil
				}
				_ = a.record(ctx, runID, name, args, "failed 500", nil)
				return problem(500, "memory_error", a.redactText(err.Error()), ""), nil
			}
			_ = a.record(ctx, runID, name, args, "done", map[string]int64{counter(class): 1})
			return CallOutcome{Result: res}, nil
		}
	}

	if allowed(definition, "memory_list") {
		set.add(MCPTool{
			Name:        "memory_list",
			Description: "Lists available durable memory slugs (metadata only: slug, tier, bytes, version, updatedAt, source).",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
			Annotations: map[string]any{"readOnlyHint": true},
		}, wrap("memory_list", Read, "", func(ctx context.Context, _ map[string]any) (any, error) {
			entries, err := a.memoryStore.ListIndex(ctx, scope)
			if err != nil {
				return nil, err
			}
			return map[string]any{"entries": entries}, nil
		}))
	}

	if allowed(definition, "memory_get") {
		set.add(MCPTool{
			Name:        "memory_get",
			Description: "Reads a durable memory entry by slug, returning its body and optimistic _version.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"slug"},
				"properties": map[string]any{
					"slug": map[string]any{"type": "string", "description": "Memory slug (e.g. \"core\" or \"billing/refund-rules\")."},
				},
			},
			Annotations: map[string]any{"readOnlyHint": true},
		}, wrap("memory_get", Read, "", func(ctx context.Context, args map[string]any) (any, error) {
			slug, err := ValidateMemorySlug(orchestration.TextOf(args["slug"]))
			if err != nil {
				return nil, err
			}
			rec, err := a.memoryStore.Get(ctx, scope, slug)
			if err != nil {
				return nil, err
			}
			if rec == nil {
				return nil, &Error{Status: 404, Code: "memory_not_found", Message: fmt.Sprintf("memory slug %q not found", slug)}
			}
			return rec, nil
		}))
	}

	if allowed(definition, "memory_set") {
		set.add(MCPTool{
			Name:        "memory_set",
			Description: "Creates or updates a durable memory entry. Pass expectedVersion to guard against concurrent edits. Core memory defaults to a 65,535-byte limit.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"slug", "body"},
				"properties": map[string]any{
					"slug":            map[string]any{"type": "string", "description": "Memory slug (\"core\" or hierarchical cold slug like \"billing/refund-rules\")."},
					"body":            map[string]any{"type": "string", "description": "Full Markdown/text content."},
					"tier":            map[string]any{"type": "string", "enum": []string{"core", "cold"}},
					"source":          map[string]any{"type": "string", "description": "Optional provenance URI, row ref, or run ID."},
					"expectedVersion": map[string]any{"type": "integer", "description": "Optional optimistic concurrency _version check (0 for create-only)."},
				},
			},
		}, wrap("memory_set", InternalWrite, "", func(ctx context.Context, args map[string]any) (any, error) {
			slug, err := ValidateMemorySlug(orchestration.TextOf(args["slug"]))
			if err != nil {
				return nil, err
			}
			if fenceErr := checkFence(ctx, slug); fenceErr != nil {
				return nil, fenceErr
			}
			var expected *int64
			if v, ok := args["expectedVersion"]; ok && v != nil {
				ev := orchestration.IntOf(v)
				expected = &ev
			}
			src := orchestration.TextOf(args["source"])
			if src == "" {
				src = "run:" + runID
			}
			rec, err := a.memoryStore.Set(ctx, scope, MemorySetInput{
				Slug:            slug,
				Body:            orchestration.TextOf(args["body"]),
				Tier:            orchestration.TextOf(args["tier"]),
				Source:          src,
				UpdatedByRunID:  runID,
				ExpectedVersion: expected,
			}, memLimits)
			if err != nil {
				return nil, err
			}
			return map[string]any{"slug": rec.Slug, "tier": rec.Tier, "_version": rec.Version, "bytes": len(rec.Body), "updatedAt": rec.UpdatedAt}, nil
		}))
	}

	if allowed(definition, "memory_patch") {
		set.add(MCPTool{
			Name:        "memory_patch",
			Description: "Applies a targeted text replacement to an existing durable memory entry with optimistic _version CAS.",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"slug", "find", "replace"},
				"properties": map[string]any{
					"slug":            map[string]any{"type": "string"},
					"find":            map[string]any{"type": "string", "description": "Exact substring to replace."},
					"replace":         map[string]any{"type": "string", "description": "Replacement text."},
					"source":          map[string]any{"type": "string"},
					"expectedVersion": map[string]any{"type": "integer"},
				},
			},
		}, wrap("memory_patch", InternalWrite, "", func(ctx context.Context, args map[string]any) (any, error) {
			slug, err := ValidateMemorySlug(orchestration.TextOf(args["slug"]))
			if err != nil {
				return nil, err
			}
			if fenceErr := checkFence(ctx, slug); fenceErr != nil {
				return nil, fenceErr
			}
			cur, err := a.memoryStore.Get(ctx, scope, slug)
			if err != nil {
				return nil, err
			}
			if cur == nil {
				return nil, &Error{Status: 404, Code: "memory_not_found", Message: fmt.Sprintf("memory slug %q not found", slug)}
			}
			ev := cur.Version
			if v, ok := args["expectedVersion"]; ok && v != nil {
				ev = orchestration.IntOf(v)
			}
			if ev != cur.Version {
				return nil, &Error{Status: 409, Code: "version_conflict", Message: fmt.Sprintf("memory %q version conflict: expected _version=%d, actual _version=%d", slug, ev, cur.Version)}
			}
			find := orchestration.TextOf(args["find"])
			replace := orchestration.TextOf(args["replace"])
			if find == "" || !strings.Contains(cur.Body, find) {
				return nil, &Error{Status: 422, Code: "memory_patch_not_found", Message: fmt.Sprintf("substring not found in memory %q", slug)}
			}
			nextBody := strings.Replace(cur.Body, find, replace, 1)
			src := orchestration.TextOf(args["source"])
			if src == "" {
				src = "run:" + runID
			}
			rec, err := a.memoryStore.Set(ctx, scope, MemorySetInput{
				Slug:            slug,
				Body:            nextBody,
				Tier:            cur.Tier,
				Source:          src,
				UpdatedByRunID:  runID,
				ExpectedVersion: &ev,
			}, memLimits)
			if err != nil {
				return nil, err
			}
			return map[string]any{"slug": rec.Slug, "tier": rec.Tier, "_version": rec.Version, "bytes": len(rec.Body), "updatedAt": rec.UpdatedAt}, nil
		}))
	}

	if allowed(definition, "memory_delete") {
		set.add(MCPTool{
			Name:        "memory_delete",
			Description: "Soft-deletes a durable memory entry (defaults to \"ask\" autonomy unless overridden by policy).",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"slug"},
				"properties": map[string]any{
					"slug":            map[string]any{"type": "string"},
					"expectedVersion": map[string]any{"type": "integer"},
				},
			},
		}, wrap("memory_delete", InternalWrite, Ask, func(ctx context.Context, args map[string]any) (any, error) {
			slug, err := ValidateMemorySlug(orchestration.TextOf(args["slug"]))
			if err != nil {
				return nil, err
			}
			if fenceErr := checkFence(ctx, slug); fenceErr != nil {
				return nil, fenceErr
			}
			var expected *int64
			if v, ok := args["expectedVersion"]; ok && v != nil {
				ev := orchestration.IntOf(v)
				expected = &ev
			}
			deleted, err := a.memoryStore.Delete(ctx, scope, slug, expected, runID)
			if err != nil {
				return nil, err
			}
			res := map[string]any{"slug": slug, "deleted": deleted}
			if deleted && slug != "core" {
				if core, err := a.memoryStore.Get(ctx, scope, "core"); err == nil && core != nil {
					if warnings := FindBrokenCoreLinks(core.Body, slug); len(warnings) > 0 {
						res["warnings"] = warnings
					}
				}
			}
			return res, nil
		}))
	}
}

// ActivityQueryOptions controls GET /api/agents/runs/{id}/activity filtering and pagination.
type ActivityQueryOptions struct {
	IncludeSuppressed bool
	Raw               bool
	Limit             int
	Before            string
}

// Activity projects a run's semantic activity feed while enforcing viewer @audience permissions (#943).
func (a *Agents) Activity(ctx context.Context, principal orchestration.Principal, runID string, opts ActivityQueryOptions) (ProjectRunActivityResult, error) {
	if principal.Kind == "agent" {
		return ProjectRunActivityResult{}, &Error{Status: 403, Code: "forbidden", Message: "an agent run may not read run activity feeds"}
	}
	run, err := a.run(ctx, a.host, runID, a.runHeadFields...)
	if err != nil {
		return ProjectRunActivityResult{}, err
	}
	if run == nil {
		return ProjectRunActivityResult{}, &Error{Status: 404, Code: "not_found", Message: fmt.Sprintf("run %s not found", runID)}
	}

	hasAdmin := false
	for _, perm := range []string{PermissionApprove, PermissionDefine, PermissionPause, PermissionAutonomy, PermissionBudgets} {
		if a.holdsPermission(principal.Permissions, perm) {
			hasAdmin = true
			break
		}
	}
	isRequester := run.Str("requestedBy") != "" && run.Str("requestedBy") == principal.Subject

	// Resolve target labels strictly as the viewing principal (never asSystem) so restricted titles never leak (#943).
	resolvedLabels := map[string]*string{}
	if a.opts.Activity != nil && a.opts.Activity.SchemaDisplay != nil {
		for k, v := range a.opts.Activity.SchemaDisplay.ResolvedLabels {
			resolvedLabels[k] = v
		}
	}
	canViewTarget := false
	viewerCtx := a.host.As(ctx, principal.Principal)
	for _, t := range targetsOf(run) {
		if t.Table == "" || t.Key == "" {
			continue
		}
		refKey := t.Table + ":" + t.Key
		if a.opts.Activity != nil && a.opts.Activity.ResolveTarget != nil {
			if lbl, ok := a.opts.Activity.ResolveTarget(viewerCtx, principal, t.Table, t.Key); ok {
				canViewTarget = true
				cp := lbl
				resolvedLabels[refKey] = &cp
			} else {
				resolvedLabels[refKey] = nil
			}
			continue
		}
		rec, found, rerr := a.host.Record(viewerCtx, t.Table, t.Key)
		if rerr == nil && found && rec != nil {
			canViewTarget = true
			lbl := orchestration.TextOf(rec["title"])
			if lbl == "" {
				lbl = orchestration.TextOf(rec["name"])
			}
			if lbl == "" {
				lbl = fmt.Sprintf("%s #%s", t.Table, t.Key)
			}
			resolvedLabels[refKey] = &lbl
		} else {
			resolvedLabels[refKey] = nil
		}
	}

	if !hasAdmin && !isRequester && !canViewTarget {
		return ProjectRunActivityResult{}, &Error{Status: 403, Code: "forbidden", Message: "not authorized to inspect this run activity"}
	}

	entries, err := a.Transcript(ctx, runID)
	if err != nil {
		return ProjectRunActivityResult{}, err
	}
	apprRows, err := orchestration.Find(ctx, a.host, a.approvals.Where().Eq("run", runID), "", 200)
	if err != nil {
		return ProjectRunActivityResult{}, err
	}
	approvals := make([]ActivityApprovalRow, 0, len(apprRows))
	for _, r := range apprRows {
		approvals = append(approvals, ActivityApprovalRow{
			ID:             r.Str("id"),
			Operation:      r.Str("operation"),
			OperationClass: r.Str("operationClass"),
			Params:         r["params"],
			Summary:        r.Str("summary"),
			State:          r.Str("state"),
			RequestedAt:    r.Str("requestedAt"),
			DecidedBy:      r.Str("decidedBy"),
			DecidedVia:     r.Str("decidedVia"),
			DecidedAt:      r.Str("decidedAt"),
		})
	}

	display := &ActivitySchemaDisplay{ResolvedLabels: resolvedLabels}
	if a.opts.Activity != nil && a.opts.Activity.SchemaDisplay != nil {
		display.Operations = a.opts.Activity.SchemaDisplay.Operations
		display.Tables = a.opts.Activity.SchemaDisplay.Tables
	}
	var vfsMetrics *ActivityVfsMetrics
	if a.opts.Activity != nil && a.opts.Activity.VfsMetricsOf != nil {
		vfsMetrics = a.opts.Activity.VfsMetricsOf(runID)
	}
	inMap := run.Object("input")
	waitingFor := ""
	if cp, ok := inMap["_checkpoint"].(map[string]any); ok {
		waitingFor, _ = cp["waitingFor"].(string)
	}

	return ProjectRunActivity(ProjectRunActivityInput{
		Run: ActivityRunRecord{
			ID:         run.Str("id"),
			Status:     run.Str("status"),
			Outcome:    run.Str("outcome"),
			Detail:     run.Str("detail"),
			AgentName:  run.Str("agentName"),
			WaitingFor: waitingFor,
			Input:      inMap,
			CreatedAt:  run.Str("createdAt"),
			StartedAt:  run.Str("startedAt"),
			EndedAt:    run.Str("endedAt"),
		},
		Transcript:        entries,
		Approvals:         approvals,
		VfsMetrics:        vfsMetrics,
		SchemaDisplay:     display,
		IncludeSuppressed: opts.IncludeSuppressed,
		Raw:               opts.Raw,
		Limit:             opts.Limit,
		Before:            opts.Before,
		RedactText:        func(s string) string { return a.redactText(s) },
		Now:               a.now(),
	}), nil
}

func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return []byte(strings.TrimSuffix(buf.String(), "\n")), nil
}

func writeActivitySSE(w http.ResponseWriter, res ProjectRunActivityResult) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	flusher, _ := w.(http.Flusher)
	for _, item := range res.Items {
		if data, err := marshalJSONNoEscape(item); err == nil {
			_, _ = fmt.Fprintf(w, "event: upsert\ndata: %s\n\n", string(data))
		}
	}
	if data, err := marshalJSONNoEscape(res.LiveState); err == nil {
		_, _ = fmt.Fprintf(w, "event: state\ndata: %s\n\n", string(data))
	}
	if flusher != nil {
		flusher.Flush()
	}
}
