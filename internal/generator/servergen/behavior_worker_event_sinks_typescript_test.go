package servergen_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// The TypeScript behavior worker of #1096's event sinks:
// fixture-event-sinks-api, whose @behaviorWorker ProblemWakeUps takes the
// events of fixture-schedules-db's Problem by the sinks its schema
// declares, built as a TypeScript API, and event-sinks-ts-stack, which
// places it on the local target.
const (
	tsEventSinksStack  = "event-sinks-ts-stack"
	tsEventSinksAPI    = "fixture-event-sinks-api"
	tsEventSinksWorker = "fixture-event-sinks-api-problem-wake-ups"
)

// tsEventSinksOrder is the order a build-all builds the fixture in.
var tsEventSinksOrder = []string{tsSchedulesDB, tsEventSinksAPI, tsEventSinksStack}

// loadTypeScriptEventSinksFixture loads the fixture with the core registry
// and stacktest's fake target, the configs narrowed as
// loadTypeScriptSchedulesFixture narrows fixture-schedules': the
// database's TypeScript types and DDL, with the Go types a DB service
// always generates, and the API's TypeScript types and server, in
// language.
func loadTypeScriptEventSinksFixture(t *testing.T, language string) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range tsEventSinksOrder {
		root := tsBehaviorsServicesRoot
		if name == tsEventSinksStack {
			root = tsBehaviorsStackRoot
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	f.configs[tsSchedulesDB].Outputs = map[string]any{
		"types": map[string]any{"go": enabled, "typescript": enabled},
		"sql":   map[string]any{"dialects": []any{"postgres", "sqlite"}},
	}
	types := map[string]any{"typescript": enabled}
	if language != "TYPESCRIPT" {
		types["go"] = enabled
	}
	f.configs[tsEventSinksAPI].Outputs = map[string]any{
		"types": types,
		"api":   map[string]any{"enabled": true, "language": language},
	}
	return f
}

// TestTypeScriptEventSinksBehaviorWorkerEntrypoint: the TypeScript worker
// of ProblemWakeUps (#1096), fixture-event-sinks-api-problem-wake-ups,
// builds the API's Deps and calls the implementation's createEventSinks,
// the host's dispatcher of the sink wake, and no createWorkers: the
// worker's one event has sinks, so the API declares no Workers. It runs
// the queues the API's package builds for it over the repositories and the
// dispatcher (problemWakeUpsQueues). Its main is held to a golden, and, but
// in -short mode, type-checks in the output root's workspace with the
// API's scaffolded implementation, whose createEventSinks stubs the sink's
// handler. Regenerate with:
//
//	go test ./internal/generator/servergen -run TestTypeScriptEventSinksBehaviorWorkerEntrypoint -update
func TestTypeScriptEventSinksBehaviorWorkerEntrypoint(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptEventSinksFixture(t, "TYPESCRIPT")
	f.build(t, repoRoot, tsBehaviorsFakePaths(repoRoot), tsEventSinksOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	dir := servergen.ServerDir(out, tsEventSinksStack, tsEventSinksWorker)
	files := map[string]string{}
	for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptPackageFile, servergen.DockerFile} {
		files[filepath.Join("server", tsEventSinksStack, tsEventSinksWorker, file)] = filepath.Join(dir, file)
	}
	compareGoldens(t, tsBehaviorsGoldenRoot, files)

	main, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptMainFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"const fixtureEventSinksApiDeps: fixtureEventSinksApiApi.Deps = {",
		"const sinks = await construct('fixture-event-sinks-api', 'event sinks', () => fixtureEventSinksApiImpl.createEventSinks(fixtureEventSinksApiDeps));",
		"fixtureEventSinksApiApi.problemWakeUpsQueues(fixtureSchedulesDbPool, orm, sinks,",
		"runWorkers(",
	} {
		if !strings.Contains(string(main), want) {
			t.Errorf("main.ts has no %s:\n%s", want, main)
		}
	}
	if strings.Contains(string(main), "createWorkers(") {
		t.Errorf("main.ts calls createWorkers, and the worker's one event has sinks:\n%s", main)
	}
	if testing.Short() {
		return
	}

	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	testpaths.BuildRulesPackage(t, bun, paths)
	realRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f = loadTypeScriptEventSinksFixture(t, "TYPESCRIPT")
	f.build(t, realRoot, paths, tsEventSinksOrder...)
	realOut := filepath.Join(realRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = realOut
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, checked := range []string{servergen.ServerDir(realOut, tsEventSinksStack, tsEventSinksWorker), naming.Default().TypeScriptImplementationDir(realRoot, tsEventSinksAPI)} {
		check := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		check.Dir = checked
		if output, err := check.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", checked, err, output)
		}
	}
}

// TestTypeScriptOperationSinksAloneBuildNoDeps: a worker whose every event
// runs an operation sink needs nothing of the project's (#1096). With the
// fixture's host sink dropped, the worker's main builds no Deps, imports no
// implementation and calls neither createWorkers nor createEventSinks: it
// opens the repositories and runs the queues the API's package builds over
// them alone.
func TestTypeScriptOperationSinksAloneBuildNoDeps(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptEventSinksFixture(t, "TYPESCRIPT")
	worker := f.schemas[tsEventSinksAPI].Worker("ProblemWakeUps")
	var declared []*ir.EventSink
	for _, sink := range worker.BehaviorWorker.Sinks {
		if sink.Host == "" {
			declared = append(declared, sink)
		}
	}
	var bound []*ir.EventSinkBinding
	for _, sink := range worker.BoundSinks {
		if sink.Host == nil {
			bound = append(bound, sink)
		}
	}
	if len(declared) != 1 || len(bound) != 1 {
		t.Fatalf("the fixture's operation sinks: declared %d, bound %d", len(declared), len(bound))
	}
	worker.BehaviorWorker.Sinks, worker.BoundSinks = declared, bound
	f.build(t, repoRoot, tsBehaviorsFakePaths(repoRoot), tsEventSinksOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	main, err := os.ReadFile(filepath.Join(servergen.ServerDir(out, tsEventSinksStack, tsEventSinksWorker), servergen.TypeScriptMainFile))
	if err != nil {
		t.Fatal(err)
	}
	if want := "fixtureEventSinksApiApi.problemWakeUpsQueues(fixtureSchedulesDbPool, orm, logger.child("; !strings.Contains(string(main), want) {
		t.Errorf("main.ts has no %s:\n%s", want, main)
	}
	for _, absent := range []string{"fixtureEventSinksApiImpl", "createWorkers(", "createEventSinks(", "fixtureEventSinksApiApi.Deps"} {
		if strings.Contains(string(main), absent) {
			t.Errorf("main.ts holds %s, and the worker's events all run operation sinks:\n%s", absent, main)
		}
	}
	// The API's package declares neither Workers nor the host's sinks.
	deps, err := os.ReadFile(filepath.Join(generator.APIDir(out, tsEventSinksAPI), "deps.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, absent := range []string{"export interface Workers", "EventSinksConstructor"} {
		if strings.Contains(string(deps), absent) {
			t.Errorf("deps.ts declares %s", absent)
		}
	}
}

// TestGoWorkerOfEventSinksIsRefused: a Go worker reads no event sink, so a
// stack that runs a behavior worker with sinks as one is refused, in words
// that say which worker and what to do (#1096): the operations and host
// sinks the schema binds the events to would not run.
func TestGoWorkerOfEventSinksIsRefused(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptEventSinksFixture(t, "GO")
	var err error
	for _, name := range tsEventSinksOrder {
		if _, err = generator.Run(f.schemas[name], f.configs[name], f.options(repoRoot, tsBehaviorsFakePaths(repoRoot))); err != nil {
			break
		}
	}
	want := "stack event-sinks-ts-stack: worker fixture-event-sinks-api-problem-wake-ups runs ProblemWakeUps of fixture-event-sinks-api as a GO worker, and ProblemWakeUps declares event sinks (#1096), which a TypeScript worker runs: a GO worker reads none, so the operations and host sinks the schema binds Problem's events to would not run; serve fixture-event-sinks-api's workers in TypeScript, or drop the sinks and handle the events in the implementation's Workers"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("the build = %v\nwant a refusal holding %q", err, want)
	}
}
