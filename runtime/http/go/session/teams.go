package session

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/singleflight"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// TeamAuthenticator is the auth step of a database's teams (#735): auth,
// the step that establishes a request's caller, then the caller's teams,
// which authority reads on every call, put on the caller (Caller.Teams),
// so an audience that names a team admits each of its members and a
// member removed from a team is refused its rows at the next call. A
// request auth establishes no caller for stays anonymous; a caller in no
// team gets none. A read that fails answers 500, since a caller is never
// held to fewer ids than it has without saying so. A nil auth is the step
// that establishes no caller.
//
// Where authority's teams are a tenant's (#923), a caller's are those of the
// tenant the request resolved, or of the one the database is bound to, and
// none with no tenant.
func TeamAuthenticator(authority access.TeamAuthority, auth func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return TeamAuthenticatorWithCache(authority, auth, nil)
}

// TeamAuthenticatorWithTTL wraps TeamAuthenticator with a short-TTL
// singleflight cache when ttl > 0 (#927). When ttl <= 0, no caching occurs.
func TeamAuthenticatorWithTTL(authority access.TeamAuthority, auth func(http.Handler) http.Handler, ttl time.Duration) func(http.Handler) http.Handler {
	if ttl <= 0 {
		return TeamAuthenticatorWithCache(authority, auth, nil)
	}
	return TeamAuthenticatorWithCache(authority, auth, singleflight.New[[]string](singleflight.Options{TTL: ttl}))
}

// TeamAuthenticatorWithCache is TeamAuthenticator with an optional
// singleflight.Cache for coalescing hot team lookups during reconnect storms (#927).
// The cache keeps each tenant's teams apart, over databases bound to
// different tenants too.
func TeamAuthenticatorWithCache(
	authority access.TeamAuthority,
	auth func(http.Handler) http.Handler,
	cache *singleflight.Cache[[]string],
) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		withTeams := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			caller := GetCaller(r.Context())
			subjects := access.TeamSubjects(caller)
			if len(subjects) == 0 {
				next.ServeHTTP(w, r)
				return
			}
			var (
				teams []string
				err   error
			)
			if cache != nil {
				teams, err = cache.GetOrLoad(r.Context(), teamsKey(r.Context(), authority, subjects), func(ctx context.Context, loadCtx *singleflight.LoadContext) ([]string, error) {
					loadCtx.MarkCheckout()
					return authority.Teams(ctx, subjects)
				})
			} else {
				teams, err = authority.Teams(r.Context(), subjects)
			}
			if err != nil {
				response.Error(w, http.StatusInternalServerError, "Internal server error")
				return
			}
			if len(teams) == 0 {
				next.ServeHTTP(w, r)
				return
			}
			caller.Teams = teams
			next.ServeHTTP(w, r.WithContext(ContextWithCaller(r.Context(), caller)))
		})
		if auth == nil {
			return withTeams
		}
		return auth(withTeams)
	}
}

// teamsKey is the key a cache holds the teams of subjects under: the
// subjects, in order, after the tenant whose teams they are, if there is
// one. A tenant's id holds no NUL (tenancy.CheckTenantID), so no tenant's
// key is another's.
func teamsKey(ctx context.Context, authority access.TeamAuthority, subjects []string) string {
	sorted := append([]string(nil), subjects...)
	sort.Strings(sorted)
	key := strings.Join(sorted, ",")
	tc, _ := tenancy.FromContext(ctx)
	tenant := tc.TenantID()
	if scoped, ok := authority.(access.TenantTeamAuthority); ok {
		tenant = scoped.TeamsTenant(ctx)
	}
	if tenant == "" {
		return key
	}
	return tenant + "\x00" + key
}
