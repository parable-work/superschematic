package servergen_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// The TypeScript Formulas fixture (#1314): fixture-formulas-api, whose
// table operations write fixture-formulas-db's Line, three of whose
// formulas give their source and one of which names its function, and
// formulas-server-ts-stack, which serves it from its default server on the
// local target.
const (
	formulasServerStack = "formulas-server-ts-stack"
	formulasServerAPI   = "fixture-formulas-api"
	formulasServerDB    = "fixture-formulas-db"
	// formulasServerGoldenRoot holds the server's files as the output root
	// lays them out.
	formulasServerGoldenRoot = "testdata/golden/behaviors/typescript-formulas-server"
)

// formulasServerOrder is the order a build-all builds the fixture in.
var formulasServerOrder = []string{formulasServerDB, formulasServerAPI, formulasServerStack}

// loadFormulasServerFixture loads the fixture with the core registry and
// stacktest's fake target, the configs narrowed to what the TypeScript
// server reads: the database's TypeScript types and the DDL of dialects,
// the first of which the server's connection follows, with the Go types a
// DB service always generates, and the API's TypeScript types and server.
func loadFormulasServerFixture(t *testing.T, dialects ...any) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range formulasServerOrder {
		root := tsBehaviorsServicesRoot
		if name == formulasServerStack {
			root = tsBehaviorsStackRoot
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	f.configs[formulasServerDB].Outputs = map[string]any{
		"types": map[string]any{"go": enabled, "typescript": enabled},
		"sql":   map[string]any{"dialects": dialects},
	}
	f.configs[formulasServerAPI].Outputs = map[string]any{
		"types": map[string]any{"typescript": enabled},
		"api":   map[string]any{"enabled": true, "language": "TYPESCRIPT"},
	}
	return f
}

// formulasServerFakePaths is tsBehaviorsFakePaths with the formula
// evaluator's package, as this repository's naming file places it.
func formulasServerFakePaths(repoRoot string) naming.LocalPaths {
	paths := tsBehaviorsFakePaths(repoRoot)
	paths.FormulasTypeScript = filepath.Join(repoRoot, "runtime", "formulas", "typescript")
	return paths
}

// TestTypeScriptFormulasServerGolden (#1314): the TypeScript server of an
// API whose database gives a Formulas field its source makes the formula
// evaluator once, which reads TypeScript sources, and opens the
// repositories with it and with who settles, the API as a behavior worker
// of its is named; its package depends on the evaluator's; and its
// Dockerfile emits the evaluator's dist/, its context holding the package
// without the dist/ a checkout built. A naming file that places the
// evaluator's package nowhere writes the server no Dockerfile, and says
// why. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestTypeScriptFormulasServerGolden -update
func TestTypeScriptFormulasServerGolden(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadFormulasServerFixture(t, "postgres")
	f.build(t, repoRoot, formulasServerFakePaths(repoRoot), formulasServerOrder...)
	dir := servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), formulasServerStack, formulasServerAPI)
	files := map[string]string{}
	for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptPackageFile, servergen.DockerFile, servergen.DockerIgnoreFile} {
		files[filepath.Join("server", formulasServerStack, formulasServerAPI, file)] = filepath.Join(dir, file)
	}
	compareGoldens(t, formulasServerGoldenRoot, files)

	read := func(dir, file string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	main := read(dir, servergen.TypeScriptMainFile)
	for _, want := range []string{
		"import { openFormulaEvaluator } from '@superschematic/formulas/node';",
		"import { stripTypeScriptTypes } from '@superschematic/http-runtime/formulas';",
		"const formulaEvaluator = await openFormulaEvaluator({ stripTypes: stripTypeScriptTypes });",
		"orm: createFixtureFormulasDbOrm(fixtureFormulasDbPool, { formulas: formulaEvaluator, formulasCaller: { subject: 'fixture-formulas-api/Formulas' } }),",
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main.ts has no %s:\n%s", want, main)
		}
	}
	if pkg := read(dir, servergen.TypeScriptPackageFile); !strings.Contains(pkg, `"@superschematic/formulas": "*"`) {
		t.Errorf("the package does not depend on the formula evaluator:\n%s", pkg)
	}
	dockerfile := read(dir, servergen.DockerFile)
	if want := "    cd runtime/formulas/typescript \\\n    && bun install --frozen-lockfile \\\n    && bunx tsc -p tsconfig.json\n"; !strings.Contains(dockerfile, want) {
		t.Errorf("the Dockerfile emits no dist/ of the evaluator's package (%s):\n%s", want, dockerfile)
	}
	ignore := strings.Split(read(dir, servergen.DockerIgnoreFile), "\n")
	for _, want := range []string{"!runtime/formulas/typescript", "runtime/formulas/typescript/dist"} {
		if !slices.Contains(ignore, want) {
			t.Errorf("the build context has no %s:\n%s", want, strings.Join(ignore, "\n"))
		}
	}

	// With no [paths] formulas_typescript the image has nothing to build
	// the evaluator from: no Dockerfile, and the reason in its place.
	bare := t.TempDir()
	f = loadFormulasServerFixture(t, "postgres")
	var log strings.Builder
	for _, name := range formulasServerOrder {
		opts := f.options(bare, tsBehaviorsFakePaths(bare))
		opts.Log = &log
		if _, err := generator.Run(f.schemas[name], f.configs[name], opts); err != nil {
			t.Fatalf("build %s: %v", name, err)
		}
	}
	bareDir := servergen.ServerDir(filepath.Join(bare, "schemas", "dist"), formulasServerStack, formulasServerAPI)
	if _, err := os.Stat(filepath.Join(bareDir, servergen.DockerFile)); err == nil {
		t.Errorf("a server with no [paths] formulas_typescript has a Dockerfile")
	}
	if want := "server " + formulasServerAPI + ": no Dockerfile, since the server opens the repositories of a database with a Formulas field that gives its source (#1314), which it settles with the formula evaluator, and the naming file's [paths] formulas_typescript, the evaluator's npm package, which no release publishes yet, is unset"; !strings.Contains(log.String(), want) {
		t.Errorf("the build did not say %q:\n%s", want, log.String())
	}
}

// TestTypeScriptFormulasServerLeavesOtherServersAlone (#1314): a server
// whose database gives no formula its source makes no evaluator and does
// not depend on its package, whatever the naming file's [paths] hold; its
// build context holds the manifest of the evaluator's package alone, which
// the workspace's root overrides the package with.
func TestTypeScriptFormulasServerLeavesOtherServersAlone(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptBehaviorsFixture(t)
	f.build(t, repoRoot, formulasServerFakePaths(repoRoot), tsBehaviorsOrder...)
	dir := servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), tsBehaviorsStack, tsBehaviorsServer)
	for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptPackageFile, servergen.DockerFile} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "ormula") {
			t.Errorf("%s of a server with no formula source names the evaluator:\n%s", file, data)
		}
	}
	ignore, err := os.ReadFile(filepath.Join(dir, servergen.DockerIgnoreFile))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(ignore), "\n")
	if !slices.Contains(lines, "!runtime/formulas/typescript/package.json") || slices.Contains(lines, "!runtime/formulas/typescript") {
		t.Errorf("the build context of a server with no formula source holds more or less than the evaluator's manifest:\n%s", ignore)
	}
}

// TestTypeScriptFormulasServerPlansOnWorkers (#1314): a server some
// environment places on Workers over a database that gives a formula its
// source plans, as the same server on Bun alone does: both take the
// evaluator's name, and the one on Workers a second, for the evaluator its
// isolate makes once, with the evaluator's engine among its bundle's
// modules.
func TestTypeScriptFormulasServerPlansOnWorkers(t *testing.T) {
	input := func(workers bool) servergen.TypeScriptInput {
		output := &tsrestgen.APIOutput{SchemaName: "lines-api", PackageName: "@schemas/lines-api-api", HasEnvConfig: true}
		output.Deps.Database = "lines-db"
		output.Deps.Dialect = "sqlite"
		output.Deps.DatabaseTypesPackage = "@schemas/lines-db-types"
		output.Deps.ORM = "LinesDbOrm"
		output.Deps.FormulaSource = "Line.subtotal"
		config := &envgen.ConfigOutput{SchemaName: "lines-api", Derived: []envgen.DerivedField{{Key: "LINES_DB_DATABASE", Kind: ir.EdgeSQL, Service: "lines-db"}}}
		return servergen.TypeScriptInput{
			Stack:   "edge-stack",
			Server:  "lines-api",
			Dir:     t.TempDir(),
			Workers: workers,
			APIs: []servergen.TypeScriptAPIInput{{
				Output:         output,
				Routes:         &apigen.APIOutput{SchemaName: "lines-api"},
				Config:         config,
				Implementation: servergen.TypeScriptImplementation{Package: "@schemas/lines-api-implementation"},
			}},
		}
	}
	plan, err := servergen.PlanTypeScript(input(false))
	if err != nil || plan.Formulas != "formulaEvaluator" || plan.FormulasIsolate != "" || len(plan.APIs) != 1 || plan.APIs[0].Formulas != plan.Formulas || plan.APIs[0].FormulasSubject != "lines-api/Formulas" {
		t.Fatalf("PlanTypeScript(a server over a formula source) = %+v, %v, want the evaluator and lines-api/Formulas", plan, err)
	}
	edge, err := servergen.PlanTypeScript(input(true))
	if err != nil || !edge.Workers || edge.Formulas != "formulaEvaluator" || edge.FormulasIsolate != "isolateFormulaEvaluator" || len(edge.APIs) != 1 || edge.APIs[0].Formulas != edge.Formulas || edge.APIs[0].FormulasSubject != "lines-api/Formulas" {
		t.Fatalf("PlanTypeScript(a server on Workers over a formula source) = %+v, %v, want the evaluator, its isolate's and lines-api/Formulas", edge, err)
	}
	if got, want := edge.BundleModules(), []servergen.TypeScriptBundleModule{{File: servergen.FormulasModule, Const: "FORMULAS_WASM", Var: "formulasWasm", Owner: "the formula evaluator's"}}; !slices.Equal(got, want) {
		t.Errorf("the bundle's modules beside superscalar's = %+v, want %+v", got, want)
	}
}

// formulasServerAuthenticator takes the place of the scaffold's, which
// establishes no one: a bearer token is the subject of the signed-in user
// it names, and the one named host holds lines.compute, the permission
// Line's Formulas config names, as an implementation that settles the
// named function would.
const (
	formulasServerScaffoldAuthenticator = "export const authenticate: AuthenticatorFactory = () => async () => null;"
	formulasServerAuthenticator         = "export const authenticate: AuthenticatorFactory = () => async ctx =>\n  ctx.bearerToken ? { subject: ctx.bearerToken, kind: 'user', permissions: ctx.bearerToken === 'host' ? ['lines.compute'] : [] } : null;"
)

// formulasServerLine is a line as the API answers it.
type formulasServerLine struct {
	Data struct {
		ID       string   `json:"id"`
		Label    string   `json:"label"`
		Quantity float64  `json:"quantity"`
		Subtotal *float64 `json:"subtotal"`
		Total    *float64 `json:"total"`
		Halved   *float64 `json:"halved"`
		Discount *float64 `json:"discount"`
	} `json:"data"`
}

// formulasServerValue is a computed field as a failure message prints it.
func formulasServerValue(v *float64) string {
	if v == nil {
		return "none"
	}
	return fmt.Sprint(*v)
}

// formulasServerServes builds the fixture on dialects with this checkout's
// packages, type-checks the server and its implementation, runs the
// server under Bun on the database databaseURL makes from the build's
// DDL, and reads its lines over HTTP (#1314): a create and an update
// answer with the values the sources compute, total after subtotal and
// from a TypeScript source, for a caller who holds no permission; a source
// that throws leaves its field with no value and the write stands, the
// other fields computed; the named function's field is left stale, which
// pending lists alone, and settles by hand; and an overridden field given
// back by recompute, an operation that leaves the row stale, is computed
// in the operation's own request.
func formulasServerServes(t *testing.T, dialects []any, databaseURL func(t *testing.T, bun, server string, f fixture, out string) string) {
	t.Helper()
	f := loadFormulasServerFixture(t, dialects...)
	built := formulasWorkersBuild(t, f)
	s := bunServer(t, built.bun, built.server, "FIXTURE_FORMULAS_DB_DATABASE_URL="+databaseURL(t, built.bun, built.server, f, built.out))
	formulasServerSettles(t, s)
}

// formulasWorkersBuilt is the fixture's TypeScript server, built and
// installed: bun's path, this checkout's packages, the output root and the
// server's package in it.
type formulasWorkersBuilt struct {
	bun         string
	paths       naming.LocalPaths
	out, server string
}

// formulasWorkersFixture is what formulasWorkersBuiltOf builds a fixture
// by: the order of its services, its stack, its API, and what the API's
// implementation is, given the scaffold the build wrote.
type formulasWorkersFixture struct {
	order          []string
	stack, api     string
	implementation func(t *testing.T, scaffold string) string
}

// formulasWorkersBuild builds the Formulas fixture f, its implementation
// knowing the callers of formulasServerAuthenticator (#1314).
func formulasWorkersBuild(t *testing.T, f fixture) formulasWorkersBuilt {
	t.Helper()
	return formulasWorkersBuiltOf(t, f, formulasWorkersFixture{
		order: formulasServerOrder, stack: formulasServerStack, api: formulasServerAPI,
		implementation: formulasWorkersImplementation,
	})
}

// formulasWorkersImplementation is the implementation of
// fixture-formulas-api given its scaffold: it knows the callers of
// formulasServerAuthenticator.
func formulasWorkersImplementation(t *testing.T, scaffold string) string {
	t.Helper()
	if !strings.Contains(scaffold, formulasServerScaffoldAuthenticator) {
		t.Fatalf("the scaffold has no %s:\n%s", formulasServerScaffoldAuthenticator, scaffold)
	}
	return strings.Replace(scaffold, formulasServerScaffoldAuthenticator, formulasServerAuthenticator, 1)
}

// formulasWorkersBuiltOf builds f with this checkout's packages, writes
// its implementation, installs the output root's workspace and type-checks
// the server, with an entry for each host it has, and the implementation.
func formulasWorkersBuiltOf(t *testing.T, f fixture, of formulasWorkersFixture) formulasWorkersBuilt {
	t.Helper()
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	testpaths.BuildRulesPackage(t, bun, paths)
	testpaths.BuildFormulasPackage(t, bun, paths)
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.build(t, repoRoot, paths, of.order...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	impl := naming.Default().TypeScriptImplementationDir(repoRoot, of.api)
	scaffold, err := os.ReadFile(filepath.Join(impl, tsrestgen.ImplementationFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(impl, tsrestgen.ImplementationFile), []byte(of.implementation(t, string(scaffold))), 0o644); err != nil {
		t.Fatal(err)
	}
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	server := servergen.ServerDir(out, of.stack, of.api)
	formulasWorkersTypeChecks(t, paths, server)
	formulasWorkersTypeChecks(t, paths, impl)
	return formulasWorkersBuilt{bun: bun, paths: paths, out: out, server: server}
}

// formulasWorkersTypeChecks type-checks the package in dir.
func formulasWorkersTypeChecks(t *testing.T, paths naming.LocalPaths, dir string) {
	t.Helper()
	check := exec.Command(filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc"), "--noEmit", "-p", "tsconfig.json")
	check.Dir = dir
	if output, err := check.CombinedOutput(); err != nil {
		t.Fatalf("tsc in %s: %v\n%s", dir, err, output)
	}
}

// formulasServerSettles reads and writes the lines of the server s, in
// either language, and stops it: what formulasServerServes says it
// answers.
func formulasServerSettles(t *testing.T, s *started) {
	t.Helper()
	formulasWorkersSettles(t, s)
	s.stop(t)
}

// formulasWorkersSettles is formulasServerSettles without the stop, for a
// Worker, whose host ends it with no graceful stop of its own (#1314).
func formulasWorkersSettles(t *testing.T, s *started) {
	t.Helper()
	held := func(what string, line formulasServerLine, subtotal, total, halved string) {
		t.Helper()
		if got := []string{formulasServerValue(line.Data.Subtotal), formulasServerValue(line.Data.Total), formulasServerValue(line.Data.Halved)}; !slices.Equal(got, []string{subtotal, total, halved}) {
			t.Errorf("%s holds subtotal, total, halved = %v, want %v\n%s", what, got, []string{subtotal, total, halved}, s.out.String())
		}
		if line.Data.Discount != nil {
			t.Errorf("%s holds discount %v, whose function is the implementation's to run", what, *line.Data.Discount)
		}
	}

	// ada holds no permission: the server settles as itself.
	var created, read, updated formulasServerLine
	callJSON(t, s, "ada", http.MethodPost, "/api/lines", `{"label": "tea", "quantity": 2, "unitPrice": 10, "taxRate": 0.5}`, &created)
	if created.Data.ID == "" {
		t.Fatalf("the create answered no id\n%s", s.out.String())
	}
	held("the create's answer", created, "20", "30", "1")
	line := "/api/lines/" + created.Data.ID
	callJSON(t, s, "ada", http.MethodGet, line, "", &read)
	held("the line read back", read, "20", "30", "1")
	callJSON(t, s, "ada", http.MethodPatch, line, `{"quantity": 3}`, &updated)
	held("the update's answer", updated, "30", "45", "1.5")

	// A source that throws: its field holds no value, and the write stands.
	var failed formulasServerLine
	callJSON(t, s, "ada", http.MethodPost, "/api/lines", `{"label": "bulk", "quantity": 200, "unitPrice": 1, "taxRate": null}`, &failed)
	held("a line whose halved throws", failed, "200", "200", "none")

	// discount names its function: it alone is pending, and the host that
	// holds the permission settles it by hand.
	operation := "/api/line/" + created.Data.ID + "/formulas/"
	var pending struct {
		Data struct {
			Basis string `json:"basis"`
			Items []struct {
				Field    string `json:"field"`
				Function string `json:"function"`
			} `json:"items"`
		} `json:"data"`
	}
	callJSON(t, s, "host", http.MethodPost, operation+"pending", `{}`, &pending)
	if len(pending.Data.Items) != 1 || pending.Data.Items[0].Field != "discount" || pending.Data.Items[0].Function != "lines.discount" {
		t.Fatalf("the line's pending = %+v, want discount alone\n%s", pending.Data, s.out.String())
	}
	basis, err := json.Marshal(pending.Data.Basis)
	if err != nil {
		t.Fatal(err)
	}
	var settled json.RawMessage
	callJSON(t, s, "host", http.MethodPost, operation+"settle", `{"basis": `+string(basis)+`, "values": {"discount": 3}, "errors": {}}`, &settled)
	var whole formulasServerLine
	callJSON(t, s, "ada", http.MethodGet, line, "", &whole)
	if whole.Data.Discount == nil || *whole.Data.Discount != 3 {
		t.Errorf("the line after the implementation's settle holds discount %s, want 3", formulasServerValue(whole.Data.Discount))
	}

	// halved is overridable: a caller's value stands over its source until
	// recompute gives the field back, which the same request computes.
	var overridden, recomputed formulasServerLine
	callJSON(t, s, "ada", http.MethodPatch, line, `{"halved": 9}`, &overridden)
	if overridden.Data.Halved == nil || *overridden.Data.Halved != 9 {
		t.Errorf("an overridden halved = %s, want the caller's 9", formulasServerValue(overridden.Data.Halved))
	}
	var answer json.RawMessage
	callJSON(t, s, "host", http.MethodPost, operation+"recompute", `{"fields": ["halved"]}`, &answer)
	callJSON(t, s, "ada", http.MethodGet, line, "", &recomputed)
	if recomputed.Data.Halved == nil || *recomputed.Data.Halved != 1.5 {
		t.Errorf("halved after recompute = %s, want 1.5 from its source: %s", formulasServerValue(recomputed.Data.Halved), answer)
	}
	formulasCheckServedForms(t, s)
}

// formulasCheckServedForms writes and reads a stay of the server s, whose
// sources read and give what a store holds in a form of its own: each
// value reaches its source as the source's types say, and its answer the
// column (#1314).
func formulasCheckServedForms(t *testing.T, s *started) {
	t.Helper()
	type stay struct {
		Data map[string]any `json:"data"`
	}
	held := func(what string, got stay, want map[string]any) {
		t.Helper()
		for _, name := range slices.Sorted(maps.Keys(want)) {
			value := got.Data[name]
			// Each language writes an instant in a text of its own.
			if at, err := time.Parse(time.RFC3339, fmt.Sprint(value)); err == nil {
				value = at.UTC().Format(time.RFC3339Nano)
			}
			if value != want[name] {
				t.Errorf("%s holds %s = %v, want %v: %v\n%s", what, name, value, want[name], got.Data, s.out.String())
			}
		}
	}
	var created, read, updated stay
	callJSON(t, s, "ada", http.MethodPost, "/api/stays", `{"checkIn": "2026-03-01T15:00:00Z", "nights": 2, "rate": 8050, "guest": {"name": "Ada", "tags": ["early", "quiet"]}, "beds": [[1, 2], [3]], "extras": {"cot": 5}}`, &created)
	want := map[string]any{"checkOut": "2026-03-03T15:00:00Z", "price": 16100.0, "deposit": 4025.0, "summary": "Ada,early,quiet,3,cot"}
	held("the create's answer", created, want)
	path := fmt.Sprintf("/api/stays/%v", created.Data["id"])
	callJSON(t, s, "ada", http.MethodGet, path, "", &read)
	held("the stay read back", read, want)
	callJSON(t, s, "ada", http.MethodPatch, path, `{"nights": 3}`, &updated)
	held("the update's answer", updated, map[string]any{"checkOut": "2026-03-04T15:00:00Z", "price": 24150.0, "deposit": nil, "summary": want["summary"]})
}

// TestTypeScriptFormulasServerSettlesOnSQLite (#1314): the generated
// TypeScript server over a SQLite file settles a line's sources with its
// evaluator, each settle in the write's transaction (formulasServerServes).
func TestTypeScriptFormulasServerSettlesOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	// A database that lists sqlite first is a SQLite file under Bun (D64);
	// the DB kind lists postgres too, for the Go ORM it always generates.
	formulasServerServes(t, []any{"sqlite", "postgres"}, func(t *testing.T, bun, _ string, f fixture, _ string) string {
		t.Helper()
		return "sqlite:" + filepath.ToSlash(formulasWorkersSQLiteFile(t, bun, f))
	})
}

// formulasWorkersSQLiteFile makes a SQLite file of fixture-formulas-db from
// the DDL of f's schema, in a directory of its own, with Bun's SQLite.
func formulasWorkersSQLiteFile(t *testing.T, bun string, f fixture) string {
	t.Helper()
	model, err := sqlmigrate.BuildModel(f.schemas[formulasServerDB], sqlgen.Options{SchemaName: formulasServerDB}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "apply.ts")
	if err := os.WriteFile(script, []byte("import { Database } from 'bun:sqlite';\nconst [file, sql] = process.argv.slice(2);\nconst db = new Database(file, { create: true });\ndb.exec(sql);\ndb.close();\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "formulas_db.sqlite")
	if output, err := exec.Command(bun, script, file, ddl).CombinedOutput(); err != nil {
		t.Fatalf("apply the SQLite DDL: %v\n%s", err, output)
	}
	return file
}

// TestTypeScriptFormulasServerSettlesOnPostgres (#1314): the same over
// Postgres, each settle in the write's transaction. It runs with
// SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL (or the ORM's) set.
func TestTypeScriptFormulasServerSettlesOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	postgres := os.Getenv(identityDatabaseEnv)
	if postgres == "" {
		postgres = os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	}
	if postgres == "" {
		t.Skipf("set %s to run the Formulas TypeScript server against Postgres", identityDatabaseEnv)
	}
	formulasServerServes(t, []any{"postgres"}, func(t *testing.T, bun, server string, _ fixture, out string) string {
		t.Helper()
		return identitySchemaTS(t, bun, server, postgres, filepath.Join(generator.SQLDir(out, formulasServerDB), "create.sql"))
	})
}
