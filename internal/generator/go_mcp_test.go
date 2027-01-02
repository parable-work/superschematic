package generator

import (
	_ "embed"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

//go:embed testdata/mcp_endpoint_go.go
var mcpEndpointGoTest string

// goMCPFixture loads fixture-mcp, the tool documents' fixture, as a Go API
// with outputs.api.mcp on (#660) whose @envVars class McpKeys holds the
// secret its config names for the confirmations of update_order, which
// asks (D93); guard edits its operations first when set.
func goMCPFixture(t *testing.T, guard func(op *ir.FieldDef)) (*ir.Schema, *schemaconfig.SchemaConfig) {
	t.Helper()
	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-mcp"))
	if err != nil {
		t.Fatalf("load fixture-mcp: %v", err)
	}
	delete(cfg.Outputs, "sdk")
	cfg.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
	cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageGo, "mcp": true, "mcpConfirmationKey": "McpKeys.MCP_CONFIRMATION_KEY"}
	schema.Types["McpKeys"] = &ir.TypeDef{Name: "McpKeys", Role: ir.RoleEmbeddedStruct, EnvVars: true, Fields: []*ir.FieldDef{
		{Name: "MCP_CONFIRMATION_KEY", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: true},
	}}
	if guard != nil {
		for _, set := range schema.OperationSets {
			for _, op := range set.Operations {
				guard(op)
			}
		}
	}
	return schema, cfg
}

type toolEntryCounts map[string]int

func (toolEntryCounts) Name() string { return "count-tools" }

func (counts toolEntryCounts) Register(r *registry.Registry) error {
	return r.RegisterToolHook(registry.ToolHook{
		Name:      counts.Name(),
		Extension: counts.Name(),
		Entry: func(_ *ir.Schema, tool registry.ToolEntry) (registry.ToolEntryKeys, error) {
			counts[tool.OperationID]++
			return registry.ToolEntryKeys{}, nil
		},
	})
}

func TestMCPAndSDKsShareToolEntries(t *testing.T) {
	counts := toolEntryCounts{}
	reg, err := Assemble(naming.Default(), counts)
	if err != nil {
		t.Fatal(err)
	}
	schema, cfg := goMCPFixture(t, nil)
	for _, output := range []string{"types", "sdk"} {
		cfg.Outputs[output] = map[string]any{
			LangTypeScript: map[string]any{"enabled": true},
			LangGo:         map[string]any{"enabled": true},
		}
	}
	result, err := Run(schema, cfg, Options{
		Registry: reg, OutputRoot: testpaths.TempDir(t), Paths: testpaths.Local(t),
		Naming: naming.Default(), Clock: codegen.FixedClock(time.Time{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(counts) == 0 || result.Outputs["api"] == "" || result.Outputs["sdk-go"] == "" || result.Outputs["sdk-typescript"] == "" {
		t.Fatalf("expected tools, the MCP router and two SDKs, got %v and %v", counts, result.Outputs)
	}
	for id, count := range counts {
		if count != 1 {
			t.Errorf("hook ran %d times for %q, want once", count, id)
		}
	}
}

func buildGoMCPFixture(t *testing.T, guard func(op *ir.FieldDef)) string {
	t.Helper()
	outputRoot := testpaths.TempDir(t)
	schema, cfg := goMCPFixture(t, guard)
	if _, err := Run(schema, cfg, Options{
		OutputRoot: outputRoot,
		Paths:      testpaths.Local(t),
		Naming:     naming.Default(),
		Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}); err != nil {
		t.Fatalf("run fixture-mcp: %v", err)
	}
	return outputRoot
}

// goToolTable is the tool table a Go API's mcp.go holds.
func goToolTable(t *testing.T, source string) []map[string]any {
	t.Helper()
	match := regexp.MustCompile("(?s)const mcpTools = `(.*?)`\n").FindStringSubmatch(source)
	if match == nil {
		t.Fatalf("mcp.go holds no tool table:\n%s", source)
	}
	var tools []map[string]any
	if err := json.Unmarshal([]byte(match[1]), &tools); err != nil {
		t.Fatal(err)
	}
	return tools
}

// TestGoAPIServesItsMCPEndpoint builds fixture-mcp as a Go API with
// outputs.api.mcp on and drives the generated package's MCP endpoint
// through RegisterRoutes' router, the implementation behind it the test's
// own (testdata/mcp_endpoint_go.go): the scenario the TypeScript router
// (tsrestgen's mcp_runtime.test.ts) and the Rust one
// (TestRustAPIServesItsMCPEndpoint) are held to. It serves the visible
// tools and no hidden or unclassified operation; a call is a request to
// its route, which reads each argument where the operation takes it and
// refuses what breaks its rules; update_order, which asks, answers a
// confirmation token and runs with it once (D93), and a call its route
// would refuse is refused at once, with no token spent (D98); and
// RegisterRoutes refuses a Config with no confirmation key.
func TestGoAPIServesItsMCPEndpoint(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go API's MCP endpoint in -short mode")
	}
	outputRoot := buildGoMCPFixture(t, nil)
	apiDir := APIDir(outputRoot, "fixture-mcp")
	if err := os.WriteFile(filepath.Join(apiDir, "mcp_endpoint_test.go"), []byte(mcpEndpointGoTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	goIn(t, apiDir, env, "mod", "tidy")
	goIn(t, apiDir, env, "vet", ".")
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "TestTheEndpoint", ".")
	cmd.Dir = apiDir
	cmd.Env = append(cmd.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test in %s: %v\n%s", apiDir, err, out)
	}
	t.Logf("the generated API's endpoint:\n%s", out)
}

// TestAGoAPIsToolTableIsTheTypeScriptRouters builds fixture-mcp as a Go
// API with outputs.api.mcp on (#660): mcp.go holds the tool table the
// TypeScript router's mcp.ts holds (tsrestgen's golden), tool for tool and
// member for member, each with its route's method and path beside it, as
// the Rust router's holds it with its route's key; and RegisterRoutes
// mounts the endpoint.
func TestAGoAPIsToolTableIsTheTypeScriptRouters(t *testing.T) {
	outputRoot := buildGoMCPFixture(t, nil)
	apiDir := APIDir(outputRoot, "fixture-mcp")
	source, err := os.ReadFile(filepath.Join(apiDir, apigen.MCPFile))
	if err != nil {
		t.Fatalf("the build wrote no mcp.go: %v", err)
	}
	golden, err := os.ReadFile(filepath.Join("tsrestgen", "testdata", "golden", "fixture-mcp", "mcp.ts"))
	if err != nil {
		t.Fatal(err)
	}
	ts := regexp.MustCompile(`(?s)export const mcpTools: readonly McpRouteTool\[\] = (\[.*?\n\]);`).FindSubmatch(golden)
	if ts == nil {
		t.Fatalf("the TypeScript golden holds no tool table:\n%s", golden)
	}
	var want []map[string]any
	if err := json.Unmarshal(ts[1], &want); err != nil {
		t.Fatal(err)
	}
	got := goToolTable(t, string(source))
	if len(got) != len(want) {
		t.Fatalf("the Go table has %d tools, the TypeScript one %d", len(got), len(want))
	}
	routes := map[string]string{"get_order": "GET /api/orders/{id}", "list_orders": "GET /api/orders", "open_return": "POST /api/returns", "update_order": "PATCH /api/orders/{id}"}
	for i, tool := range got {
		route := tool["method"].(string) + " " + tool["path"].(string)
		if routes[tool["name"].(string)] != route {
			t.Errorf("%s routes to %s", tool["name"], route)
		}
		// Each router names an operation by its own key: Go's, as Rust's,
		// is <namespace>.<name>.
		if tool["operation"] != "order."+want[i]["operation"].(string) {
			t.Errorf("%s names operation %v", tool["name"], tool["operation"])
		}
		for _, member := range []string{"method", "path", "idempotent", "operation"} {
			delete(tool, member)
		}
		delete(want[i], "operation")
		gotJSON, _ := json.Marshal(tool)
		wantJSON, _ := json.Marshal(want[i])
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("tool %d:\n go %s\n ts %s", i, gotJSON, wantJSON)
		}
	}
	routesGo, err := os.ReadFile(filepath.Join(apiDir, "routes.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"MCP MCPOptions", "mcpHandler, err := mcpEndpoint(r, cfg, openAPIVersion)", "registerMCP(r, cfg, mcpHandler)"} {
		if !strings.Contains(string(routesGo), want) {
			t.Errorf("routes.go lacks %s", want)
		}
	}
	if !strings.Contains(string(source), `"update_order": true,`) || strings.Contains(string(source), "Permits: map[string]func(gohttp.Handler) gohttp.Handler{\n\t\t\t\"") {
		t.Errorf("mcp.go checks update_order's route and asks no permission:\n%s", source)
	}
}

func TestGoMCPEmitsInstructionsFromOutputsAPI(t *testing.T) {
	outputRoot := testpaths.TempDir(t)
	schema, cfg := goMCPFixture(t, nil)
	const primer = "Household primer: amounts are cents; negative = outflow."
	cfg.Outputs["api"].(map[string]any)["mcpInstructions"] = primer
	if _, err := Run(schema, cfg, Options{
		OutputRoot: outputRoot,
		Paths:      testpaths.Local(t),
		Naming:     naming.Default(),
		Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}); err != nil {
		t.Fatalf("run fixture-mcp with mcpInstructions: %v", err)
	}
	source, err := os.ReadFile(filepath.Join(APIDir(outputRoot, "fixture-mcp"), apigen.MCPFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`const mcpInstructions = "Household primer: amounts are cents; negative = outflow."`,
		`if opts.Instructions == "" {`,
		`opts.Instructions = mcpInstructions`,
		`}.Handler(opts)`,
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("mcp.go missing %q:\n%s", want, source)
		}
	}
}

// TestGoMCPControlsServiceClausesAndManualPreCheck verifies the four remaining
// Go MCP endpoint capabilities from #660:
//   - RateLimitPerMinute and Timeout wrapping /mcp in registerMCP
//   - Challenge (WWW-Authenticate) on 401
//   - Service clauses (@requireService / @allowService) attached in registerMCP
//     and filtered in tools/list via ServicePermits
//   - Pre-checks for confirmed @manualRouteRegistration tools via CheckHandlers
//     running route middleware controls (body limit, service clause) without
//     invoking the manual handler.
func TestGoMCPControlsServiceClausesAndManualPreCheck(t *testing.T) {
	outputRoot := buildGoMCPFixture(t, func(op *ir.FieldDef) {
		switch op.Name {
		case "openReturn":
			op.Permissions = []string{"returns.open"}
			op.ServiceCallers = &ir.ServiceCallers{Mode: ir.ServiceCallersAllow, From: []string{"billing"}}
		case "updateOrder":
			op.ManualRouteRegistration = true
			limit := 1
			op.Middleware = &ir.MiddlewareConfig{BodyLimit: &limit}
		}
	})
	apiDir := APIDir(outputRoot, "fixture-mcp")
	source, err := os.ReadFile(filepath.Join(apiDir, apigen.MCPFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`runtimemiddleware.RateLimit(`,
		`runtimemiddleware.Timeout(cfg.MCP.Timeout, LoggerFromContext)`,
		`runtimemcp.ChallengeMiddleware(challenge)`,
		`serviceauth.Authenticate(cfg.ServiceAuthenticator)`,
		`ServicePermits: map[string]func(gohttp.Handler) gohttp.Handler{`,
		`"open_return": serviceauth.AllowOr([]string{"billing"},`,
		`runtimesession.RequirePermissions("returns.open")`,
		`CheckHandlers: map[string]gohttp.Handler{`,
		`"update_order": func() gohttp.Handler {`,
		`runtimemiddleware.BodyLimit(1, RespondError),`,
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("mcp.go missing %q:\n%s", want, source)
		}
	}
	if testing.Short() {
		return
	}
	const runtimeTest = `package fixturemcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-mcp"
	types "example.com/schemas/types/go/fixture-mcp"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/serviceauth"
	"github.com/parable-work/superschematic/runtime/http/go/session"
)

type svcAuth struct{}

func (svcAuth) Authenticate(r *http.Request) (*serviceauth.Caller, error) {
	svc := r.Header.Get("Service-Authorization")
	if svc == "" {
		return nil, nil
	}
	return &serviceauth.Caller{Deployable: svc, Serves: []string{svc}}, nil
}

type ordersImpl struct {
	delay time.Duration
}

func (*ordersImpl) ListOrders(context.Context, []types.OrderStatus, *float64) ([]types.Order, error) {
	return []types.Order{}, nil
}
func (*ordersImpl) ExportOrders(context.Context) (*string, error) { return nil, errors.New("unused") }
func (*ordersImpl) DeleteOrder(context.Context, types.IdentityUUID) (*types.Order, error) {
	return nil, errors.New("unused")
}
func (o *ordersImpl) GetOrder(ctx context.Context, id types.IdentityUUID) (*types.Order, error) {
	if o.delay > 0 {
		select {
		case <-time.After(o.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &types.Order{Id: id, Status: types.OrderStatus_Open, Revision: 1, TotalCents: 100}, nil
}
func (*ordersImpl) UpdateOrder(context.Context, types.IdentityUUID, *types.OrderUpdate) (*types.Order, error) {
	return nil, errors.New("manual route")
}
func (*ordersImpl) OpenReturn(_ context.Context, input *types.ReturnRequest) (*types.Order, error) {
	return &types.Order{Id: input.OrderId, Status: types.OrderStatus_Shipped}, nil
}

func TestGoMCPControlsServiceAndManualPreCheck(t *testing.T) {
	var manualRuns atomic.Int32
	impl := &ordersImpl{}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if user := r.Header.Get("X-User"); user != "" {
				ctx := session.ContextWithPrincipalID(r.Context(), user)
				if perm := r.Header.Get("X-Perm"); perm != "" {
					ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "role", Permissions: []string{perm}}})
				}
				r = r.WithContext(ctx)
			}
			next.ServeHTTP(w, r)
		})
	})
	err := api.RegisterRoutes(r, api.Config{
		Logger:               zap.NewNop(),
		ServiceAuthenticator: svcAuth{},
		ManualRoutes: &api.ManualRoutes{
			OrderUpdateOrder: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				manualRuns.Add(1)
				response.JSON(w, http.StatusOK, map[string]any{"data": map[string]any{"revision": 9}, "meta": map[string]any{}})
			}),
		},
		MCP: api.MCPOptions{
			ConfirmationKey:    []byte("kkkkkkkkkkkkkkkkeeeeeeeeeeeeeeeey"),
			RateLimitPerMinute: 20,
			Timeout:            200 * time.Millisecond,
			Challenge: func(*http.Request) string {
				return "Bearer resource_metadata=\"https://api.example.com/.well-known/oauth-protected-resource/api/mcp\""
			},
		},
		Implementations: api.Implementations{Order: impl},
	})
	if err != nil {
		t.Fatal(err)
	}

	post := func(user, perm, svc, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.RemoteAddr = "127.0.0.1:12345"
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
		r.ServeHTTP(w, req)
		return w
	}
	decode := func(w *httptest.ResponseRecorder) map[string]any {
		text := strings.TrimSuffix(strings.TrimPrefix(w.Body.String(), "event: message\ndata: "), "\n\n")
		var out map[string]any
		_ = json.Unmarshal([]byte(text), &out)
		return out
	}

	// Unauthenticated request gets 401 with WWW-Authenticate challenge.
	wUnauth := post("", "", "", ` + "`" + `{"jsonrpc":"2.0","id":0,"method":"tools/list"}` + "`" + `)
	if wUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", wUnauth.Code)
	}
	if got := wUnauth.Header().Get("WWW-Authenticate"); !strings.Contains(got, "resource_metadata=") {
		t.Errorf("401 WWW-Authenticate = %q, want resource_metadata challenge", got)
	}

	// tools/list for user without returns.open and without billing service hides open_return.
	w := post("ada", "", "", ` + "`" + `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "`" + `)
	if w.Code != http.StatusOK {
		t.Fatalf("tools/list status = %d", w.Code)
	}
	var namesNoSvc []string
	for _, item := range decode(w)["result"].(map[string]any)["tools"].([]any) {
		namesNoSvc = append(namesNoSvc, item.(map[string]any)["name"].(string))
	}
	if strings.Join(namesNoSvc, ",") != "get_order,list_orders,update_order" {
		t.Errorf("tools/list without service/perm = %v, want get_order,list_orders,update_order", namesNoSvc)
	}

	// tools/list with billing service (@allowService) includes open_return even without returns.open perm.
	w = post("ada", "", "billing", ` + "`" + `{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "`" + `)
	var namesBilling []string
	for _, item := range decode(w)["result"].(map[string]any)["tools"].([]any) {
		namesBilling = append(namesBilling, item.(map[string]any)["name"].(string))
	}
	if strings.Join(namesBilling, ",") != "get_order,list_orders,open_return,update_order" {
		t.Errorf("tools/list with billing = %v, want all four", namesBilling)
	}

	// tools/list for user WITH returns.open perm and no service also includes open_return.
	w = post("ada", "returns.open", "", ` + "`" + `{"jsonrpc":"2.0","id":21,"method":"tools/list"}` + "`" + `)
	var namesPerm []string
	for _, item := range decode(w)["result"].(map[string]any)["tools"].([]any) {
		namesPerm = append(namesPerm, item.(map[string]any)["name"].(string))
	}
	if strings.Join(namesPerm, ",") != "get_order,list_orders,open_return,update_order" {
		t.Errorf("tools/list with returns.open = %v, want all four", namesPerm)
	}

	// Confirmed manual tool update_order has @bodyLimit(1): oversized body is rejected 413 during pre-check without invoking manual handler.
	bigNote := strings.Repeat("x", 1024*1024+128)
	w = post("ada", "", "", ` + "`" + `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"update_order","arguments":{"id":"4Fd8x2LqYV9jP0aK3mTn7c","revision":1,"note":"` + "`" + `+bigNote+` + "`" + `"}}}` + "`" + `)
	res := decode(w)["result"].(map[string]any)["structuredContent"].(map[string]any)
	if res["status"] != float64(413) || manualRuns.Load() != 0 {
		t.Fatalf("oversized manual check = %v, runs = %d; want 413 and 0 runs", res, manualRuns.Load())
	}

	// Valid manual call passes pre-check, asks for confirmation (still 0 runs), then runs once when confirmed.
	w = post("ada", "", "", ` + "`" + `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"update_order","arguments":{"id":"4Fd8x2LqYV9jP0aK3mTn7c","revision":1,"note":"ok"}}}` + "`" + `)
	asked := decode(w)["result"].(map[string]any)["structuredContent"].(map[string]any)
	token, _ := asked["details"].(map[string]any)["confirmationToken"].(string)
	if asked["code"] != "confirmation_required" || token == "" || manualRuns.Load() != 0 {
		t.Fatalf("manual ask = %v, runs = %d", asked, manualRuns.Load())
	}
	w = post("ada", "", "", ` + "`" + `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"update_order","arguments":{"id":"4Fd8x2LqYV9jP0aK3mTn7c","revision":1,"note":"ok","confirmationToken":"` + "`" + `+token+` + "`" + `"}}}` + "`" + `)
	ran := decode(w)["result"].(map[string]any)["structuredContent"].(map[string]any)
	if ran["revision"] != float64(9) || manualRuns.Load() != 1 {
		t.Fatalf("manual confirmed = %v, runs = %d", ran, manualRuns.Load())
	}

	// Timeout returns 504 Gateway Timeout on slow tool call.
	impl.delay = 500 * time.Millisecond
	w = post("ada", "", "", ` + "`" + `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"get_order","arguments":{"id":"4Fd8x2LqYV9jP0aK3mTn7c"}}}` + "`" + `)
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("slow call status = %d, want 504", w.Code)
	}
	impl.delay = 0

	// RateLimitPerMinute returns 429 Too Many Requests once exhausted.
	got429 := false
	for i := 0; i < 25; i++ {
		w = post("ada", "", "", ` + "`" + `{"jsonrpc":"2.0","id":7,"method":"ping"}` + "`" + `)
		if w.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("rate limit on /api/mcp never returned 429")
	}
}
`
	if err := os.WriteFile(filepath.Join(apiDir, "mcp_controls_test.go"), []byte(runtimeTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	goIn(t, apiDir, env, "mod", "tidy")
	goIn(t, apiDir, env, "vet", ".")
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "TestGoMCPControlsServiceAndManualPreCheck", ".")
	cmd.Dir = apiDir
	cmd.Env = append(cmd.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test in %s: %v\n%s", apiDir, err, out)
	}
	t.Logf("controls & manual pre-check test:\n%s", out)
}

// TestGoMCPIdentityOAuthChallengeAndIdentityToolPreCheck verifies that a Go
// API with an authDb (Auth.Identity) wires identity.OAuthChallenge(cfg.Identity)
// on both mcpEndpoint and registerMCP, and emits CheckHandlers pre-checks for
// identity routes exposed as MCP tools.
func TestGoMCPIdentityOAuthChallengeAndIdentityToolPreCheck(t *testing.T) {
	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-user-routes-api"))
	if err != nil {
		t.Fatalf("load fixture-user-routes-api: %v", err)
	}
	authDB, authDBCfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-user-model-db"))
	if err != nil {
		t.Fatalf("load fixture-user-model-db: %v", err)
	}
	delete(authDBCfg.Outputs, "sdk")
	authDBCfg.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
	delete(cfg.Outputs, "sdk")
	cfg.Outputs["types"] = map[string]any{"go": map[string]any{"enabled": true}}
	cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageGo, "mcp": true, "mcpConfirmationKey": "McpKeys.MCP_CONFIRMATION_KEY"}
	schema.Types["McpKeys"] = &ir.TypeDef{Name: "McpKeys", Role: ir.RoleEmbeddedStruct, EnvVars: true, Fields: []*ir.FieldDef{
		{Name: "MCP_CONFIRMATION_KEY", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: true},
	}}
	// Expose an identity administration route as a confirming MCP tool.
	marked := false
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.IdentityOperation == ir.IdentityOpDisableUser {
				op.MCP = &ir.OperationMCP{Handle: "disable_user", Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "ask"}}
				op.Docs = &ir.OperationDocs{
					Title:         "Disable user",
					Description:   "Disables a user account.",
					Capability:    "identity.users.disable",
					Lifecycle:     ir.DocsLifecycleActive,
					Visibility:    ir.DocsVisibilityPublic,
					Audience:      "admins",
					MappingStatus: ir.DocsMappingStatusMapped,
				}
				marked = true
			}
		}
	}
	if !marked {
		t.Fatal("fixture-user-routes-api has no disableUser identity operation")
	}
	outputRoot := testpaths.TempDir(t)
	opts := Options{
		OutputRoot: outputRoot,
		Paths:      testpaths.Local(t),
		Naming:     naming.Default(),
		Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		LoadDependency: func(name string) (*ir.Schema, error) {
			if name == authDB.Name {
				return authDB, nil
			}
			return nil, os.ErrNotExist
		},
	}
	if _, err := Run(authDB, authDBCfg, opts); err != nil {
		t.Fatalf("run fixture-user-model-db: %v", err)
	}
	if _, err := Run(schema, cfg, opts); err != nil {
		t.Fatalf("run fixture-user-routes-api: %v", err)
	}
	apiDir := APIDir(outputRoot, "fixture-user-routes-api")
	source, err := os.ReadFile(filepath.Join(apiDir, apigen.MCPFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`identity.OAuthChallenge(cfg.Identity)`,
		`runtimemcp.ChallengeMiddleware(challenge)`,
		`CheckHandlers: map[string]gohttp.Handler{`,
		`"disable_user": func() gohttp.Handler {`,
		`cfg.Identity.RequirePermissions(`,
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("mcp.go missing %q:\n%s", want, source)
		}
	}
	if testing.Short() {
		return
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	goIn(t, apiDir, env, "mod", "tidy")
	goIn(t, apiDir, env, "vet", ".")
}
