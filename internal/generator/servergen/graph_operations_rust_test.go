package servergen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// The Rust graphs fixture (D138): fixture-graph-api, whose
// @graphOperations set serves the operations of fixture-version-graph-db's
// Recipe graph, built as a Rust API with its MCP endpoint, and
// graph-rs-stack, which serves it from its default server on the local
// target.
const (
	rsGraphsStackRoot  = "testdata/graphs/rust/services"
	rsGraphsStack      = "graph-rs-stack"
	rsGraphsServer     = "fixture-graph-api"
	rsGraphsDB         = "fixture-version-graph-db"
	rsGraphsGoldenRoot = "testdata/golden/graphs/rust"
)

// rsGraphsOrder is the order a build-all builds the fixture in.
var rsGraphsOrder = []string{rsGraphsDB, rsGraphsServer, rsGraphsStack}

// loadRustGraphsFixture loads the fixture with the core registry and
// stacktest's fake target. The API and its database are the loader's
// fixtures, whose configs it narrows to what the Rust server reads: the
// database's Rust types and Postgres DDL, with the Go types a DB service
// always generates, and the API's Rust types and server, with its MCP
// endpoint.
func loadRustGraphsFixture(t *testing.T) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range rsGraphsOrder {
		root := tsBehaviorsServicesRoot
		if name == rsGraphsStack {
			root = rsGraphsStackRoot
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	f.configs[rsGraphsDB].Outputs = map[string]any{
		"types": map[string]any{"go": enabled, "rust": enabled},
		"sql":   map[string]any{"dialects": []any{"postgres"}},
	}
	f.configs[rsGraphsServer].Outputs = map[string]any{
		"types": map[string]any{"rust": enabled},
		"api":   map[string]any{"enabled": true, "language": "RUST", "mcp": true},
	}
	return f
}

// rustGraphsFakePaths are rustFakePaths with the version-graph Rust engine
// crate at its place in a checkout at repoRoot, as this repository's
// naming file has it.
func rustGraphsFakePaths(repoRoot string) naming.LocalPaths {
	paths := rustFakePaths(repoRoot)
	paths.VersionGraphRust = filepath.Join(repoRoot, "runtime", "versiongraph", "rust-engine")
	return paths
}

// TestRustGraphOperationsServerGolden: the Rust server of fixture-graph-api
// builds its Implementations with the pool of fixture-version-graph-db, on
// which its graph operations run through the Recipe graph's Rust facade
// (D138), and its image's context takes in the version-graph Rust engine
// crate. A server that opens no pool on the graph database is refused.
// Outside -short, the generated workspace passes cargo check. Regenerate
// with:
//
//	go test ./internal/generator/servergen -run TestRustGraphOperationsServerGolden -update
func TestRustGraphOperationsServerGolden(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadRustGraphsFixture(t)
	core := filepath.Join(repoRoot, "runtime", "versiongraph", "rust")
	if err := os.MkdirAll(core, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(core, servergen.RustManifestFile), []byte("[workspace]\nmembers = [\"order-keys\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.build(t, repoRoot, rustGraphsFakePaths(repoRoot), rsGraphsOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	dir := servergen.ServerDir(out, rsGraphsStack, rsGraphsServer)
	files := map[string]string{}
	for _, file := range []string{servergen.RustManifestFile, servergen.RustMainFile, servergen.DockerFile, servergen.DockerIgnoreFile} {
		files[filepath.Join("server", rsGraphsStack, rsGraphsServer, filepath.FromSlash(file))] = filepath.Join(dir, filepath.FromSlash(file))
	}
	compareGoldens(t, rsGraphsGoldenRoot, files)

	read := func(file string) string {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	main := read(servergen.RustMainFile)
	for _, want := range []string{
		"fixture_version_graph_db_pool.clone()",
		"Implementations::new(",
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main.rs lacks %q:\n%s", want, main)
		}
	}
	manifest := read(servergen.RustManifestFile)
	if !strings.Contains(manifest, "schemas-fixture-graph-api-api") {
		t.Errorf("Cargo.toml does not depend on the API crate:\n%s", manifest)
	}
	ignore := read(servergen.DockerIgnoreFile)
	for _, crate := range []string{"rust-engine", "rust"} {
		if !strings.Contains(ignore, "!runtime/versiongraph/"+crate+"\n") {
			t.Errorf("the image's context does not take in runtime/versiongraph/%s:\n%s", crate, ignore)
		}
	}

	// PlanRust refuses a server whose API has graph operations on a
	// database it opens no pool on.
	t.Run("refuses server without graph database pool", func(t *testing.T) {
		planRoot := testpaths.TempDir(t)
		planOut := filepath.Join(planRoot, "schemas", "dist")
		paths := rustGraphsFakePaths(planRoot)
		reg := registry.New(naming.Default())
		db, err := loader.LoadService(filepath.Join(tsBehaviorsServicesRoot, rsGraphsDB), loader.WithRegistry(reg))
		if err != nil {
			t.Fatal(err)
		}
		schema, err := loader.LoadService(filepath.Join(tsBehaviorsServicesRoot, rsGraphsServer), loader.WithRegistry(reg))
		if err != nil {
			t.Fatal(err)
		}
		clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
		routes, err := apigen.Generate(schema, apigen.Options{
			SchemaName:     schema.Name,
			UpstreamSchema: db.Name,
			UpstreamIR:     db,
			Provider:       sessionauth.Provider{},
			Clock:          clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		apiDir := generator.APIDir(planOut, schema.Name)
		output, err := rustrestgen.Generate(schema, routes, rustrestgen.Options{
			SchemaName:   schema.Name,
			Dependencies: map[string]*ir.Schema{db.Name: db},
			TypesCrate:   naming.Default().RustTypesCrate(schema.Name),
			TypesDir:     generator.TypesDir(planOut, "rust", schema.Name),
			OutputDir:    apiDir,
			Clock:        clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := output.SetDeps(rustrestgen.DepsInfo{
			Database:           db.Name,
			DatabaseTypesCrate: naming.Default().RustTypesCrate(db.Name),
			DatabaseTypesPath:  "../../types/rust/" + db.Name,
		}); err != nil {
			t.Fatal(err)
		}
		output.HasEnvConfig = true
		config := &envgen.ConfigOutput{
			SchemaName: schema.Name,
			EnvConfig:  true,
			Derived:    []envgen.DerivedField{{Key: "FIXTURE_VERSION_GRAPH_DB_DATABASE", GoName: "FixtureVersionGraphDbDatabase", Kind: ir.EdgeSQL, Service: db.Name}},
		}
		impl, err := servergen.ReadRustImplementation(naming.Default(), output.SchemaName, filepath.Join(planRoot, "services", output.SchemaName, "rust"))
		if err != nil {
			t.Fatal(err)
		}
		output.Deps.Database = ""
		in := servergen.RustInput{
			Stack:      rsGraphsStack,
			Server:     rsGraphsServer,
			Dir:        servergen.ServerDir(planOut, rsGraphsStack, rsGraphsServer),
			OutputRoot: planOut,
			APIs: []servergen.RustAPIInput{{
				Output:         output,
				Routes:         routes,
				Config:         config,
				Dir:            apiDir,
				Implementation: impl,
			}},
			Naming:         naming.Default(),
			RepositoryRoot: planRoot,
			Paths:          paths,
		}
		if _, err := servergen.PlanRust(in); err == nil || !strings.Contains(err.Error(), "whose graph operations run on fixture-version-graph-db (D138), and opens no pool on it") {
			t.Errorf("PlanRust without the database's pool: %v", err)
		}
	})

	if testing.Short() {
		return
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust graph server check")
	}
	realRoot := testpaths.TempDir(t)
	paths := testpaths.Local(t)
	f = loadRustGraphsFixture(t)
	f.build(t, realRoot, paths, rsGraphsOrder...)
	realOut := filepath.Join(realRoot, "schemas", "dist")
	if _, err := os.Stat(filepath.Join(realOut, servergen.RustLockfileName)); err != nil {
		t.Fatalf("the stack's build wrote no lockfile: %v", err)
	}
	cargoCommand(t, cargo, realOut, rustTargetDir(t), "check", "--locked", "--workspace", "--quiet")
}
