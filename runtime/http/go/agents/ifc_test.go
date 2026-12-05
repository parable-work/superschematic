package agents

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/ifc"
	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

func newIFCSQLiteHarness(t *testing.T, ifcMode string, maxClearance map[string]any, enableInternet, allowUntrusted bool, ifcOpts *IFCOptions) (*sqliteAgentTestHost, *Agents, RunPrincipal, string, *[]IFCAccessLogEntry) {
	t.Helper()
	h := newSQLiteAgentTestHost(t)
	// Extend the SQLite test schema with the IFC columns from #924.
	alter := []string{
		`ALTER TABLE agent ADD COLUMN ifc_mode TEXT`,
		`ALTER TABLE agent ADD COLUMN ifc_max_clearance TEXT`,
		`ALTER TABLE agent ADD COLUMN allow_untrusted_internet_with_confidential_reads INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE agent_run ADD COLUMN ifc_flow_state TEXT`,
		`ALTER TABLE agent_run ADD COLUMN ifc_egress_blocks INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE agent_run ADD COLUMN ifc_declassifications INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE agent_approval ADD COLUMN ifc_declassification TEXT`,
	}
	for _, stmt := range alter {
		if _, err := h.db.Exec(stmt); err != nil {
			t.Fatalf("alter %q: %v", stmt, err)
		}
	}
	// Register IFC columns on orchestration definitions so .Has(...) returns true.
	h.odefs.Parts["definitions"].Columns["ifcMode"] = notifications.Column{Name: "ifc_mode"}
	h.odefs.Parts["definitions"].Columns["ifcMaxClearance"] = notifications.Column{Name: "ifc_max_clearance", SQLite: notifications.SQLiteJSON}
	h.odefs.Parts["definitions"].Columns["allowUntrustedInternetWithConfidentialReads"] = notifications.Column{Name: "allow_untrusted_internet_with_confidential_reads", SQLite: notifications.SQLiteBool}
	h.odefs.Parts["runs"].Columns["ifcFlowState"] = notifications.Column{Name: "ifc_flow_state", SQLite: notifications.SQLiteJSON}
	h.odefs.Parts["runs"].Columns["ifcEgressBlocks"] = notifications.Column{Name: "ifc_egress_blocks"}
	h.odefs.Parts["runs"].Columns["ifcDeclassifications"] = notifications.Column{Name: "ifc_declassifications"}
	h.odefs.Parts["approvals"].Columns["ifcDeclassification"] = notifications.Column{Name: "ifc_declassification", SQLite: notifications.SQLiteJSON}

	limits := map[string]any{}
	if enableInternet {
		limits["enableInternet"] = true
	}
	limitsJSON, _ := json.Marshal(limits)
	var mcJSON any
	if maxClearance != nil {
		b, _ := json.Marshal(maxClearance)
		mcJSON = string(b)
	}
	allowInt := 0
	if allowUntrusted {
		allowInt = 1
	}
	agentID := "agent-1"
	runID := "run-1"
	if _, err := h.db.Exec(
		`INSERT INTO agent (id, name, role, limits, ifc_mode, ifc_max_clearance, allow_untrusted_internet_with_confidential_reads) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		agentID, "hr-assistant", "agent", string(limitsJSON), ifcMode, mcJSON, allowInt,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(
		`INSERT INTO agent_run (id, agent, agent_name, trigger, targets, status) VALUES (?, ?, ?, ?, ?, ?)`,
		runID, agentID, "hr-assistant", TriggerPrincipal, `[{"table":"CandidateNote","key":"note-1"}]`, "running",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO agent_control (id, agent, paused, warn_at) VALUES ('ctrl-all', NULL, 0, 80)`); err != nil {
		t.Fatal(err)
	}

	var logs []IFCAccessLogEntry
	merged := IFCOptions{
		Policies: []ifc.ClassificationPolicy{
			{Name: "personnel", Levels: []string{"none", "internal", "confidential"}},
		},
		Tables: map[string]ifc.TableClassification{
			"CandidateNote": {Policy: "personnel", Field: "sensitivity", Monotonic: true, OverridePermission: "personnel.declassify"},
		},
		OnAccessLog: func(_ context.Context, entry IFCAccessLogEntry) {
			logs = append(logs, entry)
		},
	}
	if ifcOpts != nil {
		if len(ifcOpts.Policies) > 0 {
			merged.Policies = ifcOpts.Policies
		}
		if len(ifcOpts.Tables) > 0 {
			merged.Tables = ifcOpts.Tables
		}
		if ifcOpts.DefaultMode != "" {
			merged.DefaultMode = ifcOpts.DefaultMode
		}
		if ifcOpts.ExpandTeams != nil {
			merged.ExpandTeams = ifcOpts.ExpandTeams
		}
		if ifcOpts.ApproverCandidates != nil {
			merged.ApproverCandidates = ifcOpts.ApproverCandidates
		}
		if ifcOpts.PrincipalClearances != nil {
			merged.PrincipalClearances = ifcOpts.PrincipalClearances
		}
		if ifcOpts.PermitsConfidentialReads != nil {
			merged.PermitsConfidentialReads = ifcOpts.PermitsConfidentialReads
		}
	}

	ag, err := New(h, Options{
		Endpoint: "http://localhost/api/agents",
		IFC:      &merged,
		Now:      func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("agents.New: %v", err)
	}
	principal := RunPrincipal{
		Principal: orchestration.Principal{
			Subject:     runID,
			Kind:        access.KindAgent,
			Permissions: []string{"*"},
		},
		Run: runID,
	}
	return h, ag, principal, runID, &logs
}

type stubIFCSandbox struct {
	started []providers.SandboxSpec
}

func (s *stubIFCSandbox) Start(_ context.Context, spec providers.SandboxSpec) (providers.SandboxInstance, error) {
	s.started = append(s.started, spec)
	return providers.SandboxInstance{ID: "sbx-1", StartedAt: time.Now()}, nil
}
func (s *stubIFCSandbox) Cancel(context.Context, string) error { return nil }
func (s *stubIFCSandbox) Status(context.Context, string) (providers.SandboxStatus, error) {
	return providers.SandboxStatus{State: providers.SandboxRunning}, nil
}
func (s *stubIFCSandbox) Cost(context.Context, string) (providers.SandboxCost, error) {
	return providers.SandboxCost{}, nil
}

func TestGoAgentsIFCEnforceAndAllowSamePrincipal(t *testing.T) {
	ctx := context.Background()
	h, ag, principal, runID, logs := newIFCSQLiteHarness(t, ifc.ModeEnforce, nil, false, false, nil)

	if DefaultAutonomy(ExternalEgress) != Ask {
		t.Fatalf("DefaultAutonomy(ExternalEgress) = %q, want ask", DefaultAutonomy(ExternalEgress))
	}

	// Read Alice's private confidential row
	snap, err := ag.ObserveRow(ctx, principal, "CandidateNote", map[string]any{
		"id":                "note-1",
		"ownerId":           "alice",
		"effectiveAudience": []string{"alice"},
		"sensitivity":       "confidential",
	}, ObserveRowOptions{})
	if err != nil {
		t.Fatalf("ObserveRow: %v", err)
	}
	if len(snap.Readers.Principals) != 1 || snap.Readers.Principals[0] != "alice" || snap.Clearances["personnel"] != 2 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// Writing another Alice private confidential row succeeds
	okOut, err := ag.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:        "CandidateNote.createOne",
		OperationClass:   InternalWrite,
		Params:           map[string]any{"body": "alice summary"},
		DestinationTable: "CandidateNote",
		DestinationRow: map[string]any{
			"ownerId":           "alice",
			"effectiveAudience": []string{"alice"},
			"sensitivity":       "confidential",
		},
	})
	if err != nil || !okOut.Allowed {
		t.Fatalf("expected Alice private write allowed, got %+v err=%v", okOut, err)
	}

	// Writing to everyone row is blocked with 403 egress_widens_readers
	blockedPub, err := ag.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:        "CandidateNote.updateOne",
		OperationClass:   InternalWrite,
		Params:           map[string]any{"body": "public leak"},
		DestinationTable: "CandidateNote",
		DestinationRow: map[string]any{
			"ownerId":           "alice",
			"effectiveAudience": nil,
			"sensitivity":       "none",
		},
	})
	if err != nil || blockedPub.Allowed || blockedPub.Status != 403 || blockedPub.Code != ifc.CodeEgressWidensReaders {
		t.Fatalf("expected 403 egress_widens_readers, got %+v err=%v", blockedPub, err)
	}

	// External egress (message_party / externalEgress) is blocked with 403
	blockedExt, err := ag.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:      "message_party",
		OperationClass: MessageParty,
		Params:         map[string]any{"channel": "email", "body": "leaked"},
	})
	if err != nil || blockedExt.Allowed || blockedExt.Status != 403 || blockedExt.Code != ifc.CodeEgressWidensReaders {
		t.Fatalf("expected 403 on message_party, got %+v err=%v", blockedExt, err)
	}

	runRow, err := ag.run(ctx, h, runID)
	if err != nil {
		t.Fatal(err)
	}
	if runRow.Int("ifcEgressBlocks") != 2 {
		t.Fatalf("ifcEgressBlocks = %d, want 2", runRow.Int("ifcEgressBlocks"))
	}
	if len(*logs) != 2 || (*logs)[0].Kind != "ifcEgressBlock" {
		t.Fatalf("expected 2 ifcEgressBlock access log entries, got %+v", *logs)
	}
}

func TestGoAgentsIFCAskDeclassifyApproverRoutingAndHashInvalidation(t *testing.T) {
	ctx := context.Background()
	h, ag, principal, runID, _ := newIFCSQLiteHarness(t, ifc.ModeAskDeclassify, nil, false, false, &IFCOptions{
		ApproverCandidates: func(_ context.Context, _ orchestration.Row, _ ifc.FlowStateSnapshot) ([]ifc.ApproverCandidate, error) {
			return []ifc.ApproverCandidate{
				{Principal: "alice", Clearances: map[string]int{"personnel": 2}},
				{Principal: "bob", Clearances: map[string]int{"personnel": 2}},
			}, nil
		},
		PrincipalClearances: func(_ context.Context, p orchestration.Principal) (map[string]int, error) {
			if p.Subject == "alice" || p.Subject == "bob" {
				return map[string]int{"personnel": 2}, nil
			}
			return map[string]int{}, nil
		},
	})

	if _, err := ag.ObserveRow(ctx, principal, "CandidateNote", map[string]any{
		"id":                "note-1",
		"ownerId":           "alice",
		"effectiveAudience": []string{"alice"},
		"sensitivity":       "confidential",
	}, ObserveRowOptions{}); err != nil {
		t.Fatal(err)
	}

	// Attempt external egress -> 428 approval_required routed strictly to Alice
	out, err := ag.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:      "message_party",
		OperationClass: MessageParty,
		Params:         map[string]any{"channel": "email", "body": "Approved summary"},
	})
	if err != nil || out.Allowed || out.Status != 428 || out.Code != "approval_required" {
		t.Fatalf("expected 428 approval_required, got %+v err=%v", out, err)
	}
	if out.Declassification == nil || len(out.Declassification.EligibleApprovers) != 1 || out.Declassification.EligibleApprovers[0] != "alice" {
		t.Fatalf("expected Alice-only eligibleApprovers, got %+v", out.Declassification)
	}

	// Bob (even holding agents.approve) is refused!
	bob := orchestration.Principal{Subject: "bob", Kind: access.KindUser, Permissions: []string{PermissionApprove}}
	if err := ag.Approve(ctx, bob, out.Approval, "api"); err == nil || !strings.Contains(err.Error(), "not inside the observed IFC reader set") {
		t.Fatalf("expected Bob approval refused, got %v", err)
	}

	// Alice approves the exact payload
	alice := orchestration.Principal{Subject: "alice", Kind: access.KindUser, Permissions: []string{PermissionApprove}}
	if err := ag.Approve(ctx, alice, out.Approval, "api"); err != nil {
		t.Fatalf("Alice Approve failed: %v", err)
	}

	// Changing 1 character of payload invalidates/supersedes the approval hash -> 428 again!
	mutated, err := ag.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:      "message_party",
		OperationClass: MessageParty,
		Params:         map[string]any{"channel": "email", "body": "Approved summary!"},
	})
	if err != nil || mutated.Allowed || mutated.Status != 428 || mutated.Approval == out.Approval {
		t.Fatalf("expected mutated payload to require fresh 428 approval, got %+v err=%v", mutated, err)
	}

	// Approve mutated payload and replay verbatim -> allowed and increments ifcDeclassifications!
	if err := ag.Approve(ctx, alice, mutated.Approval, "api"); err != nil {
		t.Fatalf("Alice Approve mutated failed: %v", err)
	}
	replayed, err := ag.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:      "message_party",
		OperationClass: MessageParty,
		Params:         map[string]any{"channel": "email", "body": "Approved summary!"},
	})
	if err != nil || !replayed.Allowed || replayed.Approval != mutated.Approval {
		t.Fatalf("expected replayed exact payload allowed, got %+v err=%v", replayed, err)
	}
	runRow, err := ag.run(ctx, h, runID)
	if err != nil {
		t.Fatal(err)
	}
	if runRow.Int("ifcDeclassifications") != 1 {
		t.Fatalf("ifcDeclassifications = %d, want 1", runRow.Int("ifcDeclassifications"))
	}
}

func TestGoAgentsIFCNarrowingWideningEmptyIntersectionAndRestartPersistence(t *testing.T) {
	ctx := context.Background()
	h, ag, principal, runID, _ := newIFCSQLiteHarness(t, ifc.ModeEnforce, nil, false, false, nil)

	// Read {alice, bob}
	if _, err := ag.ObserveRead(ctx, principal, ifc.RestrictedLabel("default", []string{"alice", "bob"}, nil), &ifc.SourceRef{Table: "Doc", Key: "d1"}); err != nil {
		t.Fatal(err)
	}
	// Narrowing to {alice} succeeds
	narrow, err := ag.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:   "Doc.createOne",
		Params:      map[string]any{"to": "alice"},
		Destination: ptrLabel(ifc.RestrictedLabel("default", []string{"alice"}, nil)),
	})
	if err != nil || !narrow.Allowed {
		t.Fatalf("expected narrowing allowed, got %+v err=%v", narrow, err)
	}
	// Widening to {alice, bob, carol} blocked
	widen, err := ag.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:   "Doc.createOne",
		Params:      map[string]any{"to": "abc"},
		Destination: ptrLabel(ifc.RestrictedLabel("default", []string{"alice", "bob", "carol"}, nil)),
	})
	if err != nil || widen.Allowed || widen.Status != 403 || widen.Error == nil || len(widen.Error.AddedReaders) != 1 || widen.Error.AddedReaders[0] != "carol" {
		t.Fatalf("expected widening blocked with carol, got %+v err=%v", widen, err)
	}

	// Simulate replica/sandbox restart with a fresh Agents instance over the same DB
	restarted, err := New(h, Options{Endpoint: "http://localhost/api/agents"})
	if err != nil {
		t.Fatal(err)
	}
	// Reading a public row on turn 2 must NOT loosen FlowState!
	snapAfterPub, err := restarted.ObserveRead(ctx, principal, ifc.PublicLabel("default"), &ifc.SourceRef{Table: "Public", Key: "p1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapAfterPub.Readers.Principals) != 2 {
		t.Fatalf("expected monotonic {alice, bob} after public read, got %+v", snapAfterPub)
	}

	// Reading disjoint {carol} produces empty intersection Only({}) -> blocks Alice too!
	snapEmpty, err := restarted.ObserveRead(ctx, principal, ifc.RestrictedLabel("default", []string{"carol"}, nil), &ifc.SourceRef{Table: "Doc", Key: "d2"})
	if err != nil {
		t.Fatal(err)
	}
	if !snapEmpty.Readers.IsEmpty() {
		t.Fatalf("expected empty reader set, got %+v", snapEmpty)
	}
	blockedEmpty, err := restarted.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:   "Doc.createOne",
		Params:      map[string]any{},
		Destination: ptrLabel(ifc.RestrictedLabel("default", []string{"alice"}, nil)),
	})
	if err != nil || blockedEmpty.Allowed || !blockedEmpty.Error.EmptyReaderSet {
		t.Fatalf("expected empty intersection block, got %+v err=%v", blockedEmpty, err)
	}
	if got, err := restarted.FlowStateOf(ctx, runID); err != nil || !got.Readers.IsEmpty() {
		t.Fatalf("FlowStateOf = %+v err=%v", got, err)
	}
}

func TestGoAgentsIFCFreshTeamExpansionAndSandboxBoundary(t *testing.T) {
	ctx := context.Background()
	teamMembers := map[string][]string{"team-hr": {"alice", "bob"}}
	failExpand := false

	_, ag, principal, _, _ := newIFCSQLiteHarness(t, ifc.ModeEnforce, nil, false, false, &IFCOptions{
		ExpandTeams: func(_ context.Context, ids []string) ([]string, error) {
			if failExpand {
				return nil, errors.New("team store unavailable")
			}
			var out []string
			for _, id := range ids {
				if members, ok := teamMembers[id]; ok {
					out = append(out, members...)
				} else {
					out = append(out, id)
				}
			}
			return out, nil
		},
	})

	if _, err := ag.ObserveRow(ctx, principal, "CandidateNote", map[string]any{
		"id":                "note-team",
		"effectiveAudience": []string{"team-hr"},
		"sensitivity":       "internal",
	}, ObserveRowOptions{}); err != nil {
		t.Fatal(err)
	}

	// Mid-run: Carol joins team-hr
	teamMembers["team-hr"] = []string{"alice", "bob", "carol"}

	// Fresh expansion at egress time detects Carol and blocks!
	out, err := ag.CheckEgress(ctx, principal, CheckEgressInput{
		Operation:        "CandidateNote.updateOne",
		Params:           map[string]any{"body": "updated"},
		DestinationTable: "CandidateNote",
		DestinationRow: map[string]any{
			"id":                "note-team",
			"effectiveAudience": []string{"team-hr"},
			"sensitivity":       "internal",
		},
	})
	if err != nil || out.Allowed || out.Error == nil || len(out.Error.AddedReaders) != 1 || out.Error.AddedReaders[0] != "carol" {
		t.Fatalf("expected fresh team expansion to block carol, got %+v err=%v", out, err)
	}

	// Fail-closed when team expansion fails
	failExpand = true
	if _, err := ag.ObserveRow(ctx, principal, "CandidateNote", map[string]any{
		"id":                "note-team",
		"effectiveAudience": []string{"team-hr"},
		"sensitivity":       "internal",
	}, ObserveRowOptions{}); err == nil {
		t.Fatal("expected fail-closed error when team expansion fails")
	}

	// SandboxSpec internet boundary: refused when maxClearance > none unless opted in
	reg, _ := ifc.NewPolicyRegistry(ifc.ClassificationPolicy{Name: "personnel", Levels: []string{"none", "internal", "confidential"}})
	refused := ifc.CheckSandboxBoundary(map[string]any{"personnel": "confidential"}, false, true, false, reg)
	if refused.Allowed {
		t.Fatalf("expected enableInternet refused with confidential maxClearance, got %+v", refused)
	}
	opted := ifc.CheckSandboxBoundary(map[string]any{"personnel": "confidential"}, false, true, true, reg)
	if !opted.Allowed || !opted.AuditedOptIn {
		t.Fatalf("expected enableInternet allowed with audited opt-in, got %+v", opted)
	}
}

func ptrLabel(l ifc.Label) *ifc.Label { return &l }
