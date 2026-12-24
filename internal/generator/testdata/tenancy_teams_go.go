// The teams of a caller in a tenant (#735, #923), run in the generated Go ORM
// of tenant-requests-db by TestGoTenantScopedTeams.
package orm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// TestTeamsAreTheRequestsTenants reads a caller's teams as a role row-level
// security holds: those of the request's tenant, with a cache of them and
// without, and none in no tenant.
func TestTeamsAreTheRequestsTenants(t *testing.T) {
	const (
		ada   = "00000000-0000-4000-8000-0000000000ad"
		alpha = "00000000-0000-4000-8000-0000000000a1"
		beta  = "00000000-0000-4000-8000-0000000000b2"
	)
	ctx := context.Background()
	schema := os.Getenv("TENANCY_TEST_SCHEMA")
	role := schema + "_app"
	connect := func(as string) *pgxpool.Pool {
		t.Helper()
		config, err := pgxpool.ParseConfig(os.Getenv("TENANCY_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		config.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
		if as != "" {
			config.ConnConfig.RuntimeParams["role"] = as
		}
		pool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	admin := connect("")
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	// Ada is in each tenant's inner team, which is in its outer one.
	own := map[string][]string{}
	seed := "INSERT INTO workspace (id, name) VALUES ('" + alpha + "', 'Alpha'), ('" + beta + "', 'Beta');" +
		"INSERT INTO account (id, email) VALUES ('" + ada + "', 'ada@example.test');"
	for _, tenant := range []string{alpha, beta} {
		inner := "00000000-0000-4000-8000-0000000" + tenant[34:] + "001"
		outer := "00000000-0000-4000-8000-0000000" + tenant[34:] + "002"
		own[tenant] = []string{inner, outer}
		seed += "INSERT INTO team (id, tenant_id, name) VALUES ('" + inner + "', '" + tenant + "', 'Inner'), ('" + outer + "', '" + tenant + "', 'Outer');" +
			"INSERT INTO team_member (tenant_id, team, member) VALUES ('" + tenant + "', '" + inner + "', '" + ada + "'), ('" + tenant + "', '" + outer + "', '" + inner + "');"
	}
	t.Cleanup(func() {
		for _, statement := range []string{"DROP SCHEMA IF EXISTS " + schema + " CASCADE", "DROP OWNED BY " + role, "DROP ROLE " + role} {
			if _, err := admin.Exec(ctx, statement); err != nil {
				t.Errorf("%s: %v", statement, err)
			}
		}
	})
	for _, statement := range []string{
		"CREATE SCHEMA " + schema,
		"CREATE ROLE " + role + " NOSUPERUSER NOBYPASSRLS",
		string(ddl),
		seed,
		"GRANT USAGE ON SCHEMA public, " + schema + " TO " + role,
		"GRANT SELECT ON ALL TABLES IN SCHEMA " + schema + " TO " + role,
		"GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA " + schema + " TO " + role,
	} {
		if _, err := admin.Exec(ctx, statement); err != nil {
			t.Fatalf("%.200s: %v", statement, err)
		}
	}
	db, err := ConnectWithPool(connect(role))
	if err != nil {
		t.Fatal(err)
	}
	asAda := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(session.ContextWithCaller(r.Context(), access.Principal{Subject: ada, Kind: access.KindUser})))
		})
	}
	for name, authenticator := range map[string]func(http.Handler) http.Handler{
		"no cache": session.TeamAuthenticator(db, asAda),
		"a cache":  session.TeamAuthenticatorWithTTL(db, asAda, time.Minute),
	} {
		teamsIn := func(tenant string) []string {
			var teams []string
			request := httptest.NewRequest(http.MethodGet, "/", strings.NewReader(""))
			if tenant != "" {
				request = request.WithContext(tenancy.WithContext(ctx, tenancy.NewForTest(tenant, "")))
			}
			answer := httptest.NewRecorder()
			authenticator(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				teams = slices.Sorted(slices.Values(session.GetCaller(r.Context()).Teams))
			})).ServeHTTP(answer, request)
			if answer.Code != http.StatusOK {
				t.Errorf("%s: a request in %q = %d %s", name, tenant, answer.Code, answer.Body)
			}
			return teams
		}
		for _, tenant := range []string{alpha, beta, alpha} {
			if teams := teamsIn(tenant); !slices.Equal(teams, own[tenant]) {
				t.Errorf("%s: the teams in %s = %v, want %v", name, tenant, teams, own[tenant])
			}
		}
		if teams := teamsIn(""); len(teams) > 0 {
			t.Errorf("%s: the teams in no tenant = %v, want none", name, teams)
		}
	}
}
