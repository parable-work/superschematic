package servergen_test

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
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// workerdModulesTarget is a target named workerd over stacktest's
// platforms: the build writes a self-hosted environment's bundle for the
// target of that name, which extensions/workerd registers in a Go module
// of its own.
type workerdModulesTarget struct{}

func (workerdModulesTarget) Name() string { return "workerd" }

func (workerdModulesTarget) Register(r *registry.Registry) error {
	return r.RegisterTarget(registry.TargetSpec{
		Name:              "workerd",
		Extension:         "workerd",
		Platforms:         map[ir.DeployableKind]string{ir.DeployableServer: stacktest.BundlePlatform, ir.DeployableDatabase: stacktest.LitePlatform},
		DatabasePlatforms: map[string]string{registry.SQLDialectSQLite: stacktest.LitePlatform},
		Provisioner:       stacktest.Provisioner,
		Values:            json.RawMessage(`{"type": "object"}`),
	})
}

// The environments of loadWorkerdModulesFixture, one for each of a workerd
// environment's isolateMode values.
const (
	workerdModulesComposed = "Composed"
	workerdModulesIsolated = "Isolated"
)

// workerdModulesFiles are the WebAssembly modules fixture-formulas-api's
// fetch.ts imports: superscalar's, the behaviors' core's and the formula
// evaluator's engine.
var workerdModulesFiles = []string{servergen.SuperscalarModule, servergen.RulesModule, servergen.FormulasModule}

// loadWorkerdModulesFixture loads the TypeScript Formulas fixture
// (loadFormulasServerFixture), whose server imports every module of
// workerdModulesFiles, with an environment on the workerd target for each
// isolateMode.
func loadWorkerdModulesFixture(t *testing.T) fixture {
	t.Helper()
	f := loadFormulasServerFixture(t, "sqlite", "postgres")
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{}, workerdModulesTarget{})
	if err != nil {
		t.Fatal(err)
	}
	f.reg = reg
	for name, values := range map[string]map[string]any{
		workerdModulesComposed: {},
		workerdModulesIsolated: {"isolateMode": "multi-isolate"},
	} {
		f.schemas[formulasServerStack].Types[name] = &ir.TypeDef{
			Name:        name,
			Role:        ir.RoleEmbeddedStruct,
			Environment: &ir.EnvironmentDecl{Target: "workerd", Values: values},
		}
	}
	return f
}

// TestWorkerdBundlesNameTheirModules: the build of a stack with workerd
// environments gives each one's bundle.ts the WebAssembly modules its
// server imports, and a multi-isolate one's workerd.capnp each as a module
// of the server's isolate, where bundle.ts copies it. The router imports
// none.
func TestWorkerdBundlesNameTheirModules(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadWorkerdModulesFixture(t)
	f.build(t, repoRoot, formulasServerFakePaths(repoRoot), formulasServerOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	read := func(environment, file string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(servergen.WorkerdDir(out, formulasServerStack, environment), file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	// The composed bundle holds each once, however many deployables import
	// it, so its list is sorted.
	sorted := slices.Sorted(slices.Values(workerdModulesFiles))
	if want := "carryModules('the bundle', result.metafile, ['" + strings.Join(sorted, "', '") + "'], outDir);"; !strings.Contains(read(workerdModulesComposed, "bundle.ts"), want) {
		t.Errorf("the composed bundle.ts has no %s:\n%s", want, read(workerdModulesComposed, "bundle.ts"))
	}
	bundle := read(workerdModulesIsolated, "bundle.ts")
	for _, want := range []string{
		"{ name: 'router', entry: resolve('./router.ts'), modules: [] },",
		"modules: ['" + strings.Join(workerdModulesFiles, "', '") + "'] },",
	} {
		if !strings.Contains(bundle, want) {
			t.Errorf("the multi-isolate bundle.ts has no %s:\n%s", want, bundle)
		}
	}
	config := read(workerdModulesIsolated, "workerd.capnp")
	modules := fmt.Sprintf("      modules = [\n        (name = \"main.js\", esModule = embed \"dist/%s/main.js\"),\n", formulasServerAPI)
	for _, file := range workerdModulesFiles {
		modules += fmt.Sprintf("        (name = %q, wasm = embed \"dist/%s/%s\"),\n", file, formulasServerAPI, file)
	}
	if modules += "      ],\n"; !strings.Contains(config, modules) {
		t.Errorf("workerd.capnp's server isolate has no modules\n%s:\n%s", modules, config)
	}
}

// TestWorkerdBundlesCarryTheirModules: the generated TypeScript server of
// an API with behaviors and a source formula, in a self-hosted workerd
// environment, runs under the runtime's pinned workerd from what the
// environment's own bundle.ts writes: main.js beside each WebAssembly
// module it imports, by the name it imports it by. The composed bundle
// serves by its wrangler.jsonc and the multi-isolate one by its
// workerd.capnp. The bundle's admin hook gives workerd's own D1 the
// build's tables, and the server settles a line's sources
// (formulasWorkersSettles), which takes superscalar, the behaviors' core
// and the evaluator's engine.
func TestWorkerdBundlesCarryTheirModules(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping bundle and workerd check in -short mode")
	}
	workerd := formulasWorkersWorkerd(t)
	built := formulasWorkersBuild(t, loadWorkerdModulesFixture(t))
	tables, err := os.ReadFile(filepath.Join(generator.SQLDir(built.out, formulasServerDB), "sqlite", "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	const token = "workerd-modules-token"
	// migrates posts the build's tables to the admin hook with the token,
	// and answers the status and the body.
	migrates := func(t *testing.T, s *started) (int, string) {
		t.Helper()
		statements, err := json.Marshal(map[string]any{"binding": "FIXTURE_FORMULAS_DB_DATABASE", "statements": []string{string(tables)}})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, s.base+"/__superschematic/admin/d1-migrate", strings.NewReader(string(statements)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		answer, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(answer)
	}
	bundles := func(t *testing.T, environment, dist string) string {
		t.Helper()
		dir := servergen.WorkerdDir(built.out, formulasServerStack, environment)
		for _, arg := range []string{"--check", "./dist"} {
			bundle := exec.Command(built.bun, "bundle.ts", arg)
			bundle.Dir = dir
			if output, err := bundle.CombinedOutput(); err != nil {
				t.Fatalf("bun bundle.ts %s in %s: %v\n%s", arg, dir, err, output)
			}
		}
		entries, err := os.ReadDir(filepath.Join(dir, dist))
		if err != nil {
			t.Fatal(err)
		}
		var files []string
		for _, entry := range entries {
			files = append(files, entry.Name())
		}
		if want := slices.Sorted(slices.Values(append([]string{"main.js", "main.js.map"}, workerdModulesFiles...))); !slices.Equal(files, want) {
			t.Errorf("%s of %s holds %v, want %v", dist, environment, files, want)
		}
		return dir
	}
	settles := func(t *testing.T, dir, config string) {
		t.Helper()
		s := formulasWorkersServe(t, workerd, dir, config)
		if status, answer := migrates(t, s); status != http.StatusOK {
			t.Fatalf("the admin hook answered %d: %s\n%s", status, answer, s.out.String())
		}
		formulasWorkersSettles(t, s)
	}

	t.Run("composed", func(t *testing.T) {
		dir := bundles(t, workerdModulesComposed, "dist")
		// A process given no token has no hook.
		s := formulasWorkersServe(t, workerd, dir, workerdconfig.DefaultFilename)
		if status, answer := migrates(t, s); status != http.StatusNotFound {
			t.Errorf("the admin hook of a process with no token answered %d: %s\n%s", status, answer, s.out.String())
		}
		t.Setenv(workerdconfig.SecretEnvVar(workerdconfig.MigrateTokenSecret), token)
		settles(t, dir, workerdconfig.DefaultFilename)
	})
	t.Run("multi-isolate", func(t *testing.T) {
		dir := bundles(t, workerdModulesIsolated, filepath.Join("dist", formulasServerAPI))
		if err := os.MkdirAll(filepath.Join(dir, "data", "d1"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(workerdconfig.MigrateTokenBinding, token)
		settles(t, dir, "workerd.capnp")
	})
}

// TestWorkerdBundleRefusesOtherModules: in either mode, bundle.ts and its
// --check fail on a WebAssembly module the environment's configuration was
// not generated for, on one of its own that nothing imports, and on two
// files of one name that differ, of which a Worker holds one; and they
// carry one file two servers import once.
func TestWorkerdBundleRefusesOtherModules(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping bundle check in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	// Each server's module is a file of its own beside its fetch.ts, and
	// the bundle reads none: a.wasm holds what the case says.
	for _, tc := range []struct {
		name string
		// imports is what each server imports, and held what its a.wasm
		// holds; modules is what the configuration was generated for.
		imports, held []string
		modules       []string
		// composed and isolated are what each mode's failure says, empty
		// when it bundles.
		composed, isolated string
	}{
		{name: "one module of two servers", imports: []string{"./a.wasm", "./a.wasm"}, held: []string{"a", "a"}, modules: []string{"a.wasm"}},
		{
			name: "another module", imports: []string{"./b.wasm"}, held: []string{"a"},
			composed: "imports the WebAssembly module ./b.wasm; the bundle carries none",
			isolated: "imports the WebAssembly module ./b.wasm; server-0 carries none",
		},
		{
			name: "a module of a package", imports: []string{"some-package/a.wasm"}, held: []string{"a"}, modules: []string{"a.wasm"},
			composed: "imports the WebAssembly module some-package/a.wasm; the bundle carries a.wasm",
			isolated: "imports the WebAssembly module some-package/a.wasm; server-0 carries a.wasm",
		},
		{
			name: "a module nothing imports", imports: []string{""}, held: []string{"a"}, modules: []string{"a.wasm"},
			composed: "nothing the bundle imports is ./a.wasm",
			isolated: "nothing server-0 imports is ./a.wasm",
		},
		{
			// Each isolate has its own.
			name: "two files of one name", imports: []string{"./a.wasm", "./a.wasm"}, held: []string{"a", "other"}, modules: []string{"a.wasm"},
			composed: "differ, and the bundle carries one a.wasm",
		},
	} {
		for mode, want := range map[string]string{"composed": tc.composed, "multi-isolate": tc.isolated} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				out := t.TempDir()
				in := servergen.WorkerdInput{Stack: "modules", Environment: "Local", IsolateMode: mode, Naming: naming.Default()}
				for i, module := range tc.imports {
					name := fmt.Sprintf("server-%d", i)
					source := "export default { fetch: () => new Response('ok') };\n"
					if module != "" {
						source = fmt.Sprintf("import module from '%s';\nexport default { fetch: () => new Response(String(module)) };\n", module)
					}
					dir := servergen.ServerDir(out, "modules", name)
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
					for file, content := range map[string]string{"fetch.ts": source, "a.wasm": tc.held[i], "b.wasm": "b"} {
						if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
							t.Fatal(err)
						}
					}
					in.Servers = append(in.Servers, servergen.WorkerdServerInput{Deployable: name, ModuleRel: "../../../server/modules/" + name + "/fetch.ts", Exposed: i == 0, Modules: tc.modules})
				}
				dir := servergen.WorkerdDir(out, "modules", "Local")
				bundle, err := servergen.PlanWorkerd(in)
				if err != nil {
					t.Fatal(err)
				}
				if err := servergen.WriteWorkerd(bundle, dir); err != nil {
					t.Fatal(err)
				}
				for _, arg := range []string{"--check", "./dist"} {
					cmd := exec.Command(bun, "bundle.ts", arg)
					cmd.Dir = dir
					output, err := cmd.CombinedOutput()
					switch {
					case want == "" && err != nil:
						t.Errorf("bun bundle.ts %s: %v\n%s", arg, err, output)
					case want != "" && (err == nil || !strings.Contains(string(output), want)):
						t.Errorf("bun bundle.ts %s: %v, want a failure that says %q\n%s", arg, err, want, output)
					}
				}
			})
		}
	}
}
