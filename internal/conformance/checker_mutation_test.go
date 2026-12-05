package conformance_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/conformance"
	ir "github.com/parable-work/superschematic/ir"
)

func buildTestSchemas() []*ir.Schema {
	db := ir.NewSchema("tracker-db", ir.SchemaKindDB)
	db.Tenancy = &ir.TenancyConfig{
		Table:         "Workspace",
		DefaultScoped: true,
	}
	db.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{HostField: "hostname"},
		Fields: []*ir.FieldDef{
			{Name: "id", Key: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "hostname", TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	db.Types["Grant"] = &ir.TypeDef{
		Name:         "Grant",
		Role:         ir.RoleDBTable,
		AccessGrants: &ir.AccessGrantsDef{},
	}
	db.Types["Issue"] = &ir.TypeDef{
		Name:         "Issue",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Audience:     &ir.AudienceDef{Default: ir.AudiencePrivate, Agents: ir.AgentsReadOnly},
		StateMachines: []*ir.StateMachine{
			{
				Field: "status",
				Transitions: []*ir.StateTransition{
					{From: "draft", To: []string{"open"}},
					{From: "open", To: []string{"in_progress", "closed"}},
					{From: "in_progress", To: []string{"closed"}},
				},
				Terminal: []string{"closed"},
			},
		},
		Fences: []*ir.Fence{
			{Field: "revision"},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", Key: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "status", TypeRef: ir.TypeRef{Name: "IssueStatus"}},
			{Name: "revision", TypeRef: ir.TypeRef{Name: "number"}},
		},
	}

	api := ir.NewSchema("tracker-api", ir.SchemaKindAPI)
	api.Tenancy = &ir.TenancyConfig{Resolve: ir.TenancyResolveHost}
	api.OperationSets = []*ir.OperationSet{
		{
			Name: "Issues",
			Operations: []*ir.FieldDef{
				{
					Name:        "ListIssues",
					HTTPMethod:  "GET",
					RestPath:    "/issues",
					Auth:        true,
					Permissions: []string{"issues.read"},
				},
				{
					Name:        "UpdateIssue",
					HTTPMethod:  "PATCH",
					RestPath:    "/issues/{id}",
					Auth:        true,
					Permissions: []string{"issues.write"},
					Docs: &ir.OperationDocs{
						Errors: []ir.OperationDocsError{
							{Code: "issue_locked", Description: "Issue is locked", CommonCorrection: "Unlock first"},
						},
					},
				},
				{
					Name:       "HealthCheck",
					HTTPMethod: "GET",
					RestPath:   "/health",
					Public:     true,
				},
			},
		},
	}
	return []*ir.Schema{db, api}
}

func baseState(tenant, actor, kind, authVerdict string) conformance.AbstractState {
	return conformance.AbstractState{
		ResolvedTenant: tenant,
		ActorLabel:     actor,
		ActorKind:      kind,
		AuthVerdict:    authVerdict,
	}
}

func buildFullPositiveTrace() []conformance.TraceStep {
	return []conformance.TraceStep{
		{
			SchemaVersion: conformance.SchemaVersion,
			Seq:           1,
			RequestID:     "req-1",
			Service:       "tracker-api",
			RuntimeLang:   conformance.RuntimeLangGo,
			AbstractState: baseState("tenant-a", "sha256:aaa111", conformance.ActorKindUser, conformance.AuthVerdictNone),
			Action: conformance.TraceAction{
				Type: conformance.ActionTenantResolve,
				TenantResolve: &conformance.TenantResolveAction{
					BoundHostLabel: "sha256:host-a",
					ResolvedTenant: "tenant-a",
					Verdict:        conformance.VerdictAllow,
				},
			},
		},
		{
			SchemaVersion: conformance.SchemaVersion,
			Seq:           2,
			RequestID:     "req-1",
			Service:       "tracker-api",
			RuntimeLang:   conformance.RuntimeLangGo,
			AbstractState: baseState("tenant-a", "sha256:aaa111", conformance.ActorKindUser, conformance.AuthVerdictAllow),
			Action: conformance.TraceAction{
				Type: conformance.ActionAuthCheck,
				AuthCheck: &conformance.AuthCheckAction{
					Route:               "PATCH /api/issues/{id}",
					Operation:           "UpdateIssue",
					RequiredPermissions: []string{"issues.write"},
					GrantedPermissions:  []string{"issues"},
					Verdict:             conformance.VerdictAllow,
				},
			},
		},
		{
			SchemaVersion: conformance.SchemaVersion,
			Seq:           3,
			RequestID:     "req-1",
			Service:       "tracker-api",
			RuntimeLang:   conformance.RuntimeLangGo,
			AbstractState: baseState("tenant-a", "sha256:aaa111", conformance.ActorKindUser, conformance.AuthVerdictAllow),
			Action: conformance.TraceAction{
				Type: conformance.ActionAudienceRead,
				AudienceRead: &conformance.AudienceReadAction{
					Table: "Issue",
					RowLabels: []conformance.RowLabel{
						{RowID: "row-1", TenantLabel: "tenant-a", EffectiveAudienceOK: true},
					},
					Count: 1,
				},
			},
		},
		{
			SchemaVersion: conformance.SchemaVersion,
			Seq:           4,
			RequestID:     "req-1",
			Service:       "tracker-api",
			RuntimeLang:   conformance.RuntimeLangGo,
			AbstractState: baseState("tenant-a", "sha256:aaa111", conformance.ActorKindUser, conformance.AuthVerdictAllow),
			Action: conformance.TraceAction{
				Type: conformance.ActionStateMachineTransition,
				StateMachineTransition: &conformance.StateMachineTransitionAction{
					Table:     "Issue",
					RowID:     "row-1",
					Field:     "status",
					FromState: "draft",
					ToState:   "open",
					Accepted:  true,
				},
			},
		},
		{
			SchemaVersion: conformance.SchemaVersion,
			Seq:           5,
			RequestID:     "req-1",
			Service:       "tracker-api",
			RuntimeLang:   conformance.RuntimeLangGo,
			AbstractState: baseState("tenant-a", "sha256:aaa111", conformance.ActorKindUser, conformance.AuthVerdictAllow),
			Action: conformance.TraceAction{
				Type: conformance.ActionFenceAdvance,
				FenceAdvance: &conformance.FenceAdvanceAction{
					Table:     "Issue",
					RowID:     "row-1",
					Field:     "revision",
					PrevValue: 0,
					NextValue: 1,
					Accepted:  true,
				},
			},
		},
		{
			SchemaVersion: conformance.SchemaVersion,
			Seq:           6,
			RequestID:     "req-1",
			Service:       "tracker-api",
			RuntimeLang:   conformance.RuntimeLangGo,
			AbstractState: baseState("tenant-a", "sha256:aaa111", conformance.ActorKindUser, conformance.AuthVerdictAllow),
			Action: conformance.TraceAction{
				Type: conformance.ActionWriteRow,
				WriteRow: &conformance.WriteRowAction{
					Table:            "Issue",
					RowID:            "row-1",
					TenantLabel:      "tenant-a",
					CreatedOrUpdated: "updated",
				},
			},
		},
		{
			SchemaVersion: conformance.SchemaVersion,
			Seq:           7,
			RequestID:     "req-2",
			Service:       "tracker-api",
			RuntimeLang:   conformance.RuntimeLangTS,
			AbstractState: baseState("tenant-b", "sha256:party-1", conformance.ActorKindParty, conformance.AuthVerdictAllow),
			Action: conformance.TraceAction{
				Type: conformance.ActionGrantCheck,
				GrantCheck: &conformance.GrantCheckAction{
					GrantID:       "grant-1",
					HolderLabel:   "sha256:party-1",
					ActiveAtCheck: true,
					TargetOK:      true,
					Verdict:       conformance.VerdictAllow,
				},
			},
		},
		{
			SchemaVersion: conformance.SchemaVersion,
			Seq:           8,
			RequestID:     "req-3",
			Service:       "tracker-api",
			RuntimeLang:   conformance.RuntimeLangRust,
			AbstractState: baseState("tenant-b", "anonymous", conformance.ActorKindAnonymous, conformance.AuthVerdictDeny),
			Action: conformance.TraceAction{
				Type: conformance.ActionErrorEmit,
				ErrorEmit: &conformance.ErrorEmitAction{
					Status:              403,
					Code:                "forbidden",
					Reason:              "forbidden",
					InSanitizedAlphabet: true,
				},
			},
		},
	}
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func TestPositiveTraceAndConcurrentInterleaving(t *testing.T) {
	model := conformance.BuildModel(buildTestSchemas())
	steps := buildFullPositiveTrace()

	// Serialize to NDJSON and parse back through ParseTrace.
	var buf bytes.Buffer
	for _, s := range steps {
		buf.Write(mustMarshalJSON(t, s))
		buf.WriteByte('\n')
	}
	parsed, err := conformance.ParseTrace(&buf)
	if err != nil {
		t.Fatalf("ParseTrace failed on valid trace: %v", err)
	}

	report := conformance.Check(model, parsed, conformance.CheckOptions{
		RequireActions: []string{
			conformance.ActionTenantResolve,
			conformance.ActionAuthCheck,
			conformance.ActionAudienceRead,
			conformance.ActionWriteRow,
			conformance.ActionStateMachineTransition,
			conformance.ActionFenceAdvance,
			conformance.ActionGrantCheck,
			conformance.ActionErrorEmit,
		},
	})
	if !report.Passed {
		t.Fatalf("expected positive trace to pass, got:\n%s", report.FormatHuman())
	}

	// Interleaved concurrent requests across tenant-a and tenant-b, plus a
	// second request advancing the same row cleanly from open -> closed (fence 1 -> 2).
	interleaved := []conformance.TraceStep{
		{
			SchemaVersion: 1, Seq: 1, RequestID: "r-a1", Service: "tracker-api", RuntimeLang: "go",
			AbstractState: baseState("tenant-a", "sha256:u1", "user", "none"),
			Action:        conformance.TraceAction{Type: "TenantResolve", TenantResolve: &conformance.TenantResolveAction{BoundHostLabel: "sha256:h1", ResolvedTenant: "tenant-a", Verdict: "allow"}},
		},
		{
			SchemaVersion: 1, Seq: 2, RequestID: "r-b1", Service: "tracker-api", RuntimeLang: "ts",
			AbstractState: baseState("tenant-b", "sha256:u2", "user", "none"),
			Action:        conformance.TraceAction{Type: "TenantResolve", TenantResolve: &conformance.TenantResolveAction{BoundHostLabel: "sha256:h2", ResolvedTenant: "tenant-b", Verdict: "allow"}},
		},
		{
			SchemaVersion: 1, Seq: 3, RequestID: "r-a1", Service: "tracker-api", RuntimeLang: "go",
			AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
			Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.write"}, Verdict: "allow"}},
		},
		{
			SchemaVersion: 1, Seq: 4, RequestID: "r-b1", Service: "tracker-api", RuntimeLang: "ts",
			AbstractState: baseState("tenant-b", "sha256:u2", "user", "allow"),
			Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "GET /api/issues", RequiredPermissions: []string{"issues.read"}, GrantedPermissions: []string{"issues.read"}, Verdict: "allow"}},
		},
		{
			SchemaVersion: 1, Seq: 5, RequestID: "r-a1", Service: "tracker-api", RuntimeLang: "go",
			AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
			Action:        conformance.TraceAction{Type: "StateMachineTransition", StateMachineTransition: &conformance.StateMachineTransitionAction{Table: "Issue", RowID: "row-1", Field: "status", FromState: "draft", ToState: "open", Accepted: true}},
		},
		{
			SchemaVersion: 1, Seq: 6, RequestID: "r-b1", Service: "tracker-api", RuntimeLang: "ts",
			AbstractState: baseState("tenant-b", "sha256:u2", "user", "allow"),
			Action:        conformance.TraceAction{Type: "AudienceRead", AudienceRead: &conformance.AudienceReadAction{Table: "Issue", RowLabels: []conformance.RowLabel{{RowID: "row-b", TenantLabel: "tenant-b", EffectiveAudienceOK: true}}, Count: 1}},
		},
		{
			SchemaVersion: 1, Seq: 7, RequestID: "r-a1", Service: "tracker-api", RuntimeLang: "go",
			AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
			Action:        conformance.TraceAction{Type: "FenceAdvance", FenceAdvance: &conformance.FenceAdvanceAction{Table: "Issue", RowID: "row-1", Field: "revision", PrevValue: 0, NextValue: 1, Accepted: true}},
		},
		{
			SchemaVersion: 1, Seq: 8, RequestID: "r-a2", Service: "tracker-api", RuntimeLang: "rust",
			AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
			Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.write"}, Verdict: "allow"}},
		},
		{
			SchemaVersion: 1, Seq: 9, RequestID: "r-a2", Service: "tracker-api", RuntimeLang: "rust",
			AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
			Action:        conformance.TraceAction{Type: "StateMachineTransition", StateMachineTransition: &conformance.StateMachineTransitionAction{Table: "Issue", RowID: "row-1", Field: "status", FromState: "open", ToState: "closed", Accepted: true}},
		},
		{
			SchemaVersion: 1, Seq: 10, RequestID: "r-a2", Service: "tracker-api", RuntimeLang: "rust",
			AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
			Action:        conformance.TraceAction{Type: "FenceAdvance", FenceAdvance: &conformance.FenceAdvanceAction{Table: "Issue", RowID: "row-1", Field: "revision", PrevValue: 1, NextValue: 2, Accepted: true}},
		},
	}
	rep2 := conformance.Check(model, interleaved, conformance.CheckOptions{})
	if !rep2.Passed {
		t.Fatalf("expected interleaved concurrent trace to pass, got:\n%s", rep2.FormatHuman())
	}
}

// TestMutationSuite injects one deliberate defect per invariant (and sub-case)
// to prove the independent replay checker rejects every defect class (#928).
func TestMutationSuite(t *testing.T) {
	model := conformance.BuildModel(buildTestSchemas())

	cases := []struct {
		name       string
		wantInv    string
		opts       conformance.CheckOptions
		steps      []conformance.TraceStep
		wantSubstr string
	}{
		{
			name:    "auth_soundness_read_without_auth_check",
			wantInv: conformance.InvAuthSoundness,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-1", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "none"),
					Action:        conformance.TraceAction{Type: "AudienceRead", AudienceRead: &conformance.AudienceReadAction{Table: "Issue", RowLabels: []conformance.RowLabel{{RowID: "row-1", TenantLabel: "tenant-a", EffectiveAudienceOK: true}}, Count: 1}},
				},
			},
		},
		{
			name:    "auth_soundness_write_after_auth_deny",
			wantInv: conformance.InvAuthSoundness,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-2", Service: "tracker-api", RuntimeLang: "ts",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "deny"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.read"}, Verdict: "deny"}},
				},
				{
					SchemaVersion: 1, Seq: 2, RequestID: "m-2", Service: "tracker-api", RuntimeLang: "ts",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "deny"),
					Action:        conformance.TraceAction{Type: "WriteRow", WriteRow: &conformance.WriteRowAction{Table: "Issue", RowID: "row-1", TenantLabel: "tenant-a", CreatedOrUpdated: "updated"}},
				},
			},
		},
		{
			name:    "auth_soundness_uncovered_permission_allowed",
			wantInv: conformance.InvAuthSoundness,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-3", Service: "tracker-api", RuntimeLang: "rust",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.read"}, Verdict: "allow"}},
				},
			},
		},
		{
			name:    "non_interference_cross_tenant_read_leak",
			wantInv: conformance.InvNonInterference,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-4", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "none"),
					Action:        conformance.TraceAction{Type: "TenantResolve", TenantResolve: &conformance.TenantResolveAction{BoundHostLabel: "sha256:h1", ResolvedTenant: "tenant-a", Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 2, RequestID: "m-4", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "GET /api/issues", RequiredPermissions: []string{"issues.read"}, GrantedPermissions: []string{"issues.read"}, Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 3, RequestID: "m-4", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AudienceRead", AudienceRead: &conformance.AudienceReadAction{Table: "Issue", RowLabels: []conformance.RowLabel{{RowID: "row-leak", TenantLabel: "tenant-b", EffectiveAudienceOK: true}}, Count: 1}},
				},
			},
		},
		{
			name:    "non_interference_claimed_tenant_mismatch_write",
			wantInv: conformance.InvNonInterference,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-5", Service: "tracker-api", RuntimeLang: "ts",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.write"}, Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 2, RequestID: "m-5", Service: "tracker-api", RuntimeLang: "ts",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "WriteRow", WriteRow: &conformance.WriteRowAction{Table: "Issue", RowID: "row-1", TenantLabel: "tenant-a", ClaimedTenant: "tenant-b", CreatedOrUpdated: "updated"}},
				},
			},
		},
		{
			name:    "audience_soundness_row_outside_audience",
			wantInv: conformance.InvAudienceSoundness,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-6", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "GET /api/issues", RequiredPermissions: []string{"issues.read"}, GrantedPermissions: []string{"issues.read"}, Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 2, RequestID: "m-6", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AudienceRead", AudienceRead: &conformance.AudienceReadAction{Table: "Issue", RowLabels: []conformance.RowLabel{{RowID: "row-priv", TenantLabel: "tenant-a", EffectiveAudienceOK: false}}, Count: 1}},
				},
			},
		},
		{
			name:    "audience_soundness_revoked_grant_accepted",
			wantInv: conformance.InvAudienceSoundness,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-7", Service: "tracker-api", RuntimeLang: "rust",
					AbstractState: baseState("tenant-a", "sha256:party-1", "party", "allow"),
					Action:        conformance.TraceAction{Type: "GrantCheck", GrantCheck: &conformance.GrantCheckAction{GrantID: "grant-revoked", HolderLabel: "sha256:party-1", ActiveAtCheck: false, TargetOK: true, Verdict: "allow"}},
				},
			},
		},
		{
			name:    "state_machine_illegal_transition",
			wantInv: conformance.InvStateMachine,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-8", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.write"}, Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 2, RequestID: "m-8", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "StateMachineTransition", StateMachineTransition: &conformance.StateMachineTransitionAction{Table: "Issue", RowID: "row-1", Field: "status", FromState: "draft", ToState: "closed", Accepted: true}},
				},
			},
		},
		{
			name:    "state_machine_terminal_state_exit",
			wantInv: conformance.InvStateMachine,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-9", Service: "tracker-api", RuntimeLang: "ts",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.write"}, Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 2, RequestID: "m-9", Service: "tracker-api", RuntimeLang: "ts",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "StateMachineTransition", StateMachineTransition: &conformance.StateMachineTransitionAction{Table: "Issue", RowID: "row-1", Field: "status", FromState: "closed", ToState: "open", Accepted: true}},
				},
			},
		},
		{
			name:    "state_machine_stale_tracked_state_across_requests",
			wantInv: conformance.InvStateMachine,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-10a", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.write"}, Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 2, RequestID: "m-10a", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "StateMachineTransition", StateMachineTransition: &conformance.StateMachineTransitionAction{Table: "Issue", RowID: "row-1", Field: "status", FromState: "draft", ToState: "open", Accepted: true}},
				},
				{
					SchemaVersion: 1, Seq: 3, RequestID: "m-10b", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.write"}, Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 4, RequestID: "m-10b", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "StateMachineTransition", StateMachineTransition: &conformance.StateMachineTransitionAction{Table: "Issue", RowID: "row-1", Field: "status", FromState: "draft", ToState: "open", Accepted: true}},
				},
			},
		},
		{
			name:    "fence_non_monotonic_same_value",
			wantInv: conformance.InvFenceMonotonic,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-11", Service: "tracker-api", RuntimeLang: "rust",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.write"}, Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 2, RequestID: "m-11", Service: "tracker-api", RuntimeLang: "rust",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "FenceAdvance", FenceAdvance: &conformance.FenceAdvanceAction{Table: "Issue", RowID: "row-1", Field: "revision", PrevValue: 2, NextValue: 2, Accepted: true}},
				},
			},
		},
		{
			name:    "fence_stale_concurrent_write",
			wantInv: conformance.InvFenceMonotonic,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-12a", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.write"}, Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 2, RequestID: "m-12a", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "FenceAdvance", FenceAdvance: &conformance.FenceAdvanceAction{Table: "Issue", RowID: "row-1", Field: "revision", PrevValue: 0, NextValue: 1, Accepted: true}},
				},
				{
					SchemaVersion: 1, Seq: 3, RequestID: "m-12b", Service: "tracker-api", RuntimeLang: "ts",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "PATCH /api/issues/{id}", RequiredPermissions: []string{"issues.write"}, GrantedPermissions: []string{"issues.write"}, Verdict: "allow"}},
				},
				{
					SchemaVersion: 1, Seq: 4, RequestID: "m-12b", Service: "tracker-api", RuntimeLang: "ts",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "FenceAdvance", FenceAdvance: &conformance.FenceAdvanceAction{Table: "Issue", RowID: "row-1", Field: "revision", PrevValue: 0, NextValue: 1, Accepted: true}},
				},
			},
		},
		{
			name:    "sanitized_errors_flag_false",
			wantInv: conformance.InvSanitizedErrors,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-13", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "ErrorEmit", ErrorEmit: &conformance.ErrorEmitAction{Status: 500, Code: "internal_error", InSanitizedAlphabet: false}},
				},
			},
		},
		{
			name:    "sanitized_errors_independent_alphabet_rejects_raw_db_code",
			wantInv: conformance.InvSanitizedErrors,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-14", Service: "tracker-api", RuntimeLang: "ts",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					// Even if a buggy emitter falsely claims in_sanitized_alphabet=true,
					// the independent checker rejects raw constraint / SQLSTATE codes.
					Action: conformance.TraceAction{Type: "ErrorEmit", ErrorEmit: &conformance.ErrorEmitAction{Status: 409, Code: "pg_23505_issues_slug_key", InSanitizedAlphabet: true}},
				},
			},
		},
		{
			name:    "coverage_breach_impl_bug",
			wantInv: conformance.InvNoCoverageBreach,
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-15", Service: "tracker-api", RuntimeLang: "rust",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "none"),
					Action:        conformance.TraceAction{Type: "ImplBug", ImplBug: &conformance.ImplBugAction{Seam: "auth_gate", Detail: "seam exited without recording action"}},
				},
			},
		},
		{
			name:    "coverage_breach_empty_trace",
			wantInv: conformance.InvNoCoverageBreach,
			steps:   nil,
		},
		{
			name:    "coverage_breach_missing_required_action",
			wantInv: conformance.InvNoCoverageBreach,
			opts:    conformance.CheckOptions{RequireActions: []string{conformance.ActionAuthCheck, conformance.ActionErrorEmit}},
			steps: []conformance.TraceStep{
				{
					SchemaVersion: 1, Seq: 1, RequestID: "m-16", Service: "tracker-api", RuntimeLang: "go",
					AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
					Action:        conformance.TraceAction{Type: "AuthCheck", AuthCheck: &conformance.AuthCheckAction{Route: "GET /api/issues", RequiredPermissions: []string{"issues.read"}, GrantedPermissions: []string{"issues.read"}, Verdict: "allow"}},
				},
			},
			wantSubstr: "ErrorEmit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := conformance.Check(model, tc.steps, tc.opts)
			if report.Passed {
				t.Fatalf("expected mutation %q to FAIL with %s, but checker PASSED", tc.name, tc.wantInv)
			}
			found := false
			for _, v := range report.Violations {
				if v.Invariant == tc.wantInv {
					if tc.wantSubstr == "" || strings.Contains(v.Detail, tc.wantSubstr) || strings.Contains(v.Action, tc.wantSubstr) {
						found = true
						break
					}
				}
			}
			if !found {
				t.Fatalf("expected violation %s in report, got:\n%s", tc.wantInv, report.FormatHuman())
			}
		})
	}
}

func TestAllowEmptyOption(t *testing.T) {
	model := conformance.BuildModel(buildTestSchemas())
	report := conformance.Check(model, nil, conformance.CheckOptions{AllowEmpty: true})
	if !report.Passed {
		t.Fatalf("expected empty trace with AllowEmpty=true to pass, got:\n%s", report.FormatHuman())
	}
}

func TestSchemaDeclaredErrorCodeAccepted(t *testing.T) {
	model := conformance.BuildModel(buildTestSchemas())
	steps := []conformance.TraceStep{
		{
			SchemaVersion: 1, Seq: 1, RequestID: "doc-err-1", Service: "tracker-api", RuntimeLang: "go",
			AbstractState: baseState("tenant-a", "sha256:u1", "user", "allow"),
			Action:        conformance.TraceAction{Type: "ErrorEmit", ErrorEmit: &conformance.ErrorEmitAction{Status: 409, Code: "issue_locked", InSanitizedAlphabet: true}},
		},
	}
	report := conformance.Check(model, steps, conformance.CheckOptions{})
	if !report.Passed {
		t.Fatalf("expected schema-declared error code issue_locked to pass, got:\n%s", report.FormatHuman())
	}
}
