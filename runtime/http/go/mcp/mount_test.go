package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/parable-work/superschematic/runtime/http/go/middleware"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/serviceauth"
	"github.com/parable-work/superschematic/runtime/http/go/session"
)

func TestChallengeSetsWWWAuthenticateOn401(t *testing.T) {
	tools, err := ParseRouteTools(`[{"name":"ping_op","inputSchema":{"type":"object"},"operation":"sys.ping","method":"GET","path":"/api/ping","arguments":[]}]`)
	if err != nil {
		t.Fatal(err)
	}
	challenge := func(r *http.Request) string {
		if len(r.Header.Values("Authorization")) > 0 {
			return `Bearer resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/api/mcp", error="invalid_token"`
		}
		return `Bearer resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/api/mcp"`
	}
	handler, err := Mount{
		API:          "test-api",
		Version:      "1.0.0",
		RequiresAuth: true,
		Tools:        tools,
		Routes:       http.NotFoundHandler(),
	}.Handler(EndpointOptions{Challenge: challenge})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
	want := `Bearer resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/api/mcp"`
	if got := w.Header().Get("WWW-Authenticate"); got != want {
		t.Errorf("WWW-Authenticate = %q, want %q", got, want)
	}

	// ChallengeMiddleware also sets WWW-Authenticate when an auth middleware
	// answers 401 before the MCP handler runs, and leaves 200 responses alone.
	authMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer good" {
				response.RequestError(w, r, http.StatusUnauthorized, "Authentication required", "unauthorized")
				return
			}
			next.ServeHTTP(w, r.WithContext(session.ContextWithPrincipalID(r.Context(), "ada")))
		})
	}
	wrapped := ChallengeMiddleware(challenge)(authMW(handler))

	reqBad := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	reqBad.Header.Set("Content-Type", "application/json")
	reqBad.Header.Set("Accept", "application/json, text/event-stream")
	reqBad.Header.Set("Authorization", "Bearer bad")
	wBad := httptest.NewRecorder()
	wrapped.ServeHTTP(wBad, reqBad)
	if wBad.Code != http.StatusUnauthorized {
		t.Fatalf("auth middleware 401 status = %d", wBad.Code)
	}
	wantInvalid := `Bearer resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/api/mcp", error="invalid_token"`
	if got := wBad.Header().Get("WWW-Authenticate"); got != wantInvalid {
		t.Errorf("WWW-Authenticate on bad token = %q, want %q", got, wantInvalid)
	}

	reqGood := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	reqGood.Header.Set("Content-Type", "application/json")
	reqGood.Header.Set("Accept", "application/json, text/event-stream")
	reqGood.Header.Set("Authorization", "Bearer good")
	wGood := httptest.NewRecorder()
	wrapped.ServeHTTP(wGood, reqGood)
	if wGood.Code != http.StatusOK {
		t.Fatalf("authorized status = %d, want 200", wGood.Code)
	}
	if got := wGood.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("WWW-Authenticate on 200 = %q, want empty", got)
	}
}

type headerServiceAuth struct{}

func (headerServiceAuth) Authenticate(r *http.Request) (*serviceauth.Caller, error) {
	svc := r.Header.Get("Service-Authorization")
	if svc == "" {
		return nil, nil
	}
	return &serviceauth.Caller{Deployable: svc, Serves: []string{svc}}, nil
}

func TestServiceClausesFilterToolsList(t *testing.T) {
	rawTools := `[
	  {"name":"svc_only","inputSchema":{"type":"object"},"operation":"ops.svcOnly","method":"POST","path":"/api/svc","arguments":[]},
	  {"name":"svc_and_perm","inputSchema":{"type":"object"},"operation":"ops.svcAndPerm","method":"POST","path":"/api/svc-perm","arguments":[]},
	  {"name":"allow_svc","inputSchema":{"type":"object"},"operation":"ops.allowSvc","method":"POST","path":"/api/allow","arguments":[]},
	  {"name":"user_only","inputSchema":{"type":"object"},"operation":"ops.userOnly","method":"GET","path":"/api/user","arguments":[]}
	]`
	tools, err := ParseRouteTools(rawTools)
	if err != nil {
		t.Fatal(err)
	}
	mux := chi.NewRouter()
	svcAuth := headerServiceAuth{}
	handler, err := Mount{
		API:          "svc-api",
		Version:      "1.0.0",
		RequiresAuth: true,
		Tools:        tools,
		Routes:       mux,
		Permits: map[string]func(http.Handler) http.Handler{
			"svc_and_perm": session.RequirePermissions("ops.write"),
		},
		ServicePermits: map[string]func(http.Handler) http.Handler{
			"svc_only":     serviceauth.Require("billing"),
			"svc_and_perm": serviceauth.Require("billing"),
			"allow_svc":    serviceauth.AllowOr([]string{"billing"}, session.RequirePermissions("ops.write")),
		},
	}.Handler(EndpointOptions{})
	if err != nil {
		t.Fatal(err)
	}

	mux.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if user := r.Header.Get("X-User"); user != "" {
				ctx := session.ContextWithPrincipalID(r.Context(), user)
				if r.Header.Get("X-Perm") != "" {
					ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "writer", Permissions: []string{r.Header.Get("X-Perm")}}})
				}
				r = r.WithContext(ctx)
			}
			next.ServeHTTP(w, r)
		})
	})
	mux.With(serviceauth.Authenticate(svcAuth)).Handle(Path, handler)

	listNames := func(user, perm, svc string) string {
		req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if user != "" {
			req.Header.Set("X-User", user)
		}
		if perm != "" {
			req.Header.Set("X-Perm", perm)
		}
		if svc != "" {
			req.Header.Set("Service-Authorization", svc)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("tools/list (%s,%s,%s) status = %d: %s", user, perm, svc, w.Code, w.Body.String())
		}
		text := strings.TrimSuffix(strings.TrimPrefix(w.Body.String(), "event: message\ndata: "), "\n\n")
		var reply map[string]any
		if err := json.Unmarshal([]byte(text), &reply); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, item := range reply["result"].(map[string]any)["tools"].([]any) {
			names = append(names, item.(map[string]any)["name"].(string))
		}
		return strings.Join(names, ",")
	}

	// Plain user without service or permission: only user_only.
	if got := listNames("ada", "", ""); got != "user_only" {
		t.Errorf("user(ada, none, none) = %q, want user_only", got)
	}
	// User with ops.write and no service: allow_svc + user_only.
	if got := listNames("ada", "ops.write", ""); got != "allow_svc,user_only" {
		t.Errorf("user(ada, ops.write, none) = %q, want allow_svc,user_only", got)
	}
	// Listed service billing without ops.write: svc_only + allow_svc + user_only (svc_and_perm still hidden).
	if got := listNames("ada", "", "billing"); got != "svc_only,allow_svc,user_only" {
		t.Errorf("user(ada, none, billing) = %q, want svc_only,allow_svc,user_only", got)
	}
	// Listed service billing WITH ops.write: all four tools.
	if got := listNames("ada", "ops.write", "billing"); got != "svc_only,svc_and_perm,allow_svc,user_only" {
		t.Errorf("user(ada, ops.write, billing) = %q, want all four", got)
	}
	// Unlisted service other without ops.write: only user_only.
	if got := listNames("ada", "", "other"); got != "user_only" {
		t.Errorf("user(ada, none, other) = %q, want user_only", got)
	}
}

func TestCheckHandlersPreCheckManualAndIdentityTools(t *testing.T) {
	rawTools := `[
	  {"name":"manual_refund","title":"Refund","inputSchema":{"type":"object","properties":{"note":{"type":"string"}}},"operation":"billing.refund","method":"POST","path":"/api/refund","arguments":[{"key":"note","in":"body","name":"note"}],"confirm":true}
	]`
	tools, err := ParseRouteTools(rawTools)
	if err != nil {
		t.Fatal(err)
	}
	var manualRuns atomic.Int32
	mux := chi.NewRouter()
	mux.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if user := r.Header.Get("X-User"); user != "" {
				r = r.WithContext(session.ContextWithPrincipalID(r.Context(), user))
			}
			next.ServeHTTP(w, r)
		})
	})
	bodyLimit := middleware.BodyLimit(1, func(w http.ResponseWriter, r *http.Request, status int, msg string) {
		response.RequestError(w, r, status, msg, "payload_too_large")
	})
	mux.With(bodyLimit).Post("/api/refund", func(w http.ResponseWriter, r *http.Request) {
		manualRuns.Add(1)
		response.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"refunded": true}, "meta": map[string]any{}})
	})

	handler, err := Mount{
		API:          "billing-api",
		Version:      "1.0.0",
		RequiresAuth: true,
		Tools:        tools,
		Routes:       mux,
		CheckHandlers: map[string]http.Handler{
			"manual_refund": CheckProbe(bodyLimit),
		},
	}.Handler(EndpointOptions{
		ConfirmationKey:    testKey,
		RateLimitPerMinute: 60,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle(Path, handler)

	postCall := func(argsJSON string) map[string]any {
		req := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"manual_refund","arguments":`+argsJSON+`}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("X-User", "ada")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		text := strings.TrimSuffix(strings.TrimPrefix(w.Body.String(), "event: message\ndata: "), "\n\n")
		var reply map[string]any
		if err := json.Unmarshal([]byte(text), &reply); err != nil {
			t.Fatalf("unmarshal %q: %v", text, err)
		}
		return reply["result"].(map[string]any)
	}

	// Body > 1MB is refused with 413 during pre-check without minting a token or calling the manual handler.
	bigNote := strings.Repeat("a", 1024*1024+128)
	tooLarge := structured(postCall(`{"note":"` + bigNote + `"}`))
	if tooLarge["status"] != float64(413) {
		t.Fatalf("oversized manual pre-check = %v, want 413", tooLarge)
	}
	if manualRuns.Load() != 0 {
		t.Fatalf("manual handler ran %d times on 413 pre-check", manualRuns.Load())
	}

	// Valid body passes CheckProbe, asks for confirmation, and still does not call the manual handler.
	asked := structured(postCall(`{"note":"ok"}`))
	if asked["code"] != ConfirmationRequired {
		t.Fatalf("valid manual call = %v, want confirmation_required", asked)
	}
	if manualRuns.Load() != 0 {
		t.Fatalf("manual handler ran %d times during confirmation ask", manualRuns.Load())
	}
	token := asked["details"].(map[string]any)[ConfirmationArgument].(string)

	// Confirming runs the manual handler exactly once.
	ran := structured(postCall(`{"note":"ok","confirmationToken":"` + token + `"}`))
	if ran["refunded"] != true || manualRuns.Load() != 1 {
		t.Fatalf("confirmed manual call = %v, runs = %d", ran, manualRuns.Load())
	}
}
