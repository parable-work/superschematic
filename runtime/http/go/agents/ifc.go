package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/ifc"
	"github.com/parable-work/superschematic/runtime/http/go/notify"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// IFCAccessLogEntry is emitted to IFCOptions.OnAccessLog when an IFC block,
// declassification, or audit event occurs (#924).
type IFCAccessLogEntry struct {
	Kind       string
	Principal  string
	ActingFor  string
	Operation  string
	TargetType string
	TargetID   string
}

// IFCOptions configures information-flow control (IFC) on Agents (#924).
type IFCOptions struct {
	// Policies lists ordered @classificationPolicy definitions.
	Policies []ifc.ClassificationPolicy
	// Tables maps table type names to their @classification binding.
	Tables map[string]ifc.TableClassification
	// DefaultMode is used when an agent definition's ifcMode is empty ("ask-declassify" by default).
	DefaultMode string
	// Universe resolves the tenant/universe name for a run ("default" when nil or empty).
	Universe func(run orchestration.Row) string
	// ExpandTeams expands @team IDs freshly on every read/egress (no caching; fail-closed on error).
	ExpandTeams func(ctx context.Context, principalIDs []string) ([]string, error)
	// ApproverCandidates supplies candidate principals and clearances for declassification routing.
	ApproverCandidates func(ctx context.Context, run orchestration.Row, flow ifc.FlowStateSnapshot) ([]ifc.ApproverCandidate, error)
	// PrincipalClearances resolves a deciding principal's clearances for approval enforcement.
	PrincipalClearances func(ctx context.Context, principal orchestration.Principal) (map[string]int, error)
	// PermitsConfidentialReads reports whether an agent definition permits reading confidential rows.
	PermitsConfidentialReads func(definition orchestration.Row) bool
	// OnAccessLog records IFC access log events (ifcEgressBlock, ifcDeclassify, ifcAudit).
	OnAccessLog func(ctx context.Context, entry IFCAccessLogEntry)
}

// ObserveRowOptions customizes ObserveRow label extraction.
type ObserveRowOptions struct {
	OwnerField                 string
	KeyField                   string
	Field                      string
	Kind                       string
	RevealAuthorizedPrincipals []string
}

// CheckEgressInput describes an outbound write, comment, notification, or message_party egress.
type CheckEgressInput struct {
	Operation        string
	OperationClass   string
	Params           map[string]any
	Destination      *ifc.Label
	DestinationTable string
	DestinationRow   map[string]any
	OwnerField       string
	Summary          string
}

// EgressOutcome is the result of CheckEgress.
type EgressOutcome struct {
	Allowed          bool
	Mode             string
	Status           int
	Code             string
	Detail           string
	Approval         string
	Error            *ifc.EgressError
	AuditedError     *ifc.EgressError
	Declassification *ifc.DeclassificationMetadata
}

// PrepareNewRowOptions controls new-row audience/classification hardening for tainted runs.
type PrepareNewRowOptions struct {
	HasAudience  bool
	OwnerField   string
	AutoRestrict *bool
}

func (a *Agents) ifcUniverseOf(run orchestration.Row) string {
	if a.opts.IFC != nil && a.opts.IFC.Universe != nil {
		if u := strings.TrimSpace(a.opts.IFC.Universe(run)); u != "" {
			return u
		}
	}
	if u := strings.TrimSpace(run.Str("tenantId")); u != "" {
		return u
	}
	return ifc.DefaultUniverse
}

func (a *Agents) ifcModeOf(definition orchestration.Row) string {
	if definition != nil {
		switch m := definition.Str("ifcMode"); m {
		case ifc.ModeEnforce, ifc.ModeAskDeclassify, ifc.ModeAuditOnly:
			return m
		}
	}
	if a.opts.IFC != nil {
		switch a.opts.IFC.DefaultMode {
		case ifc.ModeEnforce, ifc.ModeAskDeclassify, ifc.ModeAuditOnly:
			return a.opts.IFC.DefaultMode
		}
	}
	return ifc.ModeAskDeclassify
}

func (a *Agents) logIFCAccess(ctx context.Context, kind string, run orchestration.Row, operation, targetType, targetID string) {
	if a.opts.IFC == nil || a.opts.IFC.OnAccessLog == nil {
		return
	}
	a.opts.IFC.OnAccessLog(ctx, IFCAccessLogEntry{
		Kind:       kind,
		Principal:  run.Str("id"),
		ActingFor:  run.Str("actingFor"),
		Operation:  operation,
		TargetType: targetType,
		TargetID:   targetID,
	})
}

func (a *Agents) expandPrincipalsFresh(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	if a.opts.IFC != nil && a.opts.IFC.ExpandTeams != nil {
		expanded, err := a.opts.IFC.ExpandTeams(ctx, ids)
		if err != nil {
			return nil, refuse(403, "team_expansion_failed", "fail-closed: team membership expansion failed: %v", err)
		}
		return ifc.Only(expanded...).Principals, nil
	}
	return ifc.Only(ids...).Principals, nil
}

func parseAudienceSlice(raw any) ([]string, bool, error) {
	if raw == nil {
		return nil, false, nil
	}
	switch v := raw.(type) {
	case []string:
		return v, true, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			out = append(out, orchestration.TextOf(item))
		}
		return out, true, nil
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || trimmed == "null" {
			return nil, false, nil
		}
		var out []string
		if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
			return nil, false, refuse(403, "invalid_audience", "fail-closed: malformed effectiveAudience JSON: %v", err)
		}
		return out, true, nil
	default:
		return nil, false, refuse(403, "invalid_audience", "fail-closed: unsupported audience list type %T", raw)
	}
}

func (a *Agents) resolveRowLabel(ctx context.Context, universe, table string, row map[string]any, ownerField string, revealPrincipals []string) (ifc.Label, error) {
	readers := ifc.Everyone()
	if raw, hasEff := row["effectiveAudience"]; hasEff {
		list, restricted, err := parseAudienceSlice(raw)
		if err != nil {
			return ifc.Label{}, err
		}
		// The members' id is every signed-in member, as a null is everyone on
		// a table without it (#1360): no team, so never expanded as one.
		if restricted && !slices.ContainsFunc(list, access.IsMembersID) {
			expanded, err := a.expandPrincipalsFresh(ctx, list)
			if err != nil {
				return ifc.Label{}, err
			}
			readers = ifc.Only(expanded...)
		}
	} else if aud, ok := row["audience"].(string); ok && aud != "" {
		switch aud {
		case "everyone", "public":
			readers = ifc.Everyone()
		case "private":
			ownerKey := ownerField
			if ownerKey == "" {
				if _, ok := row["ownerId"]; ok {
					ownerKey = "ownerId"
				} else {
					ownerKey = "createdBy"
				}
			}
			owner := strings.TrimSpace(orchestration.TextOf(row[ownerKey]))
			if owner == "" {
				return ifc.Label{}, refuse(403, "missing_owner", "fail-closed: private row is missing owner field %q", ownerKey)
			}
			expanded, err := a.expandPrincipalsFresh(ctx, []string{owner})
			if err != nil {
				return ifc.Label{}, err
			}
			readers = ifc.Only(expanded...)
		case "named":
			named, _, err := parseAudienceSlice(row["audienceNamed"])
			if err != nil {
				return ifc.Label{}, err
			}
			ownerKey := ownerField
			if ownerKey == "" {
				if _, ok := row["ownerId"]; ok {
					ownerKey = "ownerId"
				} else {
					ownerKey = "createdBy"
				}
			}
			if owner := strings.TrimSpace(orchestration.TextOf(row[ownerKey])); owner != "" {
				named = append(named, owner)
			}
			expanded, err := a.expandPrincipalsFresh(ctx, named)
			if err != nil {
				return ifc.Label{}, err
			}
			readers = ifc.Only(expanded...)
		default:
			return ifc.Label{}, refuse(403, "unresolved_audience", "fail-closed: audience %q requires resolved effectiveAudience", aud)
		}
	}

	if revealPrincipals != nil {
		expanded, err := a.expandPrincipalsFresh(ctx, revealPrincipals)
		if err != nil {
			return ifc.Label{}, err
		}
		readers = readers.Join(ifc.Only(expanded...))
	}

	clearances := map[string]int{}
	if a.opts.IFC != nil {
		if cls, ok := a.opts.IFC.Tables[table]; ok {
			if a.ifcPolicies == nil {
				return ifc.Label{}, refuse(403, "unknown_policy", "fail-closed: missing PolicyRegistry for policy %q", cls.Policy)
			}
			rawLevel := cls.Level
			if rawLevel == "" && cls.Field != "" {
				rawLevel = strings.TrimSpace(orchestration.TextOf(row[cls.Field]))
			}
			if rawLevel == "" {
				return ifc.Label{}, refuse(403, "missing_classification", "fail-closed: classified row %s is missing level for policy %q", table, cls.Policy)
			}
			idx, err := a.ifcPolicies.ResolveLevel(cls.Policy, rawLevel)
			if err != nil {
				return ifc.Label{}, refuse(403, "unknown_level", "fail-closed: %v", err)
			}
			if idx > 0 {
				clearances[cls.Policy] = idx
			}
		}
	}
	return ifc.Label{Universe: universe, Readers: readers, Clearances: clearances}, nil
}

// FlowStateOf returns the persisted IFC FlowState snapshot of runID.
func (a *Agents) FlowStateOf(ctx context.Context, runID string) (ifc.FlowStateSnapshot, error) {
	run, err := a.run(ctx, a.host, runID)
	if err != nil {
		return ifc.FlowStateSnapshot{}, err
	}
	if run == nil {
		return ifc.FlowStateSnapshot{}, refuse(404, "not_found", "no such run")
	}
	flow, err := ifc.ParseSnapshot(run["ifcFlowState"])
	if err != nil {
		return ifc.FlowStateSnapshot{}, err
	}
	return flow.ToSnapshot(), nil
}

// ObserveRead monotonically observes label on the run and durably persists
// AgentRun.ifcFlowState before returning.
func (a *Agents) ObserveRead(ctx context.Context, principal RunPrincipal, label ifc.Label, source *ifc.SourceRef) (ifc.FlowStateSnapshot, error) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return ifc.FlowStateSnapshot{}, err
	}
	runID := run.Str("id")
	var snap ifc.FlowStateSnapshot
	err = a.inTransaction(ctx, func(h orchestration.Host) error {
		current, err := a.run(ctx, h, runID)
		if err != nil {
			return err
		}
		if current == nil {
			current = run
		}
		flow, err := ifc.ParseSnapshot(current["ifcFlowState"])
		if err != nil {
			return refuse(403, "invalid_snapshot", "%v", err)
		}
		if egressErr := flow.Observe(label, source); egressErr != nil {
			if a.runs.Has("ifcEgressBlocks") {
				_ = a.write(a.self(ctx), h, a.runs, runID, map[string]any{"ifcEgressBlocks": current.Int("ifcEgressBlocks") + 1})
			}
			srcTable, srcKey := "", ""
			if source != nil {
				srcTable, srcKey = source.Table, source.Key
			}
			a.logIFCAccess(ctx, "ifcEgressBlock", current, "ifc.observe", srcTable, srcKey)
			return refuse(403, egressErr.Code, "%s", egressErr.Error())
		}
		snap = flow.ToSnapshot()
		if a.runs.Has("ifcFlowState") {
			raw, err := json.Marshal(snap)
			if err != nil {
				return err
			}
			if err := a.write(a.self(ctx), h, a.runs, runID, map[string]any{"ifcFlowState": json.RawMessage(raw)}); err != nil {
				return err
			}
		}
		return nil
	})
	return snap, err
}

// ObserveRow resolves row's @audience (+ fresh @teamMembers), @classification,
// and optional @decrypted reveal label, monotonically updates and persists FlowState.
func (a *Agents) ObserveRow(ctx context.Context, principal RunPrincipal, table string, row map[string]any, opts ObserveRowOptions) (ifc.FlowStateSnapshot, error) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return ifc.FlowStateSnapshot{}, err
	}
	label, err := a.resolveRowLabel(ctx, a.ifcUniverseOf(run), table, row, opts.OwnerField, opts.RevealAuthorizedPrincipals)
	if err != nil {
		return ifc.FlowStateSnapshot{}, err
	}
	keyField := opts.KeyField
	if keyField == "" {
		keyField = "id"
	}
	var source *ifc.SourceRef
	if key := strings.TrimSpace(orchestration.TextOf(row[keyField])); key != "" {
		kind := opts.Kind
		if kind == "" {
			if opts.RevealAuthorizedPrincipals != nil {
				kind = "reveal"
			} else {
				kind = "row"
			}
		}
		source = &ifc.SourceRef{Table: table, Key: key, Field: opts.Field, Kind: kind}
	}
	return a.ObserveRead(ctx, principal, label, source)
}

// CheckEgress evaluates a write, comment, notification, or message_party call
// against the run's persisted IFC FlowState.
func (a *Agents) CheckEgress(ctx context.Context, principal RunPrincipal, input CheckEgressInput) (EgressOutcome, error) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return EgressOutcome{}, err
	}
	runID := run.Str("id")
	def, err := orchestration.ByID(ctx, a.host, a.definitions, run.Str("agent"))
	if err != nil {
		return EgressOutcome{}, err
	}
	mode := a.ifcModeOf(def)
	flow, err := ifc.ParseSnapshot(run["ifcFlowState"])
	if err != nil {
		return EgressOutcome{}, refuse(403, "invalid_snapshot", "%v", err)
	}
	universe := a.ifcUniverseOf(run)

	var dest ifc.Label
	switch {
	case input.Destination != nil:
		dest = *input.Destination
	case input.DestinationRow != nil:
		resolved, err := a.resolveRowLabel(ctx, universe, input.DestinationTable, input.DestinationRow, input.OwnerField, nil)
		if err != nil {
			var refusal *Error
			if ok := asError(err, &refusal); ok {
				return EgressOutcome{Allowed: false, Mode: mode, Status: refusal.Status, Code: refusal.Code, Detail: refusal.Message}, nil
			}
			return EgressOutcome{}, err
		}
		dest = resolved
	default:
		dest = ifc.PublicLabel(universe)
	}

	egressErr := flow.CheckEgress(dest, a.ifcPolicies)
	if egressErr == nil {
		return EgressOutcome{Allowed: true, Mode: mode}, nil
	}

	detail := egressErr.Error()
	if mode == ifc.ModeAuditOnly {
		a.logIFCAccess(ctx, "ifcAudit", run, input.Operation, input.DestinationTable, "")
		_ = a.appendEntries(ctx, runID, TranscriptEntry{Kind: "note", Content: fmt.Sprintf("IFC audit-only (%s): %s", input.Operation, detail)})
		return EgressOutcome{Allowed: true, Mode: mode, AuditedError: egressErr}, nil
	}
	if mode == ifc.ModeEnforce {
		if a.runs.Has("ifcEgressBlocks") {
			_ = a.write(a.self(ctx), a.host, a.runs, runID, map[string]any{"ifcEgressBlocks": run.Int("ifcEgressBlocks") + 1})
		}
		a.logIFCAccess(ctx, "ifcEgressBlock", run, input.Operation, input.DestinationTable, "")
		return EgressOutcome{
			Allowed: false,
			Mode:    mode,
			Status:  403,
			Code:    egressErr.Code,
			Detail:  detail,
			Error:   egressErr,
		}, nil
	}

	// ask-declassify: SHA-256 parameter-bound AgentApproval routed strictly to
	// principals inside flow.Readers AND holding all required clearances.
	opName := "ifc.declassify:" + input.Operation
	cls := input.OperationClass
	if cls == "" {
		cls = ExternalEgress
	}
	params := input.Params
	if params == nil {
		params = map[string]any{}
	}
	hash := ParamsHash(opName, params)

	open, err := orchestration.Find(ctx, a.host, a.approvals.Where().Eq("run", runID).Eq("operation", opName).In("state", "pending", "approved"), "", 100)
	if err != nil {
		return EgressOutcome{}, err
	}
	var same orchestration.Row
	for _, row := range open {
		if exp := row.Time("expiresAt"); !exp.IsZero() && !exp.After(a.now()) {
			continue
		}
		if row.Str("paramsHash") != hash {
			if _, err := orchestration.UpdateID(ctx, a.host, a.approvals, row.Str("id"), map[string]any{"state": "superseded"}); err != nil {
				return EgressOutcome{}, err
			}
			continue
		}
		same = row
	}
	if same != nil && same.Str("state") == "approved" {
		if _, err := orchestration.UpdateID(ctx, a.host, a.approvals, same.Str("id"), map[string]any{"state": "used", "usedAt": a.now()}); err != nil {
			return EgressOutcome{}, err
		}
		if a.runs.Has("ifcDeclassifications") {
			_ = a.write(a.self(ctx), a.host, a.runs, runID, map[string]any{"ifcDeclassifications": run.Int("ifcDeclassifications") + 1})
		}
		if run.Str("status") == "waiting" {
			if err := a.moveRun(ctx, runID, "running", nil); err != nil {
				return EgressOutcome{}, err
			}
		}
		a.logIFCAccess(ctx, "ifcDeclassify", run, input.Operation, input.DestinationTable, "")
		return EgressOutcome{Allowed: true, Mode: mode, Approval: same.Str("id")}, nil
	}
	denied, err := orchestration.FindOne(ctx, a.host, a.approvals.Where().Eq("run", runID).Eq("operation", opName).Eq("paramsHash", hash).Eq("state", "denied"), "")
	if err != nil {
		return EgressOutcome{}, err
	}
	if denied != nil {
		return EgressOutcome{
			Allowed:  false,
			Mode:     mode,
			Status:   403,
			Code:     "approval_denied",
			Detail:   fmt.Sprintf("%s declassification was denied", input.Operation),
			Approval: denied.Str("id"),
			Error:    egressErr,
		}, nil
	}

	snap := flow.ToSnapshot()
	var candidates []ifc.ApproverCandidate
	if a.opts.IFC != nil && a.opts.IFC.ApproverCandidates != nil {
		candidates, err = a.opts.IFC.ApproverCandidates(ctx, run, snap)
		if err != nil {
			return EgressOutcome{}, err
		}
	} else if !flow.Readers.IsEveryone() {
		for _, p := range flow.Readers.Principals {
			candidates = append(candidates, ifc.ApproverCandidate{Principal: p})
		}
	}
	eligible := flow.EligibleApprovers(candidates)
	meta := &ifc.DeclassificationMetadata{
		ObservedSources:    snap.Sources,
		RequiredReaders:    snap.Readers,
		RequiredClearances: snap.Clearances,
		EligibleApprovers:  eligible,
		Error:              *egressErr,
	}

	approval := same
	if approval == nil {
		perm := PermissionApprove
		if flow.Readers.IsEmpty() {
			perm = PermissionIFCAdmin
		}
		summary := input.Summary
		if summary == "" {
			summary = fmt.Sprintf("%s asks to declassify %s: %s", run.Str("agentName"), input.Operation, detail)
		}
		approval, err = a.askDeclassificationApproval(ctx, run, opName, cls, params, perm, summary, meta)
		if err != nil {
			return EgressOutcome{}, err
		}
	}
	a.logIFCAccess(ctx, "ifcDeclassify", run, input.Operation, input.DestinationTable, "")
	if run.Str("status") == "running" {
		if err := a.moveRun(ctx, runID, "waiting", nil); err != nil {
			return EgressOutcome{}, err
		}
	}
	return EgressOutcome{
		Allowed:          false,
		Mode:             mode,
		Status:           428,
		Code:             "approval_required",
		Detail:           fmt.Sprintf("%s requires IFC declassification approval %s: %s", input.Operation, approval.Str("id"), detail),
		Approval:         approval.Str("id"),
		Error:            egressErr,
		Declassification: meta,
	}, nil
}

func (a *Agents) askDeclassificationApproval(
	ctx context.Context,
	run orchestration.Row,
	operation, class string,
	params any,
	permission, summary string,
	meta *ifc.DeclassificationMetadata,
) (orchestration.Row, error) {
	hash := ParamsHash(operation, params)
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	var created orchestration.Row
	err = a.inTransaction(ctx, func(h orchestration.Host) error {
		fields := map[string]any{
			"agent":          run.Str("agent"),
			"run":            run.Str("id"),
			"operation":      operation,
			"operationClass": class,
			"params":         a.redactJSON(params),
			"paramsHash":     hash,
			"summary":        a.redactText(summary),
			"permission":     permission,
			"state":          "pending",
			"expiresAt":      a.now().Add(time.Duration(a.opts.ApprovalTTLSeconds) * time.Second),
		}
		if a.approvals.Has("ifcDeclassification") {
			fields["ifcDeclassification"] = json.RawMessage(metaJSON)
		}
		var err error
		created, err = orchestration.Insert(ctx, h, a.approvals, fields)
		if err != nil {
			return err
		}
		// Never notify unauthorized principals; only raise approval.requested when eligibleApprovers is non-empty.
		if meta != nil && len(meta.EligibleApprovers) > 0 {
			if err := a.raise(ctx, h, a.approvals.Type, created.Str("id"), "approval.requested", map[string]any{
				"operation":           operation,
				"summary":             summary,
				"eligibleApprovers":   meta.EligibleApprovers,
				"ifcDeclassification": true,
			}, notify.Urgent); err != nil {
				return err
			}
		}
		current, err := a.run(ctx, h, run.Str("id"))
		if err != nil || current == nil {
			return err
		}
		return a.write(a.self(ctx), h, a.runs, run.Str("id"), map[string]any{"approvals": current.Int("approvals") + 1})
	})
	return created, err
}

func (a *Agents) checkDeclassificationApprover(ctx context.Context, approval orchestration.Row, principal orchestration.Principal) error {
	raw := approval["ifcDeclassification"]
	if raw == nil {
		return nil
	}
	var data []byte
	switch v := raw.(type) {
	case []byte:
		if len(v) == 0 || string(v) == "null" {
			return nil
		}
		data = v
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || trimmed == "null" {
			return nil
		}
		data = []byte(trimmed)
	default:
		b, err := json.Marshal(v)
		if err != nil || string(b) == "null" {
			return nil
		}
		data = b
	}
	var meta ifc.DeclassificationMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return refuse(403, "forbidden", "fail-closed: unreadable ifcDeclassification metadata")
	}
	isAdmin := a.holdsPermission(principal.Permissions, PermissionIFCAdmin)
	if meta.RequiredReaders.IsEmpty() {
		if !isAdmin {
			return refuse(403, "forbidden", "empty reader-set intersection declassification requires %s", PermissionIFCAdmin)
		}
		return nil
	}
	if !meta.RequiredReaders.Contains(principal.Subject) {
		return refuse(403, "forbidden", "principal %s is not inside the observed IFC reader set for this declassification", principal.Subject)
	}
	if len(meta.EligibleApprovers) > 0 && !slices.Contains(meta.EligibleApprovers, principal.Subject) && !isAdmin {
		return refuse(403, "forbidden", "principal %s is not an eligible approver for this IFC declassification", principal.Subject)
	}
	if a.opts.IFC != nil && a.opts.IFC.PrincipalClearances != nil && len(meta.RequiredClearances) > 0 {
		held, err := a.opts.IFC.PrincipalClearances(ctx, principal)
		if err != nil {
			return refuse(403, "forbidden", "fail-closed: clearance lookup failed: %v", err)
		}
		for policy, reqIdx := range meta.RequiredClearances {
			if held[policy] < reqIdx {
				return refuse(403, "forbidden", "principal %s lacks clearance on policy %q (required index %d)", principal.Subject, policy, reqIdx)
			}
		}
	}
	return nil
}

// PrepareNewRow applies the built-in IFC new-row hardening rule for a tainted
// run and checks egress on the resulting row.
func (a *Agents) PrepareNewRow(ctx context.Context, principal RunPrincipal, table string, values map[string]any, opts PrepareNewRowOptions) (map[string]any, EgressOutcome, error) {
	run, err := a.runOf(ctx, principal)
	if err != nil {
		return nil, EgressOutcome{}, err
	}
	flow, err := ifc.ParseSnapshot(run["ifcFlowState"])
	if err != nil {
		return nil, EgressOutcome{}, refuse(403, "invalid_snapshot", "%v", err)
	}
	out := make(map[string]any, len(values)+4)
	for k, v := range values {
		out[k] = v
	}
	autoRestrict := true
	if opts.AutoRestrict != nil {
		autoRestrict = *opts.AutoRestrict
	}
	if flow.IsTainted() && autoRestrict {
		if opts.HasAudience && out["audience"] == nil && !flow.Readers.IsEveryone() {
			ownerKey := opts.OwnerField
			if ownerKey == "" {
				if _, ok := out["ownerId"]; ok {
					ownerKey = "ownerId"
				} else {
					ownerKey = "createdBy"
				}
			}
			owner := strings.TrimSpace(orchestration.TextOf(out[ownerKey]))
			if len(flow.Readers.Principals) == 1 && owner != "" && flow.Readers.Principals[0] == owner {
				out["audience"] = "private"
				out["effectiveAudience"] = []string{owner}
			} else if len(flow.Readers.Principals) > 0 {
				out["audience"] = "named"
				out["audienceNamed"] = append([]string(nil), flow.Readers.Principals...)
				out["effectiveAudience"] = append([]string(nil), flow.Readers.Principals...)
			}
		}
		if a.opts.IFC != nil && a.ifcPolicies != nil {
			if cls, ok := a.opts.IFC.Tables[table]; ok && cls.Field != "" && out[cls.Field] == nil {
				if reqIdx := flow.Clearances[cls.Policy]; reqIdx > 0 {
					if lvl, ok := a.ifcPolicies.LevelName(cls.Policy, reqIdx); ok {
						out[cls.Field] = lvl
					}
				}
			}
		}
	}
	egress, err := a.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:        table + ".createOne",
		OperationClass:   InternalWrite,
		Params:           map[string]any{"table": table, "values": out},
		DestinationTable: table,
		DestinationRow:   out,
		OwnerField:       opts.OwnerField,
	})
	return out, egress, err
}

func asError(err error, target **Error) bool {
	if e, ok := err.(*Error); ok {
		*target = e
		return true
	}
	return false
}
