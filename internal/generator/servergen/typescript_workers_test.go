package servergen_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// tsWorkersStack is the fixture's stack whose Edge environment places
// ts-pricing's server on stacktest's fake bundle platform, whose artifact
// is a bundle as Cloudflare Workers' is (D64), and whose Local runs it on
// Bun.
const tsWorkersStack = "ts-workers-stack"

// tsWorkersGenerated lists the files of ts-pricing's package the build of
// ts-workers-stack writes, by their path under tsGoldenRoot.
func tsWorkersGenerated(repoRoot string) map[string]string {
	files := map[string]string{}
	dir := servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), tsWorkersStack, "ts-pricing")
	for _, file := range []string{
		servergen.TypeScriptMainFile, servergen.TypeScriptPackageFile, servergen.TypeScriptConfigFile,
		servergen.TypeScriptFetchFile, servergen.TypeScriptBundleFile, servergen.TypeScriptWorkersTypesFile,
	} {
		files[filepath.Join("server", tsWorkersStack, "ts-pricing", file)] = filepath.Join(dir, file)
	}
	return files
}

// TestTypeScriptWorkersEntrypointGolden: a TypeScript server that some
// environment places on a platform whose artifact is a bundle gets
// fetch.ts, its Workers entrypoint, bundle.ts, which bundles it for
// workerd, and workers.d.ts beside main.ts, which stack dev still runs, and
// its tsconfig.json type-checks fetch.ts too (D64). ts-pricing's fetch.ts
// reads its config from the Worker's bindings when the version loads,
// awaits its secrets per isolate, and verifies its callers against its
// callers field. The same server in ts-stack, which places it nowhere but
// on Bun, gets none of them. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestTypeScriptWorkersEntrypointGolden -update
func TestTypeScriptWorkersEntrypointGolden(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptFixture(t)
	f.build(t, repoRoot, tsFakePaths(repoRoot), "ts-pricing", tsWorkersStack, "ts-stack")
	compareGoldens(t, tsGoldenRoot, tsWorkersGenerated(repoRoot))

	plain := servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), "ts-stack", "ts-pricing")
	for _, file := range []string{servergen.TypeScriptFetchFile, servergen.TypeScriptBundleFile, servergen.TypeScriptWorkersTypesFile} {
		if _, err := os.Stat(filepath.Join(plain, file)); err == nil {
			t.Errorf("ts-stack's ts-pricing, on Bun alone, has %s", file)
		}
	}
	config, err := os.ReadFile(filepath.Join(plain, servergen.TypeScriptConfigFile))
	if err != nil || strings.Contains(string(config), "fetch.ts") {
		t.Errorf("ts-stack's ts-pricing type-checks fetch.ts: %v\n%s", err, config)
	}
}

// TestTypeScriptWorkersRefusals checks planning of Workers entrypoints: plain,
// D1, Hyperdrive, identity over Hyperdrive, identity over D1 (D92, #670), and
// deriver refusal on Workers.
func TestTypeScriptWorkersRefusals(t *testing.T) {
	input := func(edit func(*tsrestgen.APIOutput, *envgen.ConfigOutput)) servergen.TypeScriptInput {
		output := &tsrestgen.APIOutput{
			SchemaName:   "shop-api",
			PackageName:  "@schemas/shop-api-api",
			HasEnvConfig: true,
			Jobs:         []tsrestgen.JobInfo{{Name: "Reindex", Method: "reindex"}},
			Derivers:     []tsrestgen.DeriverInfo{{Name: "FillStats", Member: "fillStats"}},
		}
		config := &envgen.ConfigOutput{SchemaName: "shop-api"}
		edit(output, config)
		return servergen.TypeScriptInput{
			Stack:   "edge-stack",
			Server:  "shop-api",
			Dir:     t.TempDir(),
			Workers: true,
			APIs: []servergen.TypeScriptAPIInput{{
				Output:         output,
				Routes:         &apigen.APIOutput{SchemaName: "shop-api"},
				Config:         config,
				Implementation: servergen.TypeScriptImplementation{Package: "@schemas/shop-api-implementation"},
			}},
		}
	}
	none := func(*tsrestgen.APIOutput, *envgen.ConfigOutput) {}
	if s, err := servergen.PlanTypeScript(input(none)); err != nil || !s.Workers {
		t.Fatalf("a server on Workers = %+v, %v", s, err)
	}
	// A database that lists sqlite first, which a Worker reaches through
	// its D1 binding.
	sqliteDB := func(o *tsrestgen.APIOutput, c *envgen.ConfigOutput) {
		o.Deps.Database = "shop-db"
		o.Deps.Dialect = "sqlite"
		c.Derived = []envgen.DerivedField{{Key: "SHOP_DB_DATABASE", Kind: ir.EdgeSQL, Service: "shop-db"}}
	}
	if s, err := servergen.PlanTypeScript(input(sqliteDB)); err != nil || len(s.SQLiteDatabases()) != 1 || s.NodeCompat() {
		t.Fatalf("a server on Workers over a D1 database = %+v, %v", s, err)
	}
	// A database that lists postgres first, which a Worker reaches through
	// its Hyperdrive binding, with Node's modules (D92).
	postgresDB := func(o *tsrestgen.APIOutput, c *envgen.ConfigOutput) {
		o.Deps.Database = "shop-db"
		c.Derived = []envgen.DerivedField{{Key: "SHOP_DB_DATABASE", Kind: ir.EdgeSQL, Service: "shop-db"}}
	}
	if s, err := servergen.PlanTypeScript(input(postgresDB)); err != nil || len(s.PostgresDatabases()) != 1 || !s.NodeCompat() {
		t.Fatalf("a server on Workers over a Postgres database = %+v, %v", s, err)
	}
	// An API over the user model in a Postgres database runs its identity
	// store on the Hyperdrive pool, hashing with the runtime's portable
	// argon2id (D92).
	identity := func(o *tsrestgen.APIOutput, c *envgen.ConfigOutput) {
		postgresDB(o, c)
		o.Identity = &tsrestgen.IdentityInfo{AuthDB: "shop-db", DescriptorModule: "@schemas/shop-db-types/identity"}
	}
	if s, err := servergen.PlanTypeScript(input(identity)); err != nil || !s.Identity() || !s.NodeCompat() || s.PostgresDatabases()[0].Store == "" || !slices.Equal(s.WorkersIdentityStoreImports(), []string{"postgresIdentityStore"}) {
		t.Fatalf("a server on Workers over the user model in a Postgres database = %+v, %v", s, err)
	}
	// An API over the user model in a sqlite-first database runs its
	// identity store on D1 with d1IdentityStore, with Node's modules for
	// node:crypto and node:net (D92, #670).
	d1Identity := func(o *tsrestgen.APIOutput, c *envgen.ConfigOutput) {
		sqliteDB(o, c)
		o.Identity = &tsrestgen.IdentityInfo{AuthDB: "shop-db", DescriptorModule: "@schemas/shop-db-types/identity"}
	}
	if s, err := servergen.PlanTypeScript(input(d1Identity)); err != nil || !s.Identity() || !s.NodeCompat() || len(s.SQLiteDatabases()) != 1 || s.SQLiteDatabases()[0].Store == "" || !slices.Equal(s.WorkersIdentityStoreImports(), []string{"d1IdentityStore"}) || !slices.Equal(s.IdentityStoreImports(), []string{"sqlDatabaseIdentityStore"}) {
		t.Fatalf("a server on Workers over the user model in a D1 database = %+v, %v", s, err)
	}
	// A deriver still cannot run on Workers.
	in := input(none)
	in.Deriver = &servergen.DeriverInput{Name: "FillStats"}
	if _, err := servergen.PlanTypeScript(in); err == nil || !strings.Contains(err.Error(), "a Workers entrypoint is built for a server, a job or a worker alone") {
		t.Fatalf("PlanTypeScript(deriver on Workers) = %v, want Workers refusal", err)
	}
	// A @tableOperation merge route over a sqlite-first database is allowed on
	// Bun (openSqlite runs interactive transactions) and refused on Cloudflare
	// Workers (D1 has no interactive transactions, D147, D182, #611).
	sqliteMerge := func(o *tsrestgen.APIOutput, c *envgen.ConfigOutput) {
		sqliteDB(o, c)
		o.Deps.DatabaseTypesPackage = "@schemas/shop-db-types"
		o.Deps.ORM = "ShopDbOrm"
		o.Endpoints = []tsrestgen.EndpointInfo{{
			Name:  "mergeLabel",
			Table: &tsrestgen.TableRoute{Kind: ir.TableOperationMerge, Type: "Label", Repository: "label", Key: "id"},
		}}
	}
	if _, err := servergen.PlanTypeScript(input(sqliteMerge)); err == nil || !strings.Contains(err.Error(), "D1 has no interactive transactions so mergeInto is refused") {
		t.Fatalf("PlanTypeScript(SQLite merge route on Workers) = %v, want D1 merge refusal", err)
	}
	bunMerge := input(sqliteMerge)
	bunMerge.Workers = false
	if s, err := servergen.PlanTypeScript(bunMerge); err != nil || s.Workers {
		t.Fatalf("PlanTypeScript(SQLite merge route on Bun) = %+v, %v, want allowed", s, err)
	}
}

// TestTypeScriptWorkersD1IdentityWiring checks that a Workers server whose
// authDb lists sqlite first emits d1IdentityStore in fetch.ts, keeps
// sqlDatabaseIdentityStore in main.ts for local Bun runs, and enables
// nodeModules in bundle.ts for the identity runtime's node: imports (D92, #670).
func TestTypeScriptWorkersD1IdentityWiring(t *testing.T) {
	in := servergen.TypeScriptInput{
		Stack:   "edge-stack",
		Server:  "shop-api",
		Dir:     t.TempDir(),
		Workers: true,
		APIs: []servergen.TypeScriptAPIInput{{
			Output: &tsrestgen.APIOutput{
				SchemaName:   "shop-api",
				PackageName:  "@schemas/shop-api-api",
				HasEnvConfig: true,
				Deps:         tsrestgen.DepsInfo{Database: "shop-db", Dialect: "sqlite"},
				Identity:     &tsrestgen.IdentityInfo{AuthDB: "shop-db", DescriptorModule: "@schemas/shop-db-types/identity"},
			},
			Routes: &apigen.APIOutput{SchemaName: "shop-api"},
			Config: &envgen.ConfigOutput{
				SchemaName: "shop-api",
				Derived:    []envgen.DerivedField{{Key: "SHOP_DB_DATABASE", Kind: ir.EdgeSQL, Service: "shop-db", From: "authDb", Dialect: "sqlite"}},
			},
			Implementation: servergen.TypeScriptImplementation{Package: "@schemas/shop-api-implementation"},
		}},
	}
	s, err := servergen.PlanTypeScript(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
		t.Fatal(err)
	}
	fetch, err := os.ReadFile(filepath.Join(in.Dir, servergen.TypeScriptFetchFile))
	if err != nil {
		t.Fatal(err)
	}
	db := s.SQLiteDatabases()[0]
	for _, want := range []string{
		"import { parseIdentityConfigJSON, d1IdentityStore, type IdentityConfig } from '@superschematic/http-runtime/identity';",
		"import { identityDescriptor as " + db.Descriptor + " } from '@schemas/shop-db-types/identity';",
		"const " + db.Var + " = d1Database('SHOP_DB_DATABASE', shopApiConfig.SHOP_DB_DATABASE);",
		"const " + db.Store + " = d1IdentityStore(" + db.Var + ", " + db.Descriptor + ");",
		"shopApiApi.identityService({ store: " + db.Store + ", config: identityConfig('SHOP_API_IDENTITY', values) })",
	} {
		if !strings.Contains(string(fetch), want) {
			t.Errorf("fetch.ts does not hold %q:\n%s", want, fetch)
		}
	}
	for _, forbid := range []string{"postgresIdentityStore", "hyperdrivePool", "workersPostgresPool", "withHyperdrive", "from 'pg'"} {
		if strings.Contains(string(fetch), forbid) {
			t.Errorf("D1 identity fetch.ts unexpectedly contains %q:\n%s", forbid, fetch)
		}
	}
	mainFile, err := os.ReadFile(filepath.Join(in.Dir, servergen.TypeScriptMainFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mainFile), "sqlDatabaseIdentityStore(") || strings.Contains(string(mainFile), "d1IdentityStore") {
		t.Errorf("main.ts should still wire sqlDatabaseIdentityStore for Bun:\n%s", mainFile)
	}
	bundleFile, err := os.ReadFile(filepath.Join(in.Dir, servergen.TypeScriptBundleFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"import { builtinModules } from 'node:module';",
		"const nodeModules: BunPlugin =",
		"plugins: [nodeModules",
	} {
		if !strings.Contains(string(bundleFile), want) {
			t.Errorf("bundle.ts for D1 identity Worker missing %q:\n%s", want, bundleFile)
		}
	}
}

// TestTypeScriptWorkersEntrypointWiring plans a server on Workers whose
// API a site calls, whose operations need an end user and a calling
// service, which registers a route by hand, calls another API, lists a
// bucket and reads a secret: its fetch.ts loads the API's config on the
// isolate's first request, not when the version loads, since a Secrets
// Store secret is read only within a request, with the secret awaited
// beside the string bindings; reads the CORS field from them; builds the
// callee's client with fetch through the service binding its endpoint
// names, and the bucket over its R2 binding; mounts the router with its
// authenticator, its service authenticator and its manual routes; and
// answers CORS before the app, with the client's address (D64).
func TestTypeScriptWorkersEntrypointWiring(t *testing.T) {
	in := servergen.TypeScriptInput{
		Stack:   "edge-stack",
		Server:  "shop-api",
		Dir:     t.TempDir(),
		Workers: true,
		APIs: []servergen.TypeScriptAPIInput{{
			Output: &tsrestgen.APIOutput{
				SchemaName:        "shop-api",
				PackageName:       "@schemas/shop-api-api",
				HasEnvConfig:      true,
				HasServiceCallers: true,
				Endpoints:         []tsrestgen.EndpointInfo{{Name: "getCart", RequiresAuth: true}},
				ManualEndpoints:   []tsrestgen.EndpointInfo{{Name: "exportCart"}},
				Deps: tsrestgen.DepsInfo{
					Calls: []tsrestgen.DepsCall{{
						Service: "shop-pricing", Field: "pricing", Package: "@schemas/shop-pricing-sdk", Client: "ShopPricingSDK",
					}},
					Buckets: []tsrestgen.DepsBucket{{Service: "shop-media", Field: "media"}},
				},
			},
			Routes: &apigen.APIOutput{SchemaName: "shop-api"},
			Config: &envgen.ConfigOutput{
				SchemaName:   "shop-api",
				CallersField: ir.CallersField("shop-api"),
				Fields:       []envgen.ConfigField{{Key: "STRIPE_KEY", Secret: true}, {Key: "LOG_LEVEL"}},
				Derived: []envgen.DerivedField{
					{Key: "SHOP_PRICING_SERVICE", Kind: ir.EdgeHTTP, Service: "shop-pricing"},
					{Key: "SHOP_MEDIA_BUCKET", Kind: ir.EdgeBucket, Service: "shop-media"},
				},
			},
			Implementation: servergen.TypeScriptImplementation{Package: "@schemas/shop-api-implementation"},
			CORS:           true,
		}},
	}
	s, err := servergen.PlanTypeScript(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
		t.Fatal(err)
	}
	fetch, err := os.ReadFile(filepath.Join(in.Dir, servergen.TypeScriptFetchFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"import { binding, perIsolate, requestIP, serviceFetch, stackEnvOf, stackEnvWithSecrets, workerdServiceCredential, workerdServiceKeys } from '@superschematic/http-runtime/workers';",
		"import { openR2Bucket } from '@superschematic/http-runtime/r2';",
		"// shop-api's config holds Secret<T> fields, which a Worker reads only within\n// a request, so the isolate's first request loads it.",
		"const values = await stackEnvWithSecrets(env, ['STRIPE_KEY'], ['STRIPE_KEY']);",
		"const shopApiConfig = configure('shop-api', () => shopApiApi.loadEnvConfig(values));",
		"const shopApiOrigins = configure('shop-api', () => loadCors('SHOP_API_CORS', values));",
		"const shopPricingClient = newShopPricingClient(shopApiConfig.SHOP_PRICING_SERVICE);",
		"const shopMediaBucket = openR2Bucket(binding(env, bindingName('SHOP_MEDIA_BUCKET', shopApiConfig.SHOP_MEDIA_BUCKET.binding), 'r2'), shopApiConfig.SHOP_MEDIA_BUCKET);",
		"media: shopMediaBucket,",
		"fetch: telemetry.traced(serviceFetch(binding(env, bindingName('SHOP_PRICING_SERVICE', endpoint.binding?.name), 'service'))),",
		"const shopApiAuthenticate = await construct('shop-api', 'authenticator', () => shopApiImpl.authenticate(shopApiDeps));",
		"const shopApiManualRoutes = await construct('shop-api', 'manual routes', () => shopApiImpl.createManualRoutes(shopApiDeps));",
		"authenticate: shopApiAuthenticate, authenticateService: serviceAuthenticator(shopApiConfig.SHOP_API_CALLERS, workerdServiceKeys(env)), manualRoutes: shopApiManualRoutes",
		"const dispatch: Handle = (request, ctx) =>",
		"waitUntil: (promise: Promise<unknown>) => ctx.waitUntil(promise)",
		"return corsHandler(",
		"const server = perIsolate(build);",
	} {
		if !strings.Contains(string(fetch), want) {
			t.Errorf("fetch.ts does not hold %q:\n%s", want, fetch)
		}
	}
	if strings.Contains(string(fetch), "loadEnvConfig(stackEnvOf(env))") {
		t.Errorf("fetch.ts loads a config with a Secret<T> field when the version loads:\n%s", fetch)
	}
}

// TestTypeScriptWorkersEntrypointCompilesAndBundles: ts-pricing's package
// on Workers installs in the output root's workspace with its
// implementation; fetch.ts type-checks against the HTTP runtime's ./workers
// entry and workers.d.ts; bun bundle.ts writes main.js, its source map and
// superscalar's WebAssembly module, the same bytes into two directories of
// different depths, which the bundle's digest needs; and --check passes. A
// fetch.ts that imports node:fs, which Bun's browser target would swap
// for an empty module, fails both (D64).
func TestTypeScriptWorkersEntrypointCompilesAndBundles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	if _, err := os.Stat(filepath.Join(paths.ScalarTypeScript, "dist", "workerd", "superscalar_wasm_bg.wasm")); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("superscalar's workerd build is not built (scripts/superscalar-dep.sh builds it): %v", err))
	}
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := loadTypeScriptFixture(t)
	f.build(t, repoRoot, paths, "ts-cache", "ts-pricing", tsWorkersStack)
	out := filepath.Join(repoRoot, "schemas", "dist")
	impl := naming.Default().TypeScriptImplementationDir(repoRoot, "ts-pricing")
	if err := os.WriteFile(filepath.Join(impl, "index.ts"), []byte(tsPricingImplementation), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s in %s: %v\n%s", name, strings.Join(args, " "), dir, err, output)
		}
		return string(output)
	}
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	pkg := servergen.ServerDir(out, tsWorkersStack, "ts-pricing")
	run(pkg, filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc"), "--noEmit", "-p", "tsconfig.json")

	first, second := t.TempDir(), filepath.Join(t.TempDir(), "a", "b")
	run(pkg, bun, "bundle.ts", first)
	run(pkg, bun, "bundle.ts", second)
	for _, file := range []string{"main.js", "main.js.map", "superscalar_wasm_bg.wasm"} {
		a, err := os.ReadFile(filepath.Join(first, file))
		if err != nil {
			t.Fatalf("the bundle has no %s: %v", file, err)
		}
		b, err := os.ReadFile(filepath.Join(second, file))
		if err != nil || !bytes.Equal(a, b) {
			t.Errorf("%s differs between two bundles of the same code: %v", file, err)
		}
	}
	main, _ := os.ReadFile(filepath.Join(first, "main.js"))
	for _, want := range []string{`from"cloudflare:workers"`, `"./superscalar_wasm_bg.wasm"`, "//# sourceMappingURL=main.js.map"} {
		if !bytes.Contains(main, []byte(want)) {
			t.Errorf("main.js does not hold %s", want)
		}
	}
	// ts-pricing lists the memory store ts-cache, which a Worker holds
	// disabled: the bundle holds no Redis client (D75).
	for _, refused := range []string{"@redis/client", "node-redis", "openRedisMemoryStore"} {
		if bytes.Contains(main, []byte(refused)) {
			t.Errorf("main.js holds %s, the Redis client a Worker never reaches", refused)
		}
	}
	if output := run(pkg, bun, "bundle.ts", "--check"); !strings.Contains(output, "bundle (checked): main.js") {
		t.Errorf("bundle.ts --check printed %s", output)
	}

	fetch := filepath.Join(pkg, servergen.TypeScriptFetchFile)
	source, err := os.ReadFile(fetch)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fetch, append([]byte("import { readFileSync } from 'node:fs';\nconsole.log(readFileSync);\n"), source...), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"bundle.ts", "--check"}, {"bundle.ts", t.TempDir()}} {
		cmd := exec.Command(bun, args...)
		cmd.Dir = pkg
		output, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(output), "fetch.ts imports node:fs, which a Worker has only under nodejs_compat") {
			t.Errorf("bun %s over a node:fs import = %v:\n%s", strings.Join(args, " "), err, output)
		}
	}
}

// TestTypeScriptWorkersEntrypointCallsInProcess plans a server on Workers
// that serves shop-api and shop-pricing, with shop-api calling both
// shop-pricing and shop-quotes, another server's: the call to shop-pricing
// stays in process, its client's fetch handing each request to the
// server's own app, which the build sets once it has mounted every router;
// the call to shop-quotes goes through the service binding its endpoint
// names (D64, section 18.2). A server whose every call stays in process
// imports neither the binding lookup nor the service binding's transport.
func TestTypeScriptWorkersEntrypointCallsInProcess(t *testing.T) {
	plan := func(callees ...string) string {
		t.Helper()
		var calls []tsrestgen.DepsCall
		var derived []envgen.DerivedField
		for _, callee := range callees {
			calls = append(calls, tsrestgen.DepsCall{Service: callee, Field: strings.TrimPrefix(callee, "shop-"), Package: "@schemas/" + callee + "-sdk", Client: "SDK"})
			derived = append(derived, envgen.DerivedField{Key: strings.ToUpper(strings.ReplaceAll(callee, "-", "_")) + "_SERVICE", Kind: ir.EdgeHTTP, Service: callee})
		}
		api := func(name string, calls []tsrestgen.DepsCall, derived []envgen.DerivedField) servergen.TypeScriptAPIInput {
			return servergen.TypeScriptAPIInput{
				Output: &tsrestgen.APIOutput{
					SchemaName: name, PackageName: "@schemas/" + name + "-api", HasEnvConfig: len(calls) > 0,
					Deps: tsrestgen.DepsInfo{Calls: calls},
				},
				Routes:         &apigen.APIOutput{SchemaName: name},
				Config:         &envgen.ConfigOutput{SchemaName: name, Derived: derived},
				Implementation: servergen.TypeScriptImplementation{Package: "@schemas/" + name + "-implementation"},
			}
		}
		in := servergen.TypeScriptInput{
			Stack: "edge-stack", Server: "edge", Dir: t.TempDir(), Workers: true,
			APIs: []servergen.TypeScriptAPIInput{api("shop-api", calls, derived), api("shop-pricing", nil, nil)},
		}
		s, err := servergen.PlanTypeScript(in)
		if err != nil {
			t.Fatal(err)
		}
		if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
			t.Fatal(err)
		}
		fetch, err := os.ReadFile(filepath.Join(in.Dir, servergen.TypeScriptFetchFile))
		if err != nil {
			t.Fatal(err)
		}
		return string(fetch)
	}

	fetch := plan("shop-pricing", "shop-quotes")
	for _, want := range []string{
		"import { binding, perIsolate, requestIP, serviceFetch, stackEnvOf, workerdServiceCredential } from '@superschematic/http-runtime/workers';",
		"let self: Handle | undefined;",
		"  app.onError(errorHandler(undefined, { logger }));\n  const dispatch: Handle = (request, ctx) =>",
		"  self = request => dispatch(request);\n",
		"const inProcess = (async (input: RequestInfo | URL, init?: RequestInit) => {",
		"    baseUrl: endpoint.url,\n    fetch: telemetry.traced(inProcess),\n",
		"    fetch: telemetry.traced(serviceFetch(binding(env, bindingName('SHOP_QUOTES_SERVICE', endpoint.binding?.name), 'service'))),",
		"function bindingName(field: string, name: string | undefined): string {",
	} {
		if !strings.Contains(fetch, want) {
			t.Errorf("fetch.ts does not hold %q:\n%s", want, fetch)
		}
	}
	if strings.Contains(fetch, "bindingName('SHOP_PRICING_SERVICE'") {
		t.Errorf("fetch.ts reaches shop-pricing, which it serves, through a binding:\n%s", fetch)
	}

	alone := plan("shop-pricing")
	for _, unwanted := range []string{"serviceFetch", "binding,", "function bindingName"} {
		if strings.Contains(alone, unwanted) {
			t.Errorf("fetch.ts whose every call stays in process holds %q:\n%s", unwanted, alone)
		}
	}
	if !strings.Contains(alone, "fetch: telemetry.traced(inProcess),") {
		t.Errorf("fetch.ts does not call shop-pricing in process:\n%s", alone)
	}
}

// tsTillStack is the fixture's stack whose server tsTillServer serves
// tsCheckout and ts-pricing on stacktest's fake bundle platform, as
// Cloudflare Workers (D64): tsCheckout calls ts-pricing, whose quotes admit
// only calling services, so the call stays in process and carries the
// server's loopback credential (docs/stack-model.md, sections 9.9 and
// 18.2).
const (
	tsTillStack  = "ts-till-stack"
	tsTillServer = "Till"
	tsCheckout   = "ts-checkout"
)

// tsCheckoutImplementation answers a checkout with ts-pricing's quote,
// which it asks for with the client in its Deps.
const tsCheckoutImplementation = `import type { Constructor } from '@schemas/ts-checkout-api';

export const create: Constructor = deps => ({
  checkouts: {
    async getCheckout({ sku }, ctx) {
      const quote = await deps.tsPricing.quotes.getQuote(sku, { forward: ctx });
      return { sku, cents: quote.cents };
    },
  },
});
`

// TestTypeScriptWorkersCallAnAPIItServesWithItsLoopbackKey: Till, on
// Workers, serves ts-checkout and ts-pricing, whose quotes admit only
// calling services. Its fetch.ts generates the loopback key within the
// isolate's build, as main.ts does, and the client of ts-pricing, which
// stays in process, sends its credential when the endpoint carries none:
// the transport is the isolate's own app, so the token never leaves it,
// whatever host the endpoint names. ts-pricing's router accepts the key
// beside its callers field. The package type-checks and its bundle passes
// bundle.ts --check, and under workerd a checkout reaches the quote while
// a quote asked for from outside with no credential, or with a token
// Till's key did not sign, is 401 (D64, D37 amended; docs/stack-model.md,
// sections 9.9 and 18.2).
func TestTypeScriptWorkersCallAnAPIItServesWithItsLoopbackKey(t *testing.T) {
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths := tsFakePaths(repoRoot)
	if !testing.Short() {
		paths = testpaths.Local(t)
	}
	f := loadTypeScriptFixture(t)
	f.build(t, repoRoot, paths, "ts-cache", "ts-pricing", tsCheckout, tsTillStack)
	out := filepath.Join(repoRoot, "schemas", "dist")
	pkg := servergen.ServerDir(out, tsTillStack, tsTillServer)
	fetch, err := os.ReadFile(filepath.Join(pkg, servergen.TypeScriptFetchFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"loopbackServiceAuth, type Loopback",
		"  const loopback = await loopbackServiceAuth('Till', ['ts-checkout', 'ts-pricing']);\n",
		"const tsPricingClient = newTsPricingClient(tsCheckoutConfig.TS_PRICING_SERVICE, loopback);",
		"function newTsPricingClient(endpoint: Service, loopback: Loopback): tsPricingSdk.TsPricingSDK {",
		"    fetch: telemetry.traced(inProcess),\n    serviceCredential: serviceCredentialFor(endpoint.credential) ?? loopback.credential,\n",
		"authenticateService: serviceAuthenticator(loopback.accept(tsPricingConfig.TS_PRICING_CALLERS), workerdServiceKeys(env))",
	} {
		if !strings.Contains(string(fetch), want) {
			t.Errorf("fetch.ts does not hold %q:\n%s", want, fetch)
		}
	}
	if strings.Index(string(fetch), "const loopback =") > strings.Index(string(fetch), "const tsPricingClient =") {
		t.Errorf("fetch.ts builds the client before the loopback key:\n%s", fetch)
	}
	if testing.Short() {
		return
	}

	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	installTypeScriptRuntime(t, bun, paths)
	if _, err := os.Stat(filepath.Join(paths.ScalarTypeScript, "dist", "workerd", "superscalar_wasm_bg.wasm")); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("superscalar's workerd build is not built (scripts/superscalar-dep.sh builds it): %v", err))
	}
	names := naming.Default()
	for service, code := range map[string]string{"ts-pricing": tsPricingImplementation, tsCheckout: tsCheckoutImplementation} {
		if err := os.WriteFile(filepath.Join(names.TypeScriptImplementationDir(repoRoot, service), "index.ts"), []byte(code), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(dir, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s in %s: %v\n%s", name, strings.Join(args, " "), dir, err, output)
		}
		return string(output)
	}
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, dir := range []string{names.TypeScriptImplementationDir(repoRoot, tsCheckout), pkg} {
		run(dir, tsc, "--noEmit", "-p", "tsconfig.json")
	}
	if output := run(pkg, bun, "bundle.ts", "--check"); !strings.Contains(output, "bundle (checked): main.js") {
		t.Errorf("bundle.ts --check printed %s", output)
	}

	workerd := filepath.Join(paths.HTTPRuntimeTypeScript, "test", "workerd", "node_modules", ".bin", "workerd")
	if _, err := os.Stat(workerd); err != nil {
		testpaths.RequireOrSkipTS(t, "workerd is not installed: run bun install --frozen-lockfile in runtime/http/typescript/test/workerd")
		return
	}
	dir := t.TempDir()
	run(pkg, bun, "bundle.ts", dir)
	for _, file := range []string{"till.capnp", "tester.js"} {
		data, err := os.ReadFile(filepath.Join("testdata", "workerd", "till-loopback", file))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	output := run(dir, workerd, "test", "till.capnp")
	if testing.Verbose() {
		t.Logf("workerd test till.capnp:\n%s", output)
	}
	for _, want := range []string{
		"Till under workerd: the in-process call carried the loopback credential",
		`"msg":"quoted","stack":"ts-till-stack","server":"Till","api":"ts-pricing","sku":"tea","caller":"Till"}`,
	} {
		if !strings.Contains(output, want) {
			t.Errorf("workerd's output does not hold %s:\n%s", want, output)
		}
	}
}

// TestTypeScriptWorkersDirectPostgresWiring (#1084) checks that Postgres-backed
// Workers entrypoints (fetch.ts, scheduled.ts, drain.ts) import
// workersPostgresPool beside hyperdrivePool so self-hosted and local workerd
// can pass a direct Postgres URL (`<FIELD>_URL`) over TCP sockets without
// Hyperdrive, while still refusing Cloud SQL connector configs and D1 bindings.
func TestTypeScriptWorkersDirectPostgresWiring(t *testing.T) {
	baseAPI := func() servergen.TypeScriptAPIInput {
		return servergen.TypeScriptAPIInput{
			Output: &tsrestgen.APIOutput{
				SchemaName:   "ledger-api",
				PackageName:  "@schemas/ledger-api-api",
				HasEnvConfig: true,
				Deps:         tsrestgen.DepsInfo{Database: "ledger-db", DatabaseTypesPackage: "@schemas/ledger-db-types", Dialect: "postgres"},
				Jobs:         []tsrestgen.JobInfo{{Name: "Reconcile", Method: "reconcile"}},
				Workers: []tsrestgen.WorkerInfo{{
					Name:        "DrainSync",
					Method:      "drainSync",
					Queue:       "SyncRequested",
					Concurrency: 2,
				}},
			},
			Routes: &apigen.APIOutput{SchemaName: "ledger-api"},
			Config: &envgen.ConfigOutput{
				SchemaName: "ledger-api",
				Derived:    []envgen.DerivedField{{Key: "LEDGER_DB_DATABASE", Kind: ir.EdgeSQL, Service: "ledger-db", Dialect: "postgres"}},
			},
			Implementation: servergen.TypeScriptImplementation{Package: "@schemas/ledger-api-implementation"},
		}
	}

	cases := []struct {
		name string
		file string
		edit func(*servergen.TypeScriptInput)
	}{
		{name: "server", file: servergen.TypeScriptFetchFile, edit: func(*servergen.TypeScriptInput) {}},
		{name: "job", file: servergen.TypeScriptScheduledFile, edit: func(in *servergen.TypeScriptInput) {
			in.Job = &servergen.JobInput{Name: "Reconcile", TimeoutSeconds: 60}
		}},
		{name: "worker", file: servergen.TypeScriptDrainFile, edit: func(in *servergen.TypeScriptInput) {
			in.Worker = &servergen.WorkerInput{Name: "DrainSync", GraceSeconds: 5}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := servergen.TypeScriptInput{
				Stack:   "workerd-stack",
				Server:  "ledger-" + tc.name,
				Dir:     t.TempDir(),
				Workers: true,
				APIs:    []servergen.TypeScriptAPIInput{baseAPI()},
			}
			tc.edit(&in)
			s, err := servergen.PlanTypeScript(in)
			if err != nil {
				t.Fatalf("PlanTypeScript: %v", err)
			}
			if !s.NodeCompat() {
				t.Fatal("expected NodeCompat() for Postgres Workers entrypoint")
			}
			if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
				t.Fatalf("WriteTypeScript: %v", err)
			}
			content, err := os.ReadFile(filepath.Join(in.Dir, tc.file))
			if err != nil {
				t.Fatalf("ReadFile %s: %v", tc.file, err)
			}
			text := string(content)
			for _, want := range []string{
				"workersPostgresPool",
				"if ('hyperdrive' in db)",
				"if ('url' in db)",
				"return workersPostgresPool(db.url, options);",
				"through a Hyperdrive binding or a Postgres URL",
			} {
				if !strings.Contains(text, want) {
					t.Errorf("%s missing %q:\n%s", tc.file, want, text)
				}
			}
		})
	}
}
