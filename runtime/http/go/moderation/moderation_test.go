package moderation_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/moderation"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	_ "modernc.org/sqlite"
)

func openModerationDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ddl := `
		CREATE TABLE post (
			id TEXT PRIMARY KEY,
			body TEXT NOT NULL,
			created_by TEXT NOT NULL,
			scope_id TEXT NOT NULL DEFAULT '',
			private_to TEXT,
			moderation_removed_at TEXT,
			moderation_tombstone_reason TEXT,
			moderation_removed_by TEXT
		);
		CREATE TABLE moderation_report (
			id TEXT PRIMARY KEY,
			scope_id TEXT NOT NULL DEFAULT '',
			target_type TEXT NOT NULL,
			target_id TEXT NOT NULL,
			target_author_id TEXT,
			reporter_id TEXT NOT NULL,
			reason TEXT NOT NULL,
			note TEXT,
			status TEXT NOT NULL DEFAULT 'open',
			created_at TEXT NOT NULL,
			resolved_at TEXT,
			resolved_by TEXT
		);
		CREATE UNIQUE INDEX uq_moderation_report_open_report
			ON moderation_report (scope_id, target_type, target_id, reporter_id)
			WHERE status = 'open';
		CREATE TABLE moderation_restriction (
			id TEXT PRIMARY KEY,
			scope_id TEXT NOT NULL DEFAULT '',
			principal_id TEXT NOT NULL,
			kind TEXT NOT NULL,
			sanitized_reason TEXT NOT NULL,
			internal_note TEXT,
			issued_by TEXT NOT NULL,
			starts_at TEXT NOT NULL,
			expires_at TEXT,
			revoked_at TEXT
		);
		CREATE TABLE moderation_decision (
			id TEXT PRIMARY KEY,
			scope_id TEXT NOT NULL DEFAULT '',
			decision_kind TEXT NOT NULL,
			actor_id TEXT NOT NULL,
			target_type TEXT NOT NULL,
			target_id TEXT NOT NULL,
			restricted_principal_id TEXT,
			sanitized_reason TEXT NOT NULL,
			internal_reason TEXT,
			report_ids TEXT NOT NULL,
			enforced_at TEXT NOT NULL
		);
		CREATE TABLE platform_escalation_queue (
			id TEXT PRIMARY KEY,
			report_ids TEXT NOT NULL,
			scope_id TEXT NOT NULL DEFAULT '',
			target_type TEXT NOT NULL,
			target_id TEXT NOT NULL,
			target_snapshot TEXT NOT NULL,
			escalated_by TEXT NOT NULL,
			reason TEXT NOT NULL,
			internal_note TEXT,
			state TEXT NOT NULL DEFAULT 'ready',
			attempts INTEGER NOT NULL DEFAULT 0
		);
	`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestModerationAuthSeamAndGuardrailsGo(t *testing.T) {
	db := openModerationDB(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	if _, err := db.Exec(`INSERT INTO post (id, body, created_by, scope_id) VALUES ('post-1', 'bad text', 'user-bad', 'scope-a')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO post (id, body, created_by, scope_id, private_to) VALUES ('post-priv', 'secret', 'user-bad', 'scope-a', 'user-bad')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO post (id, body, created_by, scope_id) VALUES ('post-mod', 'mod text', 'mod-2', 'scope-a')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO post (id, body, created_by, scope_id) VALUES ('post-owner', 'owner text', 'owner-1', 'scope-a')`); err != nil {
		t.Fatal(err)
	}

	store := memorystore.NewInProcess("test-mod")
	revocationsCh := make(chan moderation.BanRevocationEvent, 4)
	sub, err := moderation.SubscribeBanRevocations(ctx, store, func(ev moderation.BanRevocationEvent) {
		revocationsCh <- ev
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()

	svc := moderation.NewService(moderation.ServiceOptions{
		DB:                db,
		ReportsTable:      "moderation_report",
		RestrictionsTable: "moderation_restriction",
		AuditTable:        "moderation_decision",
		EscalationsTable:  "platform_escalation_queue",
		MemoryStore:       store,
		Now:               clock,
		Targets: map[string]moderation.TargetConfig{
			"Post": {
				Table:               "Post",
				SQLTable:            "post",
				KeyColumn:           "id",
				Reasons:             []string{"spam", "harassment", "illegal"},
				ModeratorPermission: "moderation.act",
				EscalatePermission:  "moderation.escalate",
				OwnerPermission:     "moderation.owner",
				TombstoneField:      "body",
				AuthorField:         "created_by",
				AuthorColumn:        "created_by",
			},
		},
		ReadTarget: func(ctx context.Context, actor session.Caller, targetType, targetID string) (map[string]any, error) {
			var id, body, createdBy string
			var privateTo sql.NullString
			err := db.QueryRowContext(ctx, `SELECT id, body, created_by, private_to FROM post WHERE id = ?`, targetID).Scan(&id, &body, &createdBy, &privateTo)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			if privateTo.Valid && privateTo.String != "" && privateTo.String != actor.Subject {
				return nil, nil
			}
			return map[string]any{"id": id, "body": body, "created_by": createdBy}, nil
		},
		PermissionsOf: func(_ context.Context, principalID, _ string) ([]string, error) {
			switch principalID {
			case "mod-2":
				return []string{"moderation.act"}, nil
			case "owner-1":
				return []string{"moderation.act", "moderation.owner"}, nil
			default:
				return nil, nil
			}
		},
		Notifier: moderation.NotifierFunc(func(context.Context, string, string, map[string]any) error {
			return errors.New("notifier adapter unavailable")
		}),
	})

	// 1. Private row report -> 404; valid report -> open; duplicate -> 409 duplicate_report
	reporter := session.Caller{Subject: "rep-1", Kind: access.KindUser}
	if _, err := svc.Report(ctx, reporter, moderation.ReportInput{ScopeID: "scope-a", TargetType: "Post", TargetID: "post-priv", Reason: "spam"}); err == nil {
		t.Fatal("expected 404 for private row")
	} else if pe, ok := err.(*moderation.ProblemError); !ok || pe.Status != http.StatusNotFound {
		t.Fatalf("got %v, want 404", err)
	}
	receipt, err := svc.Report(ctx, reporter, moderation.ReportInput{ScopeID: "scope-a", TargetType: "Post", TargetID: "post-1", Reason: "spam", Note: "private"})
	if err != nil {
		t.Fatalf("report failed: %v", err)
	}
	if _, err := svc.Report(ctx, reporter, moderation.ReportInput{ScopeID: "scope-a", TargetType: "Post", TargetID: "post-1", Reason: "harassment"}); err == nil {
		t.Fatal("expected 409 duplicate_report")
	} else if pe, ok := err.(*moderation.ProblemError); !ok || pe.Status != http.StatusConflict || pe.Code != moderation.CodeDuplicateReport {
		t.Fatalf("got %v, want 409 duplicate_report", err)
	}

	// 2. Peer/owner hierarchy guardrail
	modCaller := session.Caller{Subject: "mod-1", Kind: access.KindUser}
	modPerms := []string{"moderation.act", "moderation.escalate"}
	for _, targetID := range []string{"post-mod", "post-owner"} {
		_, err := svc.Act(ctx, modCaller, modPerms, moderation.ActInput{
			ScopeID:         "scope-a",
			TargetType:      "Post",
			TargetID:        targetID,
			Action:          "ban",
			SanitizedReason: "takeover",
		})
		pe, ok := err.(*moderation.ProblemError)
		if !ok || pe.Status != http.StatusForbidden || pe.Code != moderation.CodeCannotRestrictPeerOrOwner {
			t.Fatalf("%s: got %v, want 403 cannot_restrict_peer_or_owner", targetID, err)
		}
	}

	// 3. Escalation durability with frozen targetSnapshot (even while notifier errors!)
	escRes, err := svc.Act(ctx, modCaller, modPerms, moderation.ActInput{
		ScopeID:         "scope-a",
		TargetType:      "Post",
		TargetID:        "post-1",
		Action:          "escalate",
		SanitizedReason: "Severe safety concern",
		InternalNote:    "Private escalation context",
	})
	if err != nil {
		t.Fatalf("escalate failed: %v", err)
	}
	if escRes.EscalationID == "" || len(escRes.ResolvedReportIDs) != 1 || escRes.ResolvedReportIDs[0] != receipt.ReportID {
		t.Fatalf("unexpected escalate result: %+v", escRes)
	}
	var snapshotJSON, reportsJSON, state string
	if err := db.QueryRow(`SELECT target_snapshot, report_ids, state FROM platform_escalation_queue WHERE id = ?`, escRes.EscalationID).Scan(&snapshotJSON, &reportsJSON, &state); err != nil {
		t.Fatalf("escalation not persisted: %v", err)
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(snapshotJSON), &snap); err != nil {
		t.Fatal(err)
	}
	if snap["body"] != "bad text" {
		t.Fatalf("target_snapshot = %v, want body='bad text'", snap)
	}
	if want := `["` + receipt.ReportID + `"]`; reportsJSON != want || state != "ready" {
		t.Fatalf("the escalation holds %s, %s, want %s, ready", reportsJSON, state, want)
	}

	// 4. Timeout user-bad (60s) -> reads 200, writes 403 account_timed_out until expiry; agent actingFor inherits!
	if _, err := svc.Act(ctx, modCaller, modPerms, moderation.ActInput{
		ScopeID:         "scope-a",
		TargetType:      "Post",
		TargetID:        "post-1",
		Action:          "timeout",
		DurationSeconds: 60,
		SanitizedReason: "Spam cooldown",
	}); err != nil {
		t.Fatalf("timeout act failed (notifier errors must not block): %v", err)
	}

	innerAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Header.Get("Authorization") {
			case "Bearer bad":
				ctx := session.ContextWithCaller(r.Context(), session.Caller{Subject: "user-bad", Kind: access.KindUser})
				next.ServeHTTP(w, r.WithContext(ctx))
			case "Bearer agent-for-bad":
				ctx := session.ContextWithCaller(r.Context(), session.Caller{
					Subject:   "agent-1",
					Kind:      access.KindAgent,
					ActingFor: &access.ActingFor{Kind: access.KindUser, Subject: "user-bad"},
				})
				next.ServeHTTP(w, r.WithContext(ctx))
			default:
				next.ServeHTTP(w, r)
			}
		})
	}
	authMW := moderation.Authenticator(svc.Reader(), innerAuth, moderation.AuthenticatorOptions{Now: clock})

	router := chi.NewRouter()
	router.Use(authMW)
	router.Get("/api/posts/{id}", func(w http.ResponseWriter, _ *http.Request) {
		response.JSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	router.Post("/api/posts", func(w http.ResponseWriter, _ *http.Request) {
		response.JSON(w, http.StatusOK, map[string]any{"created": true})
	})
	router.Post("/api/post/{id}/comments/post", func(w http.ResponseWriter, _ *http.Request) {
		response.JSON(w, http.StatusOK, map[string]any{"posted": true})
	})
	router.Post("/api/auth/logout", func(w http.ResponseWriter, _ *http.Request) {
		response.JSON(w, http.StatusOK, map[string]any{"loggedOut": true})
	})

	doReq := func(method, path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(nil))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Scope-Id", "scope-a")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	if rec := doReq(http.MethodGet, "/api/posts/post-1", "bad"); rec.Code != http.StatusOK {
		t.Fatalf("timed-out read status = %d, want 200", rec.Code)
	}
	for _, tc := range []struct {
		path, token string
	}{
		{"/api/posts", "bad"},
		{"/api/post/post-1/comments/post", "bad"},
		{"/api/posts", "agent-for-bad"},
	} {
		rec := doReq(http.MethodPost, tc.path, tc.token)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s (%s): status = %d, want 403", tc.path, tc.token, rec.Code)
		}
		var body struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if body.Code != moderation.CodeAccountTimedOut || body.Details["expiresAt"] == nil {
			t.Fatalf("%s (%s): body = %+v, want account_timed_out with expiresAt", tc.path, tc.token, body)
		}
	}

	// Mount MCP endpoint backed by the same auth-wrapped router to verify
	// timeouts allow read tools while rejecting mutating tools, and bans
	// reject /api/mcp immediately.
	mcpTools, err := mcp.ParseRouteTools(`[
		{"name":"get_post","inputSchema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]},"operation":"posts.get","method":"GET","path":"/api/posts/{id}","arguments":[{"name":"id","in":"path"}]},
		{"name":"create_post","inputSchema":{"type":"object"},"operation":"posts.create","method":"POST","path":"/api/posts","arguments":[]}
	]`)
	if err != nil {
		t.Fatal(err)
	}
	mcpHandler, err := mcp.Mount{
		API:          "test-api",
		Version:      "1.0.0",
		RequiresAuth: true,
		Tools:        mcpTools,
		Routes:       router,
	}.Handler(mcp.EndpointOptions{})
	if err != nil {
		t.Fatal(err)
	}
	router.Handle(mcp.Path, mcpHandler)

	doMCP := func(payload, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, mcp.Path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Scope-Id", "scope-a")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Timed-out user: MCP read tool succeeds; MCP mutating tool is rejected with account_timed_out.
	if rec := doMCP(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_post","arguments":{"id":"post-1"}}}`, "bad"); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "account_timed_out") {
		t.Fatalf("timed-out MCP read tool: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doMCP(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"create_post","arguments":{}}}`, "agent-for-bad"); !strings.Contains(rec.Body.String(), moderation.CodeAccountTimedOut) {
		t.Fatalf("timed-out agent MCP write tool: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// After timeout expires, writes succeed again automatically.
	now = now.Add(2 * time.Minute)
	if rec := doReq(http.MethodPost, "/api/posts", "bad"); rec.Code != http.StatusOK {
		t.Fatalf("post-expiry write status = %d, want 200", rec.Code)
	}

	// 5. Ban user-bad -> 403 account_banned for user AND agent actingFor, plus MemoryStore revocation signal!
	if _, err := svc.Act(ctx, modCaller, modPerms, moderation.ActInput{
		ScopeID:         "scope-a",
		TargetType:      "Post",
		TargetID:        "post-1",
		Action:          "ban",
		SanitizedReason: "Severe abuse",
	}); err != nil {
		t.Fatalf("ban act failed: %v", err)
	}
	select {
	case ev := <-revocationsCh:
		if ev.PrincipalID != "user-bad" || ev.Kind != "ban" {
			t.Fatalf("unexpected ban revocation event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for MemoryStore ban revocation event")
	}
	for _, token := range []string{"bad", "agent-for-bad"} {
		rec := doReq(http.MethodGet, "/api/posts/post-1", token)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("banned read (%s): status = %d, want 403", token, rec.Code)
		}
		var body struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if body.Code != moderation.CodeAccountBanned || body.Details["expiresAt"] != nil {
			t.Fatalf("banned read (%s): body = %+v", token, body)
		}
		// Banned principal/agent is also rejected immediately on /api/mcp.
		mcpRec := doMCP(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, token)
		if mcpRec.Code != http.StatusForbidden || !strings.Contains(mcpRec.Body.String(), moderation.CodeAccountBanned) {
			t.Fatalf("banned MCP (%s): status=%d body=%s", token, mcpRec.Code, mcpRec.Body.String())
		}
	}
	// Logout stays accessible while banned
	if rec := doReq(http.MethodPost, "/api/auth/logout", "bad"); rec.Code != http.StatusOK {
		t.Fatalf("logout while banned status = %d, want 200", rec.Code)
	}

	// 6. Tombstone masking helper
	view := map[string]any{"id": "post-1", "body": "bad text", "moderationRemovedBy": "mod-1"}
	moderation.ApplyTombstone(view, "2026-06-01T12:00:00Z", "Removed for spam", nil, "body", "moderation.act")
	if view["body"] != nil {
		t.Fatalf("expected body masked to nil, got %v", view["body"])
	}
	if _, leaked := view["moderationRemovedBy"]; leaked {
		t.Fatal("moderationRemovedBy leaked to non-moderator")
	}
}

// TestOwnerIsRestrictedByTheOwnerPermission runs the table the TypeScript and
// Rust runtimes run: an owner holds the target's ownerPermission or the bare
// owner, and only a holder of ownerPermission restricts one.
func TestOwnerIsRestrictedByTheOwnerPermission(t *testing.T) {
	const owner = "moderation.owner"
	for _, c := range []struct {
		ownerPermission, actor, author string
		allowed                        bool
	}{
		{owner, "moderation.owner", "moderation.owner", true},
		{owner, "moderation.owner", "owner", true},
		{owner, "moderation.owner", "moderation.act", true},
		{owner, "posts.read", "moderation.owner", false},
		{owner, "posts.read", "owner", false},
		{owner, "posts.read", "moderation.act", false},
		{owner, "posts.read", "posts.read", true},
		// The bare permission makes an owner, and gives no right over one.
		{owner, "owner", "owner", false},
		{"", "moderation.owner", "owner", false},
		{"", "moderation.owner", "moderation.act", false},
	} {
		actor := []string{"moderation.act", c.actor}
		err := moderation.CheckRestrictionHierarchy("mod-1", actor, "user-bad", []string{c.author}, "moderation.act", c.ownerPermission)
		if c.allowed {
			if err != nil {
				t.Errorf("%q: %s over %s: %v", c.ownerPermission, c.actor, c.author, err)
			}
			continue
		}
		var refused *moderation.ProblemError
		if !errors.As(err, &refused) || refused.Code != moderation.CodeCannotRestrictPeerOrOwner {
			t.Errorf("%q: %s over %s: got %v, want %s", c.ownerPermission, c.actor, c.author, err, moderation.CodeCannotRestrictPeerOrOwner)
		}
	}
}
