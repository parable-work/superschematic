package session_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/session"
)

func TestCoversIsEqualOrNestedUnderDot(t *testing.T) {
	cases := []struct {
		granted, required string
		want              bool
	}{
		{"a", "a", true},
		{"a", "a.b", true},
		{"a", "a.b.c", true},
		{"a.b", "a", false},
		{"a", "ab", false},
		{"admin", "billing.view", false},
	}
	for _, tc := range cases {
		if got := session.Covers(tc.granted, tc.required); got != tc.want {
			t.Errorf("Covers(%q, %q) = %v, want %v", tc.granted, tc.required, got, tc.want)
		}
	}
}

func TestHasAnyPermissionHasNoRootOverride(t *testing.T) {
	if !session.HasAnyPermission([]string{"reports"}, []string{"reports.export", "billing"}) {
		t.Fatal("reports must cover reports.export")
	}
	if session.HasAnyPermission([]string{"admin"}, []string{"reports.export"}) {
		t.Fatal("no permission covers everything in the generic model")
	}
	if !session.HasAnyPermission(nil, nil) {
		t.Fatal("an empty required set is always satisfied")
	}
	roles := []session.Role{{Name: "viewer", Permissions: []string{"reports.view"}}, {Name: "ops", Permissions: []string{"deploy"}}}
	if !session.AnyRoleCoversAny(roles, []string{"deploy.prod"}) || session.AnyRoleCovers(roles, "reports.export") {
		t.Fatalf("role coverage wrong for %+v", roles)
	}
}

func TestContextHelpersRoundTripAndReportAbsence(t *testing.T) {
	ctx := context.Background()
	if session.HasPrincipalID(ctx) || session.GetPrincipalName(ctx) != "" || session.GetSessionID(ctx) != "" || session.GetRoles(ctx) != nil {
		t.Fatal("empty context must report nothing set")
	}
	roles := []session.Role{{ID: "r1", Name: "viewer", Permissions: []string{"reports.view"}}}
	ctx = session.ContextWithPrincipalID(ctx, "p1")
	ctx = session.ContextWithPrincipalName(ctx, "Ada")
	ctx = session.ContextWithSessionID(ctx, "s1")
	ctx = session.ContextWithRoles(ctx, roles)
	if !session.HasPrincipalID(ctx) || session.GetPrincipalID(ctx) != "p1" {
		t.Fatalf("principal id = %q", session.GetPrincipalID(ctx))
	}
	if session.GetPrincipalName(ctx) != "Ada" || session.GetSessionID(ctx) != "s1" {
		t.Fatalf("name/session = %q/%q", session.GetPrincipalName(ctx), session.GetSessionID(ctx))
	}
	if got := session.GetRoles(ctx); len(got) != 1 || got[0].ID != "r1" {
		t.Fatalf("roles = %+v", got)
	}
	if session.HasPrincipalID(session.ContextWithPrincipalID(context.Background(), "")) {
		t.Fatal("an empty principal id is unauthenticated")
	}
}

func TestBearerTokenParsesOnlyNonEmptyBearer(t *testing.T) {
	h := http.Header{}
	if _, ok := session.BearerToken(h); ok {
		t.Fatal("missing header must not parse")
	}
	h.Set("Authorization", "Bearer ")
	if _, ok := session.BearerToken(h); ok {
		t.Fatal("empty token must not parse")
	}
	h.Set("Authorization", "Basic abc")
	if _, ok := session.BearerToken(h); ok {
		t.Fatal("non-bearer scheme must not parse")
	}
	h.Set("Authorization", "Bearer tok-1")
	if tok, ok := session.BearerToken(h); !ok || tok != "tok-1" {
		t.Fatalf("BearerToken = %q, %v", tok, ok)
	}
}

func serve(mw func(http.Handler) http.Handler, ctx context.Context) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })).ServeHTTP(rec, req)
	return rec
}

func TestRequireAuthAndPermissionsStatusCodes(t *testing.T) {
	anon := context.Background()
	viewer := session.ContextWithRoles(session.ContextWithPrincipalID(anon, "p1"), []session.Role{{Permissions: []string{"reports"}}})

	if rec := serve(session.RequireAuth, anon); rec.Code != http.StatusUnauthorized {
		t.Fatalf("RequireAuth anonymous = %d, want 401", rec.Code)
	}
	if rec := serve(session.RequireAuth, viewer); rec.Code != http.StatusNoContent {
		t.Fatalf("RequireAuth authenticated = %d, want 204", rec.Code)
	}
	if rec := serve(session.RequirePermissions("reports.export"), anon); rec.Code != http.StatusUnauthorized {
		t.Fatalf("RequirePermissions anonymous = %d, want 401", rec.Code)
	}
	if rec := serve(session.RequirePermissions("reports.export"), viewer); rec.Code != http.StatusNoContent {
		t.Fatalf("RequirePermissions covered = %d, want 204", rec.Code)
	}
	rec := serve(session.RequirePermissions("billing"), viewer)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("RequirePermissions uncovered = %d, want 403", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct == "" {
		t.Fatal("403 must carry the runtime's problem-detail body")
	}
}

func TestRequirePermissionsWithUsesCallerMatcher(t *testing.T) {
	root := session.ContextWithRoles(session.ContextWithPrincipalID(context.Background(), "p1"), []session.Role{{Permissions: []string{"root"}}})
	rootWins := func(roles []session.Role, _ []string) bool {
		return session.AnyRoleCovers(roles, "root")
	}
	if rec := serve(session.RequirePermissionsWith(rootWins, "anything"), root); rec.Code != http.StatusNoContent {
		t.Fatalf("custom matcher = %d, want 204", rec.Code)
	}
	if rec := serve(session.RequirePermissions("anything"), root); rec.Code != http.StatusForbidden {
		t.Fatalf("default matcher must not treat root as a wildcard, got %d", rec.Code)
	}
}

func TestGuardNilAllowedOnlyChecksAuthentication(t *testing.T) {
	always := func(context.Context) bool { return true }
	never := func(context.Context) bool { return false }
	if rec := serve(session.Guard(never, nil), context.Background()); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d, want 401", rec.Code)
	}
	if rec := serve(session.Guard(always, nil), context.Background()); rec.Code != http.StatusNoContent {
		t.Fatalf("authenticated, nil allowed = %d, want 204", rec.Code)
	}
	if rec := serve(session.Guard(always, never), context.Background()); rec.Code != http.StatusForbidden {
		t.Fatalf("authenticated, disallowed = %d, want 403", rec.Code)
	}
}

func TestWithMatcherAndMatchedPermissions(t *testing.T) {
	rootRoles := []session.Role{{Permissions: []string{"root"}}}
	rootWins := func(roles []session.Role, required []string) bool {
		return session.AnyRoleCovers(roles, "root") || session.AnyRoleCoversAny(roles, required)
	}
	exactOnly := func(roles []session.Role, required []string) bool {
		for _, req := range required {
			for _, role := range roles {
				for _, p := range role.Permissions {
					if p == req {
						return true
					}
				}
			}
		}
		return false
	}

	// WithMatcher attaches the matcher to the request context for RequirePermissions.
	rootCtx := session.ContextWithRoles(session.ContextWithPrincipalID(context.Background(), "p1"), rootRoles)
	wrapped := session.WithMatcher(rootWins)(session.RequirePermissions("orders.ship")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if session.GetMatcher(r.Context()) == nil {
			t.Error("expected matcher on request context")
		}
		w.WriteHeader(http.StatusNoContent)
	})))
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(rootCtx)
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("WithMatcher + RequirePermissions = %d, want 204", rec.Code)
	}

	// RequirePermissionsWith hands the handler behind it its matcher too.
	with := session.RequirePermissionsWith(rootWins, "orders.ship")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if session.GetMatcher(r.Context()) == nil {
			t.Error("RequirePermissionsWith left no matcher on the request context")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	rec = httptest.NewRecorder()
	with.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(rootCtx))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("RequirePermissionsWith = %d, want 204", rec.Code)
	}

	// MatchedPermissions are the matcher's own answers, each permission of
	// the catalog asked alone, once: a matcher with a root permission
	// grants every one, and the permission the roles carry is not among
	// them.
	catalog := []string{"orders", "orders.cancel", "orders.ship", "orders.ship", ""}
	if got := session.MatchedPermissions(rootRoles, catalog, rootWins); !slices.Equal(got, []string{"orders", "orders.cancel", "orders.ship"}) {
		t.Fatalf("MatchedPermissions(rootWins) = %v, want every permission of the catalog", got)
	}
	// A matcher that holds a permission by its name alone grants orders
	// and not orders.ship, which the dotted rule would read orders as
	// covering; a permission the catalog does not name is left out.
	prefixRoles := []session.Role{{Permissions: []string{"orders", "custom.dynamic"}}}
	if got := session.MatchedPermissions(prefixRoles, catalog, exactOnly); !slices.Equal(got, []string{"orders"}) {
		t.Fatalf("MatchedPermissions(exactOnly) = %v, want [orders]", got)
	}
	// Whatever the roles carry and the matcher says, the result holds no
	// permission the matcher refuses when asked of it alone.
	for _, matcher := range []session.Matcher{rootWins, exactOnly, session.AnyRoleCoversAny} {
		for _, roles := range [][]session.Role{rootRoles, prefixRoles, nil} {
			for _, got := range session.MatchedPermissions(roles, catalog, matcher) {
				if !matcher(roles, []string{got}) {
					t.Errorf("MatchedPermissions holds %q, which the matcher refuses %v", got, roles)
				}
			}
		}
	}
	if got := session.MatchedPermissions(prefixRoles, nil, rootWins); len(got) != 0 {
		t.Fatalf("MatchedPermissions of no catalog = %v, want none", got)
	}
}
