package local

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// TestWorkerdProvisionerEndToEndZeroDocker exercises the full local `workerd`
// runtime lifecycle on a real `workerd` process with ZERO Docker containers:
//
//   - SQLite-first database materialized on `workerd` D1 (and verified on disk)
//   - R2 bucket PUT/GET persisted under <stateDir>/workerd/data/r2
//   - MemoryStore backed by embedded MemoryStoreObject SQLite Durable Object
//   - Secrets injected from <stateDir>/secrets.env via WORKERD_SECRET_* (never on disk)
//   - TS-to-TS native service binding + TS-to-Go external loopback HTTP service binding
//   - Built static site served by workerd AssetsService + embedded site.js with
//     same-origin API forwarding over a native service binding
//   - On-demand `@job` run (`RunJob`) executing `scheduled.ts` inside the live
//     workerd process and writing to the shared D1 database
//   - Destroy (keeps data) and Purge (removes <stateDir>/workerd)
func TestWorkerdProvisionerEndToEndZeroDocker(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real workerd end-to-end test in -short mode")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	probeProv := &Provisioner{}
	workerdBin, err := probeProv.workerdBinary(repoRoot)
	if err != nil {
		t.Skipf("workerd not available: %v", err)
	}
	bunBin, err := probeProv.lookPath("bun")
	if err != nil {
		t.Skipf("bun not available: %v", err)
	}

	// Start a real Go HTTP server acting as a native Go callee in a mixed-language stack.
	goCallee := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ready"}`))
			return
		}
		if r.URL.Path == "/quote" {
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"from":"go-native","amount":42}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer goCallee.Close()
	goPort := goCallee.Listener.Addr().(*net.TCPAddr).Port

	apiPort, err := findFreeLoopbackPort()
	if err != nil {
		t.Fatal(err)
	}
	helperPort, err := findFreeLoopbackPort()
	if err != nil {
		t.Fatal(err)
	}
	sitePort, err := findFreeLoopbackPort()
	if err != nil {
		t.Fatal(err)
	}

	tmp := t.TempDir()
	outputRoot := filepath.Join(tmp, "dist")
	programDir := filepath.Join(tmp, "program")
	stateDir := filepath.Join(tmp, "state")
	sitePkgDir := filepath.Join(tmp, "web")
	siteDistDir := filepath.Join(sitePkgDir, "dist")
	if err := os.MkdirAll(siteDistDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Write minimal workspace root so installWorkspace succeeds offline without network.
	if err := os.MkdirAll(outputRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outputRoot, "package.json"), []byte(`{"name":"test-ws","private":true,"workspaces":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write static site package + built assets.
	if err := os.WriteFile(filepath.Join(sitePkgDir, "package.json"), []byte(`{"name":"notes-web","scripts":{"build":"true"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDistDir, "index.html"), []byte("<!doctype html><h1>notes-web-ok</h1>\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Helper to write a TS deployable's entrypoint module with bundle.ts that
	// copies its pre-bundled ES module to <outDir>/main.js.
	writeTSModule := func(deployable, workerJS string) {
		modDir := filepath.Join(outputRoot, "server", "acme", deployable)
		if err := os.MkdirAll(modDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "worker.mjs"), []byte(workerJS), 0o644); err != nil {
			t.Fatal(err)
		}
		bundleTS := `import { copyFileSync, mkdirSync } from 'node:fs';
import { join } from 'node:path';
const out = process.argv[2];
mkdirSync(out, { recursive: true });
copyFileSync(join(import.meta.dir, 'worker.mjs'), join(out, 'main.js'));
`
		if err := os.WriteFile(filepath.Join(modDir, "bundle.ts"), []byte(bundleTS), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// TS helper server (called by notes-api over a native TS-to-TS service binding).
	writeTSModule("helper-api", `import { env } from 'cloudflare:workers';
export default {
  async fetch(request) {
    const url = new URL(request.url);
    if (url.pathname === '/readyz' || url.pathname === '/healthz') {
      return new Response(JSON.stringify({ status: 'ready' }), { headers: { 'content-type': 'application/json' } });
    }
    return new Response(JSON.stringify({ from: 'ts-helper', tag: env.HELPER_TAG }), { headers: { 'content-type': 'application/json' } });
  },
};
`)

	// Main TS server exercising D1, R2, MemoryStoreObject DO, Secrets Store,
	// TS-to-TS service binding, and TS-to-Go external loopback service binding.
	writeTSModule("notes-api", `import { env } from 'cloudflare:workers';
export default {
  async fetch(request) {
    const url = new URL(request.url);
    if (url.pathname === '/readyz' || url.pathname === '/healthz') {
      await env.NOTES_DB.prepare('SELECT 1').run();
      return new Response(JSON.stringify({ status: 'ready' }), { headers: { 'content-type': 'application/json' } });
    }
    if (url.pathname === '/verify') {
      await env.NOTES_DB.prepare('CREATE TABLE IF NOT EXISTS notes (id TEXT PRIMARY KEY, body TEXT)').run();
      await env.NOTES_DB.prepare("INSERT OR REPLACE INTO notes (id, body) VALUES ('n1', 'hello-d1')").run();
      const rows = (await env.NOTES_DB.prepare('SELECT id, body FROM notes ORDER BY id').all()).results;

      await env.UPLOADS.put('hello.txt', 'hello-r2');
      const r2Obj = await env.UPLOADS.get('hello.txt');
      const r2Text = r2Obj ? await r2Obj.text() : '';

      const doStub = env.CACHE.get(env.CACHE.idFromName('rate:test'));
      const incRes = await (await doStub.fetch('http://ms/increment', {
        method: 'POST',
        body: JSON.stringify({ key: 'hits', ttlMs: 60000 }),
      })).json();

      const secretVal = await env.API_SECRET.get();
      const helperRes = await (await env.HELPER_SVC.fetch('http://helper/info')).json();
      const goRes = await (await env.GO_SVC.fetch('http://go-billing/quote')).json();

      return new Response(JSON.stringify({
        rows,
        r2Text,
        counter: incRes.value,
        secretLen: secretVal.length,
        secretMatch: secretVal === 'top-secret-workerd-val',
        helper: helperRes,
        go: goRes,
      }), { headers: { 'content-type': 'application/json' } });
    }
    if (url.pathname === '/notes') {
      const rows = (await env.NOTES_DB.prepare('SELECT id, body FROM notes ORDER BY id').all()).results;
      return new Response(JSON.stringify({ rows }), { headers: { 'content-type': 'application/json' } });
    }
    return new Response('not found', { status: 404 });
  },
};
`)

	// TS Job (`scheduled.ts`) writing a row to the shared D1 database!
	writeTSModule("notes-job", `import { env, WorkflowEntrypoint } from 'cloudflare:workers';
export class JobRun extends WorkflowEntrypoint {
  async run() { return 'ok'; }
}
export default {
  async scheduled() {
    await env.NOTES_DB.prepare('CREATE TABLE IF NOT EXISTS notes (id TEXT PRIMARY KEY, body TEXT)').run();
    await env.NOTES_DB.prepare("INSERT OR REPLACE INTO notes (id, body) VALUES ('job1', 'written-by-scheduled-job')").run();
  },
};
`)

	// Write secrets.env (never committed or copied to config.capnp).
	if err := os.WriteFile(filepath.Join(stateDir, SecretsFile), []byte("NotesConfig.API_SECRET=top-secret-workerd-val\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := &ir.ResolvedEnvironment{
		Version:     ir.ResolvedEnvironmentVersion,
		Stack:       "acme",
		Environment: "Dev",
		Target:      Target,
		Provisioner: ProvisionerName,
		Values:      map[string]any{"runtime": RuntimeWorkerd},
		Deployables: []*ir.ResolvedDeployable{
			{Name: "notes-db", Kind: ir.DeployableDatabase, Platform: SQLitePlatform, Dialect: registry.SQLDialectSQLite, Services: []ir.ServiceRef{{Name: "notes-db"}}},
			{Name: "uploads", Kind: ir.DeployableBucket, Platform: BucketPlatform, Services: []ir.ServiceRef{{Name: "uploads"}}},
			{Name: "cache", Kind: ir.DeployableMemoryStore, Platform: MemoryStorePlatform, Services: []ir.ServiceRef{{Name: "cache"}}},
			{
				Name:     "go-billing",
				Kind:     ir.DeployableServer,
				Platform: ServerPlatform,
				Language: registry.APILanguageGo,
				Services: []ir.ServiceRef{{Name: "go-billing"}},
			},
			{
				Name:     "helper-api",
				Kind:     ir.DeployableServer,
				Platform: ServerPlatform,
				Language: registry.APILanguageTypeScript,
				Services: []ir.ServiceRef{{Name: "helper-api"}},
			},
			{
				Name:     "notes-api",
				Kind:     ir.DeployableServer,
				Platform: ServerPlatform,
				Language: registry.APILanguageTypeScript,
				Services: []ir.ServiceRef{{Name: "notes-api"}},
				Bindings: []*ir.Binding{
					{Field: "NOTES_DB", Source: ir.BindingDerived, Edge: "e-d1"},
					{Field: "UPLOADS", Source: ir.BindingDerived, Edge: "e-r2"},
					{Field: "CACHE", Source: ir.BindingDerived, Edge: "e-ms"},
					{Field: "HELPER_SVC", Source: ir.BindingDerived, Edge: "e-ts"},
					{Field: "GO_SVC", Source: ir.BindingDerived, Edge: "e-go"},
					{Field: "API_SECRET", Source: ir.BindingSecret, Secret: "NotesConfig.API_SECRET"},
				},
			},
			{
				Name:     "notes-job",
				Kind:     ir.DeployableJob,
				Platform: JobPlatform,
				Language: registry.APILanguageTypeScript,
				Job:      &ir.ResolvedJob{API: "notes-api", Name: "Seed", TimeoutSeconds: 30},
				Bindings: []*ir.Binding{
					{Field: "NOTES_DB", Source: ir.BindingDerived, Edge: "e-d1-job"},
				},
			},
			{
				Name:     "notes-web",
				Kind:     ir.DeployableSite,
				Platform: SitePlatform,
				Site:     &ir.ResolvedSite{Dir: "web", Build: "build", Output: "dist", Fallback: "index.html"},
			},
		},
		Edges: []*ir.Edge{
			{ID: "e-d1", Kind: ir.EdgeSQL, From: "notes-api", To: "notes-db", Service: ir.ServiceRef{Name: "notes-db"}},
			{ID: "e-d1-job", Kind: ir.EdgeSQL, From: "notes-job", To: "notes-db", Service: ir.ServiceRef{Name: "notes-db"}},
			{ID: "e-r2", Kind: ir.EdgeBucket, From: "notes-api", To: "uploads", Service: ir.ServiceRef{Name: "uploads"}},
			{ID: "e-ms", Kind: ir.EdgeMemoryStore, From: "notes-api", To: "cache", Service: ir.ServiceRef{Name: "cache"}},
			{ID: "e-ts", Kind: ir.EdgeHTTP, From: "notes-api", To: "helper-api", Service: ir.ServiceRef{Name: "helper-api"}},
			{ID: "e-go", Kind: ir.EdgeHTTP, From: "notes-api", To: "go-billing", Service: ir.ServiceRef{Name: "go-billing"}},
		},
		Resources: &ir.ResourceGraph{
			Resources: []*ir.Resource{
				{ID: StorageContainer, Type: TypeContainer, Properties: map[string]any{
					"name": "storage", "image": DefaultStorageImage,
					"ports": []any{map[string]any{"host": Loopback, "hostPort": 23456, "containerPort": storagePort}},
				}},
				{ID: MemoryStoreContainer, Type: TypeContainer, Properties: map[string]any{
					"name": "ms", "image": DefaultMemoryStoreImage,
					"ports": []any{map[string]any{"host": Loopback, "hostPort": 26456, "containerPort": memoryStorePort}},
				}},
				{ID: bucketID("uploads"), Type: TypeBucket, Properties: map[string]any{
					"name": "uploads", "service": "uploads",
					"container": ir.Output{Resource: StorageContainer, Name: "name"},
					"endpoint":  StorageURL(23456),
				}},
				{ID: databaseID("notes-db", "notes-db"), Type: TypeSQLiteDatabase, Properties: map[string]any{
					"name": "notes_db", "service": "notes-db", "file": SQLiteFile("notes-db"),
				}},
				{ID: processID("go-billing"), Type: TypeProcess, Properties: map[string]any{
					"name": "go-billing", "module": "server/acme/go-billing", "language": LanguageGo,
					"port": goPort, "readiness": ReadinessPath,
				}},
				{ID: processID("helper-api"), Type: TypeProcess, Properties: map[string]any{
					"name": "helper-api", "module": "server/acme/helper-api", "language": LanguageTypeScript,
					"port": helperPort, "readiness": ReadinessPath,
					"env": []any{map[string]any{"name": "HELPER_TAG", "value": "v1"}},
				}},
				{ID: processID("notes-api"), Type: TypeProcess, Properties: map[string]any{
					"name": "notes-api", "module": "server/acme/notes-api", "language": LanguageTypeScript,
					"port": apiPort, "readiness": ReadinessPath,
					"env": []any{
						map[string]any{"name": "NOTES_DB_URL", "value": ir.Output{Resource: databaseID("notes-db", "notes-db"), Name: "url"}},
						map[string]any{"name": "UPLOADS_NAME", "value": "uploads"},
						map[string]any{"name": "UPLOADS_ENDPOINT", "value": StorageURL(23456)},
						map[string]any{"name": "CACHE_STORE", "value": "cache"},
						map[string]any{"name": "CACHE_URL", "value": MemoryStoreURL(26456)},
						map[string]any{"name": "CACHE_AUTH", "value": "none"},
						map[string]any{"name": "HELPER_SVC_URL", "value": ServerURL(helperPort)},
						map[string]any{"name": "GO_SVC_URL", "value": ServerURL(goPort)},
						map[string]any{"name": "API_SECRET", "secret": "NotesConfig.API_SECRET"},
					},
				}},
				{ID: jobID("notes-job"), Type: TypeJob, Properties: map[string]any{
					"name": "notes-job", "module": "server/acme/notes-job", "language": LanguageTypeScript,
					"api": "notes-api", "job": "Seed", "timeZone": "UTC", "timeoutSeconds": 30, "retries": 0,
					"env": []any{
						map[string]any{"name": "NOTES_DB_URL", "value": ir.Output{Resource: databaseID("notes-db", "notes-db"), Name: "url"}},
					},
				}},
				{ID: siteID("notes-web"), Type: TypeSite, Properties: map[string]any{
					"name": "notes-web", "dir": "web", "build": "build", "output": "dist",
					"fallback": "index.html", "port": sitePort,
					"config": map[string]any{"apis": map[string]any{"notes-api": map[string]any{"url": fmt.Sprintf("http://127.0.0.1:%d%snotes-api", sitePort, ir.SiteDevAPIPrefix)}}},
					"origin": map[string]any{"notes-api": ServerURL(apiPort)},
				}},
			},
		},
		DeployOrder: []*ir.DeployStep{
			{Step: ir.StepInfrastructure, Resources: []string{StorageContainer, MemoryStoreContainer, bucketID("uploads"), databaseID("notes-db", "notes-db")}},
			{Step: ir.StepRollout, Wave: 0, Resources: []string{processID("go-billing"), processID("helper-api")}},
			{Step: ir.StepRollout, Wave: 1, Resources: []string{processID("notes-api"), jobID("notes-job"), siteID("notes-web")}},
		},
	}

	var out bytes.Buffer
	p := &Provisioner{
		Runner:       &noDockerRunner{t: t},
		Out:          &out,
		Runtime:      RuntimeWorkerd,
		Workerd:      workerdBin,
		ReadyTimeout: 20 * time.Second,
		PollInterval: 100 * time.Millisecond,
	}
	_ = bunBin

	req := registry.ProvisionRequest{
		Environment:    env,
		Dir:            programDir,
		OutputRoot:     outputRoot,
		RepositoryRoot: tmp,
		Backend:        StateBackend(stateDir),
	}
	if err := p.Render(env, programDir); err != nil {
		t.Fatalf("Render: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	defer func() {
		_ = p.Purge(context.Background(), req)
	}()

	// Apply infrastructure (must skip Docker containers and materialize D1 SQLite file).
	if err := p.Apply(ctx, req, *env.DeployOrder[0]); err != nil {
		t.Fatalf("Apply infrastructure: %v\noutput:\n%s", err, out.String())
	}
	d1Path, ok := workerdD1Path(stateDir, "notes-db")
	if !ok {
		t.Fatalf("expected materialized workerd D1 file for notes-db")
	}
	if _, err := os.Stat(d1Path); err != nil {
		t.Fatalf("materialized D1 file missing at %s: %v", d1Path, err)
	}

	// Rollout TS servers, job, and site (go-billing is already serving on goPort via httptest).
	if err := p.Apply(ctx, req, ir.DeployStep{Step: ir.StepRollout, Wave: 0, Resources: []string{processID("helper-api")}}); err != nil {
		t.Fatalf("Apply helper-api: %v\noutput:\n%s", err, out.String())
	}
	if err := p.Apply(ctx, req, *env.DeployOrder[2]); err != nil {
		t.Fatalf("Apply wave 1: %v\noutput:\n%s", err, out.String())
	}

	// Verify config.capnp does not contain the secret value.
	capnpBytes, err := os.ReadFile(filepath.Join(stateDir, WorkerdDir, workerdConfigFile))
	if err != nil {
		t.Fatalf("read config.capnp: %v", err)
	}
	if strings.Contains(string(capnpBytes), "top-secret-workerd-val") {
		t.Fatal("secret value leaked into on-disk config.capnp")
	}

	// 1. Call notes-api /verify directly and through the site's same-origin proxy!
	httpGetJSON := func(targetURL string) map[string]any {
		t.Helper()
		resp, err := http.Get(targetURL)
		if err != nil {
			t.Fatalf("GET %s: %v", targetURL, err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s status=%d body=%s\nworkerd output:\n%s", targetURL, resp.StatusCode, string(body), out.String())
		}
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatalf("decode JSON from %s: %v (%s)", targetURL, err, string(body))
		}
		return m
	}

	got := httpGetJSON(fmt.Sprintf("http://127.0.0.1:%d/verify", apiPort))
	if got["r2Text"] != "hello-r2" {
		t.Errorf("r2Text = %v; want hello-r2", got["r2Text"])
	}
	if got["counter"] != float64(1) {
		t.Errorf("counter = %v; want 1", got["counter"])
	}
	if got["secretMatch"] != true {
		t.Errorf("secretMatch = %v; want true", got["secretMatch"])
	}
	helperMap, _ := got["helper"].(map[string]any)
	if helperMap["from"] != "ts-helper" || helperMap["tag"] != "v1" {
		t.Errorf("TS-to-TS service binding result = %v; want ts-helper/v1", helperMap)
	}
	goMap, _ := got["go"].(map[string]any)
	if goMap["from"] != "go-native" || goMap["amount"] != float64(42) {
		t.Errorf("TS-to-Go external binding result = %v; want go-native/42", goMap)
	}

	// 2. Verify built static site via workerd AssetsService + site.js!
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", sitePort))
	if err != nil {
		t.Fatalf("GET site /: %v", err)
	}
	siteBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(siteBody), "notes-web-ok") {
		t.Fatalf("site / status=%d body=%q", resp.StatusCode, string(siteBody))
	}
	// Same-origin API proxy through site.js -> native service binding -> notes-api (counter increments to 2!).
	proxied := httpGetJSON(fmt.Sprintf("http://127.0.0.1:%d%snotes-api/verify", sitePort, ir.SiteDevAPIPrefix))
	if proxied["counter"] != float64(2) {
		t.Errorf("proxied counter = %v; want 2 (shared MemoryStoreObject DO)", proxied["counter"])
	}

	// 3. Run `@job` via RunJob (invokes scheduled.ts inside live workerd process!).
	if err := p.RunJob(ctx, req, "notes-job"); err != nil {
		t.Fatalf("RunJob(notes-job): %v\noutput:\n%s", err, out.String())
	}
	notesAfterJob := httpGetJSON(fmt.Sprintf("http://127.0.0.1:%d/notes", apiPort))
	rows, _ := notesAfterJob["rows"].([]any)
	foundJobRow := false
	for _, r := range rows {
		if m, ok := r.(map[string]any); ok && m["id"] == "job1" && m["body"] == "written-by-scheduled-job" {
			foundJobRow = true
		}
	}
	if !foundJobRow {
		t.Fatalf("expected notes-job scheduled() write in shared D1 DB, got rows=%v", rows)
	}

	// 4. Destroy stops workerd while keeping persisted data; Purge removes <stateDir>/workerd.
	if err := p.Destroy(ctx, req); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, err := os.Stat(d1Path); err != nil {
		t.Fatalf("Destroy should preserve D1 file %s: %v", d1Path, err)
	}
	if err := p.Purge(ctx, req); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, WorkerdDir)); !os.IsNotExist(err) {
		t.Fatalf("Purge should remove %s", filepath.Join(stateDir, WorkerdDir))
	}
}
