package servergen

import (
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

	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// TestPlanWorkerdBindsPostgres: a bundle that reaches Postgres binds each
// connection string from the process's variable of its secret, as a string,
// and the network node-postgres's sockets go through, in each isolateMode.
// A multi-isolate one gives both to the server that reaches the database
// alone, and a composed one is configured by a workerd.capnp for it.
func TestPlanWorkerdBindsPostgres(t *testing.T) {
	url := WorkerdSecretInput{Binding: "NOTES_DB_DATABASE_URL", SecretName: "Database.NOTES_DB_URL"}
	const (
		bound   = `(name = "NOTES_DB_DATABASE_URL", fromEnvironment = "WORKERD_SECRET_DATABASE_NOTES_DB_URL"),`
		network = `(name = "WORKERD_POSTGRES_NETWORK", service = "postgres-network"),`
	)
	in := WorkerdInput{
		Stack: "acme-stack", Environment: "Prod", PostgresURLs: []WorkerdSecretInput{url},
		Servers: []WorkerdServerInput{
			{Deployable: "notes-api", ModuleRel: "../notes-api/fetch.ts", Exposed: true, PostgresURLs: []WorkerdSecretInput{url}},
			{Deployable: "tags-api", ModuleRel: "../tags-api/fetch.ts"},
		},
		Vars: map[string]string{"GREETING": "say \"hi\"\n"},
	}
	plan := func(isolateMode, mode string) map[string]string {
		t.Helper()
		in := in
		in.IsolateMode, in.Mode = isolateMode, mode
		bundle, err := PlanWorkerd(in)
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		for name, data := range bundle.Files {
			files[name] = string(data)
		}
		return files
	}
	holds := func(name, text string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %s:\n%s", name, want, text)
			}
		}
	}

	composed := plan("composed", "single")
	if _, ok := composed["wrangler.jsonc"]; ok {
		t.Error("the composed bundle has a wrangler.jsonc, which cannot bind Postgres")
	}
	holds("the composed workerd.capnp", composed["workerd.capnp"], bound, network,
		`compatibilityDate = "`+workerdconfig.DefaultCompatibilityDate+`"`,
		`(name = "GREETING", text = "say \"hi\"\n"),`, `compatibilityFlags = ["nodejs_compat"]`,
		`(name = "do-storage", disk = (path = "data", writable = true)),`)
	holds("the composed bundle.ts", composed["bundle.ts"], "plugins: [nodeModules, postgresNetwork],", "requirePostgresNetwork('the bundle');", "args.kind === 'require-call'")
	holds("the composed Dockerfile", composed["Dockerfile"],
		"COPY workerd.capnp /app/workerd.capnp\n", `VOLUME ["/app/data"]`,
		fmt.Sprintf("COPY --from=%s --chown=65532:65532 /data/ /app/data/\n", WorkerdImage),
		fmt.Sprintf("COPY --from=%s --chown=65532:65532 /data/ /app/data/workflows/\n", WorkerdImage),
		`ENTRYPOINT ["workerd", "serve", "--experimental", "/app/workerd.capnp"]`)

	// A cluster's objects are not where one process kept them, and its image
	// takes --cluster-addr after its command.
	cluster := plan("composed", "cluster")
	holds("a cluster's workerd.capnp", cluster["workerd.capnp"], `(name = "do-storage", disk = (path = "data/do", writable = true)),`)
	holds("a cluster's Dockerfile", cluster["Dockerfile"], "EXPOSE 7000\n", "/ /app/data/do/\n")

	isolated := plan("multi-isolate", "single")
	config := isolated["workerd.capnp"]
	_, notes, _ := strings.Cut(config, `(name = "srv-notes-api"`)
	notes, tags, _ := strings.Cut(notes, `(name = "srv-tags-api"`)
	holds("the notes-api isolate", notes, bound, network)
	for _, name := range []string{"NOTES_DB_DATABASE_URL", "postgres-network"} {
		if strings.Contains(tags, name) {
			t.Errorf("another isolate, or the router, has %s:\n%s", name, tags)
		}
	}
	holds("the multi-isolate bundle.ts", isolated["bundle.ts"],
		`{ name: "notes-api", entry: resolve("./isolates/notes-api.ts"), modules: [], postgres: true },`,
		`{ name: "tags-api", entry: resolve("./isolates/tags-api.ts"), modules: [] },`,
		"plugins: target.postgres ? [nodeModules, postgresNetwork] : [nodeModules],")
}

func TestWorkerdComposedSchedulesTargetTheApp(t *testing.T) {
	cfg := workerdconfig.Config{
		Name:              "orders",
		Main:              "dist/main.js",
		CompatibilityDate: "2026-10-01",
		Triggers:          &workerdconfig.Triggers{Crons: []string{"0 12 * * *"}},
		Workflows:         []workerdconfig.Workflow{{Name: "ship", Binding: "SHIP", ClassName: "Ship"}},
	}
	text, err := renderWorkerdComposedCapnp(WorkerdInput{}, cfg, 8080, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`(name = "CRONS", json = "{\"orders\":[\"0 12 * * *\"]}")`,
		`(name = "orders", service = "app")`,
		`(name = "workflow:ship", durableObjectNamespace = (className = "miniflare-workflows-ship", serviceName = "app"))`,
		`(name = "cron-storage", disk = (path = "data/cron", writable = true))`,
		`(name = "workflows-storage", disk = (path = "data/workflows", writable = true))`,
		`compatibilityDate = "2026-10-01"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("workerd.capnp missing %s", want)
		}
	}
}

// TestWorkerdComposedCapnpKeepsTheData: a composed environment that gets its
// first Postgres database is configured by a workerd.capnp from then on, and
// it finds the D1 database, bucket, memory store and workflow it kept under
// its wrangler.jsonc. The Worker has the same bindings and site, and reaches
// a private address through node-postgres's sockets alone: the pg-cloudflare
// here is the part of the package that opens one, and Postgres is a listener
// that greets.
func TestWorkerdComposedCapnpKeepsTheData(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live workerd test in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skipf("bun not available: %v", err)
	}
	workerd := findTestWorkerd(t)
	if workerd == "" {
		t.Skip("workerd binary not found")
	}
	root := t.TempDir()
	write := func(path, data string) {
		t.Helper()
		path = filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("node_modules/pg-cloudflare/package.json", `{"name": "pg-cloudflare", "type": "module", "main": "index.js"}`)
	write("node_modules/pg-cloudflare/index.js", `export async function dial(address) {
  const { connect } = await import('cloudflare:sockets');
  return connect(address);
}
`)
	write("server/keep/notes-api/fetch.ts", `import { connect } from 'cloudflare:sockets';
import { dial } from 'pg-cloudflare';

async function greeting(open: () => any): Promise<string> {
  try {
    const socket = await open();
    const { value } = await socket.readable.getReader().read();
    return new TextDecoder().decode(value);
  } catch (err) {
    return 'refused';
  }
}

export default {
  async fetch(request: Request, env: Record<string, any>) {
    const url = new URL(request.url);
    if (url.pathname === '/readyz') return Response.json({ status: 'ready' });
    if (url.pathname !== '/visit') return new Response('not found', { status: 404 });
    await env.NOTES_DB.prepare('CREATE TABLE IF NOT EXISTS visits (at TEXT)').run();
    await env.NOTES_DB.prepare("INSERT INTO visits VALUES ('now')").run();
    const visits = await env.NOTES_DB.prepare('SELECT count(*) AS n FROM visits').first('n');
    const object = await env.UPLOADS.get('visit.txt');
    const upload = object ? await object.text() : 'none';
    await env.UPLOADS.put('visit.txt', 'visit ' + visits);
    const hits = await env.CACHE.get(env.CACHE.idFromName('visits')).fetch('http://ms/increment', {
      method: 'POST',
      body: JSON.stringify({ key: 'hits', ttlMs: 600000 }),
    });
    const run = visits === 1 ? await env.WF_NOTES_API_PRUNE.create({ id: 'first' }) : await env.WF_NOTES_API_PRUNE.get('first');
    let status = await run.status();
    for (let i = 0; i < 100 && status.status !== 'complete'; i++) {
      await new Promise(resolve => setTimeout(resolve, 50));
      status = await run.status();
    }
    const address = url.searchParams.get('postgres')!;
    return Response.json({
      visits,
      upload,
      hits: (await hits.json()).value,
      workflow: status.output ?? status.status,
      secret: await env.API_KEY.get(),
      connection: env.NOTES_DB_URL ?? 'none',
      postgres: await greeting(() => dial(address)),
      other: await greeting(() => connect(address)),
    });
  },
};
`)
	write("server/keep/notes-api-prune/scheduled.ts", `import { WorkflowEntrypoint } from 'cloudflare:workers';

export class JobRun extends WorkflowEntrypoint {
  async run(_event: unknown, step: any) {
    return step.do('prune', async () => 'pruned');
  }
}

export default { scheduled() {} };
`)
	postgres, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer postgres.Close()
	go func() {
		for {
			conn, err := postgres.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(conn, "hello")
			_ = conn.Close()
		}
	}()

	dir := WorkerdDir(root, "keep", "Prod")
	data := filepath.Join(root, "data")
	in := WorkerdInput{
		Stack: "keep", Environment: "Prod", Dir: dir,
		Servers:      []WorkerdServerInput{{Deployable: "notes-api", ModuleRel: "../../../server/keep/notes-api/fetch.ts", Exposed: true}},
		Jobs:         []WorkerdJobInput{{Deployable: "notes-api-prune", ModuleRel: "../../../server/keep/notes-api-prune/scheduled.ts", Schedule: "0 5 1 1 *", ClassName: "JobRun_NotesApiPrune"}},
		D1Databases:  []WorkerdD1Input{{Binding: "NOTES_DB", DatabaseName: "notes-db", DatabaseID: WorkerdD1ID("keep", "Prod", "notes-db")}},
		R2Buckets:    []WorkerdR2Input{{Binding: "UPLOADS", BucketName: "uploads"}},
		MemoryStores: []WorkerdMemoryStoreInput{{Binding: "CACHE", Store: "cache"}},
		Secrets:      []WorkerdSecretInput{{Binding: "API_KEY", SecretName: "NotesConfig.API_KEY"}},
		Site:         &WorkerdSiteInput{ConfigJSON: `{"apis":{}}`, Origin: []WorkerdSiteOrigin{{Service: "notes-api", Path: "/api/notes-api", Deployable: "notes-api"}}},
	}
	type visit struct {
		Visits, Hits                                          int
		Upload, Workflow, Secret, Connection, Postgres, Other string
	}
	visits := func(in WorkerdInput, args ...string) visit {
		t.Helper()
		bundle, err := PlanWorkerd(in)
		if err != nil {
			t.Fatal(err)
		}
		if err := WriteWorkerd(bundle, dir); err != nil {
			t.Fatal(err)
		}
		write("workerd/keep/Prod/assets/index.html", "<h1>kept</h1>")
		build := exec.Command(bun, "bundle.ts", "./dist")
		build.Dir = dir
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("bun bundle.ts: %v\n%s", err, out)
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := l.Addr().String()
		_ = l.Close()
		serve := exec.Command(workerd, append([]string{"serve", "--experimental", "--socket-addr", "http=" + address}, args...)...)
		serve.Dir = dir
		serve.Env = append(os.Environ(), "WORKERD_SECRET_NOTESCONFIG_API_KEY=secret-123", "WORKERD_SECRET_DATABASE_NOTES_DB_URL=postgres://notes")
		// The log is read once the process has stopped.
		var logs strings.Builder
		serve.Stdout, serve.Stderr = &logs, &logs
		if err := serve.Start(); err != nil {
			t.Fatal(err)
		}
		stopped := false
		stop := func() string {
			if !stopped {
				stopped = true
				_ = serve.Process.Signal(os.Interrupt)
				_ = serve.Wait()
			}
			return logs.String()
		}
		defer stop()
		get := func(path string) (int, []byte) {
			resp, err := http.Get("http://" + address + path)
			if err != nil {
				return 0, []byte(err.Error())
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, body
		}
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if status, _ := get("/readyz"); status == http.StatusOK {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("workerd %v did not become ready:\n%s", args, stop())
			}
		}
		if status, body := get("/"); status != http.StatusOK || string(body) != "<h1>kept</h1>" {
			t.Fatalf("GET / = %d %s\n%s", status, body, stop())
		}
		status, body := get("/api/notes-api/visit?postgres=" + postgres.Addr().String())
		var out visit
		if err := json.Unmarshal(body, &out); err != nil || status != http.StatusOK {
			t.Fatalf("the server answered %d %s\n%s", status, body, stop())
		}
		return out
	}

	want := visit{Visits: 1, Hits: 1, Upload: "none", Workflow: "pruned", Secret: "secret-123", Connection: "none", Postgres: "refused", Other: "refused"}
	if got := visits(in, "--data-dir", data, "wrangler.jsonc"); got != want {
		t.Fatalf("under wrangler.jsonc: %+v, want %+v", got, want)
	}
	in.PostgresURLs = []WorkerdSecretInput{{Binding: "NOTES_DB_URL", SecretName: "Database.NOTES_DB_URL"}}
	var args []string
	for _, disk := range workerdconfig.ComposedDisks(false) {
		path := filepath.Join(data, disk.Dir)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--directory-path", disk.Service+"="+path)
	}
	want = visit{Visits: 2, Hits: 2, Upload: "visit 1", Workflow: "pruned", Secret: "secret-123", Connection: "postgres://notes", Postgres: "hello", Other: "refused"}
	if got := visits(in, append(args, "workerd.capnp")...); got != want {
		t.Errorf("under workerd.capnp: %+v, want %+v", got, want)
	}

	// With no pg-cloudflare in the bundle, node-postgres's sockets would be
	// the Worker's own.
	write("server/keep/notes-api/fetch.ts", "export default { fetch: () => new Response('ok') };\n")
	build := exec.Command(bun, "bundle.ts", "--check")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err == nil || !strings.Contains(string(out), "nothing the bundle imports is the cloudflare:sockets of pg-cloudflare") {
		t.Errorf("bundle.ts --check without pg-cloudflare: %v\n%s", err, out)
	}
}
