package servergen_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// loadTypeScriptGraphsEdgeFixture loads the TypeScript graphs fixture and adds
// an Edge environment on stacktest's fake target placing fixture-graph-api on
// fake.bundle (Cloudflare Workers) and fixture-version-graph-db on fake.sql
// (Hyperdrive Postgres).
func loadTypeScriptGraphsEdgeFixture(t *testing.T) fixture {
	t.Helper()
	f := loadTypeScriptGraphsFixture(t)
	stackSchema := f.schemas[tsGraphsStack]
	stackSchema.Types["Edge"] = &ir.TypeDef{
		Name: "Edge",
		Role: ir.RoleEmbeddedStruct,
		Environment: &ir.EnvironmentDecl{
			Target: "fake",
			Values: map[string]any{"project": "acme-graph-edge", "region": "us-east1"},
			Settings: []*ir.DeployableSettings{
				{
					Of:       ir.DeployableRef{Service: &ir.ServiceRef{Name: tsGraphsServer, Kind: ir.SchemaKindAPI}},
					Platform: "fake.bundle",
				},
				{
					Of:       ir.DeployableRef{Service: &ir.ServiceRef{Name: tsGraphsDB, Kind: ir.SchemaKindDB}},
					Platform: "fake.sql",
				},
			},
		},
	}
	return f
}

// TestTypeScriptGraphOperationsWorkersBundleAndWorkerd (D138, #592):
// fixture-graph-api on a Cloudflare Workers environment emits fetch.ts and
// bundle.ts carrying superschematic_versiongraph.wasm beside
// superscalar_wasm_bg.wasm. Outside -short, the server package and
// implementation type-check, bundle deterministically with @superschematic/versiongraph's
// workerd entry (static .wasm import, zero dynamic wasm compilation), and run
// under workerd executing orderKeys from @superschematic/versiongraph/facade
// and POST /api/mcp.
func TestTypeScriptGraphOperationsWorkersBundleAndWorkerd(t *testing.T) {
	fakeRoot := t.TempDir()
	f := loadTypeScriptGraphsEdgeFixture(t)
	f.build(t, fakeRoot, tsGraphsFakePaths(fakeRoot), tsGraphsOrder...)
	fakeOut := filepath.Join(fakeRoot, "schemas", "dist")
	fakeServerDir := servergen.ServerDir(fakeOut, tsGraphsStack, tsGraphsServer)

	fetchSrc, err := os.ReadFile(filepath.Join(fakeServerDir, servergen.TypeScriptFetchFile))
	if err != nil {
		t.Fatalf("read fetch.ts: %v", err)
	}
	for _, want := range []string{
		"import { RecipeGraph } from '@schemas/fixture-version-graph-db-types/versiongraph';",
		"import { pgPool as versionGraphPool } from '@superschematic/versiongraph/postgres';",
		"graphs: { recipe: new RecipeGraph(versionGraphPool(fixtureVersionGraphDbPool)) }",
	} {
		if !strings.Contains(string(fetchSrc), want) {
			t.Errorf("fetch.ts lacks %q:\n%s", want, fetchSrc)
		}
	}

	bundleSrc, err := os.ReadFile(filepath.Join(fakeServerDir, servergen.TypeScriptBundleFile))
	if err != nil {
		t.Fatalf("read bundle.ts: %v", err)
	}
	for _, want := range []string{
		"const VERSIONGRAPH_WASM = 'superschematic_versiongraph.wasm';",
		"basename(path) === VERSIONGRAPH_WASM",
		"copyFileSync(versionGraphWasm, join(out, VERSIONGRAPH_WASM));",
		"[MAIN, SOURCE_MAP, WASM, VERSIONGRAPH_WASM]",
	} {
		if !strings.Contains(string(bundleSrc), want) {
			t.Errorf("bundle.ts lacks %q:\n%s", want, bundleSrc)
		}
	}

	if testing.Short() {
		return
	}

	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	if _, err := os.Stat(filepath.Join(paths.ScalarTypeScript, "dist", "workerd", "superscalar_wasm_bg.wasm")); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("superscalar's workerd build is not built (scripts/superscalar-dep.sh builds it): %v", err))
	}
	for _, file := range []string{"workerd.js", "workerd-engine.js", "workerd-facade.js", "superschematic_versiongraph.wasm"} {
		if _, err := os.Stat(filepath.Join(paths.VersionGraphTypeScript, "dist", file)); err != nil {
			testpaths.RequireOrSkipTS(t, fmt.Sprintf("build %s (bun run build) for the version-graph workerd entry: %v", paths.VersionGraphTypeScript, err))
		}
	}
	installTypeScriptRuntime(t, bun, paths)

	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f = loadTypeScriptGraphsEdgeFixture(t)
	f.build(t, repoRoot, paths, tsGraphsOrder...)

	out := filepath.Join(repoRoot, "schemas", "dist")
	serverDir := servergen.ServerDir(out, tsGraphsStack, tsGraphsServer)
	implDir := naming.Default().TypeScriptImplementationDir(repoRoot, tsGraphsServer)

	// Implement getRecipe calling RecipeGraph.orderKeys so workerd exercises
	// @schemas/fixture-version-graph-db-types/versiongraph and its statically
	// imported superschematic_versiongraph.wasm module end to end without
	// needing an external Postgres instance.
	implSrc := `import { RecipeGraph } from '@schemas/fixture-version-graph-db-types/versiongraph';
import type { AuthenticatorFactory, Constructor } from '@schemas/fixture-graph-api-api';

export const authenticate: AuthenticatorFactory = () => async ctx => {
  const token = ctx.bearerToken;
  if (token === 'writer') {
    return {
      subject: '11111111-1111-4111-8111-111111111111',
      permissions: ['recipes.write'],
    };
  }
  if (token === 'releaser') {
    return {
      subject: '11111111-1111-4111-8111-111111111111',
      permissions: ['recipes.write', 'recipes.release'],
    };
  }
  return null;
};

export const create: Constructor = () => ({
  recipe: {
    async getRecipe({ id }) {
      const keys = await new RecipeGraph(null as never).orderKeys(null, null, 3);
      return {
        id,
        title: 'keys:' + keys.join(','),
        createdAt: new Date('2026-01-02T03:04:05.000Z'),
        createdBy: id,
      };
    },
  },
});
`
	if err := os.WriteFile(filepath.Join(implDir, "index.ts"), []byte(implSrc), 0o644); err != nil {
		t.Fatal(err)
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
	for _, dir := range []string{serverDir, implDir} {
		run(dir, tsc, "--noEmit", "-p", "tsconfig.json")
	}

	checkOut := run(serverDir, bun, "bundle.ts", "--check")
	if !strings.Contains(checkOut, "superschematic_versiongraph.wasm") {
		t.Errorf("bundle.ts --check output missing superschematic_versiongraph.wasm: %s", checkOut)
	}

	first, second := t.TempDir(), filepath.Join(t.TempDir(), "nested", "dir")
	run(serverDir, bun, "bundle.ts", first)
	run(serverDir, bun, "bundle.ts", second)
	for _, file := range []string{"main.js", "superscalar_wasm_bg.wasm", "superschematic_versiongraph.wasm"} {
		a, err := os.ReadFile(filepath.Join(first, file))
		if err != nil {
			t.Fatalf("bundle missing %s: %v", file, err)
		}
		b, err := os.ReadFile(filepath.Join(second, file))
		if err != nil || !bytes.Equal(a, b) {
			t.Errorf("%s differs across two bundles of the same graph worker: %v", file, err)
		}
	}
	for _, dir := range []string{first, second} {
		if _, err := os.Stat(filepath.Join(dir, "main.js.map")); err != nil {
			t.Fatalf("bundle missing main.js.map in %s: %v", dir, err)
		}
	}
	mainJS, err := os.ReadFile(filepath.Join(first, "main.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"./superscalar_wasm_bg.wasm", "./superschematic_versiongraph.wasm"} {
		if !bytes.Contains(mainJS, []byte(want)) {
			t.Errorf("graph worker main.js missing %s", want)
		}
	}

	workerd := filepath.Join(paths.HTTPRuntimeTypeScript, "test", "workerd", "node_modules", ".bin", "workerd")
	if _, err := os.Stat(workerd); err != nil {
		testpaths.RequireOrSkipTS(t, "workerd is not installed: run bun install --frozen-lockfile in runtime/http/typescript/test/workerd")
		return
	}

	runDir := t.TempDir()
	for _, file := range []string{"main.js", "superscalar_wasm_bg.wasm", "superschematic_versiongraph.wasm"} {
		data, err := os.ReadFile(filepath.Join(first, file))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, file), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const testerJS = `function check(ok, message) {
  if (!ok) throw new Error(message);
}

export default {
  async test(_ctrl, env) {
    const health = await env.API.fetch('http://api.internal/healthz');
    check(health.status === 200, 'healthz status = ' + health.status);

    // Exercise @superschematic/versiongraph/facade orderKeys inside workerd via
    // the statically imported superschematic_versiongraph.wasm module.
    const id = '11111111-1111-4111-8111-111111111111';
    const recipe = await env.API.fetch('http://api.internal/api/recipes/' + id, {
      headers: { authorization: 'Bearer writer' },
    });
    const recipeBody = await recipe.json();
    check(recipe.status === 200, 'getRecipe status = ' + recipe.status + ' ' + JSON.stringify(recipeBody));
    check(
      typeof recipeBody?.data?.title === 'string' && recipeBody.data.title.startsWith('keys:') && recipeBody.data.title.split(',').length === 3,
      'unexpected getRecipe title: ' + JSON.stringify(recipeBody),
    );

    // Exercise POST /api/mcp tools/list inside workerd.
    const mcp = await env.API.fetch('http://api.internal/api/mcp', {
      method: 'POST',
      headers: {
        authorization: 'Bearer releaser',
        'content-type': 'application/json',
        accept: 'application/json, text/event-stream',
      },
      body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/list' }),
    });
    check(mcp.status === 200, 'mcp status = ' + mcp.status);
    const sse = await mcp.text();
    check(sse.startsWith('event: message\ndata: '), 'unexpected mcp frame: ' + sse);
    const parsed = JSON.parse(sse.slice('event: message\ndata: '.length));
    const names = (parsed?.result?.tools ?? []).map(t => t.name).filter(n => n.startsWith('recipe_')).sort();
    check(names.length === 17 && names.includes('recipe_save') && names.includes('recipe_ref') && names.includes('recipe_release'), 'unexpected mcp tools: ' + JSON.stringify(names));

    console.log('graph worker fetch.ts under workerd: instantiated @superschematic/versiongraph from wasm module and served MCP tools');
  },
};
`
	const capnp = `using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "api", worker = .apiWorker),
    (name = "postgres", external = (address = "127.0.0.1:9", tcp = ())),
    (name = "tester", worker = .testerWorker),
  ],
);

const apiWorker :Workerd.Worker = (
  modules = [
    (name = "main.js", esModule = embed "main.js"),
    (name = "superscalar_wasm_bg.wasm", wasm = embed "superscalar_wasm_bg.wasm"),
    (name = "superschematic_versiongraph.wasm", wasm = embed "superschematic_versiongraph.wasm"),
  ],
  bindings = [
    (name = "FIXTURE_VERSION_GRAPH_DB_DATABASE", hyperdrive = (designator = "postgres", database = "test", user = "test", password = "test", scheme = "postgresql")),
    (name = "FIXTURE_VERSION_GRAPH_DB_DATABASE_HYPERDRIVE_BINDING", text = "FIXTURE_VERSION_GRAPH_DB_DATABASE"),
    (name = "FIXTURE_VERSION_GRAPH_DB_DATABASE_HYPERDRIVE_CONFIG", text = "a76a99bc342644deb02c38d66082262a"),
  ],
  compatibilityDate = "2026-09-15",
  compatibilityFlags = ["nodejs_compat"],
);

const testerWorker :Workerd.Worker = (
  modules = [(name = "tester.js", esModule = embed "tester.js")],
  bindings = [(name = "API", service = "api")],
  compatibilityDate = "2026-09-15",
);
`
	if err := os.WriteFile(filepath.Join(runDir, "tester.js"), []byte(testerJS), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "graph.capnp"), []byte(capnp), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(workerd, "test", "graph.capnp")
	cmd.Dir = runDir
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	if err != nil || testing.Verbose() {
		t.Logf("workerd test graph.capnp:\n%s", output)
	}
	if err != nil {
		t.Fatalf("workerd test graph.capnp exited %v", err)
	}
	if want := "graph worker fetch.ts under workerd: instantiated @superschematic/versiongraph from wasm module and served MCP tools"; !strings.Contains(string(output), want) {
		t.Errorf("workerd output missing %q:\n%s", want, output)
	}
}
