package servergen_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// formulasWorkersGoldenRoot holds the files of the Formulas fixture's
// server on Workers (#1314), as the output root lays them out.
const formulasWorkersGoldenRoot = "testdata/golden/behaviors/typescript-formulas-workers"

// formulasWorkersLoadFixture loads the TypeScript Formulas fixture
// (loadFormulasServerFixture) with a second environment, Edge, on
// stacktest's fake target: it places fixture-formulas-api on the fake
// bundle platform, as Workers, and fixture-formulas-db on database, the
// fake SQLite platform, as D1, or the fake Postgres one, as Hyperdrive. The
// server's package then holds fetch.ts and bundle.ts beside main.ts.
func formulasWorkersLoadFixture(t *testing.T, database string, dialects ...any) fixture {
	t.Helper()
	f := loadFormulasServerFixture(t, dialects...)
	f.schemas[formulasServerStack].Types["Edge"] = &ir.TypeDef{
		Name: "Edge",
		Role: ir.RoleEmbeddedStruct,
		Environment: &ir.EnvironmentDecl{
			Target: "fake",
			Values: map[string]any{"project": "acme-lines-edge", "region": "us-east1"},
			Settings: []*ir.DeployableSettings{
				{
					Of:       ir.DeployableRef{Service: &ir.ServiceRef{Name: formulasServerAPI, Kind: ir.SchemaKindAPI}},
					Platform: stacktest.BundlePlatform,
				},
				{
					Of:       ir.DeployableRef{Service: &ir.ServiceRef{Name: formulasServerDB, Kind: ir.SchemaKindDB}},
					Platform: database,
				},
			},
		},
	}
	return f
}

// TestFormulasWorkersGolden (#1314): the TypeScript server of an API whose
// database gives a Formulas field its source, which an environment places
// on Workers, has a fetch.ts that makes the formula evaluator once for the
// isolate, from the engine its package's workerd entry imports, and opens
// the repositories with it, and a bundle.ts that carries the engine, the
// module superschematic_formulas_quickjs.wasm, beside superscalar's and
// the behaviors' core's. Its main.ts, the same server under Bun, is the
// one a stack with no such environment writes. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestFormulasWorkersGolden -update
func TestFormulasWorkersGolden(t *testing.T) {
	repoRoot := t.TempDir()
	f := formulasWorkersLoadFixture(t, stacktest.LitePlatform, "sqlite", "postgres")
	f.build(t, repoRoot, formulasServerFakePaths(repoRoot), formulasServerOrder...)
	dir := servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), formulasServerStack, formulasServerAPI)
	files := map[string]string{}
	for _, file := range []string{servergen.TypeScriptFetchFile, servergen.TypeScriptBundleFile, servergen.TypeScriptPackageFile} {
		files[filepath.Join("server", formulasServerStack, formulasServerAPI, file)] = filepath.Join(dir, file)
	}
	compareGoldens(t, formulasWorkersGoldenRoot, files)

	read := func(dir, file string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	fetch := read(dir, servergen.TypeScriptFetchFile)
	for _, want := range []string{
		"import { openFormulaEvaluator } from '@superschematic/formulas/workerd';",
		"import { stripTypeScriptTypes } from '@superschematic/http-runtime/formulas';",
		"const isolateFormulaEvaluator = perIsolate(() => openFormulaEvaluator({ stripTypes: stripTypeScriptTypes }));",
		"  const formulaEvaluator = await isolateFormulaEvaluator();",
		"{ formulas: formulaEvaluator, formulasCaller: { subject: 'fixture-formulas-api/Formulas' } }",
	} {
		if !strings.Contains(fetch, want) {
			t.Errorf("fetch.ts has no %s:\n%s", want, fetch)
		}
	}
	if strings.Contains(fetch, "@superschematic/formulas/node") {
		t.Errorf("fetch.ts imports the evaluator's node entry, which reads the engine from disk:\n%s", fetch)
	}
	bundle := read(dir, servergen.TypeScriptBundleFile)
	for _, want := range []string{
		"const FORMULAS_WASM = 'superschematic_formulas_quickjs.wasm';",
		"      } else if (basename(path) === FORMULAS_WASM && path.startsWith('.')) {\n        formulasWasm = resolve(dirname(importer), path);",
		"a Worker carries superscalar's, the behaviors' core's and the formula evaluator's alone",
		"  copyFileSync(formulasWasm, join(out, FORMULAS_WASM));",
		"![MAIN, SOURCE_MAP, WASM, RULES_WASM, FORMULAS_WASM].includes(file)",
		"a Worker's bundle is ${MAIN}, ${SOURCE_MAP}, ${WASM}, ${RULES_WASM} and ${FORMULAS_WASM}",
	} {
		if !strings.Contains(bundle, want) {
			t.Errorf("bundle.ts has no %s:\n%s", want, bundle)
		}
	}

	// main.ts, the server under Bun, is the one the stack writes with no
	// environment on Workers: the evaluator from disk, made as it starts.
	local := t.TempDir()
	plain := loadFormulasServerFixture(t, "sqlite", "postgres")
	plain.build(t, local, formulasServerFakePaths(local), formulasServerOrder...)
	localDir := servergen.ServerDir(filepath.Join(local, "schemas", "dist"), formulasServerStack, formulasServerAPI)
	if got, want := read(dir, servergen.TypeScriptMainFile), read(localDir, servergen.TypeScriptMainFile); got != want {
		t.Errorf("main.ts of the server an environment places on Workers differs from the one of a stack with none:\n%s\nwant:\n%s", got, want)
	}
	if _, err := os.Stat(filepath.Join(localDir, servergen.TypeScriptBundleFile)); err == nil {
		t.Errorf("the server of a stack with no environment on Workers has a bundle.ts")
	}
}

// formulasWorkersWorkerd is the runtime's pinned workerd.
func formulasWorkersWorkerd(t *testing.T) string {
	t.Helper()
	paths := testpaths.Local(t)
	if _, err := os.Stat(filepath.Join(paths.ScalarTypeScript, "dist", "workerd", "superscalar_wasm_bg.wasm")); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("superscalar's workerd build is not built (scripts/superscalar-dep.sh builds it): %v", err))
	}
	workerd := filepath.Join(paths.HTTPRuntimeTypeScript, "test", "workerd", "node_modules", ".bin", "workerd")
	if _, err := os.Stat(workerd); err != nil {
		testpaths.RequireOrSkipTS(t, "workerd is not installed: run bun install --frozen-lockfile in runtime/http/typescript/test/workerd")
	}
	return workerd
}

// formulasWorkersBundle writes the Workers bundle of the package pkg into
// dir and checks what it holds: main.js, its source map and three
// WebAssembly modules, the evaluator's engine the package's own file.
func formulasWorkersBundle(t *testing.T, built formulasWorkersBuilt, pkg, dir string) {
	t.Helper()
	bundle := exec.Command(built.bun, servergen.TypeScriptBundleFile, dir)
	bundle.Dir = pkg
	if output, err := bundle.CombinedOutput(); err != nil {
		t.Fatalf("bun bundle.ts in %s: %v\n%s", pkg, err, output)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, entry := range entries {
		files = append(files, entry.Name())
	}
	engine := "superschematic_formulas_quickjs.wasm"
	if want := []string{"main.js", "main.js.map", "superscalar_wasm_bg.wasm", engine, "superschematic_rules_wasm.wasm"}; !slices.Equal(files, want) {
		t.Errorf("the bundle of %s holds %v, want %v", pkg, files, want)
	}
	carried, err := os.ReadFile(filepath.Join(dir, engine))
	if err != nil {
		t.Fatal(err)
	}
	shipped, err := os.ReadFile(filepath.Join(built.paths.FormulasTypeScript, "engine", "quickjs.wasm"))
	if err != nil || !bytes.Equal(carried, shipped) {
		t.Errorf("the bundle's %s is not the evaluator's package's engine/quickjs.wasm (%v)", engine, err)
	}
}

// formulasWorkersCopy copies each file of files, by its name in dir.
func formulasWorkersCopy(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// formulasWorkersServe serves dir's workerd configuration config on a free
// port and waits for the server's /healthz.
func formulasWorkersServe(t *testing.T, workerd, dir, config string) *started {
	t.Helper()
	port := freePort(t)
	out := &syncBuilder{}
	cmd := exec.Command(workerd, "serve", "--experimental", "--socket-addr=http=127.0.0.1:"+port, config)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &started{cmd: cmd, base: "http://127.0.0.1:" + port, out: out}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, err := http.Get(s.base + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return s
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the Worker in %s did not answer /healthz: %v\n%s", dir, err, out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestFormulasWorkersServerSettlesOnD1 (#1314): the generated TypeScript
// server's Workers bundle, under the runtime's pinned workerd on workerd's
// own D1 (testdata/workerd/formulas/d1.capnp), settles a line's sources
// with the engine the bundle carries: a create and an update answer with
// the computed values, as formulasServerServes says the server under Bun
// does.
func TestFormulasWorkersServerSettlesOnD1(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	workerd := formulasWorkersWorkerd(t)
	built := formulasWorkersBuild(t, formulasWorkersLoadFixture(t, stacktest.LitePlatform, "sqlite", "postgres"))
	dir := t.TempDir()
	formulasWorkersBundle(t, built, built.server, dir)
	formulasWorkersCopy(t, dir, map[string]string{
		"d1.capnp":   filepath.Join("testdata", "workerd", "formulas", "d1.capnp"),
		"tables.js":  filepath.Join("testdata", "workerd", "formulas", "tables.js"),
		"create.sql": filepath.Join(generator.SQLDir(built.out, formulasServerDB), "sqlite", "create.sql"),
	})
	if err := os.Mkdir(filepath.Join(dir, "d1"), 0o755); err != nil {
		t.Fatal(err)
	}
	apply := exec.Command(workerd, "test", "--experimental", "d1.capnp")
	apply.Dir = dir
	if output, err := apply.CombinedOutput(); err != nil {
		t.Fatalf("workerd test d1.capnp: %v\n%s", err, output)
	}
	formulasWorkersSettles(t, formulasWorkersServe(t, workerd, dir, "d1.capnp"))
}

// TestFormulasWorkersServerSettlesOnPostgres (#1314): the same bundle's
// server over Postgres through workerd's hyperdrive binding, each settle in
// the write's transaction (testdata/workerd/formulas/hyperdrive.capnp). It
// runs with SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL set, and makes a
// database of its own there.
func TestFormulasWorkersServerSettlesOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	dsn := os.Getenv(queueDatabaseVariable)
	if dsn == "" {
		t.Skipf("set %s to run the Formulas Worker against Postgres", queueDatabaseVariable)
	}
	address, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	workerd := formulasWorkersWorkerd(t)
	built := formulasWorkersBuild(t, formulasWorkersLoadFixture(t, stacktest.SQLPlatform, "postgres"))

	// The script sits in the server's package, which depends on pg.
	script := filepath.Join(built.server, "formulas-sql.ts")
	if err := os.WriteFile(script, []byte(sqlScript), 0o644); err != nil {
		t.Fatal(err)
	}
	query := func(target, text string) error {
		cmd := exec.Command(built.bun, script, target, text)
		cmd.Dir = built.server
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("query %.60q: %w\n%s", text, err, output)
		}
		return nil
	}
	database := fmt.Sprintf("formulas_workers_%d", time.Now().UnixNano())
	if err := query(dsn, "CREATE DATABASE "+database); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := query(dsn, "DROP DATABASE IF EXISTS "+database+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	ddl, err := os.ReadFile(filepath.Join(generator.SQLDir(built.out, formulasServerDB), "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	lines := *address
	lines.Path = "/" + database
	if err := query(lines.String(), string(pgtest.CreateSQL(ddl))); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	formulasWorkersBundle(t, built, built.server, dir)
	config, err := os.ReadFile(filepath.Join("testdata", "workerd", "formulas", "hyperdrive.capnp"))
	if err != nil {
		t.Fatal(err)
	}
	password, _ := address.User.Password()
	filled := strings.NewReplacer(
		"$PG_ADDRESS", ledgerCapnpText(address.Host),
		"$PG_DATABASE", database,
		"$PG_USER", ledgerCapnpText(address.User.Username()),
		"$PG_PASSWORD", ledgerCapnpText(password),
	).Replace(string(config))
	if err := os.WriteFile(filepath.Join(dir, "hyperdrive.capnp"), []byte(filled), 0o644); err != nil {
		t.Fatal(err)
	}
	formulasWorkersSettles(t, formulasWorkersServe(t, workerd, dir, "hyperdrive.capnp"))
}

// formulasWorkersLoadBackgroundFixture loads the timers fixture
// (loadTypeScriptTimersFixture) with what an API with background work over a
// source formula has (#1314): a Ticket whose badge is a formula that gives
// its source, beside its Timers; a queue Intake with a worker TakeIn; and a
// job Recount. Edge places the job on the fake Cron platform, both workers
// on the fake drain one and the database on the fake SQLite one, as Workers
// over D1.
func formulasWorkersLoadBackgroundFixture(t *testing.T) fixture {
	t.Helper()
	f := loadTypeScriptTimersFixture(t)
	root := t.TempDir()
	base, err := filepath.Abs(filepath.Join(tsBehaviorsServicesRoot, "..", "tsconfig.base.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tsconfig.base.json"), []byte(fmt.Sprintf(`{"extends": %q}`, base)), 0o644); err != nil {
		t.Fatal(err)
	}
	service := filepath.Join(root, "services", tsTimersDB)
	if err := os.CopyFS(service, os.DirFS(filepath.Join(tsBehaviorsServicesRoot, tsTimersDB))); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(service, "src", "tickets.schema.ts")
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data) + "\n@queue()\nexport abstract class Intake {\n  title: string;\n}\n"
	for _, edit := range [][2]string{
		{"import { AutoGenerate, Timers, Workflow, key }", "import { AutoGenerate, Formulas, Timers, Workflow, key, queue }"},
		{"  permission: \"tickets.timers\";\n}> {\n", `  permission: "tickets.timers";
}>, Formulas<Ticket, {
  fields: { badge: { from: ["title"]; source: "({ title }: { title: string }): string => title.toUpperCase()" } };
  permission: "tickets.timers";
}> {
`},
		{"  title: string;\n  visitAt?", "  title: string;\n  badge?: string;\n  visitAt?"},
	} {
		if strings.Count(text, edit[0]) != 1 {
			t.Fatalf("%s holds %q %d times, want once", source, edit[0], strings.Count(text, edit[0]))
		}
		text = strings.Replace(text, edit[0], edit[1], 1)
	}
	if err := os.WriteFile(source, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	schema, _, err := loader.LoadServiceWithConfig(service, loader.WithRegistry(f.reg))
	if err != nil {
		t.Fatal(err)
	}
	f.schemas[tsTimersDB] = schema
	f.configs[tsTimersDB].Outputs["sql"] = map[string]any{"dialects": []any{"sqlite", "postgres"}}

	api := f.schemas[tsTimersAPI]
	api.Jobs = append(api.Jobs, &ir.Job{Name: "Recount", Schedule: "0 * * * *"})
	api.Workers = append(api.Workers, &ir.Worker{Name: "TakeIn", Queue: "Intake"})
	edge := f.schemas[tsTimersStack].Types["Edge"].Environment
	for _, s := range edge.Settings {
		if s.Of.Service != nil && s.Of.Service.Name == tsTimersDB {
			s.Platform = stacktest.LitePlatform
		}
	}
	ref := &ir.ServiceRef{Name: tsTimersAPI, Kind: ir.SchemaKindAPI}
	edge.Settings = append(edge.Settings,
		&ir.DeployableSettings{Of: ir.DeployableRef{Service: ref, Job: "Recount"}, Platform: stacktest.CronPlatform},
		&ir.DeployableSettings{Of: ir.DeployableRef{Service: ref, Worker: "TakeIn"}, Platform: stacktest.DrainPlatform},
	)
	return f
}

// formulasWorkersBackgroundImplementation is the timers API's
// implementation for formulasWorkersLoadBackgroundFixture: its job and its
// worker each write a ticket through the repositories, with no badge.
const formulasWorkersBackgroundImplementation = `import type { AuthenticatorFactory, Constructor, JobsConstructor, WorkersConstructor } from '@schemas/fixture-timers-api-api';

export const create: Constructor = () => ({});

export const authenticate: AuthenticatorFactory = () => async () => null;

export const createJobs: JobsConstructor = deps => ({
  async recount() {
    await deps.orm.ticket.createOne({ title: 'from the job' });
  },
});

export const createWorkers: WorkersConstructor = deps => ({
  async takeIn(message) {
    await deps.orm.ticket.createOne({ title: message.title });
  },
});
`

// TestFormulasWorkersBackgroundSettlesOnD1 (#1314): a job's scheduled.ts,
// a worker's drain.ts and a behavior worker's, over a table that gives a
// formula its source, type-check, bundle with the evaluator's engine and,
// under the runtime's pinned workerd on its own D1, settle the rows they
// write (testdata/workerd/formulas/background.capnp): the ones the job and
// the worker create through the repositories, and one the behavior worker
// moves at its deadline.
func TestFormulasWorkersBackgroundSettlesOnD1(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	workerd := formulasWorkersWorkerd(t)
	built := formulasWorkersBuiltOf(t, formulasWorkersLoadBackgroundFixture(t), formulasWorkersFixture{
		order: tsTimersOrder, stack: tsTimersStack, api: tsTimersAPI,
		implementation: func(*testing.T, string) string { return formulasWorkersBackgroundImplementation },
	})
	dir := t.TempDir()
	for _, deployable := range []string{ir.JobDeployableName(tsTimersAPI, "Recount"), tsTimersAPI + "-take-in", tsTimersWorker} {
		formulasWorkersTypeChecks(t, built.paths, servergen.ServerDir(built.out, tsTimersStack, deployable))
		formulasWorkersBundle(t, built, servergen.ServerDir(built.out, tsTimersStack, deployable), filepath.Join(dir, deployable))
	}
	formulasWorkersCopy(t, dir, map[string]string{
		"background.capnp": filepath.Join("testdata", "workerd", "formulas", "background.capnp"),
		"background.js":    filepath.Join("testdata", "workerd", "formulas", "background.js"),
		"create.sql":       filepath.Join(generator.SQLDir(built.out, tsTimersDB), "sqlite", "create.sql"),
	})
	if err := os.Mkdir(filepath.Join(dir, "d1"), 0o755); err != nil {
		t.Fatal(err)
	}
	test := exec.Command(workerd, "test", "--experimental", "background.capnp")
	test.Dir = dir
	output, err := test.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "the job, the worker and the behavior worker settled their tickets under workerd") {
		t.Fatalf("workerd test background.capnp: %v\n%s", err, output)
	}
}
