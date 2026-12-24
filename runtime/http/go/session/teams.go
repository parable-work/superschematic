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
				sorted := append([]string(nil), subjects...)
				sort.Strings(sorted)
				key := strings.Join(sorted, ",")
				if tenant, ok := tenancy.FromContext(r.Context()); ok {
					// A caller's teams in one tenant are not another's (#923).
					key = tenant.TenantID() + " " + key
				}
				teams, err = cache.GetOrLoad(r.Context(), key, func(ctx context.Context, loadCtx *singleflight.LoadContext) ([]string, error) {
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
