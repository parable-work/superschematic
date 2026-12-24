package moderation_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/moderation"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// openModerationPostgres is the tables of openModerationDB in a schema of its
// own on Postgres, with the post's key and author UUID columns, as a
// generated table's Identity.UUID fields are.
func openModerationPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run moderation on Postgres")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("moderation_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, `
		CREATE TABLE post (id UUID PRIMARY KEY, body TEXT NOT NULL, created_by UUID NOT NULL);
		CREATE TABLE moderation_report (
			id UUID PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '', target_type TEXT NOT NULL, target_id TEXT NOT NULL,
			target_author_id TEXT, reporter_id TEXT NOT NULL, reason TEXT NOT NULL, note TEXT, status TEXT NOT NULL DEFAULT 'open',
			created_at TIMESTAMPTZ NOT NULL, resolved_at TIMESTAMPTZ, resolved_by TEXT);
		CREATE TABLE moderation_restriction (
			id UUID PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '', principal_id TEXT NOT NULL, kind TEXT NOT NULL,
			sanitized_reason TEXT NOT NULL, internal_note TEXT, issued_by TEXT NOT NULL,
			starts_at TIMESTAMPTZ NOT NULL, expires_at TIMESTAMPTZ, revoked_at TIMESTAMPTZ);
		CREATE TABLE moderation_decision (
			id UUID PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '', decision_kind TEXT NOT NULL, actor_id TEXT NOT NULL,
			target_type TEXT NOT NULL, target_id TEXT NOT NULL, restricted_principal_id TEXT, sanitized_reason TEXT NOT NULL,
			internal_reason TEXT, report_ids JSONB NOT NULL, enforced_at TIMESTAMPTZ NOT NULL);
	`); err != nil {
		t.Fatal(err)
	}
	return pool
}

// A database holds a UUID author hyphenated, and a caller's subject is that
// UUID in base62: a ban or a timeout made through Act holds the caller all
// the same, whichever form a restriction was stored in.
func TestRestrictionsHoldAnAuthorWhoseFieldIsAUUID(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) {
		db := openModerationDB(t)
		db.SetMaxOpenConns(1) // Each connection to :memory: is a database of its own.
		restrictionsHoldAUUIDAuthor(t, db, false, map[string]moderation.RestrictionReader{
			"NewORMRestrictions": moderation.NewORMRestrictions(db, "moderation_restriction"),
		})
	})
	t.Run("Postgres", func(t *testing.T) {
		pool := openModerationPostgres(t)
		db := stdlib.OpenDBFromPool(pool)
		t.Cleanup(func() { _ = db.Close() })
		restrictionsHoldAUUIDAuthor(t, db, true, map[string]moderation.RestrictionReader{
			"NewORMRestrictions": moderation.NewORMRestrictions(pool, "moderation_restriction"),
		})
	})
}

// A row its caller reads without its author, as a generated ORM's leaves out
// a relation's key, is reported with the author its stored row names.
func TestReportKeepsTheStoredAuthor(t *testing.T) {
	db := openModerationDB(t)
	db.SetMaxOpenConns(1) // Each connection to :memory: is a database of its own.
	if _, err := db.Exec(`INSERT INTO post (id, body, created_by) VALUES ('post-1', 'bad text', 'author')`); err != nil {
		t.Fatal(err)
	}
	svc := moderation.NewService(moderation.ServiceOptions{
		DB:                db,
		ReportsTable:      "moderation_report",
		RestrictionsTable: "moderation_restriction",
		AuditTable:        "moderation_decision",
		Targets: map[string]moderation.TargetConfig{"Post": {
			Table: "Post", SQLTable: "post", KeyColumn: "id", Reasons: []string{"spam"},
			ModeratorPermission: "moderation.act", TombstoneField: "body", AuthorField: "createdBy", AuthorColumn: "created_by",
		}},
		ReadTarget: func(_ context.Context, caller session.Caller, _, _ string) (map[string]any, error) {
			if caller.Subject != "reader" {
				return nil, nil
			}
			return map[string]any{}, nil
		},
	})
	report := func(by string) error {
		_, err := svc.Report(context.Background(), session.Caller{Subject: by, Kind: access.KindUser}, moderation.ReportInput{TargetType: "Post", TargetID: "post-1", Reason: "spam"})
		return err
	}
	if err := report("reader"); err != nil {
		t.Fatal(err)
	}
	var author string
	if err := db.QueryRow(`SELECT target_author_id FROM moderation_report`).Scan(&author); err != nil || author != "author" {
		t.Errorf("the report names the author %q, %v", author, err)
	}
	var problem *moderation.ProblemError
	if err := report("stranger"); !errors.As(err, &problem) || problem.Status != http.StatusNotFound {
		t.Errorf("a report of a row its caller may not see = %v, want 404", err)
	}
}

// IdentityPermissions are those of every role a user holds, none for someone
// the store has no user for, and an error for a store that fails.
func TestIdentityPermissions(t *testing.T) {
	down := errors.New("the store is down")
	permissionsOf := moderation.IdentityPermissions(func(_ context.Context, id string) ([]identity.Role, error) {
		switch id {
		case "mod":
			return []identity.Role{{Permissions: []string{"moderation.act"}}, {Permissions: []string{"notes.read"}}}, nil
		case "gone":
			return nil, identity.ErrNotFound
		}
		return nil, down
	})
	ctx := context.Background()
	if held, err := permissionsOf(ctx, "mod", ""); err != nil || !slices.Equal(held, []string{"moderation.act", "notes.read"}) {
		t.Errorf("mod holds %v, %v", held, err)
	}
	if held, err := permissionsOf(ctx, "gone", ""); err != nil || len(held) != 0 {
		t.Errorf("a user the store has not holds %v, %v", held, err)
	}
	if _, err := permissionsOf(ctx, "any", ""); !errors.Is(err, down) {
		t.Errorf("a failed store = %v, want its error", err)
	}
}

func restrictionsHoldAUUIDAuthor(t *testing.T, db *sql.DB, postgres bool, readers map[string]moderation.RestrictionReader) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	author, other, post := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec(fmt.Sprintf(`INSERT INTO post (id, body, created_by) VALUES ('%s', 'bad text', '%s')`, post, author))

	svc := moderation.NewService(moderation.ServiceOptions{
		DB:                db,
		Postgres:          postgres,
		ReportsTable:      "moderation_report",
		RestrictionsTable: "moderation_restriction",
		AuditTable:        "moderation_decision",
		Now:               clock,
		Targets: map[string]moderation.TargetConfig{"Post": {
			Table: "Post", SQLTable: "post", KeyColumn: "id", Reasons: []string{"spam"},
			ModeratorPermission: "moderation.act", TombstoneField: "body", AuthorField: "createdBy", AuthorColumn: "created_by",
		}},
	})
	readers["Service.Reader"] = svc.Reader()

	status := func(reader moderation.RestrictionReader, caller session.Caller) int {
		inner := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(session.ContextWithCaller(r.Context(), caller)))
			})
		}
		handler := moderation.Authenticator(reader, inner, moderation.AuthenticatorOptions{Now: clock})(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/posts", nil))
		return rec.Code
	}
	held := func(when string) {
		t.Helper()
		for name, reader := range readers {
			for _, subject := range []string{rowrefs.UUIDFromDB(author), author} {
				if got := status(reader, session.Caller{Subject: subject, Kind: access.KindUser}); got != http.StatusForbidden {
					t.Errorf("%s: %s: the author %q: status %d, want 403", when, name, subject, got)
				}
				agent := session.Caller{Subject: "agent-1", Kind: access.KindAgent, ActingFor: &access.ActingFor{Kind: access.KindUser, Subject: subject}}
				if got := status(reader, agent); got != http.StatusForbidden {
					t.Errorf("%s: %s: an agent for the author %q: status %d, want 403", when, name, subject, got)
				}
			}
			if got := status(reader, session.Caller{Subject: rowrefs.UUIDFromDB(other), Kind: access.KindUser}); got != http.StatusOK {
				t.Errorf("%s: %s: another user: status %d, want 200", when, name, got)
			}
		}
	}

	moderator := session.Caller{Subject: "mod-1", Kind: access.KindUser}
	perms := []string{"moderation.act"}
	for _, action := range []string{"timeout", "ban"} {
		exec(`DELETE FROM moderation_restriction`)
		if _, err := svc.Act(ctx, moderator, perms, moderation.ActInput{TargetType: "Post", TargetID: post, Action: action, DurationSeconds: 60, SanitizedReason: "Spam"}); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		held(action)
	}

	// A restriction written by the subject's own form holds too, and the
	// queue's history of the author counts both.
	restrict := func(principal string) {
		t.Helper()
		exec(fmt.Sprintf(`INSERT INTO moderation_restriction (id, principal_id, kind, sanitized_reason, issued_by, starts_at) VALUES ('%s', '%s', 'ban', 'Before', 'mod-1', '2026-05-01T00:00:00Z')`, uuid.NewString(), principal))
	}
	exec(`DELETE FROM moderation_restriction`)
	restrict(rowrefs.UUIDFromDB(author))
	held("stored in base62")
	restrict(author)
	if _, err := svc.Report(ctx, session.Caller{Subject: "reporter", Kind: access.KindUser}, moderation.ReportInput{TargetType: "Post", TargetID: post, Reason: "spam"}); err != nil {
		t.Fatal(err)
	}
	queue, err := svc.Queue(ctx, perms, "", "Post")
	if err != nil {
		t.Fatal(err)
	}
	if len(queue) != 1 || queue[0].AuthorHistory.PriorRestrictionsCount != 2 || queue[0].AuthorHistory.ActiveRestrictionKind != "ban" {
		t.Errorf("queue = %+v, want one item whose author has 2 restrictions, a ban active", queue)
	}

	// A moderator cannot restrict themselves, whose subject is base62.
	_, err = svc.Act(ctx, session.Caller{Subject: rowrefs.UUIDFromDB(author), Kind: access.KindUser}, perms, moderation.ActInput{TargetType: "Post", TargetID: post, Action: "ban", SanitizedReason: "Spam"})
	var problem *moderation.ProblemError
	if !errors.As(err, &problem) || problem.Code != moderation.CodeCannotRestrictPeerOrOwner {
		t.Errorf("a moderator bans themselves: %v, want %s", err, moderation.CodeCannotRestrictPeerOrOwner)
	}
}
