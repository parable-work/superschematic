package generator

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

const wiringCORSSite = "fixture-agent-runs-web"

// buildWiringCORSStack builds fixture-agent-runs-db (with a calendar source
// added on Task so every wired route family is active), fixture-agent-runs-go-api,
// a static site calling the API (enabling site CORS), and the stack on SQLite.
// When withIdentity is true, the API is public over fixture-agent-runs-db's user
// model so the identity runtime and its trustedOrigins CORS are wired too.
func buildWiringCORSStack(t *testing.T, repoRoot string, withIdentity bool) string {
	t.Helper()
	outputRoot := filepath.Join(repoRoot, "schemas", "dist")
	schemas := map[string]*ir.Schema{}
	configs := map[string]*schemaconfig.SchemaConfig{}
	for name, dir := range map[string]string{wiringDB: tsFixtures, wiringAPI: tsFixtures, wiringStack: depsFixtures} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		schemas[name], configs[name] = schema, cfg
	}

	// Add a calendar source on Task so Routes and CORSRoutes cover all four
	// wired route families: inbox, agent approvals/steering, calendar, search.
	if task := schemas[wiringDB].Types["Task"]; task != nil {
		task.CalendarSources = []ir.CalendarSourceDef{{
			Name:  "tasks",
			Field: "createdAt",
			Title: "title",
			Kind:  "deadline",
		}}
	}

	dbCfg := *configs[wiringDB]
	dbCfg.Outputs = map[string]any{
		"types": map[string]any{"go": map[string]any{"enabled": true}},
		"sql":   map[string]any{"dialects": []any{"sqlite", "postgres"}},
	}
	configs[wiringDB] = &dbCfg

	if withIdentity {
		apiCfg := *configs[wiringAPI]
		apiCfg.Public = true
		apiCfg.AuthDB = wiringDB
		configs[wiringAPI] = &apiCfg
	}

	// Add a static site that calls fixture-agent-runs-go-api so the stack
	// enables site CORS for the API.
	siteSchema := ir.NewSchema(wiringCORSSite, ir.SchemaKindSite)
	siteSchema.Calls = []ir.ServiceRef{{Name: wiringAPI, Kind: ir.SchemaKindAPI}}
	siteCfg := &schemaconfig.SchemaConfig{
		Name: wiringCORSSite,
		Kind: ir.SchemaKindSite,
		Calls: []schemaconfig.ServiceDependency{{
			Name: wiringAPI,
			Kind: ir.SchemaKindAPI,
		}},
	}
	schemas[wiringCORSSite] = siteSchema
	configs[wiringCORSSite] = siteCfg
	for _, td := range schemas[wiringStack].Types {
		if td != nil && td.Stack != nil {
			td.Stack.Deploy = append(td.Stack.Deploy, ir.ServiceRef{Name: wiringCORSSite, Kind: ir.SchemaKindSite})
		}
	}

	for _, service := range []string{wiringDB, wiringAPI, wiringStack} {
		if _, err := Run(schemas[service], configs[service], Options{
			OutputRoot:     outputRoot,
			Paths:          testpaths.Local(t),
			Naming:         naming.Default(),
			Clock:          codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			RepositoryRoot: repoRoot,
			LoadDependency: func(name string) (*ir.Schema, error) {
				if schema, ok := schemas[name]; ok {
					return schema, nil
				}
				return nil, fmt.Errorf("no fixture %s", name)
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				cfg, ok := configs[name]
				return cfg, ok
			},
			LoadDependencyConfig: func(name string) (*schemaconfig.SchemaConfig, error) {
				if cfg, ok := configs[name]; ok {
					return cfg, nil
				}
				return nil, fmt.Errorf("no fixture %s", name)
			},
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}
	return outputRoot
}

// startWiringCORSServer compiles and launches the generated server binary on a
// seeded SQLite file, returning its base URL, a customer grant token, and a
// stop helper.
func startWiringCORSServer(t *testing.T, withIdentity bool, extraEnv ...string) (base, grantToken string, serverDir string) {
	t.Helper()
	repoRoot := testpaths.TempDir(t)
	outputRoot := buildWiringCORSStack(t, repoRoot, withIdentity)

	implFile := filepath.Join(naming.Default().GoImplementationDir(repoRoot, wiringAPI), "implementation.go")
	impl, err := os.ReadFile(implFile)
	if err != nil {
		t.Fatal(err)
	}
	scaffolded := `Agents: agents.Options{Endpoint: "http://localhost:8080/api/agents"},`
	if !strings.Contains(string(impl), scaffolded) {
		t.Fatalf("the scaffold's NewWiring names no agent endpoint:\n%s", impl)
	}
	if err := os.WriteFile(implFile, []byte(strings.Replace(string(impl), scaffolded, `Agents: agents.Options{Endpoint: deps.Config.AgentEndpoint},`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}

	serverDir = servergen.ServerDir(outputRoot, wiringStack, wiringServer)
	if err := os.MkdirAll(filepath.Join(serverDir, "probe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serverDir, "probe", "main.go"), []byte(wiringProbeSQLite), 0o644); err != nil {
		t.Fatal(err)
	}

	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	bin := t.TempDir()
	goIn(t, serverDir, env, "mod", "tidy")
	goIn(t, serverDir, env, "vet", ".", "./probe")
	goIn(t, serverDir, env, "build", "-o", filepath.Join(bin, "server"), ".")
	goIn(t, serverDir, env, "build", "-o", filepath.Join(bin, "probe"), "./probe")

	database := "sqlite:" + filepath.Join(t.TempDir(), wiringDB+".sqlite")
	runProbe := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(filepath.Join(bin, "probe"), args...)
		cmd.Env = append(os.Environ(), "PROBE_DATABASE_URL="+database)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("probe %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	runProbe("setup", filepath.Join(SQLDir(outputRoot, wiringDB), SQLiteSubdir, "create.sql"))
	var seeded map[string]string
	if err := json.Unmarshal([]byte(runProbe("seed")), &seeded); err != nil {
		t.Fatal(err)
	}

	relay := newStandInRelay(t)
	port := freeLocalPort(t)
	base = "http://127.0.0.1:" + port
	runEnv := append(os.Environ(),
		"PORT="+port,
		"FIXTURE_AGENT_RUNS_DB_DATABASE_URL="+database,
		"SMS=sms-relay-a", "SMS_URL="+relay.server.URL, "SMS_TOKEN="+wiringRelayToken, "SMS_SENDER=+15550109999",
		"AGENT_ENDPOINT="+base+"/api/agents",
	)
	runEnv = append(runEnv, extraEnv...)

	output := &syncBuffer{}
	cmd := exec.Command(filepath.Join(bin, "server"))
	cmd.Env = runEnv
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})

	for deadline := time.Now().Add(30 * time.Second); ; {
		if status, _ := httpGet(base + "/readyz"); status == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server not ready within 30s:\n%s", output.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	return base, seeded["token"], serverDir
}

func doCORSRequest(t *testing.T, method, url, origin, askMethod, token string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if askMethod != "" {
		req.Header.Set("Access-Control-Request-Method", askMethod)
		req.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Clone(), string(body)
}

// TestGoWiringCORSEndToEnd verifies end-to-end HTTP CORS on generated Go
// servers for browser-facing wired routes (inbox, search, calendar, agent
// approvals and run steering), exclusion of relay webhooks and internal
// sandbox agent routes, and Identity trustedOrigins CORS on wired routes
// (D192, #621).
func TestGoWiringCORSEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Go wired-route CORS end-to-end test in -short mode")
	}

	const (
		siteOrigin    = "https://site.example.com"
		trustedOrigin = "https://trusted.example.com"
		evilOrigin    = "https://evil.example"
	)

	t.Run("site CORS on wired routes excludes webhooks and sandbox endpoints", func(t *testing.T) {
		base, token, serverDir := startWiringCORSServer(t, false,
			"FIXTURE_AGENT_RUNS_GO_API_CORS_ORIGINS="+siteOrigin,
		)

		// Verify cors.go merged DELETE and POST from wired routes with the
		// API's single GET endpoint.
		corsFile, err := os.ReadFile(filepath.Join(serverDir, servergen.CORSFile))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(corsFile), `methods: []string{"DELETE", "GET", "POST"}`) {
			t.Fatalf("cors.go did not merge wired methods:\n%s", corsFile)
		}

		// Allowed site origin preflights on every browser-facing wired route.
		preflights := []struct {
			path string
			ask  string
		}{
			{"/api/inbox", http.MethodGet},
			{"/api/inbox/notice-1/read", http.MethodPost},
			{"/api/inbox/notice-1/ack", http.MethodPost},
			{"/api/search", http.MethodGet},
			{"/api/calendar", http.MethodGet},
			{"/api/calendar/feeds", http.MethodPost},
			{"/api/calendar/feeds/feed-1/rotate", http.MethodPost},
			{"/api/calendar/feeds/feed-1", http.MethodDelete},
			{"/api/calendar/feed/tok.ics", http.MethodGet},
			{"/api/agents/approvals/apr-1/approve", http.MethodPost},
			{"/api/agents/approvals/apr-1/deny", http.MethodPost},
			{"/api/agents/runs/run-1/steer", http.MethodPost},
		}
		for _, tc := range preflights {
			status, headers, _ := doCORSRequest(t, http.MethodOptions, base+tc.path, siteOrigin, tc.ask, "")
			if status != http.StatusNoContent {
				t.Errorf("OPTIONS %s (%s) from siteOrigin = %d, want 204", tc.path, tc.ask, status)
			}
			if got := headers.Get("Access-Control-Allow-Origin"); got != siteOrigin {
				t.Errorf("OPTIONS %s Access-Control-Allow-Origin = %q, want %q", tc.path, got, siteOrigin)
			}
			if got := headers.Get("Access-Control-Allow-Credentials"); got != "true" {
				t.Errorf("OPTIONS %s Access-Control-Allow-Credentials = %q, want true", tc.path, got)
			}
			if got := headers.Get("Access-Control-Allow-Methods"); got != "DELETE, GET, POST" {
				t.Errorf("OPTIONS %s Access-Control-Allow-Methods = %q, want %q", tc.path, got, "DELETE, GET, POST")
			}
		}

		// Actual cross-origin GET and POST requests carry Access-Control-Allow-Origin.
		actuals := []struct {
			method     string
			path       string
			token      string
			wantStatus []int
		}{
			{http.MethodGet, "/api/inbox", token, []int{http.StatusOK}},
			{http.MethodGet, "/api/inbox", "", []int{http.StatusUnauthorized}},
			{http.MethodGet, "/api/search?q=pump", token, []int{http.StatusOK}},
			{http.MethodGet, "/api/calendar?from=2026-01-01&to=2026-12-31", token, []int{http.StatusOK}},
			{http.MethodPost, "/api/agents/approvals/none/approve", "", []int{http.StatusUnauthorized}},
			{http.MethodPost, "/api/agents/runs/none/steer", "", []int{http.StatusUnauthorized}},
		}
		for _, tc := range actuals {
			status, headers, body := doCORSRequest(t, tc.method, base+tc.path, siteOrigin, "", tc.token)
			if !slices.Contains(tc.wantStatus, status) {
				t.Errorf("%s %s = %d (%s), want one of %v", tc.method, tc.path, status, body, tc.wantStatus)
			}
			if got := headers.Get("Access-Control-Allow-Origin"); got != siteOrigin {
				t.Errorf("%s %s Access-Control-Allow-Origin = %q, want %q", tc.method, tc.path, got, siteOrigin)
			}
			if got := headers.Get("Access-Control-Allow-Credentials"); got != "true" {
				t.Errorf("%s %s Access-Control-Allow-Credentials = %q, want true", tc.method, tc.path, got)
			}
		}

		// Unlisted origin gets no Access-Control-Allow-Origin on preflight or actual calls.
		for _, tc := range []struct {
			method string
			path   string
			ask    string
		}{
			{http.MethodOptions, "/api/inbox", http.MethodGet},
			{http.MethodOptions, "/api/search", http.MethodGet},
			{http.MethodOptions, "/api/calendar", http.MethodGet},
			{http.MethodOptions, "/api/agents/approvals/apr-1/approve", http.MethodPost},
			{http.MethodGet, "/api/inbox", ""},
			{http.MethodGet, "/api/search?q=pump", ""},
			{http.MethodGet, "/api/calendar?from=2026-01-01&to=2026-12-31", ""},
		} {
			status, headers, _ := doCORSRequest(t, tc.method, base+tc.path, evilOrigin, tc.ask, token)
			if got := headers.Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("%s %s from evilOrigin got Access-Control-Allow-Origin = %q, want empty", tc.method, tc.path, got)
			}
			if tc.method == http.MethodOptions && status == http.StatusNoContent {
				t.Errorf("OPTIONS %s from evilOrigin unexpectedly returned 204", tc.path)
			}
		}

		// Relay webhooks, internal sandbox agent routes, and unsupported methods
		// must never advertise site CORS.
		excluded := []struct {
			method string
			path   string
			ask    string
		}{
			{http.MethodOptions, "/webhooks/sms/inbound", http.MethodPost},
			{http.MethodOptions, "/webhooks/sms/status", http.MethodPost},
			{http.MethodPost, "/webhooks/sms/inbound", ""},
			{http.MethodOptions, "/api/agents/turn", http.MethodPost},
			{http.MethodOptions, "/api/agents/task", http.MethodGet},
			{http.MethodOptions, "/api/agents/steer", http.MethodGet},
			{http.MethodOptions, "/api/agents/mcp", http.MethodPost},
			{http.MethodOptions, "/api/agents/credential", http.MethodPost},
			{http.MethodOptions, "/api/agents/credential-fill", http.MethodPost},
			{http.MethodOptions, "/api/agents/finish", http.MethodPost},
			{http.MethodOptions, "/api/agents/gate", http.MethodPost},
			{http.MethodOptions, "/api/agents/suspend", http.MethodPost},
			{http.MethodPost, "/api/agents/turn", ""},
			{http.MethodOptions, "/api/inbox", http.MethodDelete},
			{http.MethodOptions, "/webhooks/stripe", http.MethodPost},
			{http.MethodOptions, "/api/agents/dashboard", http.MethodGet},
			{http.MethodOptions, "/api/inbox/custom", http.MethodGet},
			{http.MethodOptions, "/api/calendar/custom", http.MethodGet},
			{http.MethodOptions, "/api/search/extra", http.MethodGet},
		}
		for _, tc := range excluded {
			status, headers, _ := doCORSRequest(t, tc.method, base+tc.path, siteOrigin, tc.ask, "")
			if got := headers.Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("%s %s (%s) from siteOrigin leaked Access-Control-Allow-Origin = %q", tc.method, tc.path, tc.ask, got)
			}
			if tc.method == http.MethodOptions && status == http.StatusNoContent {
				t.Errorf("OPTIONS %s (%s) from siteOrigin unexpectedly returned 204", tc.path, tc.ask)
			}
		}
	})

	t.Run("identity trustedOrigins CORS on wired routes", func(t *testing.T) {
		identityCfg := `{"trustedOrigins":["` + trustedOrigin + `"],"cookie":{"secure":false}}`
		base, token, _ := startWiringCORSServer(t, true,
			"FIXTURE_AGENT_RUNS_GO_API_CORS_ORIGINS="+siteOrigin,
			"FIXTURE_AGENT_RUNS_GO_API_IDENTITY="+identityCfg,
		)

		// Preflights from trustedOrigins (not in site CORS) succeed with 204
		// on every browser-facing wired route without hitting auth or 405.
		for _, tc := range []struct {
			path string
			ask  string
		}{
			{"/api/inbox", http.MethodGet},
			{"/api/inbox/notice-1/read", http.MethodPost},
			{"/api/search", http.MethodGet},
			{"/api/calendar", http.MethodGet},
			{"/api/calendar/feeds/feed-1", http.MethodDelete},
			{"/api/agents/approvals/apr-1/approve", http.MethodPost},
			{"/api/agents/runs/run-1/steer", http.MethodPost},
		} {
			status, headers, _ := doCORSRequest(t, http.MethodOptions, base+tc.path, trustedOrigin, tc.ask, "")
			if status != http.StatusNoContent {
				t.Errorf("OPTIONS %s (%s) from trustedOrigin = %d, want 204", tc.path, tc.ask, status)
			}
			if got := headers.Get("Access-Control-Allow-Origin"); got != trustedOrigin {
				t.Errorf("OPTIONS %s from trustedOrigin Access-Control-Allow-Origin = %q, want %q", tc.path, got, trustedOrigin)
			}
			if got := headers.Get("Access-Control-Allow-Credentials"); got != "true" {
				t.Errorf("OPTIONS %s from trustedOrigin Access-Control-Allow-Credentials = %q, want true", tc.path, got)
			}
			if got := headers.Get("Access-Control-Allow-Methods"); got != tc.ask {
				t.Errorf("OPTIONS %s from trustedOrigin Access-Control-Allow-Methods = %q, want %q", tc.path, got, tc.ask)
			}
		}

		// Actual cross-origin GET from trustedOrigin gets Access-Control-Allow-Origin.
		status, headers, body := doCORSRequest(t, http.MethodGet, base+"/api/inbox", trustedOrigin, "", token)
		if status != http.StatusOK {
			t.Errorf("GET /api/inbox from trustedOrigin = %d (%s), want 200", status, body)
		}
		if got := headers.Get("Access-Control-Allow-Origin"); got != trustedOrigin {
			t.Errorf("GET /api/inbox from trustedOrigin Access-Control-Allow-Origin = %q, want %q", got, trustedOrigin)
		}

		// Site origin preflight still works alongside trustedOrigins.
		status, headers, _ = doCORSRequest(t, http.MethodOptions, base+"/api/inbox", siteOrigin, http.MethodGet, "")
		if status != http.StatusNoContent || headers.Get("Access-Control-Allow-Origin") != siteOrigin {
			t.Errorf("OPTIONS /api/inbox from siteOrigin = %d ACAO=%q, want 204 %q", status, headers.Get("Access-Control-Allow-Origin"), siteOrigin)
		}

		// Unlisted origin preflight on wired route gets 405 and no ACAO.
		status, headers, _ = doCORSRequest(t, http.MethodOptions, base+"/api/inbox", evilOrigin, http.MethodGet, "")
		if status != http.StatusMethodNotAllowed || headers.Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("OPTIONS /api/inbox from evilOrigin = %d ACAO=%q, want 405 empty", status, headers.Get("Access-Control-Allow-Origin"))
		}

		// Webhooks and internal agent endpoints do not advertise identity CORS either.
		for _, tc := range []struct {
			path string
			ask  string
		}{
			{"/webhooks/sms/inbound", http.MethodPost},
			{"/api/agents/turn", http.MethodPost},
		} {
			status, headers, _ := doCORSRequest(t, http.MethodOptions, base+tc.path, trustedOrigin, tc.ask, "")
			if status != http.StatusMethodNotAllowed || headers.Get("Access-Control-Allow-Origin") != "" {
				t.Errorf("OPTIONS %s from trustedOrigin = %d ACAO=%q, want 405 empty", tc.path, status, headers.Get("Access-Control-Allow-Origin"))
			}
		}
	})
}
