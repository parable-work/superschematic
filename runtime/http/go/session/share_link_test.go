package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/share"
	"github.com/parable-work/superschematic/runtime/schema/go/sharing"
)

type linksFake map[string]sharing.Link

func (f linksFake) ResolveLink(_ context.Context, token string) (sharing.Link, error) {
	if token == "broken" {
		return sharing.Link{}, errors.New("the database is away: " + token)
	}
	if link, ok := f[token]; ok {
		return link, nil
	}
	return sharing.Link{}, sharing.ErrLinkEnded
}

// bearer is an auth step as the identity runtime's: a user by
// Authorization, 401 for a bad credential, and for none unless the request
// may go on with nobody.
func bearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch credential := r.Header.Get("Authorization"); {
		case credential == "" && NobodyAdmitted(r.Context()):
			next.ServeHTTP(w, r)
		case credential == "ada":
			ctx := ContextWithCaller(r.Context(), Caller{Subject: "ada", Kind: access.KindUser, Guest: true, Links: []string{"held"}})
			next.ServeHTTP(w, r.WithContext(ContextWithRoles(ctx, []Role{{Name: "staff"}})))
		default:
			response.Error(w, http.StatusUnauthorized, "bad credential")
		}
	})
}

func TestShareLinkAuthenticator(t *testing.T) {
	links := linksFake{"r": {ID: "link-r", Level: "read"}, "c": {ID: "link-c", Level: "comment"}, "e": {ID: "link-e", Level: "edit"}}
	type step = func(http.Handler) http.Handler
	for _, test := range []struct {
		name       string
		inner      step
		gate       step
		token      []string
		credential string
		status     int
		code       string
		caller     Caller
		roles      int
	}{
		{name: "no link", inner: bearer, gate: AdmitShareLink, credential: "ada", status: 200, caller: Caller{Subject: "ada", Kind: access.KindUser, Guest: true, Links: []string{"held"}}, roles: 1},
		{name: "no link and no credential", inner: bearer, gate: AdmitShareLink, status: 401},
		{name: "a link beside a caller", inner: bearer, gate: RefuseShareLink, token: []string{"r"}, credential: "ada", status: 200, caller: Caller{Subject: "ada", Kind: access.KindUser, Guest: true, Links: []string{"held", "link-r"}}, roles: 1},
		{name: "an edit link beside a caller adds nothing", inner: bearer, gate: RefuseShareLink, token: []string{"e"}, credential: "ada", status: 200, caller: Caller{Subject: "ada", Kind: access.KindUser, Guest: true, Links: []string{"held"}}, roles: 1},
		{name: "a bad credential beside a link stands", inner: bearer, gate: AdmitShareLink, token: []string{"r"}, credential: "eve", status: 401},
		{name: "a link alone, admitted", inner: bearer, gate: AdmitShareLink, token: []string{"c"}, status: 200, caller: Caller{Subject: "link-c", Kind: access.KindLink, Links: []string{"link-c"}}},
		{name: "a link alone, with no auth step", gate: AdmitShareLink, token: []string{"c"}, status: 200, caller: Caller{Subject: "link-c", Kind: access.KindLink, Links: []string{"link-c"}}},
		{name: "a link alone, refused", inner: bearer, gate: RefuseShareLink, token: []string{"r"}, status: 401},
		{name: "a link alone on a route with no gate is nobody", inner: bearer, token: []string{"r"}, status: 200},
		{name: "an edit link alone", inner: bearer, gate: AdmitShareLink, token: []string{"e"}, status: 401, code: "sign_in_required"},
		{name: "a link that ended", inner: bearer, gate: AdmitShareLink, token: []string{"x"}, status: 403, code: "link_ended"},
		{name: "a link that ended beside a caller", inner: bearer, gate: AdmitShareLink, token: []string{"x"}, credential: "ada", status: 403, code: "link_ended"},
		{name: "an empty token", inner: bearer, gate: AdmitShareLink, token: []string{""}, credential: "ada", status: 403, code: "link_ended"},
		{name: "two tokens", inner: bearer, gate: AdmitShareLink, token: []string{"r", "c"}, status: 403, code: "link_ended"},
		{name: "a database that fails", inner: bearer, gate: AdmitShareLink, token: []string{"broken"}, credential: "ada", status: 500},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got Caller
			var roles int
			var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, roles = GetCaller(r.Context()), len(GetRoles(r.Context()))
				if NobodyAdmitted(r.Context()) {
					t.Error("the handler's context still lets nobody through")
				}
			})
			if test.gate != nil {
				handler = test.gate(handler)
			}
			auth := ShareLinkAuthenticator(links, test.inner)
			// Twice over, as the MCP endpoint's call of a tool runs it.
			for _, h := range []http.Handler{auth(handler), auth(AdmitShareLink(auth(handler)))} {
				got, roles = Caller{}, 0
				r := httptest.NewRequest(http.MethodGet, "/pages", nil)
				for _, token := range test.token {
					r.Header.Add(share.Header, token)
				}
				if test.credential != "" {
					r.Header.Set("Authorization", test.credential)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				var problem struct {
					Code string `json:"code"`
				}
				_ = json.Unmarshal(w.Body.Bytes(), &problem)
				if w.Code != test.status || (test.code != "" && problem.Code != test.code) {
					t.Fatalf("answered %d %q, want %d %q: %s", w.Code, problem.Code, test.status, test.code, w.Body)
				}
				if got.Subject != test.caller.Subject || got.Kind != test.caller.Kind || got.Guest != test.caller.Guest || !slices.Equal(got.Links, test.caller.Links) || roles != test.roles {
					t.Fatalf("the caller is %+v with %d roles, want %+v with %d", got, roles, test.caller, test.roles)
				}
				if strings.Contains(w.Body.String(), "broken") {
					t.Fatalf("the answer holds the token: %s", w.Body)
				}
			}
		})
	}
}

func TestOnShareLinkLeavesOtherRequestsAlone(t *testing.T) {
	reached := false
	handler := OnShareLink(ShareLinkAuthenticator(linksFake{}, bearer))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached = GetCaller(r.Context()).Anonymous()
	}))
	r := httptest.NewRequest(http.MethodGet, "/pages", nil)
	r.Header.Set("Authorization", "eve")
	handler.ServeHTTP(httptest.NewRecorder(), r)
	if !reached {
		t.Fatal("a public route's request with no link met the auth step")
	}
	r.Header.Set(share.Header, "x")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("a public route answers a link that ended %d", w.Code)
	}
}
