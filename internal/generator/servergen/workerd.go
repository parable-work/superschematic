package servergen

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// WorkerdImage is the pinned multi-arch official workerd container image used
// by generated self-hosted Dockerfiles (Linux x86-64 and ARM64).
const WorkerdImage = "docker.io/cloudflare/workerd:1.20261207.1"

// WorkerdDir returns the directory of the composed self-hosted workerd bundle
// for an environment of a stack: `<output-root>/workerd/<stack>/<environment>`.
func WorkerdDir(outputRoot, stack, environment string) string {
	return filepath.Join(outputRoot, "workerd", stack, environment)
}

// OffWorkerd reports whether env, an environment on the workerd target, runs
// d somewhere else than in its bundle: on a managed host, whose deployer
// ships d alone, or on a guest provider's platform (D63). The bundle's
// process has none of d's configuration, so the bundle holds nothing of it.
func OffWorkerd(env *ir.ResolvedEnvironment, d *ir.ResolvedDeployable) bool {
	return d.HasHost() || slices.ContainsFunc(env.Guests, func(g *ir.GuestProvider) bool {
		return g != nil && slices.Contains(g.Deployables, d.Name)
	})
}

// WorkerdInput describes everything needed to emit a composed self-hosted
// `workerd` bundle (`entrypoint.ts`, `bundle.ts`, `wrangler.jsonc` or
// `workerd.capnp`, `Dockerfile`, `package.json`, `tsconfig.json`) for one
// environment (#1086).
type WorkerdInput struct {
	Stack             string
	Environment       string
	Dir               string
	Mode              string // "single" or "cluster"
	IsolateMode       string // "composed" (default) or "multi-isolate"
	Port              int
	ClusterPort       int
	CompatibilityDate string
	NodeCompat        bool
	Naming            naming.Naming

	// PublicPort reports that the bundle's one port takes traffic from
	// outside, through a Service of Kubernetes, while a server of the
	// bundle may not be exposed: the composed entrypoint then answers no
	// request for such a server by its path. A multi-isolate router never
	// does.
	PublicPort bool

	Servers      []WorkerdServerInput
	Jobs         []WorkerdJobInput
	Workers      []WorkerdWorkerInput
	D1Databases  []WorkerdD1Input
	R2Buckets    []WorkerdR2Input
	MemoryStores []WorkerdMemoryStoreInput
	Site         *WorkerdSiteInput
	Vars         map[string]string
	Secrets      []WorkerdSecretInput

	// PostgresURLs are the connection strings of the Postgres databases the
	// environment's servers, jobs and workers reach, each server's own
	// (WorkerdServerInput.PostgresURLs) among them. A composed environment
	// with one is configured by a workerd.capnp, not a wrangler.jsonc
	// (renderWorkerdComposedCapnp).
	PostgresURLs []WorkerdSecretInput

	// Calls are the service bindings through which the environment's
	// servers, jobs and workers reach other servers of the bundle, each
	// server's own (WorkerdServerInput.Calls) among them. workerd gives a
	// composed Worker none to itself, so its entrypoint makes them.
	Calls []WorkerdServiceCall

	// ServiceKeys has the bundle hold the keys its callers sign with
	// (workerdconfig.ServiceKeysScript): a server of it verifies the calls
	// of another deployable of it.
	ServiceKeys bool
}

// WorkerdServiceCall is a service binding of a Worker to another server of
// its bundle.
type WorkerdServiceCall struct {
	// Binding is the binding's name: the config field the http edge fills,
	// which the edge's connector names it after.
	Binding          string
	TargetDeployable string
}

type WorkerdServerInput struct {
	Deployable   string
	ModuleRel    string // relative path to server/<stack>/<deployable>/fetch.ts
	RoutePrefix  string
	Exposed      bool
	Services     []string
	Vars         map[string]string
	Secrets      []WorkerdSecretInput
	D1Databases  []WorkerdD1Input
	R2Buckets    []WorkerdR2Input
	MemoryStores []WorkerdMemoryStoreInput
	Calls        []WorkerdServiceCall

	// SignsCalls has the server sign its calls with the bundle's service
	// keys, since a server it calls verifies them, and VerifiesCalls has it
	// read the keys of the bundle's deployables that call it.
	SignsCalls    bool
	VerifiesCalls bool

	// PostgresURLs are the connection strings of the server's Postgres
	// databases: the variable its config reads each from, and the secret
	// that holds it.
	PostgresURLs []WorkerdSecretInput

	// Modules are the file names of the WebAssembly modules fetch.ts
	// imports (TypeScriptServer.BundleModuleFiles).
	Modules []string
}

type WorkerdJobInput struct {
	Deployable string
	ModuleRel  string // relative path to server/<stack>/<deployable>/scheduled.ts
	Schedule   string
	ClassName  string // exported Workflow class name, e.g. JobRun_ShopOrdersShip

	// Modules are the WebAssembly modules scheduled.ts imports, as
	// WorkerdServerInput's are fetch.ts's.
	Modules []string
}

type WorkerdWorkerInput struct {
	Deployable string
	ModuleRel  string // relative path to server/<stack>/<deployable>/drain.ts
	Schedule   string
	ClassName  string // exported Workflow class name, e.g. QueueWake_ShopNotify

	// Modules are the WebAssembly modules drain.ts imports, as
	// WorkerdServerInput's are fetch.ts's.
	Modules []string
}

type WorkerdD1Input struct {
	Binding      string
	DatabaseName string
	DatabaseID   string
}

type WorkerdR2Input struct {
	Binding    string
	BucketName string
}

type WorkerdMemoryStoreInput struct {
	Binding string
	Store   string
}

type WorkerdSiteInput struct {
	Deployable string
	Dir        string
	Output     string
	Fallback   string
	ConfigJSON string
	Origin     []WorkerdSiteOrigin
}

type WorkerdSiteOrigin struct {
	Service    string
	Path       string
	Deployable string
}

type WorkerdSecretInput struct {
	Binding    string
	SecretName string
}

// WorkerdBundle holds the planned files of a composed self-hosted workerd
// environment before anything is written to disk.
type WorkerdBundle struct {
	Stack       string
	Environment string
	Dir         string
	Files       map[string][]byte
}

// WorkerdD1ID is the database_id a composed bundle gives the D1 database of a
// DB service, which names the file workerd keeps it in.
func WorkerdD1ID(stack, environment, service string) string {
	return strings.ToLower(stack + "-" + environment + "-" + service)
}

// PlanWorkerd plans every file of a composed self-hosted `workerd` bundle.
// It is pure and byte-deterministic.
func PlanWorkerd(in WorkerdInput) (*WorkerdBundle, error) {
	if in.Stack == "" || in.Environment == "" {
		return nil, fmt.Errorf("servergen: workerd bundle requires stack and environment")
	}
	port := in.Port
	if port <= 0 {
		port = 8080
	}
	clusterPort := in.ClusterPort
	if clusterPort <= 0 {
		clusterPort = 7000
	}
	compatDate := in.CompatibilityDate
	if compatDate == "" {
		compatDate = workerdconfig.DefaultCompatibilityDate
	}
	mode := in.Mode
	if mode == "" {
		mode = "single"
	}
	// node-postgres runs on Node's modules.
	if len(in.PostgresURLs) > 0 {
		in.NodeCompat = true
	}
	if in.IsolateMode == "multi-isolate" {
		return planWorkerdMultiIsolate(in, port, compatDate)
	}

	files := map[string][]byte{}

	// 1. wrangler.jsonc via stack/workerdconfig, or the workerd.capnp that
	// says the same and binds Postgres.
	compatFlags := []string{"nodejs_als"}
	if in.NodeCompat {
		compatFlags = []string{"nodejs_compat"}
	}
	cfg := workerdconfig.Config{
		Name:               workerdSlug(in.Stack + "-" + in.Environment),
		Main:               "./dist/main.js",
		NoBundle:           true,
		CompatibilityDate:  compatDate,
		CompatibilityFlags: compatFlags,
	}
	if len(in.Vars) > 0 {
		cfg.Vars = maps.Clone(in.Vars)
	}
	for _, db := range in.D1Databases {
		cfg.D1Databases = append(cfg.D1Databases, workerdconfig.D1Database{
			Binding:      db.Binding,
			DatabaseName: db.DatabaseName,
			DatabaseID:   db.DatabaseID,
		})
	}
	for _, b := range in.R2Buckets {
		cfg.R2Buckets = append(cfg.R2Buckets, workerdconfig.R2Bucket{
			Binding:    b.Binding,
			BucketName: b.BucketName,
		})
	}
	if len(in.MemoryStores) > 0 {
		bindings := make([]workerdconfig.DurableObjectBinding, 0, len(in.MemoryStores))
		for _, ms := range in.MemoryStores {
			bindings = append(bindings, workerdconfig.DurableObjectBinding{
				Name:      ms.Binding,
				ClassName: "MemoryStoreObject",
			})
		}
		cfg.DurableObjects = &workerdconfig.DurableObjects{Bindings: bindings}
		cfg.Migrations = []workerdconfig.Migration{{
			Tag:              "v1",
			NewSqliteClasses: []string{"MemoryStoreObject"},
		}}
		files["memorystore-object.js"] = []byte(workerdconfig.MemoryStoreObjectScript)
	}
	if in.ServiceKeys {
		files["service-keys.js"] = []byte(workerdconfig.ServiceKeysScript)
	}
	var crons []string
	for _, j := range in.Jobs {
		cfg.Workflows = append(cfg.Workflows, workerdconfig.Workflow{
			Name:      workerdSlug(j.Deployable),
			Binding:   "WF_" + ir.EnvName(j.Deployable),
			ClassName: j.ClassName,
		})
		if j.Schedule != "" && !slices.Contains(crons, j.Schedule) {
			crons = append(crons, j.Schedule)
		}
	}
	for _, w := range in.Workers {
		cfg.Workflows = append(cfg.Workflows, workerdconfig.Workflow{
			Name:      workerdSlug(w.Deployable),
			Binding:   "WF_" + ir.EnvName(w.Deployable),
			ClassName: w.ClassName,
		})
		sched := w.Schedule
		if sched == "" {
			sched = "* * * * *"
		}
		if !slices.Contains(crons, sched) {
			crons = append(crons, sched)
		}
	}
	slices.Sort(crons)
	if len(crons) > 0 {
		cfg.Triggers = &workerdconfig.Triggers{Crons: crons}
	}
	for _, s := range in.Secrets {
		cfg.SecretsStoreSecrets = append(cfg.SecretsStoreSecrets, workerdconfig.SecretsStoreSecret{
			Binding:    s.Binding,
			StoreID:    "default",
			SecretName: s.SecretName,
		})
	}
	if in.bindsMigrateToken() {
		cfg.SecretsStoreSecrets = append(cfg.SecretsStoreSecrets, workerdconfig.SecretsStoreSecret{
			Binding:    workerdconfig.MigrateTokenBinding,
			StoreID:    "default",
			SecretName: workerdconfig.MigrateTokenSecret,
		})
	}
	if in.Site != nil {
		runFirst := []string{"/__superschematic/*", "/.well-known/*"}
		for _, o := range in.Site.Origin {
			runFirst = append(runFirst, o.Path, o.Path+"/*")
		}
		cfg.Assets = &workerdconfig.Assets{
			Directory:      "./assets",
			Binding:        "ASSETS",
			HTMLHandling:   "none",
			RunWorkerFirst: runFirst,
		}
		if cfg.Vars == nil {
			cfg.Vars = map[string]string{}
		}
		cfg.Vars["SITE_CONFIG"] = in.Site.ConfigJSON
		if in.Site.Fallback != "" {
			cfg.Vars["SITE_FALLBACK"] = in.Site.Fallback
		}
	}
	if len(in.PostgresURLs) > 0 {
		capnp, err := renderWorkerdComposedCapnp(in, cfg, port, mode == "cluster")
		if err != nil {
			return nil, fmt.Errorf("servergen: composed workerd.capnp: %w", err)
		}
		files["workerd.capnp"] = []byte(capnp)
	} else {
		wranglerBytes, err := cfg.Marshal()
		if err != nil {
			return nil, fmt.Errorf("servergen: workerd wrangler.jsonc: %w", err)
		}
		files["wrangler.jsonc"] = wranglerBytes
	}

	// 2. entrypoint.ts
	files["entrypoint.ts"] = []byte(renderWorkerdEntrypoint(in))

	// 3. bundle.ts
	bundleTS, err := renderWorkerdBundleTS(in)
	if err != nil {
		return nil, err
	}
	files["bundle.ts"] = []byte(bundleTS)

	// 4. Dockerfile (minimal official docker.io/cloudflare/workerd image).
	files["Dockerfile"] = []byte(renderWorkerdDockerfile(in, mode, port, clusterPort))

	// 5. package.json & tsconfig.json
	pkg := map[string]any{
		"name":    "@superschematic/workerd-" + workerdSlug(in.Stack+"-"+in.Environment),
		"private": true,
		"type":    "module",
		"scripts": map[string]string{
			"bundle": "bun bundle.ts ./dist",
			"check":  "bun bundle.ts --check",
		},
	}
	pkgBytes, err := json.MarshalIndent(pkg, "", "  ")
	if err != nil {
		return nil, err
	}
	files["package.json"] = append(pkgBytes, '\n')

	tsconfig := map[string]any{
		"compilerOptions": map[string]any{
			"target":           "ES2022",
			"module":           "ESNext",
			"moduleResolution": "bundler",
			"strict":           true,
			"noEmit":           true,
			"skipLibCheck":     true,
		},
		"include": []string{"entrypoint.ts", "bundle.ts"},
	}
	tsconfigBytes, err := json.MarshalIndent(tsconfig, "", "  ")
	if err != nil {
		return nil, err
	}
	files["tsconfig.json"] = append(tsconfigBytes, '\n')

	return &WorkerdBundle{
		Stack:       in.Stack,
		Environment: in.Environment,
		Dir:         in.Dir,
		Files:       files,
	}, nil
}

// bindsMigrateToken reports whether the composed configuration binds the D1
// admin hook's token as a secret of its own: when the bundle has a D1
// database to migrate, and no config of its servers holds the name.
func (in WorkerdInput) bindsMigrateToken() bool {
	_, isVar := in.Vars[workerdconfig.MigrateTokenBinding]
	return len(in.D1Databases) > 0 && !isVar && !slices.ContainsFunc(in.Secrets, func(s WorkerdSecretInput) bool {
		return s.Binding == workerdconfig.MigrateTokenBinding
	})
}

// WriteWorkerd writes a planned WorkerdBundle into dir, replacing any previous
// generated files there.
func WriteWorkerd(bundle *WorkerdBundle, dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("servergen: reset workerd bundle %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("servergen: create workerd bundle %s: %w", dir, err)
	}
	for _, name := range slices.Sorted(maps.Keys(bundle.Files)) {
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, bundle.Files[name], 0o644); err != nil {
			return fmt.Errorf("servergen: write %s: %w", target, err)
		}
	}
	return nil
}

func renderWorkerdEntrypoint(in WorkerdInput) string {
	var b strings.Builder
	b.WriteString("// Code generated by superschematic. DO NOT EDIT.\n")
	fmt.Fprintf(&b, "// Composed self-hosted workerd entrypoint for stack %s environment %s (#1086).\n\n", in.Stack, in.Environment)

	if in.bindsServices() {
		b.WriteString("import { env as bindings, waitUntil } from 'cloudflare:workers';\n")
	}
	if len(in.MemoryStores) > 0 {
		b.WriteString("export { MemoryStoreObject } from './memorystore-object.js';\n")
	}
	if in.ServiceKeys {
		b.WriteString("import { serviceKeys } from './service-keys.js';\n")
	}
	for i, s := range in.Servers {
		fmt.Fprintf(&b, "import server_%d from %s;\n", i, tsQuote(s.ModuleRel))
	}
	for i, j := range in.Jobs {
		fmt.Fprintf(&b, "import job_%d, { JobRun as %s } from %s;\n", i, j.ClassName, tsQuote(j.ModuleRel))
		fmt.Fprintf(&b, "export { %s };\n", j.ClassName)
	}
	for i, w := range in.Workers {
		fmt.Fprintf(&b, "import worker_%d, { QueueWake as %s } from %s;\n", i, w.ClassName, tsQuote(w.ModuleRel))
		fmt.Fprintf(&b, "export { %s };\n", w.ClassName)
	}

	b.WriteString(`
interface ExecutionContext {
  waitUntil(promise: Promise<unknown>): void;
}
interface ScheduledController {
  readonly cron: string;
  readonly scheduledTime: number;
}
interface WorkerHandler {
  fetch(request: Request, env: Record<string, unknown>, ctx: ExecutionContext): Response | Promise<Response>;
}
interface ScheduledHandler {
  scheduled(controller: ScheduledController, env: Record<string, unknown>, ctx: ExecutionContext): void | Promise<void>;
}

const SERVERS: ReadonlyArray<{ readonly name: string; readonly prefix: string; readonly handler: WorkerHandler }> = [
`)
	for i, s := range in.Servers {
		fmt.Fprintf(&b, "  { name: %s, prefix: %s, handler: server_%d as unknown as WorkerHandler },\n",
			tsQuote(s.Deployable), tsQuote(s.RoutePrefix), i)
	}
	b.WriteString("];\n\n")
	routed := "SERVERS"
	if in.PublicPort {
		var exposed []string
		for _, s := range in.Servers {
			if s.Exposed {
				exposed = append(exposed, s.Deployable)
			}
		}
		b.WriteString("// The port takes traffic from outside, so a request reaches the exposed servers\n// alone by its path.\n")
		fmt.Fprintf(&b, "const ROUTED = SERVERS.filter(s => (%s as readonly string[]).includes(s.name));\n\n", workerdModulesTS(exposed))
		routed = "ROUTED"
	}

	b.WriteString(renderWorkerdComposedCalls(in))

	b.WriteString("const SCHEDULED: ReadonlyArray<{ readonly name: string; readonly cron: string; readonly handler: ScheduledHandler }> = [\n")
	for i, j := range in.Jobs {
		fmt.Fprintf(&b, "  { name: %s, cron: %s, handler: job_%d as unknown as ScheduledHandler },\n",
			tsQuote(j.Deployable), tsQuote(j.Schedule), i)
	}
	for i, w := range in.Workers {
		sched := w.Schedule
		if sched == "" {
			sched = "* * * * *"
		}
		fmt.Fprintf(&b, "  { name: %s, cron: %s, handler: worker_%d as unknown as ScheduledHandler },\n",
			tsQuote(w.Deployable), tsQuote(sched), i)
	}
	b.WriteString("];\n")

	if in.Site != nil {
		b.WriteString("\nconst SITE_ORIGINS: ReadonlyArray<{ readonly path: string; readonly serverName: string }> = [\n")
		for _, o := range in.Site.Origin {
			fmt.Fprintf(&b, "  { path: %s, serverName: %s },\n", tsQuote(o.Path), tsQuote(o.Deployable))
		}
		b.WriteString("];\n")
	}

	b.WriteString(`
async function checkReady(request: Request, env: Record<string, unknown>, ctx: ExecutionContext): Promise<Response> {
  const unavailable: string[] = [];
  for (const s of SERVERS) {
    const res = await s.handler.fetch(new Request(new URL('/readyz', request.url)), env, ctx);
    if (res.status !== 200) unavailable.push(s.name);
  }
  if (unavailable.length > 0) {
    return new Response(JSON.stringify({ status: 'unavailable', unavailable }), {
      status: 503,
      headers: { 'content-type': 'application/json' },
    });
  }
  return new Response(JSON.stringify({ status: 'ready' }), {
    status: 200,
    headers: { 'content-type': 'application/json' },
  });
}

// The admin hook's token, empty when the process was given none: a Secrets
// Store binding, whose get() then throws, or a var.
async function migrateToken(env: Record<string, unknown>): Promise<string> {
  const bound = env.WORKERD_MIGRATE_TOKEN as string | { get(): Promise<string> } | undefined;
  if (bound === undefined || typeof bound === 'string') return bound ?? '';
  try {
    return await bound.get();
  } catch {
    return '';
  }
}

async function handleD1AdminMigrate(request: Request, env: Record<string, unknown>): Promise<Response> {
  const token = await migrateToken(env);
  if (!token || request.headers.get('authorization') !== 'Bearer ' + token) {
    return new Response('not found\n', { status: 404 });
  }
  const body = (await request.json()) as { binding?: string; statements?: string[] };
  if (!body.binding || !Array.isArray(body.statements)) {
    return new Response(JSON.stringify({ error: 'expected { binding, statements }' }), {
      status: 400,
      headers: { 'content-type': 'application/json' },
    });
  }
  const db = env[body.binding] as { prepare(sql: string): unknown; batch(statements: unknown[]): Promise<unknown> } | undefined;
  if (!db || typeof db.prepare !== 'function') {
    return new Response(JSON.stringify({ error: 'unknown D1 binding ' + body.binding }), {
      status: 404,
      headers: { 'content-type': 'application/json' },
    });
  }
  // One batch is one transaction. A migration that fails keeps none of its
  // statements, so it can be sent again, and a plan's PRAGMA
  // defer_foreign_keys = ON lasts to its last statement.
  const statements = body.statements.filter((sql) => sql.trim() !== '').map((sql) => db.prepare(sql));
  if (statements.length > 0) await db.batch(statements);
  return new Response(JSON.stringify({ applied: body.statements.length }), {
    status: 200,
    headers: { 'content-type': 'application/json' },
  });
}
`)

	if in.Site != nil {
		b.WriteString(`
async function forwardToServer(request: Request, url: URL, pathPrefix: string, serverName: string, env: Record<string, unknown>, ctx: ExecutionContext): Promise<Response> {
  const target = SERVERS.find(s => s.name === serverName);
  if (!target) return new Response('not found\n', { status: 404 });
  const rewritten = new URL(url.toString());
  rewritten.pathname = url.pathname.slice(pathPrefix.length) || '/';
  const headers = new Headers(request.headers);
  headers.set('x-forwarded-host', url.host);
  headers.set('x-forwarded-proto', url.protocol.slice(0, -1));
  headers.set('x-forwarded-prefix', pathPrefix);
  const init: RequestInit = { method: request.method, headers };
  if (request.method !== 'GET' && request.method !== 'HEAD') init.body = request.body;
  return target.handler.fetch(new Request(rewritten, init), env, ctx);
}
`)
	}

	b.WriteString(`
export default {
  async fetch(request: Request, env: Record<string, unknown>, ctx: ExecutionContext): Promise<Response> {
    const url = new URL(request.url);
    if (url.pathname === '/healthz') {
      return new Response(JSON.stringify({ status: 'ok' }), {
        status: 200,
        headers: { 'content-type': 'application/json' },
      });
    }
    if (url.pathname === '/readyz') {
      return checkReady(request, env, ctx);
    }
    if (request.method === 'POST' && url.pathname === '/__superschematic/admin/d1-migrate') {
      return handleD1AdminMigrate(request, env);
    }
`)

	if in.Site != nil {
		b.WriteString(`    for (const origin of SITE_ORIGINS) {
      if (url.pathname === origin.path || url.pathname.startsWith(origin.path + '/')) {
        return forwardToServer(request, url, origin.path, origin.serverName, env, ctx);
      }
    }
    if (url.pathname === '/__superschematic/config.json' && (request.method === 'GET' || request.method === 'HEAD')) {
      return new Response(request.method === 'HEAD' ? null : String(env.SITE_CONFIG ?? '{}'), {
        headers: { 'content-type': 'application/json', 'cache-control': 'no-store' },
      });
    }
    const assets = env.ASSETS as { fetch(req: Request): Promise<Response> } | undefined;
    if (assets && (request.method === 'GET' || request.method === 'HEAD')) {
      const direct = await assets.fetch(request);
      if (direct.status !== 404) return direct;
      const idxUrl = new URL(request.url);
      idxUrl.pathname = url.pathname.replace(/\/?$/u, '/index.html');
      idxUrl.search = '';
      const idx = await assets.fetch(new Request(idxUrl, { method: request.method, headers: request.headers }));
      if (idx.status !== 404) return idx;
      if (typeof env.SITE_FALLBACK === 'string' && env.SITE_FALLBACK !== '') {
        const fbUrl = new URL(request.url);
        fbUrl.pathname = '/' + env.SITE_FALLBACK.replace(/^\/+/u, '');
        fbUrl.search = '';
        const fb = await assets.fetch(new Request(fbUrl, { method: request.method, headers: request.headers }));
        if (fb.status !== 404) return fb;
      }
    }
`)
	}

	b.WriteString(strings.ReplaceAll(`    if ($routed.length === 1) {
      return $routed[0]!.handler.fetch(request, env, ctx);
    }
    for (const s of $routed) {
      if (s.prefix && (url.pathname === s.prefix || url.pathname.startsWith(s.prefix + '/'))) {
        return s.handler.fetch(request, env, ctx);
      }
    }
    for (const s of $routed) {
      const res = await s.handler.fetch(request, env, ctx);
      if (res.status !== 404) return res;
    }
    return new Response('not found\n', { status: 404 });
  },

  async scheduled(controller: ScheduledController, env: Record<string, unknown>, ctx: ExecutionContext): Promise<void> {
    for (const item of SCHEDULED) {
      if (item.cron === '' || item.cron === controller.cron || controller.cron === '*') {
        await item.handler.scheduled(controller, env, ctx);
      }
    }
  },
};
`, "$routed", routed))
	return b.String()
}

// bindsServices reports whether the composed entrypoint makes bindings.
func (in WorkerdInput) bindsServices() bool { return len(in.Calls) > 0 || in.ServiceKeys }

// renderWorkerdComposedCalls gives the composed Worker its service bindings to
// its own servers. A wrangler.jsonc has no field for one, and workerd lets no
// Worker connect to its own address, so each is the other server's handler,
// and a call stays in the process. The servers read them on their first
// request, after this module has run.
func renderWorkerdComposedCalls(in WorkerdInput) string {
	if !in.bindsServices() {
		return ""
	}
	var b strings.Builder
	b.WriteString(`// What a server, job or worker here calls another server through: workerd has no
// service binding from a Worker to itself, so each is the other server's own
// handler, and the call never leaves the process.
function serviceBinding(serverName: string): { fetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> } {
  const target = SERVERS.find(s => s.name === serverName)!;
  return { fetch: async (input, init) => target.handler.fetch(new Request(input, init), bindings as Record<string, unknown>, { waitUntil }) };
}

Object.assign(bindings, {
`)
	for _, call := range in.Calls {
		fmt.Fprintf(&b, "  %s: serviceBinding(%s),\n", tsQuote(call.Binding), tsQuote(call.TargetDeployable))
	}
	if in.ServiceKeys {
		b.WriteString("  // One Worker runs every caller, so it signs as each.\n")
		fmt.Fprintf(&b, "  %s: { fetch: (input: RequestInfo | URL, init?: RequestInit) => serviceKeys(new Request(input, init), () => true) },\n", tsQuote(workerdconfig.ServiceKeysBinding))
	}
	b.WriteString("});\n\n")
	return b.String()
}

// modules are the WebAssembly modules the composed bundle carries: each its
// servers, jobs and workers import, once.
func (in WorkerdInput) modules() []string {
	var out []string
	for _, s := range in.Servers {
		out = append(out, s.Modules...)
	}
	for _, j := range in.Jobs {
		out = append(out, j.Modules...)
	}
	for _, w := range in.Workers {
		out = append(out, w.Modules...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// workerdModulesTS is a TypeScript array of the modules' file names.
func workerdModulesTS(modules []string) string {
	quoted := make([]string, len(modules))
	for i, m := range modules {
		quoted[i] = tsQuote(m)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// workerdCarryModulesTS is the function both bundle.ts scripts of a workerd
// environment carry their WebAssembly modules with, by the rule a Workers
// bundle's bundle.ts keeps (templates/bundle.ts.tmpl): Bun.build keeps each
// *.wasm import external and writes no file for it, so the metafile says
// where the import found it. It uses copyFileSync and readFileSync of
// node:fs, and basename, dirname, join and resolve of node:path.
const workerdCarryModulesTS = `
/**
 * Copies each WebAssembly module a bundle imports into dir, beside its
 * main.js, under the name main.js imports it by: workerd compiles no
 * WebAssembly from bytes, so each is a module of the Worker's own. modules
 * are the ones the environment's configuration was generated for: it throws
 * on another, and on one of them nothing imports. With no dir it checks
 * alone.
 */
function carryModules(name: string, metafile: Bun.BuildMetafile | undefined, modules: readonly string[], dir?: string): void {
  const found = new Map<string, string>();
  const problems = new Set<string>();
  // The metafile names each input relative to the working directory.
  for (const [input, { imports = [] }] of Object.entries(metafile?.inputs ?? {})) {
    const importer = resolve(process.cwd(), input);
    for (const { path } of imports) {
      if (!path.endsWith('.wasm')) continue;
      const file = basename(path);
      if (path !== './' + file || !modules.includes(file)) {
        problems.add(importer + ' imports the WebAssembly module ' + path + '; ' + name + ' carries ' + (modules.join(', ') || 'none'));
        continue;
      }
      const source = join(dirname(importer), file);
      const first = found.get(file) ?? source;
      if (first !== source && !readFileSync(first).equals(readFileSync(source))) {
        problems.add(first + ' and ' + source + ' differ, and ' + name + ' carries one ' + file);
      }
      found.set(file, first);
    }
  }
  for (const file of modules) {
    if (!found.has(file)) problems.add('nothing ' + name + ' imports is ./' + file + ': the workerd build of the package that ships it did not resolve');
  }
  if (problems.size > 0) throw new Error([...problems].sort().join('\n'));
  if (dir === undefined) return;
  for (const [file, source] of found) copyFileSync(source, join(dir, file));
}
`

// workerdNodeModulesTS is the plugin a bundle.ts keeps Node's modules external
// with, the one a Workers server's own bundle.ts has.
func workerdNodeModulesTS() (string, error) {
	set, err := templates()
	if err != nil {
		return "", fmt.Errorf("servergen: templates: %w", err)
	}
	var b strings.Builder
	if err := set.ExecuteTemplate(&b, "ts-node-modules-plugin", nil); err != nil {
		return "", fmt.Errorf("servergen: node modules plugin: %w", err)
	}
	return b.String() + "\n", nil
}

// workerdPostgresNetworkTS is the plugin a bundle.ts opens node-postgres's
// sockets with through the network service of the environment's workerd.capnp.
const workerdPostgresNetworkTS = `
/** The namespace of the cloudflare:sockets node-postgres is given. */
const POSTGRES_NETWORK = 'superschematic-postgres-network';

/** Whether the last build gave node-postgres its sockets. */
let postgresSockets = false;

/**
 * Opens node-postgres's sockets through the Worker's binding of the network
 * workerd.capnp defines for them, which reaches a database on a private
 * address. A socket or a fetch of anything else in the bundle goes through
 * the Worker's own network, the public internet alone.
 */
const postgresNetwork: BunPlugin = {
  name: 'postgres-network',
  setup(build) {
    postgresSockets = false;
    build.onResolve({ filter: /^cloudflare:sockets$/ }, args => {
      if (!/[\\/]pg-cloudflare[\\/]/.test(args.importer)) return undefined;
      postgresSockets = true;
      return { path: 'cloudflare:sockets', namespace: POSTGRES_NETWORK };
    });
    build.onLoad({ filter: /.*/, namespace: POSTGRES_NETWORK }, () => ({
      contents: [
        "import { env } from 'cloudflare:workers';",
        "export const connect = (address, options) => env.` + workerdconfig.PostgresNetworkBinding + `.connect(address, options);",
      ].join('\n'),
      loader: 'js',
    }));
  },
};

/** Throws when the build did not give node-postgres its sockets: workerd would refuse it a database on a private address. */
function requirePostgresNetwork(name: string): void {
  if (!postgresSockets) throw new Error('nothing ' + name + ' imports is the cloudflare:sockets of pg-cloudflare, which node-postgres opens its sockets with on workerd');
}
`

func renderWorkerdBundleTS(in WorkerdInput) (string, error) {
	var b strings.Builder
	b.WriteString("// Code generated by superschematic. DO NOT EDIT.\n")
	fmt.Fprintf(&b, "// Bundles the composed workerd environment %s of stack %s.\n", in.Environment, in.Stack)
	b.WriteString("// Usage:\n")
	b.WriteString("//   bun bundle.ts <outDir>   writes dist/main.js (+ *.wasm) into <outDir>\n")
	b.WriteString("//   bun bundle.ts --check    verifies bundling into a temp dir and cleans up\n\n")
	b.WriteString("import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync } from 'node:fs';\n")
	b.WriteString("import { tmpdir } from 'node:os';\n")
	b.WriteString("import { basename, dirname, join, resolve } from 'node:path';\n")
	if in.NodeCompat {
		b.WriteString("import { builtinModules } from 'node:module';\n")
		b.WriteString("import type { BunPlugin } from 'bun';\n")
	}
	b.WriteString("\nconst checkOnly = process.argv.includes('--check');\n")
	b.WriteString("const outDir = checkOnly ? mkdtempSync(join(tmpdir(), 'superschematic-workerd-')) : resolve(process.argv[2] ?? join(import.meta.dir, 'dist'));\n")
	var plugins []string
	if in.NodeCompat {
		plugin, err := workerdNodeModulesTS()
		if err != nil {
			return "", err
		}
		b.WriteString("\n" + plugin)
		plugins = append(plugins, "nodeModules")
	}
	if len(in.PostgresURLs) > 0 {
		b.WriteString(workerdPostgresNetworkTS)
		plugins = append(plugins, "postgresNetwork")
	}
	b.WriteString(workerdCarryModulesTS)
	b.WriteString(`
try {
  mkdirSync(outDir, { recursive: true });
  const result = await Bun.build({
    entrypoints: [join(import.meta.dir, 'entrypoint.ts')],
    outdir: outDir,
    target: 'browser',
    conditions: ['workerd', 'worker', 'browser'],
    format: 'esm',
    minify: true,
    sourcemap: 'linked',
    naming: { entry: 'main.js' },
    external: ['cloudflare:*', 'node:*', '*.wasm'],
    metafile: true,
`)
	if len(plugins) > 0 {
		fmt.Fprintf(&b, "    plugins: [%s],\n", strings.Join(plugins, ", "))
	}
	b.WriteString(`  });
  if (!result.success) {
    for (const log of result.logs) console.error(log);
    process.exit(1);
  }
`)
	if len(in.PostgresURLs) > 0 {
		b.WriteString("  requirePostgresNetwork('the bundle');\n")
	}
	b.WriteString(`  carryModules('the bundle', result.metafile, ` + workerdModulesTS(in.modules()) + `, outDir);
  if (!existsSync(join(outDir, 'main.js'))) {
    throw new Error('bundle produced no main.js in ' + outDir);
  }
  if (checkOnly) {
    const files = readdirSync(outDir).sort();
    console.log('workerd bundle check ok:', files.join(', '));
  }
} finally {
  if (checkOnly) rmSync(outDir, { recursive: true, force: true });
}
`)
	return b.String(), nil
}

func renderWorkerdDockerfile(in WorkerdInput, mode string, port, clusterPort int) string {
	var b strings.Builder
	b.WriteString("# Code generated by superschematic. DO NOT EDIT.\n")
	fmt.Fprintf(&b, "# Self-hosted workerd runtime image for stack %s environment %s (%s mode, #1086).\n", in.Stack, in.Environment, mode)
	b.WriteString("# Multi-arch (linux/amd64, linux/arm64) with zero Rust or Bun toolchain in the final image.\n")
	fmt.Fprintf(&b, "FROM %s\n\n", WorkerdImage)
	// The whole command: a container's arguments are options after it, as a
	// cluster's --cluster-addr is (extensions/workerd's Deployment).
	config, dataDir := "wrangler.jsonc", workerdconfig.ImageDataDir
	command := []string{"workerd", "serve", "--experimental", "/app/wrangler.jsonc", "--data-dir", dataDir, "--socket-addr", fmt.Sprintf("http=*:%d", port)}
	if len(in.PostgresURLs) > 0 {
		config, dataDir = "workerd.capnp", workerdconfig.ImageIsolateDataDir
		command = []string{"workerd", "serve", "--experimental", "/app/workerd.capnp"}
	}
	b.WriteString("WORKDIR /app\n")
	fmt.Fprintf(&b, "COPY %s /app/%s\n", config, config)
	b.WriteString("COPY dist/ /app/dist/\n")
	if in.Site != nil {
		b.WriteString("COPY assets/ /app/assets/\n")
	}
	if len(in.PostgresURLs) > 0 {
		b.WriteString(workerdDataDirs(append([]string{""}, workerdconfig.ComposedDataDirs()...)))
	}
	fmt.Fprintf(&b, "\nVOLUME [%q]\n", dataDir)
	fmt.Fprintf(&b, "EXPOSE %d\n", port)
	if mode == "cluster" {
		fmt.Fprintf(&b, "EXPOSE %d\n", clusterPort)
	}
	quoted := make([]string, len(command))
	for i, arg := range command {
		quoted[i] = strconv.Quote(arg)
	}
	fmt.Fprintf(&b, "\nENTRYPOINT [%s]\n", strings.Join(quoted, ", "))
	return b.String()
}

// workerdDataDirs are the lines that make the directories of an image's disk
// services, which a workerd.capnp names under data/.
func workerdDataDirs(dirs []string) string {
	var b strings.Builder
	b.WriteString("\n# workerd makes no directory of its disk services. Each is a copy of the base\n")
	b.WriteString("# image's own data directory, which is empty and its user's.\n")
	for _, dir := range dirs {
		fmt.Fprintf(&b, "COPY --from=%s --chown=%d:%d %s/ %s/\n", WorkerdImage, workerdconfig.ImageUser, workerdconfig.ImageUser, workerdconfig.ImageDataDir, path.Join(workerdconfig.ImageIsolateDataDir, dir))
	}
	return b.String()
}

func workerdSlug(s string) string {
	var b strings.Builder
	for i, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			if i > 0 && s[i-1] != '-' && s[i-1] != '_' {
				b.WriteByte('-')
			}
			b.WriteRune(r - 'A' + 'a')
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
