package apigen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

func markGetTenantSubscribable(schema *ir.Schema) {
	maxStreams := 2
	minInterval := 15
	maxLifetime := 30
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.Name == "getTenant" {
				op.Subscribable = &ir.SubscribableConfig{
					Watches:             []string{"Tenant"},
					MaxStreamsPerCaller: &maxStreams,
					MinIntervalMs:       &minInterval,
					MaxLifetimeSeconds:  &maxLifetime,
					ResolvedWatches: []ir.SubscriptionWatch{
						{Table: "Tenant", SQLTable: "tenant", Key: "id"},
					},
				}
			}
		}
	}
}

func TestSubscribableGoRoutesGeneration(t *testing.T) {
	apiSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-api"))
	if err != nil {
		t.Fatalf("load fixture-api: %v", err)
	}
	dbSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatalf("load fixture-db: %v", err)
	}
	markGetTenantSubscribable(apiSchema)

	output, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     "fixture-api",
		ModulePath:     "example.com/schemas/api/fixture-api",
		TypesModule:    "example.com/schemas/types/go/fixture-api",
		IsPublic:       true,
		UpstreamSchema: "fixture-db",
		UpstreamIR:     dbSchema,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	if !output.HasSubscribableEndpoints() {
		t.Fatal("expected HasSubscribableEndpoints() == true")
	}

	dir := t.TempDir()
	if err := apigen.WriteAPI(output, dir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}

	routesBytes, err := os.ReadFile(filepath.Join(dir, "routes.go"))
	if err != nil {
		t.Fatalf("read routes.go: %v", err)
	}
	routesSrc := string(routesBytes)
	for _, want := range []string{
		"Subscriptions runtimesubscribe.Hub",
		"runtimesubscribe.SkipOnEventStream(",
		"runtimesubscribe.AcceptsEventStream(r.Header)",
		"serveSubscribable(",
		"subscribableTenantGetTenantHandlerRoute(",
	} {
		if !strings.Contains(routesSrc, want) {
			t.Errorf("routes.go missing %q", want)
		}
	}

	subBytes, err := os.ReadFile(filepath.Join(dir, "subscribable.go"))
	if err != nil {
		t.Fatalf("read subscribable.go: %v", err)
	}
	subSrc := string(subBytes)
	for _, want := range []string{
		"subscribableTenantGetTenantHandlerConfig",
		`SQLTable: "tenant"`,
		`Key: "id"`,
		"MaxStreamsPerCaller: 2",
		"runtimesubscribe.RecheckMiddlewares(",
		"runtimesubscribe.Serve(",
	} {
		if !strings.Contains(subSrc, want) {
			t.Errorf("subscribable.go missing %q\n%s", want, subSrc)
		}
	}
}

func TestSubscribableGoRoutesLiveSSE(t *testing.T) {
	apiDir := buildFixtureAPI(t, sessionauth.Provider{}, markGetTenantSubscribable)

	const liveTestSrc = `package fixtureapi

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	orm "example.com/schemas/orm/fixture-db"
	types "example.com/schemas/types/go/fixture-api"
	"github.com/go-chi/chi/v5"
	runtimemiddleware "github.com/parable-work/superschematic/runtime/http/go/middleware"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/subscribe"
	"go.uber.org/zap"
)

type stubDB struct{ orm.DatabaseInterface }

type stubDecryptor struct{ runtimemiddleware.PayloadDecryptor }

type stubSession struct{}

func (stubSession) CurrentTenant(context.Context) (*types.TenantView, error) {
	return nil, nil
}

type stubTenant struct {
	mu   sync.Mutex
	name string
}

func (s *stubTenant) CustomHandler(context.Context) (*types.TenantView, error) { return nil, nil }
func (s *stubTenant) ListTenants(context.Context, []types.IdentityUUID, []types.TenantListStatus) ([]types.TenantView, error) {
	return nil, nil
}
func (s *stubTenant) CreateTenant(context.Context, *types.CreateTenantInput) (*types.TenantView, error) {
	return nil, nil
}
func (s *stubTenant) UpdateSecret(context.Context, types.IdentityUUID, string) (*types.TenantView, error) {
	return nil, nil
}
func (s *stubTenant) GetTenant(_ context.Context, id types.IdentityUUID, _ bool) (*types.TenantView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &types.TenantView{
		Id:        id,
		Name:      types.IdentityName(s.name),
		UserCount: 3,
	}, nil
}

type sseFrame struct {
	id    string
	event string
	data  string
}

func readFrame(t *testing.T, r *bufio.Reader) sseFrame {
	t.Helper()
	var f sseFrame
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE frame: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if f.event != "" || f.data != "" || f.id != "" {
				return f
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "id: "):
			f.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			f.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			f.data = strings.TrimPrefix(line, "data: ")
		}
	}
}

func TestGeneratedSubscribableRouteEndToEnd(t *testing.T) {
	// The trigger's notice holds the key hyphenated (<column>::text); a
	// client names the row by the id a response wrote, base62 (#1078).
	const tenantID = "11111111-1111-4111-8111-111111111111"
	const tenantWireID = "WCfTognyye34UJm92NqYz"
	impl := &stubTenant{name: "Acme Alpha"}
	hub := subscribe.NewHub()
	defer hub.Close()

	var authAllowed atomic.Bool
	authAllowed.Store(true)

	router := chi.NewRouter()
	err := RegisterRoutes(router, Config{
		DB:     &stubDB{},
		Logger: zap.NewNop(),
		AuthMiddleware: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !authAllowed.Load() {
					w.Header().Set("Content-Type", "application/problem+json")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(` + "`" + `{"status":401,"code":"unauthenticated","detail":"session revoked"}` + "`" + `))
					return
				}
				ctx := session.ContextWithPrincipalID(r.Context(), "user-1")
				ctx = session.ContextWithRoles(ctx, []session.Role{
					{Name: "reader", Permissions: []string{"tenants.read"}},
				})
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		},
		PayloadDecryptor: stubDecryptor{},
		Subscriptions:    hub,
		Implementations: Implementations{
			Session: stubSession{},
			Tenant:  impl,
		},
	})
	if err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	srv := httptest.NewServer(router)
	defer srv.Close()

	// 1. Plain GET without Accept: text/event-stream falls back to JSON.
	jsonResp, err := http.Get(srv.URL + "/api/tenants/" + tenantID + "?includeArchived=false")
	if err != nil {
		t.Fatalf("GET json: %v", err)
	}
	if jsonResp.StatusCode != http.StatusOK {
		t.Fatalf("json status = %d", jsonResp.StatusCode)
	}
	if !strings.Contains(jsonResp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("json content-type = %q", jsonResp.Header.Get("Content-Type"))
	}
	_, _ = io.ReadAll(jsonResp.Body)
	_ = jsonResp.Body.Close()

	// 2. Open SSE stream and receive initial frame + live update.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/tenants/"+tenantWireID+"?includeArchived=false", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE open: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE content-type = %q", resp.Header.Get("Content-Type"))
	}

	reader := bufio.NewReader(resp.Body)
	first := readFrame(t, reader)
	if first.event != "data" || !strings.Contains(first.data, "Acme Alpha") {
		t.Fatalf("first frame = %+v", first)
	}

	// Mutate state and notify matching key.
	impl.mu.Lock()
	impl.name = "Acme Beta"
	impl.mu.Unlock()
	hub.Notify(subscribe.Notice{Table: "tenant", Key: tenantID})

	second := readFrame(t, reader)
	if second.event != "data" || !strings.Contains(second.data, "Acme Beta") {
		t.Fatalf("second frame = %+v", second)
	}

	// 3. Second concurrent stream works (cap=2), third returns 429.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, srv.URL+"/api/tenants/"+tenantID+"?includeArchived=false", nil)
	req2.Header.Set("Accept", "text/event-stream")
	req2.Header.Set("Last-Event-ID", second.id)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("SSE 2 open: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("SSE 2 status = %d", resp2.StatusCode)
	}

	// Wait briefly for stream 2 to acquire its slot, then verify stream 3 gets 429.
	time.Sleep(30 * time.Millisecond)
	req3, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/tenants/"+tenantID+"?includeArchived=false", nil)
	req3.Header.Set("Accept", "text/event-stream")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("SSE 3 open: %v", err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("SSE 3 status = %d, want 429", resp3.StatusCode)
	}

	// 4. Revoke auth and trigger a refresh -> terminal event: error with 401.
	authAllowed.Store(false)
	hub.Notify(subscribe.Notice{Table: "tenant", Key: tenantID})

	errFrame := readFrame(t, reader)
	if errFrame.event != "error" {
		t.Fatalf("expected error frame after auth revoke, got %+v", errFrame)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(errFrame.data), &payload); err != nil {
		t.Fatalf("unmarshal error frame: %v", err)
	}
	if payload["status"] != float64(401) {
		t.Fatalf("error frame status = %v, want 401", payload["status"])
	}
}
`

	if err := os.WriteFile(filepath.Join(apiDir, "subscribable_live_test.go"), []byte(liveTestSrc), 0o600); err != nil {
		t.Fatalf("write live test: %v", err)
	}

	cmd := exec.Command("go", "test", "-race", "-count=1", "-v", "-run", "TestGeneratedSubscribableRouteEndToEnd", "./...")
	cmd.Dir = apiDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated Go SSE route test failed: %v\n%s", err, out)
	}
}

func TestSubscribableGoDeltaAndMultiplexGeneration(t *testing.T) {
	apiSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-api"))
	if err != nil {
		t.Fatalf("load fixture-api: %v", err)
	}
	dbSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatalf("load fixture-db: %v", err)
	}
	maxBackfill := 200
	retention := 1800
	markGetTenantSubscribable(apiSchema)
	for _, set := range apiSchema.OperationSets {
		for _, op := range set.Operations {
			if op.Name == "getTenant" && op.Subscribable != nil {
				op.Subscribable.Mode = ir.SubscribableModeDelta
				op.Subscribable.CursorField = "updatedAt"
				op.Subscribable.MaxBackfillRows = &maxBackfill
				op.Subscribable.RetentionWindowSeconds = &retention
				op.Subscribable.ResolvedWatches[0].AudienceScoped = true
			}
		}
	}

	output, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     "fixture-api",
		ModulePath:     "example.com/schemas/api/fixture-api",
		TypesModule:    "example.com/schemas/types/go/fixture-api",
		IsPublic:       true,
		UpstreamSchema: "fixture-db",
		UpstreamIR:     dbSchema,
		Subscriptions: &apigen.SubscriptionsConfig{
			SSE:                     true,
			MultiplexWebSocket:      "/api/subscriptions",
			MaxSubsPerConnection:    32,
			DrainJitterMs:           3000,
			SingleflightAuthCacheMs: 1500,
			MaxQueueFrames:          16,
			MaxQueueBytes:           65536,
		},
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	if !output.HasMultiplexWebSocket() {
		t.Fatal("expected HasMultiplexWebSocket() == true")
	}

	dir := t.TempDir()
	if err := apigen.WriteAPI(output, dir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	routesBytes, err := os.ReadFile(filepath.Join(dir, "routes.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(routesBytes), "registerMultiplexSubscriptions(r, cfg)") {
		t.Errorf("routes.go missing registerMultiplexSubscriptions")
	}
	subBytes, err := os.ReadFile(filepath.Join(dir, "subscribable.go"))
	if err != nil {
		t.Fatal(err)
	}
	subSrc := string(subBytes)
	for _, want := range []string{
		`runtimesubscribe.ModeDelta`,
		`CursorField:`,
		`"updatedAt"`,
		`MaxBackfillRows:`,
		`200,`,
		`1800 * time.Second`,
		`AudienceScoped: true`,
		`const MultiplexWebSocketPath = "/api/subscriptions"`,
		`MaxSubsPerConnection: 32`,
		`runtimesubscribe.MultiplexHandler(`,
	} {
		if !strings.Contains(subSrc, want) {
			t.Errorf("subscribable.go missing %q", want)
		}
	}
	// The slow-consumer bounds of outputs.api.subscriptions bound both a
	// route's stream and the multiplexed socket (#927).
	flat := strings.Join(strings.Fields(subSrc), " ")
	for _, want := range []string{
		"subscriptionMaxQueueFrames = 16",
		"subscriptionMaxQueueBytes = 65536",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("subscribable.go missing %q:\n%s", want, subSrc)
		}
	}
	for _, want := range []string{"MaxQueueFrames: subscriptionMaxQueueFrames,", "MaxQueueBytes: subscriptionMaxQueueBytes,"} {
		if got := strings.Count(flat, want); got != 2 {
			t.Errorf("subscribable.go holds %q %d times, want twice: a route's stream and the socket", want, got)
		}
	}
}
