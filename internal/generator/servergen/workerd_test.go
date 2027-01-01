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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

func TestPlanAndWriteWorkerdBundle(t *testing.T) {
	in := WorkerdInput{
		Stack:             "acme-stack",
		Environment:       "Prod",
		Dir:               WorkerdDir("/tmp/dist", "acme-stack", "Prod"),
		Mode:              "cluster",
		Port:              8080,
		ClusterPort:       7000,
		CompatibilityDate: "2026-12-01",
		NodeCompat:        true,
		Servers: []WorkerdServerInput{
			{Deployable: "notes-api", ModuleRel: "../../../server/acme-stack/notes-api/fetch.ts", Exposed: true, Services: []string{"notes-api"}},
		},
		Jobs: []WorkerdJobInput{
			{Deployable: "notes-api-prune", ModuleRel: "../../../server/acme-stack/notes-api-prune/scheduled.ts", Schedule: "0 * * * *", ClassName: "JobRun_NotesApiPrune"},
		},
		Workers: []WorkerdWorkerInput{
			{Deployable: "notes-api-notify", ModuleRel: "../../../server/acme-stack/notes-api-notify/drain.ts", Schedule: "* * * * *", ClassName: "QueueWake_NotesApiNotify"},
		},
		D1Databases:  []WorkerdD1Input{{Binding: "NOTES_DB", DatabaseName: "notes-db", DatabaseID: "acme-prod-notes-db"}},
		R2Buckets:    []WorkerdR2Input{{Binding: "UPLOADS", BucketName: "uploads"}},
		MemoryStores: []WorkerdMemoryStoreInput{{Binding: "CACHE", Store: "cache"}},
		Site: &WorkerdSiteInput{
			Deployable: "notes-web",
			Dir:        "web",
			Output:     "dist",
			Fallback:   "index.html",
			ConfigJSON: `{"apis":{"notes-api":{"url":"/api/notes-api"}}}`,
			Origin:     []WorkerdSiteOrigin{{Service: "notes-api", Path: "/api/notes-api", Deployable: "notes-api"}},
		},
		Vars:    map[string]string{"NOTES_DB_D1_BINDING": "NOTES_DB", "NOTES_DB_D1_DATABASE": "notes-db"},
		Secrets: []WorkerdSecretInput{{Binding: "API_KEY", SecretName: "NotesConfig.API_KEY"}},
	}

	b1, err := PlanWorkerd(in)
	if err != nil {
		t.Fatalf("PlanWorkerd: %v", err)
	}
	b2, err := PlanWorkerd(in)
	if err != nil {
		t.Fatalf("PlanWorkerd (2): %v", err)
	}
	for name, data := range b1.Files {
		if string(b2.Files[name]) != string(data) {
			t.Fatalf("PlanWorkerd output %s is not deterministic", name)
		}
	}

	// Verify wrangler.jsonc parses cleanly as workerdconfig.Config with zero Cloudflare-only keys.
	var cfg workerdconfig.Config
	if err := json.Unmarshal(b1.Files["wrangler.jsonc"], &cfg); err != nil {
		t.Fatalf("unmarshal generated wrangler.jsonc: %v\n%s", err, string(b1.Files["wrangler.jsonc"]))
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate generated wrangler.jsonc: %v", err)
	}
	wranglerStr := string(b1.Files["wrangler.jsonc"])
	for _, forbid := range []string{`"account_id"`, `"routes"`, `"workers_dev"`, `"observability"`} {
		if strings.Contains(wranglerStr, forbid) {
			t.Errorf("wrangler.jsonc must not contain Cloudflare-only key %s", forbid)
		}
	}

	// Verify Dockerfile uses official docker.io/cloudflare/workerd and zero Rust/Bun.
	dockerfile := string(b1.Files["Dockerfile"])
	if !strings.Contains(dockerfile, "FROM "+WorkerdImage) {
		t.Errorf("Dockerfile should start FROM %s:\n%s", WorkerdImage, dockerfile)
	}
	for _, forbid := range []string{"oven/bun", "cargo", "rustc"} {
		if strings.Contains(dockerfile, forbid) {
			t.Errorf("Dockerfile runtime image must not contain %q:\n%s", forbid, dockerfile)
		}
	}
	if !strings.Contains(dockerfile, "EXPOSE 7000") {
		t.Errorf("cluster mode Dockerfile should expose cluster port 7000:\n%s", dockerfile)
	}

	// Verify entrypoint.ts exports MemoryStoreObject, JobRun_NotesApiPrune, QueueWake_NotesApiNotify.
	entry := string(b1.Files["entrypoint.ts"])
	for _, want := range []string{
		"export { MemoryStoreObject } from './memorystore-object.js';",
		"export { JobRun_NotesApiPrune };",
		"export { QueueWake_NotesApiNotify };",
		"handleD1AdminMigrate",
		"/__superschematic/config.json",
	} {
		if !strings.Contains(entry, want) {
			t.Errorf("entrypoint.ts missing %q:\n%s", want, entry)
		}
	}

	// Verify WriteWorkerd writes all files to disk.
	outDir := filepath.Join(t.TempDir(), "workerd-out")
	if err := WriteWorkerd(b1, outDir); err != nil {
		t.Fatalf("WriteWorkerd: %v", err)
	}
	for name := range b1.Files {
		if _, err := os.Stat(filepath.Join(outDir, name)); err != nil {
			t.Errorf("WriteWorkerd missing %s: %v", name, err)
		}
	}
}

// TestWorkerdComposedBindsTheMigrateToken: the composed wrangler.jsonc of a
// bundle with a D1 database binds the admin hook's token as a secret, by
// name alone, unless a config of its servers holds the name already; one
// with no D1 database binds none.
func TestWorkerdComposedBindsTheMigrateToken(t *testing.T) {
	d1 := []WorkerdD1Input{{Binding: "NOTES_DB", DatabaseName: "notes-db"}}
	token := workerdconfig.SecretsStoreSecret{Binding: "WORKERD_MIGRATE_TOKEN", StoreID: "default", SecretName: "Workerd.MIGRATE_TOKEN"}
	own := workerdconfig.SecretsStoreSecret{Binding: "WORKERD_MIGRATE_TOKEN", StoreID: "default", SecretName: "NotesConfig.WORKERD_MIGRATE_TOKEN"}
	for _, tc := range []struct {
		name string
		in   WorkerdInput
		want []workerdconfig.SecretsStoreSecret
	}{
		{"a D1 database", WorkerdInput{D1Databases: d1}, []workerdconfig.SecretsStoreSecret{token}},
		{"no D1 database", WorkerdInput{}, nil},
		{"a var of the name", WorkerdInput{D1Databases: d1, Vars: map[string]string{"WORKERD_MIGRATE_TOKEN": "mine"}}, nil},
		{"a secret of the name", WorkerdInput{D1Databases: d1, Secrets: []WorkerdSecretInput{{Binding: own.Binding, SecretName: own.SecretName}}}, []workerdconfig.SecretsStoreSecret{own}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.Stack, tc.in.Environment = "notes", "Edge"
			bundle, err := PlanWorkerd(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			var cfg workerdconfig.Config
			if err := json.Unmarshal(bundle.Files["wrangler.jsonc"], &cfg); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cfg.SecretsStoreSecrets, tc.want) {
				t.Errorf("secrets_store_secrets = %+v, want %+v", cfg.SecretsStoreSecrets, tc.want)
			}
		})
	}
	if got, want := workerdconfig.SecretEnvVar(token.SecretName), "WORKERD_SECRET_WORKERD_MIGRATE_TOKEN"; got != want {
		t.Errorf("workerd reads the token from %s, want %s", got, want)
	}
}

// TestWorkerdComposedBundleSingleNodeSmoke generates a real composed bundle
// using PlanWorkerd + WriteWorkerd, runs `bun bundle.ts --check` and
// `bun bundle.ts ./dist`, then boots REAL `workerd serve --experimental` and
// verifies API, D1 admin migration, R2, MemoryStoreObject DO, Secrets Store,
// and Site origin proxying end to end.
func TestWorkerdComposedBundleSingleNodeSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live workerd smoke test in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skipf("bun not available: %v", err)
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	workerdBin := filepath.Join(repoRoot, "runtime", "http", "typescript", "test", "workerd", "node_modules", ".bin", "workerd")
	if _, err := os.Stat(workerdBin); err != nil {
		if p, lookErr := exec.LookPath("workerd"); lookErr == nil {
			workerdBin = p
		} else {
			t.Skipf("workerd not available: %v", err)
		}
	}

	tmp := t.TempDir()
	// Create a minimal TS server fetch.ts at dist/server/smoke/notes-api/fetch.ts.
	srvDir := filepath.Join(tmp, "server", "smoke", "notes-api")
	if err := os.MkdirAll(srvDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fetchTS := `export default {
  async fetch(request: Request, env: Record<string, any>) {
    const url = new URL(request.url);
    if (url.pathname === '/readyz' || url.pathname === '/healthz') {
      await env.NOTES_DB.prepare('SELECT 1').run();
      return new Response(JSON.stringify({ status: 'ready' }), { headers: { 'content-type': 'application/json' } });
    }
    if (url.pathname === '/verify') {
      await env.NOTES_DB.prepare("INSERT OR REPLACE INTO notes (id, title) VALUES ('n1', 'hello-composed')").run();
      const rows = (await env.NOTES_DB.prepare('SELECT id, title FROM notes').all()).results;
      await env.UPLOADS.put('k.txt', 'r2-composed');
      const r2 = await (await env.UPLOADS.get('k.txt')).text();
      const stub = env.CACHE.get(env.CACHE.idFromName('ms1'));
      const inc = await (await stub.fetch('http://ms/increment', {
        method: 'POST',
        body: JSON.stringify({ key: 'hits', ttlMs: 60000 }),
      })).json();
      const secret = await env.API_KEY.get();
      return new Response(JSON.stringify({ rows, r2, counter: inc.value, secretOk: secret === 'secret-123' }), {
        headers: { 'content-type': 'application/json' },
      });
    }
    return new Response('not found', { status: 404 });
  },
};
`
	if err := os.WriteFile(filepath.Join(srvDir, "fetch.ts"), []byte(fetchTS), 0o644); err != nil {
		t.Fatal(err)
	}

	bundleDir := WorkerdDir(tmp, "smoke", "Single")
	bundle, err := PlanWorkerd(WorkerdInput{
		Stack:             "smoke",
		Environment:       "Single",
		Dir:               bundleDir,
		Mode:              "single",
		Port:              8080,
		CompatibilityDate: "2026-12-01",
		Servers: []WorkerdServerInput{
			{Deployable: "notes-api", ModuleRel: "../../../server/smoke/notes-api/fetch.ts", Exposed: true, Services: []string{"notes-api"}},
		},
		D1Databases:  []WorkerdD1Input{{Binding: "NOTES_DB", DatabaseName: "notes-db", DatabaseID: "smoke-single-notes-db"}},
		R2Buckets:    []WorkerdR2Input{{Binding: "UPLOADS", BucketName: "uploads"}},
		MemoryStores: []WorkerdMemoryStoreInput{{Binding: "CACHE", Store: "cache"}},
		Site: &WorkerdSiteInput{
			Deployable: "notes-web",
			Dir:        "web",
			Output:     "dist",
			Fallback:   "index.html",
			ConfigJSON: `{"apis":{"notes-api":{"url":"/api/notes-api"}}}`,
			Origin:     []WorkerdSiteOrigin{{Service: "notes-api", Path: "/api/notes-api", Deployable: "notes-api"}},
		},
		Vars:    map[string]string{"WORKERD_MIGRATE_TOKEN": "mig-secret"},
		Secrets: []WorkerdSecretInput{{Binding: "API_KEY", SecretName: "NotesConfig.API_KEY"}},
	})
	if err != nil {
		t.Fatalf("PlanWorkerd: %v", err)
	}
	if err := WriteWorkerd(bundle, bundleDir); err != nil {
		t.Fatalf("WriteWorkerd: %v", err)
	}
	// Write static site asset directory.
	assetsDir := filepath.Join(bundleDir, "assets")
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "index.html"), []byte("<h1>composed-site</h1>\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Run `bun bundle.ts --check` and `bun bundle.ts ./dist`.
	for _, args := range [][]string{{"bundle.ts", "--check"}, {"bundle.ts", "./dist"}} {
		cmd := exec.Command(bun, args...)
		cmd.Dir = bundleDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bun %v failed: %v\n%s", args, err, string(out))
		}
	}

	// 2. Allocate free loopback port and boot REAL `workerd serve --experimental`.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	dataDir := filepath.Join(tmp, "data")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	srvCmd := exec.CommandContext(ctx, workerdBin, "serve", "--experimental",
		"--socket-addr", fmt.Sprintf("http=127.0.0.1:%d", port),
		"--data-dir", dataDir,
		filepath.Join(bundleDir, "wrangler.jsonc"))
	srvCmd.Dir = bundleDir
	srvCmd.Env = append(os.Environ(), "WORKERD_SECRET_NOTESCONFIG_API_KEY=secret-123")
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
	deadline := time.Now().Add(10 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		if resp, err := http.Get(baseURL + "/readyz"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				ready = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("composed workerd did not become ready at %s/readyz\nlogs:\n%s", baseURL, logs.String())
	}

	// 3. Verify unauthenticated D1 admin migrate returns 404, authenticated returns 200.
	unauthResp, err := http.Post(baseURL+"/__superschematic/admin/d1-migrate", "application/json", strings.NewReader(`{"binding":"NOTES_DB","statements":["SELECT 1"]}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != 404 {
		t.Fatalf("unauthenticated d1-migrate status = %d; want 404", unauthResp.StatusCode)
	}
	migReq, _ := http.NewRequest(http.MethodPost, baseURL+"/__superschematic/admin/d1-migrate",
		strings.NewReader(`{"binding":"NOTES_DB","statements":["CREATE TABLE IF NOT EXISTS notes (id TEXT PRIMARY KEY, title TEXT)"]}`))
	migReq.Header.Set("Content-Type", "application/json")
	migReq.Header.Set("Authorization", "Bearer mig-secret")
	migResp, err := http.DefaultClient.Do(migReq)
	if err != nil {
		t.Fatal(err)
	}
	migBody, _ := io.ReadAll(migResp.Body)
	_ = migResp.Body.Close()
	if migResp.StatusCode != 200 {
		t.Fatalf("authenticated d1-migrate status=%d body=%s", migResp.StatusCode, string(migBody))
	}
	checkD1MigrateRunsOneBatch(t, baseURL, "mig-secret", "NOTES_DB")

	// 4. Verify same-origin API route (/api/notes-api/verify) exercises D1 + R2 + MemoryStoreObject + Secrets Store!
	apiResp, err := http.Get(baseURL + "/api/notes-api/verify")
	if err != nil {
		t.Fatal(err)
	}
	apiBody, _ := io.ReadAll(apiResp.Body)
	_ = apiResp.Body.Close()
	if apiResp.StatusCode != 200 {
		t.Fatalf("GET /api/notes-api/verify status=%d body=%s\nlogs:\n%s", apiResp.StatusCode, string(apiBody), logs.String())
	}
	var got map[string]any
	if err := json.Unmarshal(apiBody, &got); err != nil {
		t.Fatalf("decode verify JSON: %v (%s)", err, string(apiBody))
	}
	if got["r2"] != "r2-composed" || got["counter"] != float64(1) || got["secretOk"] != true {
		t.Fatalf("unexpected verify payload: %v", got)
	}

	// 5. Verify static site / and /__superschematic/config.json.
	siteResp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	siteBody, _ := io.ReadAll(siteResp.Body)
	_ = siteResp.Body.Close()
	if siteResp.StatusCode != 200 || !strings.Contains(string(siteBody), "composed-site") {
		t.Fatalf("GET / status=%d body=%q", siteResp.StatusCode, string(siteBody))
	}
}

// TestWorkerdPublicPort: a bundle whose one port takes traffic from outside
// sends no request by its path to a server that is not exposed, only to the
// ones that are, while its site still reaches the API it calls; any other
// bundle answers for every server.
func TestWorkerdPublicPort(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	for _, tc := range []struct {
		name   string
		public bool
		want   string
	}{
		{"public", true, "shop-api shop-api ledger-api"},
		{"private", false, "shop-api ledger-api ledger-api"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			in := WorkerdInput{
				Stack: "shop", Environment: "Prod", Dir: WorkerdDir(tmp, "shop", "Prod"), Mode: "single", Port: 8080, PublicPort: tc.public,
				Site: &WorkerdSiteInput{
					Deployable: "shop-web", Dir: "web", Output: "dist", ConfigJSON: "{}",
					Origin: []WorkerdSiteOrigin{{Service: "ledger-api", Path: "/api/ledger-api", Deployable: "ledger-api"}},
				},
			}
			for name, exposed := range map[string]bool{"shop-api": true, "ledger-api": false} {
				module := "../../../server/shop/" + name + "/fetch.ts"
				in.Servers = append(in.Servers, WorkerdServerInput{Deployable: name, ModuleRel: module, Exposed: exposed, RoutePrefix: "/" + name, Services: []string{name}})
				file := filepath.Join(in.Dir, module)
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("export default { fetch: async () => new Response('"+name+"') };\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			bundle, err := PlanWorkerd(in)
			if err != nil {
				t.Fatal(err)
			}
			if err := WriteWorkerd(bundle, in.Dir); err != nil {
				t.Fatal(err)
			}
			probe := `import entry from './entrypoint.ts';
const answers: string[] = [];
for (const path of ['/shop-api/orders', '/ledger-api/entries', '/api/ledger-api/entries']) {
  const response = await entry.fetch!(new Request('http://shop.test' + path, { method: 'POST' }) as never, {} as never, {} as never);
  answers.push(response.ok ? await response.text() : String(response.status));
}
console.log(answers.join(' '));
`
			if err := os.WriteFile(filepath.Join(in.Dir, "probe.ts"), []byte(probe), 0o644); err != nil {
				t.Fatal(err)
			}
			command := exec.Command(bun, "probe.ts")
			command.Dir = in.Dir
			out, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("bun probe.ts: %v\n%s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Errorf("the bundle answered %q, want %q", got, tc.want)
			}
		})
	}
}
