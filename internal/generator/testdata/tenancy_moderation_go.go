// The Go moderation service and the generated ORM's restrictions (#931) over
// a tenant's tables (#923), run in the ORM's module of tenant-requests-db by
// TestGoTenantScopedModerationEndToEnd.
package orm_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/parable-work/superschematic/runtime/http/go/moderation"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
	_ "modernc.org/sqlite"

	orm "example.com/schemas/orm/tenant-requests-db"
)

const (
	alpha = "00000000-0000-4000-8000-0000000000a1"
	beta  = "00000000-0000-4000-8000-0000000000b2"
	ada   = "00000000-0000-4000-8000-00000000000a"
	memo  = "00000000-0000-4000-8000-00000000000c"

	// seed is a memo of ada's in beta.
	seed = `INSERT INTO workspace (id, name) VALUES ('` + alpha + `', 'Alpha'), ('` + beta + `', 'Beta');
		INSERT INTO memo (tenant_id, id, title, owner) VALUES ('` + beta + `', '` + memo + `', 'Notes', '` + ada + `');`
)

func ddl(t *testing.T, name string) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// openPostgres is the database as a role that bypasses row-level security,
// or one its policies hold, over one connection.
func openPostgres(t *testing.T, held bool) (orm.DatabaseInterface, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	open := func(role string) *pgxpool.Pool {
		cfg, err := pgxpool.ParseConfig(os.Getenv("TENANCY_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns = 1
		cfg.ConnConfig.RuntimeParams["search_path"] = os.Getenv("TENANCY_TEST_SCHEMA") + ",public"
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
	owner, schema, role := open(""), os.Getenv("TENANCY_TEST_SCHEMA"), ""
	exec := func(text string) {
		t.Helper()
		if _, err := owner.Exec(ctx, text, pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE SCHEMA " + schema)
	t.Cleanup(func() { exec("DROP SCHEMA " + schema + " CASCADE") })
	exec(ddl(t, "create.sql"))
	exec(seed)
	if held {
		role = schema + "_app"
		exec("CREATE ROLE " + role + " NOSUPERUSER NOBYPASSRLS; GRANT USAGE ON SCHEMA " + schema + " TO " + role + "; GRANT ALL ON ALL TABLES IN SCHEMA " + schema + " TO " + role)
		t.Cleanup(func() { exec("DROP OWNED BY " + role + "; DROP ROLE " + role) })
	}
	pool := open(role)
	db, err := orm.ConnectWithPool(pool)
	if err != nil {
		t.Fatal(err)
	}
	raw := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = raw.Close() })
	return db, raw
}

func openSQLite(t *testing.T) (orm.DatabaseInterface, *sql.DB) {
	t.Helper()
	raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "tenants.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	for _, text := range []string{ddl(t, "sqlite.sql"), seed} {
		if _, err := raw.Exec(text); err != nil {
			t.Fatal(err)
		}
	}
	db, err := orm.OpenSQLite(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	return db, raw
}

func TestTenantModeration(t *testing.T) {
	t.Run("on Postgres as a role that bypasses the policies", func(t *testing.T) {
		db, raw := openPostgres(t, false)
		bansInTheTenant(t, db, raw, true)
	})
	t.Run("on Postgres as a role the policies hold", func(t *testing.T) {
		db, raw := openPostgres(t, true)
		bansInTheTenant(t, db, raw, true)
	})
	t.Run("on SQLite", func(t *testing.T) {
		db, raw := openSQLite(t)
		bansInTheTenant(t, db, raw, false)
	})
}

// bansInTheTenant reports and bans ada in beta, which holds her there alone.
func bansInTheTenant(t *testing.T, db orm.DatabaseInterface, raw *sql.DB, postgres bool) {
	service := moderation.NewService(moderation.ServiceOptions{
		DB: raw, Postgres: postgres,
		ReportsTable: "moderation_report", RestrictionsTable: "moderation_restriction", AuditTable: "moderation_decision",
		Targets: map[string]moderation.TargetConfig{"Memo": {
			Table: "Memo", SQLTable: "memo", KeyColumn: "id", Reasons: []string{"spam"},
			ModeratorPermission: "moderation.act", AuthorField: "owner", AuthorColumn: "owner",
		}},
	})
	within := func(tenant string) context.Context {
		return tenancy.WithContext(context.Background(), tenancy.NewForTest(tenant, ""))
	}
	id := rowrefs.UUIDFromDB(memo)
	report := func(ctx context.Context) (string, error) {
		receipt, err := service.Report(ctx, session.Caller{Subject: "ben", Kind: access.KindUser}, moderation.ReportInput{TargetType: "Memo", TargetID: id, Reason: "spam"})
		if err != nil {
			return "", err
		}
		return receipt.ReportID, nil
	}
	for tenant, want := range map[string]int{alpha: http.StatusNotFound, "": http.StatusForbidden} {
		ctx := context.Background()
		if tenant != "" {
			ctx = within(tenant)
		}
		_, err := report(ctx)
		var problem *moderation.ProblemError
		if !errors.As(err, &problem) || problem.Status != want {
			t.Errorf("a report of beta's memo in the tenant %q: %v, want a %d", tenant, err, want)
		}
	}
	reported, err := report(within(beta))
	if err != nil {
		t.Fatal(err)
	}
	perms := []string{"moderation.act"}
	for tenant, want := range map[string]int{alpha: 0, beta: 1} {
		items, err := service.Queue(within(tenant), perms, "", "")
		if err != nil || len(items) != want {
			t.Errorf("the queue of %s is %+v (%v), want %d items", tenant, items, err, want)
		}
	}
	done, err := service.Act(within(beta), session.Caller{Subject: "mod", Kind: access.KindUser}, perms, moderation.ActInput{TargetType: "Memo", TargetID: id, Action: "ban", SanitizedReason: "Spam"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(done.ResolvedReportIDs, " ") != reported {
		t.Errorf("the ban resolved %v, want %s", done.ResolvedReportIDs, reported)
	}

	// The generated servers' authenticator, after the tenant's middleware.
	status := func(db any, ctx context.Context) int {
		caller := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := session.ContextWithCaller(r.Context(), session.Caller{Subject: rowrefs.UUIDFromDB(ada), Kind: access.KindUser})
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		}
		handler := moderation.Authenticator(moderation.NewORMRestrictions(db, "moderation_restriction"), caller)(
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/memos", nil).WithContext(ctx))
		return rec.Code
	}
	inTenant := func(tenant string) any {
		tenants, ok := db.(interface {
			InTenant(tenancy.Context) orm.DatabaseInterface
		})
		if !ok {
			t.Fatalf("%T has no InTenant", db)
		}
		return tenants.InTenant(tenancy.NewForTest(tenant, ""))
	}
	for _, test := range []struct {
		name string
		db   any
		ctx  context.Context
		want int
	}{
		{"in alpha", db, within(alpha), http.StatusOK},
		{"in beta", db, within(beta), http.StatusForbidden},
		{"with no tenant", db, context.Background(), http.StatusOK},
		{"with no tenant, on a database bound to alpha", inTenant(alpha), context.Background(), http.StatusOK},
		{"with no tenant, on a database bound to beta", inTenant(beta), context.Background(), http.StatusForbidden},
		{"in alpha, on a database bound to beta", inTenant(beta), within(alpha), http.StatusOK},
	} {
		if got := status(test.db, test.ctx); got != test.want {
			t.Errorf("ada's request %s: %d, want %d", test.name, got, test.want)
		}
	}
}
