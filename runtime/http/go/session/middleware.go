package session

import (
	"context"
	"net/http"

	"github.com/parable-work/superschematic/runtime/http/go/conformance"
	"github.com/parable-work/superschematic/runtime/http/go/response"
)

// BearerToken extracts the bearer token from the Authorization header.
// Returns the token and true when the header carries a non-empty
// "Bearer <token>" value, or ("", false) otherwise.
func BearerToken(h http.Header) (string, bool) {
	v := h.Get("Authorization")
	if len(v) > 7 && v[:7] == "Bearer " {
		if token := v[7:]; token != "" {
			return token, true
		}
	}
	return "", false
}

// Guard is the middleware skeleton every permission check shares: 401
// Unauthorized when authenticated reports false, 403 Forbidden when allowed
// reports false, otherwise the next handler. A nil allowed only checks
// authentication. Projects with their own identity and permission types
// build their middlewares on it so the two responses stay the same
// everywhere.
func Guard(authenticated func(context.Context) bool, allowed func(context.Context) bool) func(http.Handler) http.Handler {
	return guardWithPermissions(authenticated, allowed, nil)
}

func guardWithPermissions(authenticated func(context.Context) bool, allowed func(context.Context) bool, required []string) func(http.Handler) http.Handler {
	reqCopy := append([]string{}, required...)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			seam := conformance.Arm(ctx, "auth_gate")
			defer seam.Close()

			recordAuth := func(verdict string) {
				if !conformance.Active(ctx) {
					return
				}
				caller := GetCaller(ctx)
				actingFor := ""
				if caller.ActingFor != nil {
					actingFor = caller.ActingFor.Subject
				}
				conformance.SetActor(ctx, caller.Subject, string(caller.Kind), actingFor)
				conformance.SetAuthVerdict(ctx, verdict)
				route, op := conformance.RouteOf(ctx)
				if route == "" {
					route = r.Method + " " + r.URL.Path
				}
				var granted []string
				for _, role := range GetRoles(ctx) {
					granted = append(granted, role.Permissions...)
				}
				reqPerms := reqCopy
				if reqPerms == nil {
					reqPerms = []string{}
				}
				seam.Record(conformance.AuthCheckAction{
					Type:                "AuthCheck",
					Route:               route,
					Operation:           op,
					RequiredPermissions: reqPerms,
					GrantedPermissions:  granted,
					Verdict:             verdict,
				})
			}

			if !authenticated(ctx) {
				recordAuth(conformance.VerdictDeny)
				response.Error(w, http.StatusUnauthorized, "Authentication required")
				return
			}
			if allowed != nil && !allowed(ctx) {
				recordAuth(conformance.VerdictDeny)
				response.Error(w, http.StatusForbidden, "Insufficient permissions")
				return
			}
			recordAuth(conformance.VerdictAllow)
			next.ServeHTTP(w, r)
		})
	}
}

// RequireAuth is a middleware that requires an authenticated principal.
func RequireAuth(next http.Handler) http.Handler {
	return Guard(HasPrincipalID, nil)(next)
}

// Matcher decides whether the principal's roles satisfy the required
// permissions of a route.
type Matcher func(roles []Role, required []string) bool

// WithMatcher returns a middleware that attaches matcher to each request's
// context so RequirePermissions and behavior callers evaluate permissions
// with it. A nil matcher is a no-op.
func WithMatcher(matcher Matcher) func(http.Handler) http.Handler {
	if matcher == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(ContextWithMatcher(r.Context(), matcher)))
		})
	}
}

// RequirePermissions is a middleware that requires the principal's roles to
// cover any of permissions under the request context's custom Matcher when
// set, or the package's hierarchical rule (AnyRoleCoversAny) otherwise.
// 401 when unauthenticated, 403 when not covered.
func RequirePermissions(permissions ...string) func(http.Handler) http.Handler {
	return guardWithPermissions(HasPrincipalID, func(ctx context.Context) bool {
		matcher := GetMatcher(ctx)
		if matcher == nil {
			matcher = AnyRoleCoversAny
		}
		return matcher(GetRoles(ctx), permissions)
	}, permissions)
}

// RequirePermissionsWith is RequirePermissions with the caller's matcher in
// place of AnyRoleCoversAny. The handler behind it finds the matcher on its
// request's context, as behind WithMatcher, so a behavior caller it builds
// is held to the matcher that admitted the request (D103).
func RequirePermissionsWith(matcher Matcher, permissions ...string) func(http.Handler) http.Handler {
	guard := guardWithPermissions(HasPrincipalID, func(ctx context.Context) bool {
		return matcher(GetRoles(ctx), permissions)
	}, permissions)
	return func(next http.Handler) http.Handler {
		return guard(WithMatcher(matcher)(next))
	}
}
