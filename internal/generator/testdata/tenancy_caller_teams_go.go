// A caller's teams (#735) as the generated ORM reads them where the
// @teamMembers table is a tenant's (#923), run in the ORM's module of
// tenant-requests-db beside tenancy_moderation_go.go, whose databases it
// opens, by TestGoTenantScopedModerationEndToEnd.
package orm_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/singleflight"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"

	orm "example.com/schemas/orm/tenant-requests-db"
)

// Ada is in desk, which is in floor, in alpha, and in guild in beta.
const (
	desk  = "00000000-0000-4000-8000-0000000000d1"
	floor = "00000000-0000-4000-8000-0000000000d2"
	guild = "00000000-0000-4000-8000-0000000000d3"
)

var teamSeeds = map[string][]string{
	alpha: {
		`INSERT INTO account (id, email) VALUES ('` + ada + `', 'ada@example.com')`,
		`INSERT INTO team (tenant_id, id, name) VALUES ('` + alpha + `', '` + desk + `', 'Desk'), ('` + alpha + `', '` + floor + `', 'Floor')`,
		`INSERT INTO team_member (tenant_id, team, member) VALUES ('` + alpha + `', '` + desk + `', '` + ada + `')`,
		`INSERT INTO team_member (tenant_id, team, member) VALUES ('` + alpha + `', '` + floor + `', '` + desk + `')`,
	},
	beta: {
		`INSERT INTO team (tenant_id, id, name) VALUES ('` + beta + `', '` + guild + `', 'Guild')`,
		`INSERT INTO team_member (tenant_id, team, member) VALUES ('` + beta + `', '` + guild + `', '` + ada + `')`,
	},
}

func TestTenantTeams(t *testing.T) {
	t.Run("on Postgres as a role that bypasses the policies", func(t *testing.T) {
		db, raw := openPostgres(t, false)
		teamsOfTheTenant(t, db, raw, true)
	})
	t.Run("on Postgres as a role the policies hold", func(t *testing.T) {
		db, raw := openPostgres(t, true)
		teamsOfTheTenant(t, db, raw, true)
	})
	t.Run("on SQLite", func(t *testing.T) {
		db, raw := openSQLite(t)
		teamsOfTheTenant(t, db, raw, false)
	})
}

func teamsOfTheTenant(t *testing.T, db orm.DatabaseInterface, raw *sql.DB, postgres bool) {
	background := context.Background()
	for _, tenant := range []string{alpha, beta} {
		tx, err := raw.BeginTx(background, nil)
		if err != nil {
			t.Fatal(err)
		}
		if postgres {
			if _, err := tx.Exec("SELECT set_config('app.tenant_id', $1, true)", tenant); err != nil {
				t.Fatal(err)
			}
		}
		for _, text := range teamSeeds[tenant] {
			if _, err := tx.Exec(text); err != nil {
				t.Fatalf("%s: %v", text, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	within := func(ctx context.Context, tenant string) context.Context {
		return tenancy.WithContext(ctx, tenancy.NewForTest(tenant, ""))
	}
	type database interface {
		access.TeamAuthority
		Notifications() notifications.Host
	}
	inTenant := func(tenant string) database {
		bound := db.(interface {
			InTenant(tenancy.Context) orm.DatabaseInterface
		}).InTenant(tenancy.NewForTest(tenant, ""))
		return bound.(database)
	}
	unbound, bypass := db.(database), tenancy.WithSystemBypass(background)
	ofAlpha, ofBeta := []string{desk, floor}, []string{guild}
	cases := []struct {
		name string
		db   database
		ctx  context.Context
		want []string
	}{
		{"in alpha", unbound, within(background, alpha), ofAlpha},
		{"in beta", unbound, within(background, beta), ofBeta},
		{"with no tenant", unbound, background, nil},
		{"with only a system bypass", unbound, bypass, nil},
		{"in alpha under a system bypass", unbound, within(bypass, alpha), ofAlpha},
		{"with no tenant, on a database bound to alpha", inTenant(alpha), background, ofAlpha},
		{"with no tenant, on a database bound to beta", inTenant(beta), background, ofBeta},
		{"in alpha, on a database bound to beta", inTenant(beta), within(background, alpha), ofAlpha},
	}
	check := func(t *testing.T, got []string, err error, want []string) {
		t.Helper()
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("ada's teams are %v (%v), want %v", got, err, want)
		}
	}

	// The caller of a request, as the generated servers authenticate it.
	authenticated := func(authority access.TeamAuthority, ctx context.Context, cache *singleflight.Cache[[]string]) (teams []string, status int) {
		caller := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := session.ContextWithCaller(r.Context(), session.Caller{Subject: rowrefs.UUIDFromDB(ada), Kind: access.KindUser})
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		}
		handler := session.TeamAuthenticatorWithCache(authority, caller, cache)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			teams = slices.Clone(session.GetCaller(r.Context()).Teams)
		}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/memos", nil).WithContext(ctx))
		return teams, rec.Code
	}
	cache := singleflight.New[[]string](singleflight.Options{TTL: time.Minute})
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, err := test.db.Teams(test.ctx, []string{ada})
			check(t, got, err, test.want)
			for name, cache := range map[string]*singleflight.Cache[[]string]{"no cache": nil, "a cache the tenants share": cache} {
				got, status := authenticated(test.db, test.ctx, cache)
				if status != http.StatusOK {
					t.Errorf("with %s a request answered %d", name, status)
				}
				check(t, got, nil, test.want)
			}

			// The notifier's host, which the MCP event bridge reads a
			// subscriber's teams through (#1167).
			host := test.db.Notifications()
			got, err = host.(access.TeamAuthority).Teams(test.ctx, []string{ada})
			check(t, got, err, test.want)
			for name, began := range map[string]context.Context{"the tenant's transaction": test.ctx, "a transaction that bypasses the policies": bypass} {
				if name != "the tenant's transaction" && test.db != unbound {
					continue // A bound database's transactions are its tenant's.
				}
				if err := host.Transaction(began, func(h notifications.Host) error {
					got, err := h.(access.TeamAuthority).Teams(test.ctx, []string{ada})
					check(t, got, err, test.want)
					return nil
				}); err != nil {
					t.Errorf("in %s: %v", name, err)
				}
			}
		})
	}
}
