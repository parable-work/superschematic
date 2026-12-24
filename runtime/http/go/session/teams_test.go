package session

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/singleflight"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// tenantTeams is a database whose teams are a tenant's: the team of each
// tenant is named for it. bound is the tenant the database is bound to.
type tenantTeams struct {
	bound string
	reads *int
}

func (a tenantTeams) TeamsTenant(ctx context.Context) string {
	if tc, ok := tenancy.FromContext(ctx); ok {
		return tc.TenantID()
	}
	return a.bound
}

func (a tenantTeams) Teams(ctx context.Context, _ []string) ([]string, error) {
	*a.reads++
	if tenant := a.TeamsTenant(ctx); tenant != "" {
		return []string{"team of " + tenant}, nil
	}
	return nil, nil
}

// teamsOfRequest are the teams handler, a team authenticator over next,
// puts on the caller of a request in tenant, "" for none.
func teamsOfRequest(authenticator func(http.Handler) http.Handler, tenant string) []string {
	var teams []string
	handler := authenticator(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		teams = GetCaller(r.Context()).Teams
	}))
	ctx := context.Background()
	if tenant != "" {
		ctx = tenancy.WithContext(ctx, tenancy.NewForTest(tenant, ""))
	}
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
	return teams
}

func authAs(caller Caller) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(ContextWithCaller(r.Context(), caller)))
		})
	}
}

// TestTeamAuthenticatorCachesEachTenantApart: a cache answers a caller with
// the teams of the request's tenant, never with another's (#923).
func TestTeamAuthenticatorCachesEachTenantApart(t *testing.T) {
	reads := 0
	authenticator := TeamAuthenticatorWithTTL(tenantTeams{reads: &reads}, authAs(Caller{Subject: "ada", Kind: access.KindUser}), time.Minute)
	for range 2 {
		for tenant, want := range map[string][]string{"alpha": {"team of alpha"}, "beta": {"team of beta"}, "": nil} {
			if got := teamsOfRequest(authenticator, tenant); !slices.Equal(got, want) {
				t.Errorf("in the tenant %q the caller's teams are %v, want %v", tenant, got, want)
			}
		}
	}
	if reads != 3 {
		t.Errorf("the teams were read %d times, want once for each tenant and once with none", reads)
	}
}

// TestTeamAuthenticatorCachesEachBoundTenantApart: databases bound to
// different tenants may share a cache.
func TestTeamAuthenticatorCachesEachBoundTenantApart(t *testing.T) {
	reads := 0
	cache := singleflight.New[[]string](singleflight.Options{TTL: time.Minute})
	for _, bound := range []string{"alpha", "beta"} {
		authenticator := TeamAuthenticatorWithCache(tenantTeams{bound: bound, reads: &reads}, authAs(Caller{Subject: "ada", Kind: access.KindUser}), cache)
		if got, want := teamsOfRequest(authenticator, ""), []string{"team of " + bound}; !slices.Equal(got, want) {
			t.Errorf("on a database bound to %s the caller's teams are %v, want %v", bound, got, want)
		}
	}
}

// TestTeamAuthenticatorCacheKeysAreUnambiguous: a tenant's id and a
// subject's are kept apart in the key, whatever they hold.
func TestTeamAuthenticatorCacheKeysAreUnambiguous(t *testing.T) {
	reads := 0
	cache := singleflight.New[[]string](singleflight.Options{TTL: time.Minute})
	run := Caller{Subject: "alpha", Kind: access.KindAgent, ActingFor: &access.ActingFor{Subject: "ben"}}
	teamsOfRequest(TeamAuthenticatorWithCache(tenantTeams{reads: &reads}, authAs(run), cache), "")
	got := teamsOfRequest(TeamAuthenticatorWithCache(tenantTeams{reads: &reads}, authAs(Caller{Subject: "ben", Kind: access.KindUser}), cache), "alpha")
	if want := []string{"team of alpha"}; !slices.Equal(got, want) {
		t.Errorf("ben's teams in alpha are %v, want %v", got, want)
	}
}
