package tsrestgen

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/importplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// requireOrSkipTSTooling decides what a missing TypeScript toolchain means:
// a skip locally, a failure in CI (SUPERSCHEMATIC_REQUIRE_TS_CHECKS=1), the
// same rule as sdkgen's compile gate.
func requireOrSkipTSTooling(t *testing.T, reason string) {
	t.Helper()
	testpaths.RequireOrSkipTS(t, reason)
}

// generatedTree is an API package materialized beside its type packages
// and linked to the real runtime and the scalar library, the way a
// consuming service sees it.
type generatedTree struct {
	bun        string
	apiDir     string
	runtimeDir string
	// root holds the tree; typesDirs maps each type package's name to its
	// directory.
	root      string
	typesDirs map[string]string
	// env is what runTest sets beside API_DIR, NAME=value.
	env []string
}

func link(t *testing.T, target, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatalf("create link parent %s: %v", name, err)
	}
	_ = os.RemoveAll(name)
	if err := os.Symlink(target, name); err != nil {
		t.Fatalf("symlink %s -> %s: %v", name, target, err)
	}
}

// installRuntime installs the http runtime's dependencies and builds it:
// its build script links the in-repository package it imports, and a
// consumer resolves the runtime to its compiled dist/. It returns the bun
// binary, the runtime directory and the in-repository runtime paths.
func installRuntime(t *testing.T) (string, string, naming.LocalPaths) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping TypeScript gate in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	testpaths.BuildHTTPRuntime(t, bunPath, paths)
	return bunPath, paths.HTTPRuntimeTypeScript, paths
}

// apiFixture is one API schema a compile gate materializes: its type
// packages are generated for the schema and for each dependency.
type apiFixture struct {
	name   string
	schema *ir.Schema
	deps   map[string]*ir.Schema
	// authDB is the authDb the schema's config names, loaded; nil for
	// none. Its type package is generated too.
	authDB *ir.Schema
	// endpoints is apigen's extraction for the schema.
	endpoints *apigen.APIOutput
	// mcp is outputs.api.mcp: the router serves its MCP endpoint (D81).
	mcp bool
	// registry is the registry the schemas were loaded with, which
	// declares the behaviors a database's tables compose (D103); nil for
	// the core one. tsgen writes a database's orm.ts with it.
	registry *registry.Registry
	// depsInfo is what the API's Deps holds (SetDeps), set before the package
	// is written; the zero value for an API whose generated code reads
	// none of it.
	depsInfo DepsInfo
	// sqlite generates the database packages for a DB service that lists
	// the sqlite dialect beside postgres: their orm-sqlite.ts too (D182).
	sqlite bool
	// importers is the plan of the API's @importer classes (#820), nil for
	// one with none.
	importers *importplan.Plan
}

// fixtureAPI is fixture-api with its fixture-db dependency.
func fixtureAPI(t *testing.T) apiFixture {
	t.Helper()
	apiSchema, dbSchema := loadFixtureAPI(t)
	return apiFixture{
		name:      "fixture-api",
		schema:    apiSchema,
		deps:      map[string]*ir.Schema{"fixture-db": dbSchema},
		endpoints: extractEndpoints(t, apiSchema, dbSchema),
	}
}

// materializeAPI generates the fixture's type packages (dependencies first)
// under one Bun workspace root and installs them once at that root, then
// generates the API package and links every peer it resolves by name: the
// type packages, the scalar library, the http runtime, and hono (from the
// runtime's own install so both sides see one copy of the framework).
func materializeAPI(t *testing.T, fixture apiFixture) *generatedTree {
	t.Helper()
	bunPath, runtimeDir, paths := installRuntime(t)

	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	names := naming.Default()
	typesRoot := filepath.Join(tempRoot, "types", "typescript")

	type typesCase struct {
		name   string
		schema *ir.Schema
		deps   map[string]*ir.Schema
		sqlite bool
	}
	var typesCases []typesCase
	depPackages := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(fixture.deps)) {
		typesCases = append(typesCases, typesCase{name: name, schema: fixture.deps[name], sqlite: fixture.sqlite})
		depPackages[name] = names.NpmTypesPackage(name)
	}
	if fixture.authDB != nil && fixture.deps[fixture.authDB.Name] == nil {
		typesCases = append(typesCases, typesCase{name: fixture.authDB.Name, schema: fixture.authDB})
	}
	typesCases = append(typesCases, typesCase{name: fixture.name, schema: fixture.schema, deps: fixture.deps})

	typesDirs := map[string]string{}
	for _, tc := range typesCases {
		tsOutput, err := tsgen.Generate(tc.schema, tsgen.Options{
			SchemaName:         tc.name,
			Dependencies:       tc.deps,
			DependencyPackages: depPackages,
			Registry:           fixture.registry,
			Clock:              fixedClock,
			SQLite:             tc.sqlite,
		})
		if err != nil {
			t.Fatalf("tsgen.Generate %s: %v", tc.name, err)
		}
		typesDir := filepath.Join(typesRoot, tc.name)
		if err := tsgen.SetScalarLibSpec(tsOutput, paths, typesDir); err != nil {
			t.Fatalf("set superscalar spec for %s: %v", tc.name, err)
		}
		if tsOutput.ORM != nil && tsOutput.ORM.Rules != nil {
			// orm.ts of a table whose fields are behaviors imports the
			// rules package's initSync, whose declarations and wasm module
			// are its dist/ (D103).
			testpaths.BuildRulesPackage(t, bunPath, paths)
		}
		if len(tsOutput.VersionGraphs) > 0 {
			// A graph's facade imports the version-graph package, whose
			// declarations and wasm module are its dist/ (D19, D138): a
			// test never builds it in place.
			for _, file := range []string{"facade.d.ts", "superschematic_versiongraph.wasm"} {
				if _, err := os.Stat(filepath.Join(paths.VersionGraphTypeScript, "dist", file)); err != nil {
					requireOrSkipTSTooling(t, fmt.Sprintf("build %s (bun install && bun run build) for the version-graph facade: %v", paths.VersionGraphTypeScript, err))
				}
			}
			if err := tsgen.SetVersionGraphLibSpec(tsOutput, paths, typesDir); err != nil {
				t.Fatalf("set version-graph spec for %s: %v", tc.name, err)
			}
		}
		if err := tsgen.WriteTypes(tsOutput, typesDir); err != nil {
			t.Fatalf("write types %s: %v", tc.name, err)
		}
		typesDirs[names.NpmTypesPackage(tc.name)] = typesDir
	}
	if err := (tsgen.WorkspaceRoot{OutputRoot: tempRoot, Paths: paths}).Write(); err != nil {
		t.Fatalf("write workspace root: %v", err)
	}
	install := exec.Command(bunPath, "install")
	install.Dir = tempRoot
	if out, err := install.CombinedOutput(); err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun install failed for the type packages of %s (likely offline): %v\n%s", fixture.name, err, out))
	}
	// Point the workspace's http-runtime entry (and any per-package copy) at
	// runtimeDir so type packages and the API package resolve the exact same
	// @superschematic/http-runtime instance (unique symbol brands and runtime
	// AsyncLocalStorage singletons such as TenantContext).
	runtimeRel := filepath.FromSlash(names.HTTPRuntimeNpmPackage)
	link(t, runtimeDir, filepath.Join(tempRoot, "node_modules", runtimeRel))
	for _, dir := range typesDirs {
		pkgRuntime := filepath.Join(dir, "node_modules", runtimeRel)
		if _, err := os.Lstat(pkgRuntime); err == nil {
			link(t, runtimeDir, pkgRuntime)
		}
	}

	output, err := Generate(fixture.schema, fixture.endpoints, Options{
		SchemaName:   fixture.name,
		Dependencies: fixture.deps,
		Clock:        fixedClock,
		AuthDB:       fixture.authDB,
		MCP:          fixture.mcp,
		Importers:    fixture.importers,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := output.SetDeps(fixture.depsInfo); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	apiDir := filepath.Join(tempRoot, "api", fixture.name)
	if err := WriteAPI(output, apiDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}

	modules := filepath.Join(apiDir, "node_modules")
	for name, dir := range typesDirs {
		link(t, dir, filepath.Join(modules, filepath.FromSlash(name)))
	}
	link(t, paths.ScalarTypeScript, filepath.Join(modules, names.ScalarNpmPackage))
	link(t, runtimeDir, filepath.Join(modules, filepath.FromSlash(names.HTTPRuntimeNpmPackage)))
	runtimeDeps := []string{"hono", "typescript", filepath.Join("@types", "node")}
	if output.DepsPool() {
		// deps.ts types Deps.db as pg's Pool, which the package peers on.
		runtimeDeps = append(runtimeDeps, "pg", filepath.Join("@types", "pg"))
	}
	for _, dep := range runtimeDeps {
		link(t, filepath.Join(runtimeDir, "node_modules", dep), filepath.Join(modules, dep))
	}
	return &generatedTree{bun: bunPath, apiDir: apiDir, runtimeDir: runtimeDir, root: tempRoot, typesDirs: typesDirs}
}

// typeCheck runs tsc over the generated package.
func (tree *generatedTree) typeCheck(t *testing.T) {
	t.Helper()
	tsc := filepath.Join(tree.runtimeDir, "node_modules", ".bin", "tsc")
	check := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
	check.Dir = tree.apiDir
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("generated API package does not type-check: %v\n%s", err, out)
	}
}

// stage copies testdata/<name> into the generated package, so its imports
// (hono, the runtime, the generated modules) resolve like a consumer's, and
// returns its path there. A .ts file staged before typeCheck is checked
// with the package.
func (tree *generatedTree) stage(t *testing.T, name string) string {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve current test file path")
	}
	source, err := os.ReadFile(filepath.Join(filepath.Dir(currentFile), "testdata", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	staged := filepath.Join(tree.apiDir, name)
	if err := os.WriteFile(staged, source, 0o644); err != nil {
		t.Fatalf("stage %s: %v", name, err)
	}
	return staged
}

// runTest stages testdata/<name> inside the generated package and runs it
// under bun with API_DIR set to the package.
func (tree *generatedTree) runTest(t *testing.T, name string) {
	t.Helper()
	testFile := tree.stage(t, name)
	cmd := exec.Command(tree.bun, "test", testFile)
	cmd.Dir = tree.apiDir
	cmd.Env = append(append(os.Environ(), "API_DIR="+tree.apiDir), tree.env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v\n%s", name, err, out)
	}
	if !strings.Contains(string(out), " 0 fail") {
		t.Fatalf("unexpected bun test summary for %s:\n%s", name, out)
	}
	if testing.Verbose() {
		t.Logf("%s:\n%s", name, out)
	}
}

// TestGeneratedAPICompiles type-checks the generated fixture-api package
// against locally generated type packages, the real runtime, and Hono, so a
// template that emits an invalid import or a signature the runtime does not
// offer fails here rather than in a consuming service.
func TestGeneratedAPICompiles(t *testing.T) {
	materializeAPI(t, fixtureAPI(t)).typeCheck(t)
}

// TestGeneratedRouterRuntime boots the generated router with stub
// implementations under bun and drives it over HTTP: envelopes, the strict
// body parser, the auth gate, parameter decoding, and the manual-route hook.
func TestGeneratedRouterRuntime(t *testing.T) {
	materializeAPI(t, fixtureAPI(t)).runTest(t, "router_runtime.test.ts")
}
