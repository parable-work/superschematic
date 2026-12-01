package identity_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
)

const sqliteRoleProposalDDL = `
CREATE TABLE user_role_proposal (
	id TEXT PRIMARY KEY DEFAULT (
		lower(hex(randomblob(4))) || '-' ||
		lower(hex(randomblob(2))) || '-4' ||
		substr(lower(hex(randomblob(2))), 2) || '-' ||
		substr('89ab', abs(random()) % 4 + 1, 1) ||
		substr(lower(hex(randomblob(2))), 2) || '-' ||
		lower(hex(randomblob(6)))
	),
	kind TEXT NOT NULL,
	status TEXT NOT NULL,
	role_id TEXT NOT NULL REFERENCES role(id) ON DELETE CASCADE,
	user_id TEXT REFERENCES "user"(id) ON DELETE CASCADE,
	role_name TEXT,
	permissions TEXT,
	proposed_by_id TEXT NOT NULL REFERENCES "user"(id) ON DELETE CASCADE,
	proposed_at TEXT NOT NULL,
	decided_by_id TEXT REFERENCES "user"(id) ON DELETE SET NULL,
	decided_at TEXT
);
CREATE INDEX idx_user_role_proposal_status ON user_role_proposal(status);
`

const postgresRoleProposalDDL = `
CREATE TABLE user_role_proposal (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	kind TEXT NOT NULL,
	status TEXT NOT NULL,
	role_id UUID NOT NULL REFERENCES role(id) ON DELETE CASCADE,
	user_id UUID REFERENCES "user"(id) ON DELETE CASCADE,
	role_name TEXT,
	permissions TEXT[],
	proposed_by_id UUID NOT NULL REFERENCES "user"(id) ON DELETE CASCADE,
	proposed_at TIMESTAMPTZ NOT NULL,
	decided_by_id UUID REFERENCES "user"(id) ON DELETE SET NULL,
	decided_at TIMESTAMPTZ
);
CREATE INDEX idx_user_role_proposal_status ON user_role_proposal(status);
`

func roleProposalDescriptorJSON(t *testing.T) []byte {
	t.Helper()
	return descriptorJSON(t, func(d map[string]any) {
		d["roleProposal"] = map[string]any{
			"table": "user_role_proposal",
			"columns": map[string]any{
				"id":          "id",
				"kind":        "kind",
				"status":      "status",
				"role":        "role_id",
				"user":        "user_id",
				"roleName":    "role_name",
				"permissions": "permissions",
				"proposedBy":  "proposed_by_id",
				"proposedAt":  "proposed_at",
				"decidedBy":   "decided_by_id",
				"decidedAt":   "decided_at",
			},
		}
	})
}

func applyRoleProposalDDL(t *testing.T, db testDB) {
	t.Helper()
	ddl := sqliteRoleProposalDDL
	if db.dialect == identity.Postgres {
		ddl = postgresRoleProposalDDL
	}
	if _, err := db.db.Exec(ddl); err != nil {
		t.Fatalf("apply role proposal DDL: %v", err)
	}
}

func TestParseDescriptorRoleProposal(t *testing.T) {
	d, err := identity.ParseDescriptor(roleProposalDescriptorJSON(t))
	if err != nil {
		t.Fatalf("ParseDescriptor with roleProposal: %v", err)
	}
	if d.RoleProposal == nil || d.RoleProposal.Table != "user_role_proposal" {
		t.Fatalf("RoleProposal = %+v", d.RoleProposal)
	}
	// Refuses roleProposal without role/roleGrant.
	bad := descriptorJSON(t, func(m map[string]any) {
		delete(m, "role")
		delete(m, "roleGrant")
		m["roleProposal"] = map[string]any{
			"table": "user_role_proposal",
			"columns": map[string]any{
				"id": "id", "kind": "kind", "status": "status",
				"role": "role_id", "user": "user_id", "roleName": "role_name",
				"permissions": "permissions", "proposedBy": "proposed_by_id",
				"proposedAt": "proposed_at", "decidedBy": "decided_by_id",
				"decidedAt": "decided_at",
			},
		}
	})
	if _, err := identity.ParseDescriptor(bad); err == nil {
		t.Fatal("expected error for roleProposal without role")
	}
}

func TestRoleProposalsStoreAndTrigger(t *testing.T) {
	for _, db := range databases(t) {
		t.Run(string(db.dialect), func(t *testing.T) {
			applyRoleProposalDDL(t, db)
			// Add a grant audit trigger on SQLite mimicking @enqueueOnChange(..., { of: "grants" }).
			if db.dialect == identity.SQLite {
				if _, err := db.db.Exec(`
					CREATE TABLE grant_events (id INTEGER PRIMARY KEY AUTOINCREMENT, user_id TEXT NOT NULL, role_id TEXT NOT NULL);
					CREATE TRIGGER trg_grant_event AFTER INSERT ON user_role_grant
					BEGIN
						INSERT INTO grant_events (user_id, role_id) VALUES (NEW.user_id, NEW.role_id);
					END;
				`); err != nil {
					t.Fatalf("create grant trigger: %v", err)
				}
			}
			store, err := identity.NewSQLStore(db.db, db.dialect, roleProposalDescriptorJSON(t))
			if err != nil {
				t.Fatal(err)
			}
			if !store.HasRoleProposals() {
				t.Fatal("HasRoleProposals = false")
			}

			ctx := context.Background()
			t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
			proposer, err := store.CreateUser(ctx, identity.NewUser{Login: "proposer@example.com", Name: "Proposer", PasswordHash: "h", At: t0})
			if err != nil {
				t.Fatal(err)
			}
			reviewer, err := store.CreateUser(ctx, identity.NewUser{Login: "reviewer@example.com", Name: "Reviewer", PasswordHash: "h", At: t0})
			if err != nil {
				t.Fatal(err)
			}
			target, err := store.CreateUser(ctx, identity.NewUser{Login: "target@example.com", Name: "Target", PasswordHash: "h", At: t0})
			if err != nil {
				t.Fatal(err)
			}
			role, err := store.CreateRole(ctx, "editor", []string{"docs.read"})
			if err != nil {
				t.Fatal(err)
			}
			otherRole, err := store.CreateRole(ctx, "auditor", []string{"audit.read"})
			if err != nil {
				t.Fatal(err)
			}

			// 1. Propose updateRole: pending, does not mutate role yet.
			editProp, err := store.CreateRoleProposal(ctx, identity.NewRoleProposal{
				Kind:        identity.RoleProposalKindUpdateRole,
				RoleID:      role.ID,
				RoleName:    "senior-editor",
				Permissions: []string{"docs.read", "docs.write"},
				ProposedBy:  proposer.ID,
				ProposedAt:  t0.Add(time.Minute),
			})
			if err != nil {
				t.Fatalf("CreateRoleProposal(updateRole): %v", err)
			}
			if editProp.Status != identity.RoleProposalStatusPending || editProp.RoleName != "senior-editor" {
				t.Fatalf("unexpected edit proposal: %+v", editProp)
			}
			gotRole, err := store.GetRole(ctx, role.ID)
			if err != nil || gotRole.Name != "editor" {
				t.Fatalf("role mutated before approval: %+v, %v", gotRole, err)
			}

			// Self-approval refused.
			if _, err := store.ApproveRoleProposal(ctx, editProp.ID, proposer.ID, t0.Add(2*time.Minute)); !errors.Is(err, identity.ErrSelfApproval) {
				t.Fatalf("self-approval err = %v, want ErrSelfApproval", err)
			}

			// Reviewer approves updateRole atomically.
			approvedEdit, err := store.ApproveRoleProposal(ctx, editProp.ID, reviewer.ID, t0.Add(2*time.Minute))
			if err != nil {
				t.Fatalf("ApproveRoleProposal(updateRole): %v", err)
			}
			if approvedEdit.Status != identity.RoleProposalStatusApproved || approvedEdit.DecidedBy != reviewer.ID || approvedEdit.DecidedAt == nil {
				t.Fatalf("unexpected approved edit: %+v", approvedEdit)
			}
			gotRole, err = store.GetRole(ctx, role.ID)
			if err != nil || gotRole.Name != "senior-editor" || !slices.Equal(gotRole.Permissions, []string{"docs.read", "docs.write"}) {
				t.Fatalf("role after approval = %+v, %v", gotRole, err)
			}

			// Already-decided cannot be approved or denied again.
			if _, err := store.ApproveRoleProposal(ctx, editProp.ID, reviewer.ID, t0.Add(3*time.Minute)); !errors.Is(err, identity.ErrNotPending) {
				t.Fatalf("re-approve err = %v, want ErrNotPending", err)
			}
			if _, err := store.DenyRoleProposal(ctx, editProp.ID, reviewer.ID, t0.Add(3*time.Minute)); !errors.Is(err, identity.ErrNotPending) {
				t.Fatalf("deny approved err = %v, want ErrNotPending", err)
			}

			// 2. Propose grantRole: does not grant or fire trigger until approved.
			grantProp, err := store.CreateRoleProposal(ctx, identity.NewRoleProposal{
				Kind:       identity.RoleProposalKindGrantRole,
				RoleID:     role.ID,
				UserID:     target.ID,
				ProposedBy: proposer.ID,
				ProposedAt: t0.Add(4 * time.Minute),
			})
			if err != nil {
				t.Fatalf("CreateRoleProposal(grantRole): %v", err)
			}
			if db.dialect == identity.SQLite {
				var count int
				if err := db.db.QueryRow(`SELECT COUNT(*) FROM grant_events`).Scan(&count); err != nil || count != 0 {
					t.Fatalf("grant_events before approval = %d, %v; want 0", count, err)
				}
			}
			approvedGrant, err := store.ApproveRoleProposal(ctx, grantProp.ID, reviewer.ID, t0.Add(5*time.Minute))
			if err != nil {
				t.Fatalf("ApproveRoleProposal(grantRole): %v", err)
			}
			if approvedGrant.Status != identity.RoleProposalStatusApproved {
				t.Fatalf("unexpected approved grant: %+v", approvedGrant)
			}
			roles, err := store.UserRoles(ctx, target.ID)
			if err != nil || len(roles) != 1 || roles[0].ID != role.ID {
				t.Fatalf("target roles after grant approval = %+v, %v", roles, err)
			}
			if db.dialect == identity.SQLite {
				var count int
				if err := db.db.QueryRow(`SELECT COUNT(*) FROM grant_events`).Scan(&count); err != nil || count != 1 {
					t.Fatalf("grant_events after approval = %d, %v; want 1", count, err)
				}
			}

			// 3. Propose and deny.
			denyProp, err := store.CreateRoleProposal(ctx, identity.NewRoleProposal{
				Kind:       identity.RoleProposalKindGrantRole,
				RoleID:     otherRole.ID,
				UserID:     target.ID,
				ProposedBy: proposer.ID,
				ProposedAt: t0.Add(6 * time.Minute),
			})
			if err != nil {
				t.Fatal(err)
			}
			denied, err := store.DenyRoleProposal(ctx, denyProp.ID, reviewer.ID, t0.Add(7*time.Minute))
			if err != nil || denied.Status != identity.RoleProposalStatusDenied || denied.DecidedBy != reviewer.ID {
				t.Fatalf("DenyRoleProposal = %+v, %v", denied, err)
			}
			if _, err := store.DenyRoleProposal(ctx, denyProp.ID, reviewer.ID, t0.Add(8*time.Minute)); !errors.Is(err, identity.ErrNotPending) {
				t.Fatalf("re-deny err = %v, want ErrNotPending", err)
			}

			// 4. List filtering by status.
			all, err := store.ListRoleProposals(ctx, "")
			if err != nil || len(all) != 3 {
				t.Fatalf("ListRoleProposals('') = %d, %v; want 3", len(all), err)
			}
			deniedList, err := store.ListRoleProposals(ctx, identity.RoleProposalStatusDenied)
			if err != nil || len(deniedList) != 1 || deniedList[0].ID != denyProp.ID {
				t.Fatalf("ListRoleProposals('denied') = %+v, %v", deniedList, err)
			}

			// 5. Missing proposal returns ErrNotFound.
			if _, err := store.ApproveRoleProposal(ctx, "00000000-0000-4000-8000-000000000000", reviewer.ID, t0.Add(9*time.Minute)); !errors.Is(err, identity.ErrNotFound) {
				t.Fatalf("missing approve err = %v, want ErrNotFound", err)
			}
			if _, err := store.DenyRoleProposal(ctx, "00000000-0000-4000-8000-000000000000", reviewer.ID, t0.Add(9*time.Minute)); !errors.Is(err, identity.ErrNotFound) {
				t.Fatalf("missing deny err = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestRoleReviewHTTPFlow(t *testing.T) {
	db := testDB{dialect: identity.SQLite, db: openSQLite(t)}
	applyRoleProposalDDL(t, db)
	h := newHarnessOver(t, db, roleProposalDescriptorJSON(t), testConfig, false,
		identity.WithRoleReview(identity.RoleReview{Permission: "identity.roles.review"}),
	)
	cfg, err := identity.ParseConfig([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	now := h.clock.Now()
	ctx := context.Background()
	hash, err := identity.HashPassword(adminPassword, cfg.Argon2Params())
	if err != nil {
		t.Fatal(err)
	}
	// Proposer holds identity.roles.write, docs, AND identity.roles.review (to verify self-approval is refused!).
	_, proposer, err := h.store.Bootstrap(ctx, identity.NewBootstrap{
		Role:        "admin",
		Permissions: []string{"identity", "docs"},
		User:        identity.NewUser{Login: "proposer@example.com", Name: "Proposer", PasswordHash: hash, At: now},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Dedicated reviewer holds ONLY identity.roles.review.
	revRole, err := h.store.CreateRole(ctx, "reviewer", []string{"identity.roles.review"})
	if err != nil {
		t.Fatal(err)
	}
	reviewer, err := h.store.CreateUser(ctx, identity.NewUser{Login: "reviewer@example.com", Name: "Reviewer", PasswordHash: hash, At: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.GrantRole(ctx, reviewer.ID, revRole.ID, now); err != nil {
		t.Fatal(err)
	}
	// Writer holds ONLY identity.roles.write (no review permission).
	writerRole, err := h.store.CreateRole(ctx, "writer", []string{"identity.roles.write", "docs"})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := h.store.CreateUser(ctx, identity.NewUser{Login: "writer@example.com", Name: "Writer", PasswordHash: hash, At: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.GrantRole(ctx, writer.ID, writerRole.ID, now); err != nil {
		t.Fatal(err)
	}
	// Member is the grant target; targetRole is edited and granted.
	member, err := h.store.CreateUser(ctx, identity.NewUser{Login: "member@example.com", Name: "Member", PasswordHash: hash, At: now})
	if err != nil {
		t.Fatal(err)
	}
	targetRole, err := h.store.CreateRole(ctx, "viewer", []string{"docs.read"})
	if err != nil {
		t.Fatal(err)
	}

	proposerTok := bearer(h.login("proposer@example.com", adminPassword))
	reviewerTok := bearer(h.login("reviewer@example.com", adminPassword))
	writerTok := bearer(h.login("writer@example.com", adminPassword))

	// Direct UpdateRole / GrantRole service calls are refused when roleReview is configured.
	if _, err := h.svc.UpdateRole(ctx, identity.Principal{ID: proposer.ID, Permissions: []string{"identity", "docs"}}, targetRole.ID, identity.RoleInput{Name: "x", Permissions: []string{}}); err == nil {
		t.Fatal("expected direct UpdateRole to fail when role review is active")
	}
	if _, err := h.svc.GrantRole(ctx, identity.Principal{ID: proposer.ID, Permissions: []string{"identity", "docs"}}, member.ID, targetRole.ID); err == nil {
		t.Fatal("expected direct GrantRole to fail when role review is active")
	}

	// PUT /auth/admin/roles/{id} proposes a role edit (with empty permissions slice preserved on the wire).
	resp := h.do(http.MethodPut, "/auth/admin/roles/"+targetRole.ID, map[string]any{"name": "viewer-v2", "permissions": []string{}}, proposerTok...)
	if resp.status != http.StatusOK {
		t.Fatalf("PUT role status=%d body=%+v", resp.status, resp.body)
	}
	editData := resp.data()
	editID, _ := editData["id"].(string)
	if editData["status"] != "pending" || editData["kind"] != "updateRole" {
		t.Fatalf("unexpected proposal envelope: %+v", editData)
	}
	if perms, exists := editData["permissions"]; !exists || perms == nil {
		t.Fatalf("expected empty permissions array on updateRole proposal, got %+v", editData)
	}

	// Writer without review permission gets 403 listing/approving/denying.
	if r := h.do(http.MethodGet, "/auth/admin/role-proposals", nil, writerTok...); r.status != http.StatusForbidden {
		t.Fatalf("writer list status=%d, want 403", r.status)
	}
	if r := h.do(http.MethodPost, "/auth/admin/role-proposals/"+editID+"/approve", nil, writerTok...); r.status != http.StatusForbidden {
		t.Fatalf("writer approve status=%d, want 403", r.status)
	}

	// Proposer self-approval is refused 403 even though proposer holds identity.roles.review!
	if r := h.do(http.MethodPost, "/auth/admin/role-proposals/"+editID+"/approve", nil, proposerTok...); r.status != http.StatusForbidden || r.code() != identity.CodeForbidden {
		t.Fatalf("self-approval status=%d code=%q, want 403 forbidden", r.status, r.code())
	}

	// Reviewer lists pending proposals.
	listResp := h.do(http.MethodGet, "/auth/admin/role-proposals?status=pending", nil, reviewerTok...)
	if listResp.status != http.StatusOK || len(listResp.list()) != 1 {
		t.Fatalf("list pending status=%d body=%+v", listResp.status, listResp.body)
	}
	// Invalid status filter -> 400.
	if badResp := h.do(http.MethodGet, "/auth/admin/role-proposals?status=bogus", nil, reviewerTok...); badResp.status != http.StatusBadRequest {
		t.Fatalf("invalid status filter code=%d, want 400", badResp.status)
	}

	// Reviewer approves edit proposal -> 200 and role updated!
	approveResp := h.do(http.MethodPost, "/auth/admin/role-proposals/"+editID+"/approve", nil, reviewerTok...)
	if approveResp.status != http.StatusOK || approveResp.data()["status"] != "approved" {
		t.Fatalf("approve status=%d body=%+v", approveResp.status, approveResp.body)
	}
	// Re-approving -> 409 not_pending.
	if r := h.do(http.MethodPost, "/auth/admin/role-proposals/"+editID+"/approve", nil, reviewerTok...); r.status != http.StatusConflict || r.code() != identity.CodeNotPending {
		t.Fatalf("replay approve status=%d code=%q, want 409 not_pending", r.status, r.code())
	}

	// PUT /auth/admin/users/{id}/roles/{roleId} proposes a grantRole.
	grantResp := h.do(http.MethodPut, "/auth/admin/users/"+member.ID+"/roles/"+targetRole.ID, nil, proposerTok...)
	if grantResp.status != http.StatusOK {
		t.Fatalf("PUT grant status=%d body=%+v", grantResp.status, grantResp.body)
	}
	grantData := grantResp.data()
	grantID, _ := grantData["id"].(string)
	if _, hasPerms := grantData["permissions"]; hasPerms {
		t.Fatalf("grantRole proposal should omit permissions, got %+v", grantData)
	}
	// Reviewer denies grant proposal -> 200; re-denying -> 409.
	if r := h.do(http.MethodPost, "/auth/admin/role-proposals/"+grantID+"/deny", nil, reviewerTok...); r.status != http.StatusOK || r.data()["status"] != "denied" {
		t.Fatalf("deny status=%d body=%+v", r.status, r.body)
	}
	if r := h.do(http.MethodPost, "/auth/admin/role-proposals/"+grantID+"/deny", nil, reviewerTok...); r.status != http.StatusConflict || r.code() != identity.CodeNotPending {
		t.Fatalf("re-deny status=%d code=%q, want 409 not_pending", r.status, r.code())
	}

	// Missing proposal -> 404.
	if r := h.do(http.MethodPost, "/auth/admin/role-proposals/00000000-0000-4000-8000-000000000000/approve", nil, reviewerTok...); r.status != http.StatusNotFound {
		t.Fatalf("missing approve status=%d, want 404", r.status)
	}
	// Stale proposal when target role is deleted -> 404.
	staleResp := h.do(http.MethodPut, "/auth/admin/users/"+member.ID+"/roles/"+targetRole.ID, nil, proposerTok...)
	staleID, _ := staleResp.data()["id"].(string)
	if err := h.store.DeleteRole(ctx, targetRole.ID); err != nil {
		t.Fatal(err)
	}
	if r := h.do(http.MethodPost, "/auth/admin/role-proposals/"+staleID+"/approve", nil, reviewerTok...); r.status != http.StatusNotFound {
		t.Fatalf("stale approve status=%d body=%+v, want 404", r.status, r.body)
	}
}
