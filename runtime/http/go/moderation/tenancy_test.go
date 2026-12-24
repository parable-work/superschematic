package moderation_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/parable-work/superschematic/runtime/http/go/moderation"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

const (
	alpha = "00000000-0000-4000-8000-0000000000a1"
	beta  = "00000000-0000-4000-8000-0000000000b2"
)

// tenantDDL is the moderation tables and a reported table, each a tenant's
// (#923), as the generator writes their tenant column. Each tenant has a
// post `post-1`: ada's in alpha, bea's in beta.
const tenantDDL = `
	CREATE TABLE post (
		tenant_id {uuid} NOT NULL, id TEXT NOT NULL, created_by TEXT NOT NULL,
		moderation_removed_at {time}, moderation_tombstone_reason TEXT, moderation_removed_by TEXT,
		PRIMARY KEY (tenant_id, id));
	CREATE TABLE moderation_report (
		tenant_id {uuid} NOT NULL, id {uuid} PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '',
		target_type TEXT NOT NULL, target_id TEXT NOT NULL, target_author_id TEXT, reporter_id TEXT NOT NULL,
		reason TEXT NOT NULL, note TEXT, status TEXT NOT NULL DEFAULT 'open', created_at {time} NOT NULL,
		resolved_at {time}, resolved_by TEXT);
	CREATE UNIQUE INDEX one_open_report ON moderation_report (tenant_id, reporter_id, target_type, target_id) WHERE status = 'open';
	CREATE TABLE moderation_restriction (
		tenant_id {uuid} NOT NULL, id {uuid} PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '',
		principal_id TEXT NOT NULL, kind TEXT NOT NULL, sanitized_reason TEXT NOT NULL, internal_note TEXT,
		issued_by TEXT NOT NULL, starts_at {time} NOT NULL, expires_at {time}, revoked_at {time});
	CREATE TABLE moderation_decision (
		tenant_id {uuid} NOT NULL, id {uuid} PRIMARY KEY, scope_id TEXT NOT NULL DEFAULT '',
		decision_kind TEXT NOT NULL, actor_id TEXT NOT NULL, target_type TEXT NOT NULL, target_id TEXT NOT NULL,
		restricted_principal_id TEXT, sanitized_reason TEXT NOT NULL, internal_reason TEXT,
		report_ids {json} NOT NULL, enforced_at {time} NOT NULL);
	CREATE TABLE escalation (
		tenant_id {uuid} NOT NULL, id {uuid} PRIMARY KEY, report_ids {json} NOT NULL, scope_id TEXT NOT NULL,
		target_type TEXT NOT NULL, target_id TEXT NOT NULL, target_snapshot {json} NOT NULL,
		escalated_by TEXT NOT NULL, reason TEXT NOT NULL, internal_note TEXT);
	INSERT INTO post (tenant_id, id, created_by) VALUES ('` + alpha + `', 'post-1', 'ada'), ('` + beta + `', 'post-1', 'bea');`

// tenantStore is a database of tenantDDL.
type tenantStore struct {
	t *testing.T
	// owner reads and writes each tenant's rows, whatever the policies.
	owner *sql.DB
	// served is the service's handle, of one connection: a service that held
	// it while it asked for another would never get one.
	served *sql.DB
	// orm is what NewORMRestrictions takes over the same connection.
	orm      any
	postgres bool
}

// onTenantStores runs test on SQLite, and on Postgres as a role that
// bypasses row-level security, which each statement's own condition holds,
// and as one the generated policies hold.
func onTenantStores(t *testing.T, test func(tenantStore)) {
	t.Run("SQLite", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(strings.NewReplacer("{uuid}", "TEXT", "{time}", "TEXT", "{json}", "TEXT").Replace(tenantDDL)); err != nil {
			t.Fatal(err)
		}
		test(tenantStore{t: t, owner: db, served: db, orm: db})
	})
	t.Run("Postgres, a role that bypasses the policies", func(t *testing.T) { test(openTenantPostgres(t, false)) })
	t.Run("Postgres, a role the policies hold", func(t *testing.T) { test(openTenantPostgres(t, true)) })
}

func openTenantPostgres(t *testing.T, held bool) tenantStore {
	t.Helper()
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run moderation on Postgres")
	}
	ctx := context.Background()
	schema := "moderation_tenants_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	open := func(role string, conns int32) *pgxpool.Pool {
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns = conns
		cfg.ConnConfig.RuntimeParams["search_path"] = schema
		if role != "" {
			cfg.ConnConfig.RuntimeParams["role"] = role
		}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	owner, role := open("", 2), ""
	ddl := "CREATE SCHEMA " + schema + ";" + strings.NewReplacer("{uuid}", "UUID", "{time}", "TIMESTAMPTZ", "{json}", "JSONB").Replace(tenantDDL)
	if held {
		role = schema
		ddl += "CREATE ROLE " + role + " NOSUPERUSER NOBYPASSRLS; GRANT USAGE ON SCHEMA " + schema + " TO " + role + "; GRANT ALL ON ALL TABLES IN SCHEMA " + schema + " TO " + role + ";"
		for _, table := range []string{"post", "moderation_report", "moderation_restriction", "moderation_decision", "escalation"} {
			ddl += strings.NewReplacer("{table}", table, "{own}", `current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid`).Replace(`
				ALTER TABLE {table} ENABLE ROW LEVEL SECURITY;
				ALTER TABLE {table} FORCE ROW LEVEL SECURITY;
				CREATE POLICY {table}_tenant_isolation ON {table} USING ({own}) WITH CHECK ({own});`)
		}
	}
	t.Cleanup(func() {
		drop := "DROP SCHEMA IF EXISTS " + schema + " CASCADE;"
		if held {
			drop += "DROP OWNED BY " + role + "; DROP ROLE " + role
		}
		if _, err := owner.Exec(ctx, drop, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Errorf("drop the schema: %v", err)
		}
	})
	if _, err := owner.Exec(ctx, ddl, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	served := open(role, 1)
	ownerDB, servedDB := stdlib.OpenDBFromPool(owner), stdlib.OpenDBFromPool(served)
	t.Cleanup(func() { _, _ = ownerDB.Close(), servedDB.Close() })
	return tenantStore{t: t, owner: ownerDB, served: servedDB, orm: served, postgres: true}
}

func (s tenantStore) exec(query string) {
	s.t.Helper()
	if _, err := s.owner.Exec(query); err != nil {
		s.t.Fatalf("%s: %v", query, err)
	}
}

// column holds query's one column to want, in order.
func (s tenantStore) column(what, query string, want ...string) {
	s.t.Helper()
	rows, err := s.owner.Query(query)
	if err != nil {
		s.t.Fatalf("%s: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			s.t.Fatal(err)
		}
		got = append(got, text)
	}
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		s.t.Errorf("%s: %v, want %v", what, got, want)
	}
}

func (s tenantStore) service(change ...func(*moderation.ServiceOptions)) *moderation.Service {
	opts := moderation.ServiceOptions{
		DB:                s.served,
		Postgres:          s.postgres,
		ReportsTable:      "moderation_report",
		RestrictionsTable: "moderation_restriction",
		AuditTable:        "moderation_decision",
		EscalationsTable:  "escalation",
		Targets: map[string]moderation.TargetConfig{"Post": {
			Table: "Post", SQLTable: "post", KeyColumn: "id", Reasons: []string{"spam"},
			ModeratorPermission: "moderation.act", AuthorField: "createdBy", AuthorColumn: "created_by",
		}},
	}
	for _, set := range change {
		set(&opts)
	}
	return moderation.NewService(opts)
}

// readers are each reader of the restrictions: the service's, and the
// generated servers'.
func (s tenantStore) readers(service *moderation.Service) map[string]moderation.RestrictionReader {
	return map[string]moderation.RestrictionReader{
		"Service.Reader":     service.Reader(),
		"NewORMRestrictions": moderation.NewORMRestrictions(s.orm, "moderation_restriction"),
	}
}

// in is a request's context in tenant, or one that resolved none for "".
// It ends in time to fail a service that waits for itself.
func in(t *testing.T, tenant string) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	if tenant == "" {
		return ctx
	}
	return tenancy.WithContext(ctx, tenancy.NewForTest(tenant, ""))
}

func reportPost(ctx context.Context, service *moderation.Service, id string) (string, error) {
	receipt, err := service.Report(ctx, session.Caller{Subject: "ben", Kind: access.KindUser}, moderation.ReportInput{TargetType: "Post", TargetID: id, Reason: "spam"})
	if err != nil {
		return "", err
	}
	return receipt.ReportID, nil
}

// actOn is a moderator's action on post-1, and the reports it resolved.
func actOn(ctx context.Context, service *moderation.Service, action string) ([]string, error) {
	done, err := service.Act(ctx, session.Caller{Subject: "mod", Kind: access.KindUser}, []string{"moderation.act"}, moderation.ActInput{
		TargetType: "Post", TargetID: "post-1", Action: action, DurationSeconds: 60, SanitizedReason: "Spam",
	})
	if err != nil {
		return nil, err
	}
	return done.ResolvedReportIDs, nil
}

func queueOf(ctx context.Context, service *moderation.Service) ([]moderation.QueueItem, error) {
	return service.Queue(ctx, []string{"moderation.act"}, "", "")
}

func must[T any](t *testing.T) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func refused(t *testing.T, what string, err error, status int) {
	t.Helper()
	var problem *moderation.ProblemError
	if !errors.As(err, &problem) || problem.Status != status {
		t.Errorf("%s: %v, want a %d", what, err, status)
	}
}

func TestTheQueueIsTheTenants(t *testing.T) {
	onTenantStores(t, func(s tenantStore) {
		s.exec(fmt.Sprintf(`INSERT INTO moderation_report (tenant_id, id, target_type, target_id, target_author_id, reporter_id, reason, created_at) VALUES
			('%s', '00000000-0000-4000-8000-00000000000a', 'Post', 'post-a', 'bea', 'ben', 'spam', '2026-01-01T00:00:00Z'),
			('%s', '00000000-0000-4000-8000-00000000000b', 'Post', 'post-b', 'bea', 'ben', 'spam', '2026-01-01T00:00:00Z')`, alpha, beta))
		s.exec(fmt.Sprintf(`INSERT INTO moderation_restriction (tenant_id, id, principal_id, kind, sanitized_reason, issued_by, starts_at) VALUES
			('%s', '00000000-0000-4000-8000-00000000000c', 'bea', 'ban', 'Spam', 'mod', '2026-01-01T00:00:00Z')`, alpha))
		service := s.service()
		// Alpha's ban of bea is no part of bea's history in beta.
		for tenant, want := range map[string]moderation.QueueItem{
			alpha: {TargetID: "post-a", AuthorHistory: moderation.AuthorHistory{PriorRestrictionsCount: 1, ActiveRestrictionKind: "ban"}},
			beta:  {TargetID: "post-b"},
		} {
			items := must[[]moderation.QueueItem](s.t)(queueOf(in(s.t, tenant), service))
			if len(items) != 1 || items[0].TargetID != want.TargetID || items[0].AuthorHistory != want.AuthorHistory {
				s.t.Errorf("the queue of %s is %+v, want %s alone with the history %+v", tenant, items, want.TargetID, want.AuthorHistory)
			}
		}
	})
}

func TestAReportAndADecisionAreTheTenants(t *testing.T) {
	onTenantStores(t, func(s tenantStore) {
		service := s.service()
		inAlpha, inBeta := in(s.t, alpha), in(s.t, beta)
		// Both tenants have a post-1: each report names its own post's author.
		ofAlpha := must[string](s.t)(reportPost(inAlpha, service, "post-1"))
		ofBeta := must[string](s.t)(reportPost(inBeta, service, "post-1"))
		s.column("the reports", "SELECT CAST(tenant_id AS TEXT) || ' ' || target_author_id FROM moderation_report ORDER BY 1", alpha+" ada", beta+" bea")
		_, err := reportPost(inAlpha, service, "post-1")
		refused(s.t, "a second report", err, http.StatusConflict)

		// A removal in alpha resolves and marks alpha's rows alone.
		if got := must[[]string](s.t)(actOn(inAlpha, service, "remove")); !slices.Equal(got, []string{ofAlpha}) {
			s.t.Errorf("the removal resolved %v, want %s", got, ofAlpha)
		}
		s.column("the open", "SELECT CAST(tenant_id AS TEXT) FROM moderation_report WHERE status = 'open'", beta)
		s.column("the removed", "SELECT CAST(tenant_id AS TEXT) FROM post WHERE moderation_removed_at IS NOT NULL", alpha)

		// A ban in beta is of beta's author and holds in beta alone.
		if got := must[[]string](s.t)(actOn(inBeta, service, "ban")); !slices.Equal(got, []string{ofBeta}) {
			s.t.Errorf("the ban resolved %v, want %s", got, ofBeta)
		}
		s.column("the banned", "SELECT CAST(tenant_id AS TEXT) || ' ' || principal_id FROM moderation_restriction", beta+" bea")
		for name, reader := range s.readers(service) {
			for tenant, banned := range map[string]bool{alpha: false, beta: true, "": false} {
				active, err := reader.ActiveRestriction(in(s.t, tenant), []string{"bea"}, "", time.Now().Add(time.Second))
				if err != nil || (active != nil) != banned {
					s.t.Errorf("%s: bea's restriction in the tenant %q is %+v (%v), want one: %t", name, tenant, active, err, banned)
				}
			}
		}

		must[[]string](s.t)(actOn(inAlpha, service, "escalate"))
		var snapshot string
		if err := s.owner.QueryRow("SELECT target_snapshot FROM escalation WHERE tenant_id = '" + alpha + "'").Scan(&snapshot); err != nil {
			s.t.Fatal(err)
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(snapshot), &row); err != nil || row["created_by"] != "ada" {
			s.t.Errorf("the escalation holds %s (%v), want ada's post", snapshot, err)
		}
		s.column("the decisions", "SELECT CAST(tenant_id AS TEXT) || ' ' || decision_kind FROM moderation_decision ORDER BY 1",
			alpha+" escalate", alpha+" remove", beta+" ban")
	})
}

// A target only another tenant has is not found, whichever role reads it,
// and a decision about it is of no author.
func TestAnotherTenantsTargetIsNotFound(t *testing.T) {
	onTenantStores(t, func(s tenantStore) {
		s.exec("DELETE FROM post WHERE tenant_id = '" + alpha + "'")
		service := s.service()
		_, err := reportPost(in(s.t, alpha), service, "post-1")
		refused(s.t, "a report of beta's post", err, http.StatusNotFound)
		_, err = actOn(in(s.t, alpha), service, "ban")
		refused(s.t, "a ban of beta's author", err, http.StatusBadRequest)
		must[[]string](s.t)(actOn(in(s.t, alpha), service, "remove"))
		s.column("the removed", "SELECT id FROM post WHERE moderation_removed_at IS NOT NULL")
	})
}

func TestWithNoTenantTheServiceRefuses(t *testing.T) {
	onTenantStores(t, func(s tenantStore) {
		read := s.service()
		must[string](s.t)(reportPost(in(s.t, alpha), read, "post-1"))
		// A host's own read of the target takes no part of the refusal.
		hosted := s.service(func(opts *moderation.ServiceOptions) {
			opts.ReadTarget = func(context.Context, session.Caller, string, string) (map[string]any, error) {
				return map[string]any{"createdBy": "ada"}, nil
			}
		})
		// Nor does a mark for the ORM's reads across tenants.
		for name, ctx := range map[string]context.Context{"no tenant": in(s.t, ""), "a system bypass": tenancy.WithSystemBypass(in(s.t, ""))} {
			for _, service := range []*moderation.Service{read, hosted} {
				_, err := reportPost(ctx, service, "post-1")
				refused(s.t, name+": a report", err, http.StatusForbidden)
				_, err = queueOf(ctx, service)
				refused(s.t, name+": the queue", err, http.StatusForbidden)
				for _, action := range []string{"dismiss", "remove", "timeout", "ban", "escalate"} {
					_, err = actOn(ctx, service, action)
					refused(s.t, name+": "+action, err, http.StatusForbidden)
				}
			}
		}
		s.column("the open", "SELECT CAST(tenant_id AS TEXT) FROM moderation_report WHERE status = 'open'", alpha)
		s.column("the decisions", "SELECT CAST(tenant_id AS TEXT) FROM moderation_decision")
	})
}

// The host's callbacks run in the request's tenant, and may read through
// the service's own pool, whose one connection the service does not hold.
func TestTheHostReadsThroughTheServicesPool(t *testing.T) {
	onTenantStores(t, func(s tenantStore) {
		asked := map[string]string{}
		ask := func(ctx context.Context, by string) error {
			tenant, _ := tenancy.FromContext(ctx)
			asked[by] = tenant.TenantID()
			var one int
			return s.served.QueryRowContext(ctx, "SELECT 1").Scan(&one)
		}
		service := s.service(func(opts *moderation.ServiceOptions) {
			opts.ReadTarget = func(ctx context.Context, _ session.Caller, _, _ string) (map[string]any, error) {
				return map[string]any{"createdBy": "bea"}, ask(ctx, "ReadTarget")
			}
			opts.PermissionsOf = func(ctx context.Context, _, _ string) ([]string, error) { return nil, ask(ctx, "PermissionsOf") }
			opts.Notifier = moderation.NotifierFunc(func(ctx context.Context, _, _ string, _ map[string]any) error { return ask(ctx, "Notifier") })
			opts.OnBestEffortErr = func(phase string, err error) { s.t.Errorf("%s: %v", phase, err) }
		})
		must[string](s.t)(reportPost(in(s.t, beta), service, "post-1"))
		must[[]string](s.t)(actOn(in(s.t, beta), service, "ban"))
		for _, by := range []string{"ReadTarget", "PermissionsOf", "Notifier"} {
			if asked[by] != beta {
				s.t.Errorf("%s ran in the tenant %q, want %s", by, asked[by], beta)
			}
		}
	})
}
