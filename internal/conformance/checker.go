package conformance

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// Named invariants verified by the independent conformance replay checker.
const (
	InvAuthSoundness     = "Inv_AuthSoundness"
	InvNonInterference   = "Inv_NonInterference"
	InvAudienceSoundness = "Inv_AudienceSoundness"
	InvStateMachine      = "Inv_StateMachine"
	InvFenceMonotonic    = "Inv_FenceMonotonic"
	InvSanitizedErrors   = "Inv_SanitizedErrors"
	InvNoCoverageBreach  = "Inv_NoCoverageBreach"
)

// CheckOptions configures trace replay verification.
type CheckOptions struct {
	// RequireActions lists action types that must appear at least once in the
	// trace (prevents vacuous green runs).
	RequireActions []string

	// AllowEmpty permits an empty trace to pass (default false).
	AllowEmpty bool
}

// Violation is one concrete invariant failure found during trace replay.
type Violation struct {
	Seq       uint64 `json:"seq"`
	RequestID string `json:"request_id,omitempty"`
	Invariant string `json:"invariant"`
	Action    string `json:"action,omitempty"`
	Expected  string `json:"expected"`
	Observed  string `json:"observed"`
	Detail    string `json:"detail"`
}

// Report is the structured outcome of Check.
type Report struct {
	Passed       bool           `json:"passed"`
	StepCount    int            `json:"step_count"`
	ActionCounts map[string]int `json:"action_counts"`
	Violations   []Violation    `json:"violations,omitempty"`
}

// FormatHuman renders a concise, plain-ASCII human-readable diagnostic report.
func (r *Report) FormatHuman() string {
	var b strings.Builder
	if r.Passed {
		fmt.Fprintf(&b, "conformance check passed (%d steps)\n", r.StepCount)
		if len(r.ActionCounts) > 0 {
			keys := make([]string, 0, len(r.ActionCounts))
			for k := range r.ActionCounts {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%d", k, r.ActionCounts[k]))
			}
			fmt.Fprintf(&b, "actions: %s\n", strings.Join(parts, ", "))
		}
		return b.String()
	}

	fmt.Fprintf(&b, "conformance check failed: %d violation(s) across %d step(s)\n", len(r.Violations), r.StepCount)
	for _, v := range r.Violations {
		fmt.Fprintf(&b, "  [seq=%d", v.Seq)
		if v.RequestID != "" {
			fmt.Fprintf(&b, " req=%s", v.RequestID)
		}
		if v.Action != "" {
			fmt.Fprintf(&b, " action=%s", v.Action)
		}
		fmt.Fprintf(&b, "] %s: %s\n", v.Invariant, v.Detail)
		fmt.Fprintf(&b, "    expected: %s\n", v.Expected)
		fmt.Fprintf(&b, "    observed: %s\n", v.Observed)
	}
	return b.String()
}

type requestContextState struct {
	authSeen       bool
	authAllow      bool
	authPublic     bool
	authRoute      string
	authOperation  string
	requiredPerms  []string
	grantedPerms   []string
	tenantResolved bool
	resolvedTenant string
	tenantDenied   bool
	grantDenied    bool
	errorEmitted   bool
}

type rowFieldKey struct {
	table string
	rowID string
	field string
}

type rowKey struct {
	table string
	rowID string
}

// Check replays steps sequentially against model, maintaining independent
// per-request auth/tenant state and shared per-row state for interleaved
// concurrent requests.
func Check(model *Model, steps []TraceStep, opts CheckOptions) *Report {
	report := &Report{
		StepCount:    len(steps),
		ActionCounts: make(map[string]int),
	}

	addViolation := func(step TraceStep, inv, expected, observed, detail string) {
		report.Violations = append(report.Violations, Violation{
			Seq:       step.Seq,
			RequestID: step.RequestID,
			Invariant: inv,
			Action:    step.Action.Type,
			Expected:  expected,
			Observed:  observed,
			Detail:    detail,
		})
	}

	if len(steps) == 0 {
		if !opts.AllowEmpty {
			report.Violations = append(report.Violations, Violation{
				Seq:       0,
				Invariant: InvNoCoverageBreach,
				Expected:  "at least 1 trace step (or pass --allow-empty)",
				Observed:  "0 trace steps",
				Detail:    "trace file is empty; refusing vacuous pass",
			})
		}
		for _, reqAction := range opts.RequireActions {
			if reqAction == "" {
				continue
			}
			report.Violations = append(report.Violations, Violation{
				Seq:       0,
				Invariant: InvNoCoverageBreach,
				Action:    reqAction,
				Expected:  fmt.Sprintf("at least 1 %s step", reqAction),
				Observed:  "0 steps",
				Detail:    fmt.Sprintf("required action %s never appeared in trace", reqAction),
			})
		}
		report.Passed = len(report.Violations) == 0
		return report
	}

	// Track per-request state independently while maintaining shared per-row
	// state for state machines, fences, and tenant ownership across concurrent
	// interleaved requests.
	reqStates := make(map[string]*requestContextState)
	rowStates := make(map[rowFieldKey]string)
	rowFences := make(map[rowFieldKey]int64)
	rowTenants := make(map[rowKey]string)

	getReq := func(id string) *requestContextState {
		st, ok := reqStates[id]
		if !ok {
			st = &requestContextState{}
			reqStates[id] = st
		}
		return st
	}

	var lastSeq uint64
	for _, step := range steps {
		report.ActionCounts[step.Action.Type]++

		if step.Seq <= lastSeq {
			addViolation(
				step,
				InvNoCoverageBreach,
				fmt.Sprintf("seq > %d", lastSeq),
				fmt.Sprintf("seq=%d", step.Seq),
				"trace sequence numbers must increase monotonically",
			)
		}
		lastSeq = step.Seq

		rs := getReq(step.RequestID)

		// Check consistency of resolved tenant if TenantResolve already ran.
		if rs.tenantResolved && rs.resolvedTenant != "" && step.AbstractState.ResolvedTenant != "" && step.AbstractState.ResolvedTenant != rs.resolvedTenant {
			addViolation(
				step,
				InvNonInterference,
				fmt.Sprintf("abstract_state.resolved_tenant == %q", rs.resolvedTenant),
				fmt.Sprintf("abstract_state.resolved_tenant == %q", step.AbstractState.ResolvedTenant),
				"request tenant context mutated mid-request",
			)
		}

		switch step.Action.Type {
		case ActionImplBug:
			a := step.Action.ImplBug
			addViolation(
				step,
				InvNoCoverageBreach,
				"seam records a valid conformance action before exit",
				fmt.Sprintf("ImplBug(seam=%q, detail=%q)", a.Seam, a.Detail),
				fmt.Sprintf("coverage breach at seam %q: %s", a.Seam, a.Detail),
			)

		case ActionAuthCheck:
			checkAuthCheck(model, step, rs, addViolation)

		case ActionTenantResolve:
			checkTenantResolve(step, rs, addViolation)

		case ActionGrantCheck:
			checkGrantCheck(step, rs, addViolation)

		case ActionAudienceRead:
			checkAudienceRead(model, step, rs, rowTenants, addViolation)

		case ActionWriteRow:
			checkWriteRow(model, step, rs, rowTenants, addViolation)

		case ActionStateMachineTransition:
			checkStateMachineTransition(model, step, rs, rowStates, addViolation)

		case ActionFenceAdvance:
			checkFenceAdvance(model, step, rs, rowFences, addViolation)

		case ActionErrorEmit:
			checkErrorEmit(model, step, rs, addViolation)
		}
	}

	// Enforce --require-actions (non-vacuous coverage).
	for _, reqAction := range opts.RequireActions {
		reqAction = strings.TrimSpace(reqAction)
		if reqAction == "" {
			continue
		}
		if report.ActionCounts[reqAction] == 0 {
			report.Violations = append(report.Violations, Violation{
				Seq:       lastSeq,
				Invariant: InvNoCoverageBreach,
				Action:    reqAction,
				Expected:  fmt.Sprintf("at least 1 %s step", reqAction),
				Observed:  "0 steps",
				Detail:    fmt.Sprintf("required action %s never appeared in trace", reqAction),
			})
		}
	}

	report.Passed = len(report.Violations) == 0
	return report
}

type violationFn func(step TraceStep, inv, expected, observed, detail string)

func checkAuthCheck(model *Model, step TraceStep, rs *requestContextState, fail violationFn) {
	a := step.Action.AuthCheck
	op := model.LookupOperation(a.Route, a.Operation)

	rs.authSeen = true
	rs.authRoute = a.Route
	rs.authOperation = a.Operation
	rs.requiredPerms = append([]string(nil), a.RequiredPermissions...)
	rs.grantedPerms = append([]string(nil), a.GrantedPermissions...)

	if op != nil {
		rs.authPublic = op.Public
		// Verify every schema-declared permission for the operation was checked.
		if len(op.RequiredPermissions) > 0 {
			for _, reqPerm := range op.RequiredPermissions {
				if !slices.Contains(a.RequiredPermissions, reqPerm) {
					fail(
						step,
						InvAuthSoundness,
						fmt.Sprintf("required_permissions contains %q for %s", reqPerm, op.OperationName),
						fmt.Sprintf("required_permissions=%v", a.RequiredPermissions),
						"emitter omitted a schema-declared required permission from AuthCheck",
					)
				}
			}
		}
	}

	if a.Verdict == VerdictAllow {
		if step.AbstractState.AuthVerdict == AuthVerdictDeny {
			fail(
				step,
				InvAuthSoundness,
				"abstract_state.auth_verdict != deny when AuthCheck verdict is allow",
				fmt.Sprintf("abstract_state.auth_verdict=%q", step.AbstractState.AuthVerdict),
				"contradictory auth_verdict on allowed AuthCheck",
			)
		}
		// If the operation requires authentication or permissions, anonymous
		// callers must not be allowed unless the route is public.
		needsUser := len(a.RequiredPermissions) > 0 || (op != nil && op.RequiresAuth)
		if needsUser && step.AbstractState.ActorKind == ActorKindAnonymous {
			fail(
				step,
				InvAuthSoundness,
				"authenticated principal on protected route",
				"actor_kind=anonymous with verdict=allow",
				fmt.Sprintf("anonymous caller allowed on protected route %q", a.Route),
			)
		}
		// Independently verify permission coverage whenever required permissions
		// exist and granted_permissions were recorded (or absent when non-public).
		effectiveReq := a.RequiredPermissions
		if op != nil && len(op.RequiredPermissions) > 0 {
			effectiveReq = op.RequiredPermissions
		}
		if len(effectiveReq) > 0 && a.GrantedPermissions != nil {
			if !permissionsCoverAny(a.GrantedPermissions, effectiveReq) {
				fail(
					step,
					InvAuthSoundness,
					fmt.Sprintf("granted permissions cover one of %v", effectiveReq),
					fmt.Sprintf("granted_permissions=%v with verdict=allow", a.GrantedPermissions),
					fmt.Sprintf("caller allowed on %q without covering permissions", a.Route),
				)
			}
		}
		rs.authAllow = true
	} else {
		rs.authAllow = false
	}
}

func checkTenantResolve(step TraceStep, rs *requestContextState, fail violationFn) {
	a := step.Action.TenantResolve
	if a.ClaimedTenant != "" && a.ResolvedTenant != "" && a.ClaimedTenant != a.ResolvedTenant && a.Verdict == VerdictAllow {
		fail(
			step,
			InvNonInterference,
			fmt.Sprintf("verdict=deny on claimed_tenant (%q) != resolved_tenant (%q)", a.ClaimedTenant, a.ResolvedTenant),
			"verdict=allow",
			"tenant resolver allowed a request with mismatched claimed and resolved tenants",
		)
	}
	if a.Verdict == VerdictAllow {
		if a.ResolvedTenant == "" {
			fail(
				step,
				InvNonInterference,
				"non-empty resolved_tenant when TenantResolve verdict is allow",
				"resolved_tenant=\"\"",
				"tenant resolver allowed request without binding a resolved tenant",
			)
			return
		}
		if step.AbstractState.ResolvedTenant != "" && step.AbstractState.ResolvedTenant != a.ResolvedTenant {
			fail(
				step,
				InvNonInterference,
				fmt.Sprintf("abstract_state.resolved_tenant == %q", a.ResolvedTenant),
				fmt.Sprintf("abstract_state.resolved_tenant == %q", step.AbstractState.ResolvedTenant),
				"abstract_state tenant disagrees with TenantResolve outcome",
			)
		}
		rs.tenantResolved = true
		rs.resolvedTenant = a.ResolvedTenant
		rs.tenantDenied = false
	} else {
		rs.tenantDenied = true
		rs.tenantResolved = false
		rs.resolvedTenant = ""
		if a.ResolvedTenant != "" && a.ClaimedTenant == "" {
			fail(
				step,
				InvNonInterference,
				"resolved_tenant=\"\" when TenantResolve verdict is deny",
				fmt.Sprintf("resolved_tenant=%q", a.ResolvedTenant),
				"denied TenantResolve still populated resolved_tenant",
			)
		}
	}
}

func checkGrantCheck(step TraceStep, rs *requestContextState, fail violationFn) {
	a := step.Action.GrantCheck
	if !a.ActiveAtCheck && a.Verdict == VerdictAllow {
		fail(
			step,
			InvAudienceSoundness,
			"verdict=deny when grant is inactive or revoked (active_at_check=false)",
			fmt.Sprintf("grant_id=%q verdict=allow", a.GrantID),
			"revoked or inactive @accessGrants grant was accepted",
		)
	}
	if !a.TargetOK && a.Verdict == VerdictAllow {
		fail(
			step,
			InvAudienceSoundness,
			"verdict=deny when target is outside grant reach (target_ok=false)",
			fmt.Sprintf("grant_id=%q verdict=allow", a.GrantID),
			"grant accepted for a target outside its declared reach",
		)
	}
	if a.Verdict == VerdictDeny {
		rs.grantDenied = true
	}
}

func checkAuthAndGrantBeforeDataAccess(model *Model, step TraceStep, rs *requestContextState, table string, fail violationFn) {
	if step.AbstractState.ActorKind == ActorKindSystem {
		return
	}
	if rs.tenantDenied {
		fail(
			step,
			InvNonInterference,
			"no data access after TenantResolve(deny)",
			fmt.Sprintf("%s on table %q executed after denied tenant resolution", step.Action.Type, table),
			"request continued executing data operations after tenant denial",
		)
	}
	if rs.grantDenied {
		fail(
			step,
			InvAudienceSoundness,
			"no data access after GrantCheck(deny)",
			fmt.Sprintf("%s on table %q executed after denied grant check", step.Action.Type, table),
			"request continued executing data operations after grant denial",
		)
	}
	if rs.authSeen && !rs.authAllow {
		fail(
			step,
			InvAuthSoundness,
			"no data access after AuthCheck(deny)",
			fmt.Sprintf("%s on table %q executed after denied AuthCheck", step.Action.Type, table),
			"protected data operation executed despite denied authorization",
		)
		return
	}
	if step.AbstractState.AuthVerdict == AuthVerdictDeny {
		fail(
			step,
			InvAuthSoundness,
			"abstract_state.auth_verdict != deny before data access",
			"abstract_state.auth_verdict=deny",
			"data access executed with denied auth_verdict",
		)
		return
	}
	// If no AuthCheck(allow) preceded this data access on a request where the
	// schema has protected operations (or the table is @audience/@tenantScoped),
	// require an explicit preceding AuthCheck(allow).
	tm := model.LookupTable(table)
	tableNeedsAuth := tm != nil && (tm.TenantScoped || tm.HasAudience)
	if !rs.authAllow && !rs.authPublic {
		if tableNeedsAuth || model.HasProtectedOperations || step.AbstractState.AuthVerdict != AuthVerdictAllow {
			fail(
				step,
				InvAuthSoundness,
				"preceding AuthCheck(allow) for request before data access",
				fmt.Sprintf("authSeen=%v authAllow=%v auth_verdict=%q", rs.authSeen, rs.authAllow, step.AbstractState.AuthVerdict),
				fmt.Sprintf("%s on table %q executed without preceding AuthCheck(allow)", step.Action.Type, table),
			)
		}
	}
}

func activeTenantOf(step TraceStep, rs *requestContextState) string {
	if rs.resolvedTenant != "" {
		return rs.resolvedTenant
	}
	return step.AbstractState.ResolvedTenant
}

func checkAudienceRead(model *Model, step TraceStep, rs *requestContextState, rowTenants map[rowKey]string, fail violationFn) {
	a := step.Action.AudienceRead
	checkAuthAndGrantBeforeDataAccess(model, step, rs, a.Table, fail)

	tm := model.LookupTable(a.Table)
	isTenantScoped := tm != nil && tm.TenantScoped
	isAudience := tm != nil && tm.HasAudience
	resolvedTenant := activeTenantOf(step, rs)

	if len(a.RowLabels) != a.Count {
		fail(
			step,
			InvAudienceSoundness,
			fmt.Sprintf("len(row_labels) == count (%d)", a.Count),
			fmt.Sprintf("len(row_labels)=%d count=%d", len(a.RowLabels), a.Count),
			fmt.Sprintf("AudienceRead on %q reported mismatched row_labels length and count", a.Table),
		)
	}

	if isTenantScoped && step.AbstractState.ActorKind != ActorKindSystem && resolvedTenant == "" {
		fail(
			step,
			InvNonInterference,
			"non-empty resolved_tenant when reading @tenantScoped table",
			"resolved_tenant=\"\"",
			fmt.Sprintf("read of @tenantScoped table %q executed without resolved tenant context", a.Table),
		)
	}

	for _, rl := range a.RowLabels {
		if !rl.EffectiveAudienceOK {
			fail(
				step,
				InvAudienceSoundness,
				"effective_audience_ok == true for every returned row",
				fmt.Sprintf("table=%q row_id=%q effective_audience_ok=false", a.Table, rl.RowID),
				fmt.Sprintf("row %q from %q leaked outside caller's effective audience", rl.RowID, a.Table),
			)
		}

		// Non-interference on tenant labels.
		if isTenantScoped && step.AbstractState.ActorKind != ActorKindSystem {
			if rl.TenantLabel == "" {
				fail(
					step,
					InvNonInterference,
					fmt.Sprintf("row tenant_label == %q", resolvedTenant),
					fmt.Sprintf("table=%q row_id=%q tenant_label=\"\"", a.Table, rl.RowID),
					fmt.Sprintf("row %q from @tenantScoped table %q missing tenant_label", rl.RowID, a.Table),
				)
			} else if resolvedTenant != "" && rl.TenantLabel != resolvedTenant {
				fail(
					step,
					InvNonInterference,
					fmt.Sprintf("row tenant_label == resolved_tenant (%q)", resolvedTenant),
					fmt.Sprintf("table=%q row_id=%q tenant_label=%q", a.Table, rl.RowID, rl.TenantLabel),
					fmt.Sprintf("cross-tenant read leak: row %q belongs to tenant %q, caller is in %q", rl.RowID, rl.TenantLabel, resolvedTenant),
				)
			}
		} else if rl.TenantLabel != "" && resolvedTenant != "" && step.AbstractState.ActorKind != ActorKindSystem && rl.TenantLabel != resolvedTenant {
			fail(
				step,
				InvNonInterference,
				fmt.Sprintf("row tenant_label == resolved_tenant (%q)", resolvedTenant),
				fmt.Sprintf("table=%q row_id=%q tenant_label=%q", a.Table, rl.RowID, rl.TenantLabel),
				fmt.Sprintf("cross-tenant read leak on %q: row %q belongs to %q, caller is in %q", a.Table, rl.RowID, rl.TenantLabel, resolvedTenant),
			)
		}

		if rl.TenantLabel != "" && rl.RowID != "" {
			rk := rowKey{table: canonicalTableKey(tm, a.Table), rowID: rl.RowID}
			if prev, exists := rowTenants[rk]; exists && prev != rl.TenantLabel {
				fail(
					step,
					InvNonInterference,
					fmt.Sprintf("row %q tenant immutable (%q)", rl.RowID, prev),
					fmt.Sprintf("row %q observed with tenant %q", rl.RowID, rl.TenantLabel),
					"row observed under two distinct tenants across trace steps",
				)
			} else {
				rowTenants[rk] = rl.TenantLabel
			}
		}
	}

	_ = isAudience
}

func checkWriteRow(model *Model, step TraceStep, rs *requestContextState, rowTenants map[rowKey]string, fail violationFn) {
	a := step.Action.WriteRow
	checkAuthAndGrantBeforeDataAccess(model, step, rs, a.Table, fail)

	tm := model.LookupTable(a.Table)
	isTenantScoped := tm != nil && tm.TenantScoped
	resolvedTenant := activeTenantOf(step, rs)

	if step.AbstractState.ActorKind != ActorKindSystem {
		if a.ClaimedTenant != "" && resolvedTenant != "" && a.ClaimedTenant != resolvedTenant {
			fail(
				step,
				InvNonInterference,
				fmt.Sprintf("claimed_tenant mismatch rejected with Deny/ErrorEmit (resolved=%q)", resolvedTenant),
				fmt.Sprintf("WriteRow(table=%q, row_id=%q, claimed_tenant=%q)", a.Table, a.RowID, a.ClaimedTenant),
				"write executed despite claimed tenant differing from resolved tenant",
			)
		}
		if isTenantScoped {
			if resolvedTenant == "" {
				fail(
					step,
					InvNonInterference,
					"non-empty resolved_tenant when writing @tenantScoped table",
					"resolved_tenant=\"\"",
					fmt.Sprintf("write to @tenantScoped table %q executed without resolved tenant context", a.Table),
				)
			} else if a.TenantLabel == "" {
				fail(
					step,
					InvNonInterference,
					fmt.Sprintf("tenant_label == %q", resolvedTenant),
					"tenant_label=\"\"",
					fmt.Sprintf("write to @tenantScoped table %q omitted tenant_label", a.Table),
				)
			} else if a.TenantLabel != resolvedTenant {
				fail(
					step,
					InvNonInterference,
					fmt.Sprintf("tenant_label == resolved_tenant (%q)", resolvedTenant),
					fmt.Sprintf("tenant_label=%q", a.TenantLabel),
					fmt.Sprintf("cross-tenant write on %q row %q: row tenant %q != resolved tenant %q", a.Table, a.RowID, a.TenantLabel, resolvedTenant),
				)
			}
		} else if a.TenantLabel != "" && resolvedTenant != "" && a.TenantLabel != resolvedTenant {
			fail(
				step,
				InvNonInterference,
				fmt.Sprintf("tenant_label == resolved_tenant (%q)", resolvedTenant),
				fmt.Sprintf("tenant_label=%q", a.TenantLabel),
				fmt.Sprintf("cross-tenant write on %q row %q", a.Table, a.RowID),
			)
		}
	}

	if a.TenantLabel != "" {
		rk := rowKey{table: canonicalTableKey(tm, a.Table), rowID: a.RowID}
		if prev, exists := rowTenants[rk]; exists && prev != a.TenantLabel {
			fail(
				step,
				InvNonInterference,
				fmt.Sprintf("row %q remains in tenant %q", a.RowID, prev),
				fmt.Sprintf("write stamped tenant %q", a.TenantLabel),
				"cross-tenant row overwrite detected across requests",
			)
		} else {
			rowTenants[rk] = a.TenantLabel
		}
	}
}

func checkStateMachineTransition(model *Model, step TraceStep, rs *requestContextState, rowStates map[rowFieldKey]string, fail violationFn) {
	a := step.Action.StateMachineTransition
	if a.Accepted {
		checkAuthAndGrantBeforeDataAccess(model, step, rs, a.Table, fail)
	}

	tm := model.LookupTable(a.Table)
	var sm *ir.StateMachine
	if tm != nil {
		sm = tm.StateMachines[a.Field]
	}
	if sm == nil {
		if a.Accepted {
			fail(
				step,
				InvStateMachine,
				fmt.Sprintf("declared @stateMachine on %s.%s", a.Table, a.Field),
				"no @stateMachine declaration in Schema IR",
				fmt.Sprintf("accepted transition on undeclared state machine %s.%s", a.Table, a.Field),
			)
		}
		return
	}

	if !a.Accepted {
		return
	}

	key := rowFieldKey{
		table: canonicalTableKey(tm, a.Table),
		rowID: a.RowID,
		field: a.Field,
	}

	// Verify continuity with checker's tracked shared state for (table, row_id, field).
	if tracked, exists := rowStates[key]; exists && tracked != a.FromState {
		fail(
			step,
			InvStateMachine,
			fmt.Sprintf("from_state == tracked state %q for (%s, %s, %s)", tracked, a.Table, a.RowID, a.Field),
			fmt.Sprintf("from_state=%q -> to_state=%q", a.FromState, a.ToState),
			"accepted state machine transition disagrees with checker's tracked current state (possible unmonitored write or lost update)",
		)
	}

	// Verify the transition edge is legal according to the IR StateMachine.
	if !isAllowedTransition(sm, a.FromState, a.ToState) {
		fail(
			step,
			InvStateMachine,
			fmt.Sprintf("legal @stateMachine edge from %q on %s.%s", a.FromState, a.Table, a.Field),
			fmt.Sprintf("%q -> %q (accepted=true)", a.FromState, a.ToState),
			fmt.Sprintf("illegal state transition %q -> %q accepted on %s.%s (row %s)", a.FromState, a.ToState, a.Table, a.Field, a.RowID),
		)
	}

	rowStates[key] = a.ToState
}

func isAllowedTransition(sm *ir.StateMachine, fromState, toState string) bool {
	// Per ir/state_machine.go: an unchanged value is no move.
	if fromState == toState {
		return true
	}
	// Transition from SQL NULL ("").
	if fromState == "" {
		return slices.Contains(sm.FromNull, toState)
	}
	// Terminal states cannot leave.
	if slices.Contains(sm.Terminal, fromState) {
		return false
	}
	for _, tr := range sm.Transitions {
		if tr == nil || tr.From != fromState {
			continue
		}
		if toState == "" {
			return tr.ToNull
		}
		return slices.Contains(tr.To, toState)
	}
	return false
}

func checkFenceAdvance(model *Model, step TraceStep, rs *requestContextState, rowFences map[rowFieldKey]int64, fail violationFn) {
	a := step.Action.FenceAdvance
	if a.Accepted {
		checkAuthAndGrantBeforeDataAccess(model, step, rs, a.Table, fail)
	}

	tm := model.LookupTable(a.Table)
	var fence *ir.Fence
	if tm != nil {
		fence = tm.Fences[a.Field]
	}
	if fence == nil && tm != nil && len(tm.Fences) > 0 && a.Accepted {
		fail(
			step,
			InvFenceMonotonic,
			fmt.Sprintf("declared @fenced field on %s", a.Table),
			fmt.Sprintf("undeclared fence field %s.%s", a.Table, a.Field),
			"accepted fence advance on a field without @fenced in Schema IR",
		)
	}

	if !a.Accepted {
		return
	}

	if a.NextValue <= a.PrevValue {
		fail(
			step,
			InvFenceMonotonic,
			fmt.Sprintf("next_value > prev_value (%d)", a.PrevValue),
			fmt.Sprintf("prev_value=%d next_value=%d (accepted=true)", a.PrevValue, a.NextValue),
			fmt.Sprintf("non-monotonic fence write accepted on %s.%s (row %s)", a.Table, a.Field, a.RowID),
		)
		return
	}

	key := rowFieldKey{
		table: canonicalTableKey(tm, a.Table),
		rowID: a.RowID,
		field: a.Field,
	}
	if last, exists := rowFences[key]; exists {
		if a.PrevValue < last || a.NextValue <= last {
			fail(
				step,
				InvFenceMonotonic,
				fmt.Sprintf("prev_value >= %d and next_value > %d", last, last),
				fmt.Sprintf("prev_value=%d next_value=%d (last committed=%d)", a.PrevValue, a.NextValue, last),
				fmt.Sprintf("stale or non-monotonic fence write accepted on %s.%s (row %s)", a.Table, a.Field, a.RowID),
			)
			return
		}
	}
	rowFences[key] = a.NextValue
}

func checkErrorEmit(model *Model, step TraceStep, rs *requestContextState, fail violationFn) {
	a := step.Action.ErrorEmit
	rs.errorEmitted = true

	if !a.InSanitizedAlphabet {
		fail(
			step,
			InvSanitizedErrors,
			"in_sanitized_alphabet == true",
			fmt.Sprintf("status=%d code=%q in_sanitized_alphabet=false", a.Status, a.Code),
			"unsanitized error emitted outside closed RFC 9457 alphabet",
		)
		return
	}
	if !model.IsSanitizedErrorCode(a.Code) {
		fail(
			step,
			InvSanitizedErrors,
			"error code in closed RFC 9457 / schema alphabet",
			fmt.Sprintf("status=%d code=%q", a.Status, a.Code),
			fmt.Sprintf("error code %q is not in the checker's closed sanitized alphabet", a.Code),
		)
	}
}

// permissionsCoverAny is the checker's own independent dotted-path permission
// matcher (never imported from runtime/http): a granted permission g covers a
// required permission r iff g == r or r starts with g + ".". There is no root
// wildcard permission.
func permissionsCoverAny(granted, required []string) bool {
	if len(required) == 0 {
		return true
	}
	for _, r := range required {
		if r == "" {
			continue
		}
		for _, g := range granted {
			if g == "" {
				continue
			}
			if g == r || strings.HasPrefix(r, g+".") {
				return true
			}
		}
	}
	return false
}

func canonicalTableKey(tm *TableModel, fallback string) string {
	if tm != nil && tm.TypeName != "" {
		return tm.TypeName
	}
	return fallback
}
