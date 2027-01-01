package servergen

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPlanWorkerdMultiIsolateCapnp(t *testing.T) {
	in := WorkerdInput{
		Stack:             "acme-stack",
		Environment:       "Isolated",
		Dir:               WorkerdDir("/tmp/dist", "acme-stack", "Isolated"),
		Mode:              "single",
		IsolateMode:       "multi-isolate",
		Port:              8080,
		CompatibilityDate: "2026-12-01",
		Servers: []WorkerdServerInput{
			{
				Deployable:  "notes-api",
				ModuleRel:   "../../../server/acme-stack/notes-api/fetch.ts",
				RoutePrefix: "/notes",
				Exposed:     true,
				Services:    []string{"notes-api"},
				Vars:        map[string]string{"APP_NAME": "notes"},
				Secrets:     []WorkerdSecretInput{{Binding: "NOTES_KEY", SecretName: "NotesConfig.API_KEY"}},
				D1Databases: []WorkerdD1Input{{Binding: "NOTES_DB", DatabaseName: "notes-db", DatabaseID: "acme-notes-db"}},
				Calls:       []WorkerdServiceCall{{Binding: "SVC_PRICING_API", TargetDeployable: "pricing-api"}},
			},
			{
				Deployable: "pricing-api",
				ModuleRel:  "../../../server/acme-stack/pricing-api/fetch.ts",
				Exposed:    false,
				Services:   []string{"pricing-api"},
				Secrets:    []WorkerdSecretInput{{Binding: "PRICING_KEY", SecretName: "PricingConfig.SECRET"}},
			},
		},
	}

	b1, err := PlanWorkerd(in)
	if err != nil {
		t.Fatalf("PlanWorkerd multi-isolate: %v", err)
	}
	b2, err := PlanWorkerd(in)
	if err != nil {
		t.Fatalf("PlanWorkerd multi-isolate (2): %v", err)
	}
	for name, data := range b1.Files {
		if string(b2.Files[name]) != string(data) {
			t.Fatalf("PlanWorkerd multi-isolate %s is not deterministic", name)
		}
	}

	// Must emit workerd.capnp, router.ts, per-server isolates/*.ts, bundle.ts, and Dockerfile.
	for _, wantFile := range []string{
		"workerd.capnp",
		"router.ts",
		"isolates/notes-api.ts",
		"isolates/pricing-api.ts",
		"bundle.ts",
		"Dockerfile",
		"package.json",
		"tsconfig.json",
	} {
		if _, ok := b1.Files[wantFile]; !ok {
			t.Errorf("missing expected multi-isolate file %s", wantFile)
		}
	}
	if _, ok := b1.Files["wrangler.jsonc"]; ok {
		t.Errorf("multi-isolate mode should emit workerd.capnp, not wrangler.jsonc")
	}

	capnp := string(b1.Files["workerd.capnp"])
	for _, want := range []string{
		`name = "srv-notes-api"`,
		`name = "srv-pricing-api"`,
		`name = "router"`,
		`(name = "SVC_PRICING_API", service = "srv-pricing-api")`,
		`fromEnvironment = "WORKERD_SECRET_NOTESCONFIG_API_KEY"`,
		`fromEnvironment = "WORKERD_SECRET_PRICINGCONFIG_SECRET"`,
	} {
		if !strings.Contains(capnp, want) {
			t.Errorf("workerd.capnp missing %s:\n%s", want, capnp)
		}
	}

	// Verify router isolate holds zero server application secrets.
	routerIdx := strings.Index(capnp, `name = "router"`)
	if routerIdx < 0 {
		t.Fatalf("missing router service in workerd.capnp")
	}
	routerBlock := capnp[routerIdx:]
	if strings.Contains(routerBlock, "NOTES_KEY") || strings.Contains(routerBlock, "PRICING_KEY") {
		t.Errorf("router isolate must not bind application secrets:\n%s", routerBlock)
	}

	dockerfile := string(b1.Files["Dockerfile"])
	if !strings.Contains(dockerfile, "FROM "+WorkerdImage) || !strings.Contains(dockerfile, "/app/workerd.capnp") {
		t.Errorf("unexpected multi-isolate Dockerfile:\n%s", dockerfile)
	}
}

// TestWorkerdMultiIsolateCapnpSmoke bundles two isolated servers into separate
// V8 isolates, boots a real `workerd serve --experimental workerd.capnp`, and
// proves:
//  1. Each server runs in its own V8 isolate with strictly scoped secrets
//     (notes-api cannot read PRICING_KEY; pricing-api cannot read NOTES_KEY).
//  2. notes-api calls pricing-api over a Cap'n Proto service binding.
//  3. D1 admin migration + queries work cleanly.
func findTestWorkerd(t *testing.T) string {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err == nil {
		cand := filepath.Join(repoRoot, "runtime", "http", "typescript", "test", "workerd", "node_modules", ".bin", "workerd")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if p, err := exec.LookPath("workerd"); err == nil {
		return p
	}
	return ""
}

func TestWorkerdMultiIsolateCapnpSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live workerd smoke test in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not on PATH; skipping multi-isolate workerd smoke test")
	}
	workerdBin := findTestWorkerd(t)
	if workerdBin == "" {
		t.Skip("workerd binary not found; skipping multi-isolate workerd smoke test")
	}

	tmp := t.TempDir()
	notesDir := filepath.Join(tmp, "server", "iso", "notes-api")
	pricingDir := filepath.Join(tmp, "server", "iso", "pricing-api")
	for _, d := range []string{notesDir, pricingDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	notesTS := `export default {
  async fetch(request: Request, env: Record<string, any>) {
    const url = new URL(request.url);
    if (url.pathname === '/healthz' || url.pathname === '/readyz') {
      return new Response(JSON.stringify({ status: 'ok', isolate: 'notes' }), { headers: { 'content-type': 'application/json' } });
    }
    if (url.pathname === '/check') {
      const notesSecret = await env.NOTES_KEY.get();
      const hasPricingSecret = Boolean(env.PRICING_KEY);
      const quoteResp = await env.SVC_PRICING_API.fetch('http://pricing/quote');
      const quote = await quoteResp.json();
      await env.NOTES_DB.prepare("INSERT OR REPLACE INTO items (id, label) VALUES ('i1', 'isolated')").run();
      const rows = (await env.NOTES_DB.prepare('SELECT id, label FROM items').all()).results;
      return new Response(JSON.stringify({
        notesSecret,
        hasPricingSecret,
        quote,
        rows,
      }), { headers: { 'content-type': 'application/json' } });
    }
    return new Response('not found', { status: 404 });
  },
};
`
	pricingTS := `export default {
  async fetch(request: Request, env: Record<string, any>) {
    const url = new URL(request.url);
    if (url.pathname === '/readyz') return new Response('ready');
    if (url.pathname === '/quote') {
      const pricingSecret = await env.PRICING_KEY.get();
      const hasNotesSecret = Boolean(env.NOTES_KEY);
      return new Response(JSON.stringify({
        price: 42,
        pricingSecret,
        hasNotesSecret,
      }), { headers: { 'content-type': 'application/json' } });
    }
    return new Response('not found', { status: 404 });
  },
};
`
	if err := os.WriteFile(filepath.Join(notesDir, "fetch.ts"), []byte(notesTS), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pricingDir, "fetch.ts"), []byte(pricingTS), 0o644); err != nil {
		t.Fatal(err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	bundleDir := WorkerdDir(tmp, "iso", "Multi")
	bundle, err := PlanWorkerd(WorkerdInput{
		Stack:             "iso",
		Environment:       "Multi",
		Dir:               bundleDir,
		Mode:              "single",
		IsolateMode:       "multi-isolate",
		Port:              port,
		CompatibilityDate: "2026-12-01",
		Vars:              map[string]string{"WORKERD_MIGRATE_TOKEN": "iso-mig-token"},
		Servers: []WorkerdServerInput{
			{
				Deployable:  "notes-api",
				ModuleRel:   "../../../server/iso/notes-api/fetch.ts",
				Exposed:     true,
				Services:    []string{"notes-api"},
				Secrets:     []WorkerdSecretInput{{Binding: "NOTES_KEY", SecretName: "NotesConfig.API_KEY"}},
				D1Databases: []WorkerdD1Input{{Binding: "NOTES_DB", DatabaseName: "notes-db", DatabaseID: "iso-notes-db"}},
				Calls:       []WorkerdServiceCall{{Binding: "SVC_PRICING_API", TargetDeployable: "pricing-api"}},
			},
			{
				Deployable: "pricing-api",
				ModuleRel:  "../../../server/iso/pricing-api/fetch.ts",
				Exposed:    false,
				Services:   []string{"pricing-api"},
				Secrets:    []WorkerdSecretInput{{Binding: "PRICING_KEY", SecretName: "PricingConfig.SECRET"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("PlanWorkerd multi-isolate: %v", err)
	}
	if err := WriteWorkerd(bundle, bundleDir); err != nil {
		t.Fatalf("WriteWorkerd: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bundleDir, "data", "d1"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"bundle.ts", "--check"}, {"bundle.ts", "./dist"}} {
		cmd := exec.Command(bun, args...)
		cmd.Dir = bundleDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bun %v failed: %v\n%s", args, err, string(out))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srvCmd := exec.CommandContext(ctx, workerdBin, "serve", "--experimental",
		"--socket-addr", fmt.Sprintf("http=127.0.0.1:%d", port),
		filepath.Join(bundleDir, "workerd.capnp"))
	srvCmd.Dir = bundleDir
	srvCmd.Env = append(os.Environ(),
		"WORKERD_SECRET_NOTESCONFIG_API_KEY=secret-notes-only",
		"WORKERD_SECRET_PRICINGCONFIG_SECRET=secret-pricing-only",
	)
	var logs strings.Builder
	srvCmd.Stdout = &logs
	srvCmd.Stderr = &logs
	if err := srvCmd.Start(); err != nil {
		t.Fatalf("start workerd: %v", err)
	}
	defer func() {
		_ = srvCmd.Process.Kill()
		_ = srvCmd.Wait()
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	ready := false
	for range 50 {
		resp, err := http.Get(baseURL + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("multi-isolate workerd not ready at %s/readyz\nlogs:\n%s", baseURL, logs.String())
	}

	// Apply D1 migration via router admin hook.
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/__superschematic/admin/d1-migrate",
		strings.NewReader(`{"binding":"NOTES_DB","statements":["CREATE TABLE IF NOT EXISTS items (id TEXT PRIMARY KEY, label TEXT)"]}`))
	req.Header.Set("Authorization", "Bearer iso-mig-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("d1-migrate: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("d1-migrate status %d: %s", resp.StatusCode, string(body))
	}
	checkD1MigrateRunsOneBatch(t, baseURL, "iso-mig-token", "NOTES_DB")

	// Verify cross-isolate service binding + strict secret isolation + D1 write.
	resp, err = http.Get(baseURL + "/check")
	if err != nil {
		t.Fatalf("GET /check: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /check status %d: %s\nlogs:\n%s", resp.StatusCode, string(body), logs.String())
	}
	var got struct {
		NotesSecret      string `json:"notesSecret"`
		HasPricingSecret bool   `json:"hasPricingSecret"`
		Quote            struct {
			Price          int    `json:"price"`
			PricingSecret  string `json:"pricingSecret"`
			HasNotesSecret bool   `json:"hasNotesSecret"`
		} `json:"quote"`
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal /check: %v (%s)", err, string(body))
	}
	if got.NotesSecret != "secret-notes-only" || got.HasPricingSecret {
		t.Errorf("notes-api secret isolation failed: %+v", got)
	}
	if got.Quote.Price != 42 || got.Quote.PricingSecret != "secret-pricing-only" || got.Quote.HasNotesSecret {
		t.Errorf("pricing-api secret isolation or service binding failed: %+v", got.Quote)
	}
	if len(got.Rows) != 1 || got.Rows[0]["label"] != "isolated" {
		t.Errorf("unexpected D1 rows: %+v", got.Rows)
	}
}
