package generator

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

var updateNamingGolden = flag.Bool("update", false, "rewrite the naming golden manifests")

const namingFixtureDir = "testdata/naming"

// defaultCoordinateRE matches every default coordinate a manifest could
// carry: module roots, npm scope, Python module prefixes, crate prefixes,
// the runtime modules, the scalar library, the history actor setting and
// the vendor extension prefix.
var defaultCoordinateRE = regexp.MustCompile(`x-superschematic|superschematic\.history_actor_id|example\.com/schemas|@schemas/|schemas_types_|schemas_[a-z0-9_]+_sdk|schemas-[a-z0-9-]+-(types|sdk|api)|parable-work/superschematic|parable-work/superscalar|superschematic-http-runtime|@superschematic/http-runtime|@superschematic/versiongraph|@superschematic/rules|@superschematic/engine\b|superschematic[-_]versiongraph|\bsuperscalar\b`)

// TestRunWithFixtureNamingEmitsFixtureNames builds the fixture services with
// a superschematic.toml whose every value differs from the core defaults,
// scans every generated file for a default coordinate, and compares the
// emitted manifests (go.mod, package.json, pyproject.toml, Cargo.toml)
// against goldens. Regenerate the goldens with:
//
//	go test ./internal/generator -run TestRunWithFixtureNamingEmitsFixtureNames -update
func TestRunWithFixtureNamingEmitsFixtureNames(t *testing.T) {
	names, err := naming.LoadFile(filepath.Join(namingFixtureDir, naming.FileName))
	if err != nil {
		t.Fatalf("load fixture naming: %v", err)
	}
	// Every string coordinate must be set in the fixture: a key added to
	// Naming without a fixture value would otherwise keep its default and the
	// scan below would pass without exercising it. AuthProvider selects a
	// registered provider rather than naming an output, and the core
	// registers only one, so it is exempt. TypeComments and PrivateRemarks
	// say how the reader reads a comment and name no output, so they are
	// exempt too, as is ValuesSchemaWithoutEnvVars, which says whether a
	// file is written and names nothing in it, ToolAnyJSONNull, which says
	// whether a type list holds null and names nothing, Behaviors, the
	// directory of the project's own behaviors (D103's step 5), and the
	// unexported directory the file was read from.
	defaults := reflect.ValueOf(naming.Default())
	fixture := reflect.ValueOf(names)
	for i := 0; i < fixture.NumField(); i++ {
		field := fixture.Type().Field(i)
		if field.Type.Kind() != reflect.String || !field.IsExported() || field.Name == "AuthProvider" || field.Name == "TypeComments" || field.Name == "PrivateRemarks" || field.Name == "ValuesSchemaWithoutEnvVars" || field.Name == "ToolAnyJSONNull" || field.Name == "Behaviors" {
			continue
		}
		if fixture.Field(i).String() == defaults.Field(i).String() {
			t.Errorf("fixture %s leaves Naming.%s (%s) at its default %q", naming.FileName, field.Name, field.Tag.Get("toml"), defaults.Field(i).String())
		}
	}

	fixedClock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	outputRoot := t.TempDir()
	loadDependency := func(name string) (*ir.Schema, error) {
		return loader.LoadService(filepath.Join(tsFixtures, name))
	}

	// fixture-db enables go and typescript types; widen it to every type
	// language so each manifest template renders.
	dbSchema, dbCfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-db"))
	if err != nil {
		t.Fatalf("load fixture-db: %v", err)
	}
	dbCfg.Outputs["types"] = map[string]any{
		"go":         map[string]any{"enabled": true},
		"typescript": map[string]any{"enabled": true},
		"python":     map[string]any{"enabled": true},
		"rust":       map[string]any{"enabled": true},
	}
	if _, err := Run(dbSchema, dbCfg, Options{OutputRoot: outputRoot, Naming: names, Clock: fixedClock}); err != nil {
		t.Fatalf("run fixture-db: %v", err)
	}

	apiSchema, apiCfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-api"))
	if err != nil {
		t.Fatalf("load fixture-api: %v", err)
	}
	// Every SDK needs the types of its language.
	apiCfg.Outputs["types"] = map[string]any{
		"typescript": map[string]any{"enabled": true},
		"go":         map[string]any{"enabled": true},
		"python":     map[string]any{"enabled": true},
		"rust":       map[string]any{"enabled": true},
	}
	apiCfg.Outputs["sdk"] = map[string]any{
		"typescript": map[string]any{"enabled": true},
		"go":         map[string]any{"enabled": true},
		"python":     map[string]any{"enabled": true},
		"rust":       map[string]any{"enabled": true},
	}
	if _, err := Run(apiSchema, apiCfg, Options{
		OutputRoot:     outputRoot,
		Naming:         names,
		Clock:          fixedClock,
		LoadDependency: loadDependency,
	}); err != nil {
		t.Fatalf("run fixture-api: %v", err)
	}

	// The TypeScript API server shares api/<service> with the Go server, so
	// it is built into its own root under the scanned tree. It refuses an
	// encrypted operation that is not @manualRouteRegistration.
	manualEncryptedOperations(apiSchema)
	tsAPICfg := *apiCfg
	tsAPICfg.Outputs = map[string]any{}
	for key, value := range apiCfg.Outputs {
		tsAPICfg.Outputs[key] = value
	}
	tsAPICfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageTypeScript}
	if _, err := Run(apiSchema, &tsAPICfg, Options{
		OutputRoot:     filepath.Join(outputRoot, "typescript-api"),
		Naming:         names,
		Clock:          fixedClock,
		LoadDependency: loadDependency,
	}); err != nil {
		t.Fatalf("run fixture-api with the TypeScript server: %v", err)
	}

	// fixture-version-graph-db writes the version-graph shell into its ORM,
	// which imports the binding named by versiongraph_go_module and replaces
	// it with [paths] versiongraph_go, the graph's descriptor into its Go
	// types, the graph's facade into its TypeScript types, which import the
	// package named by versiongraph_npm_package and depend on it at [paths]
	// versiongraph_typescript, and the typed facade into its Rust types,
	// whose Cargo.toml depends on the engine named by versiongraph_rust_crate
	// at [paths] versiongraph_rust, and into its Python types, which import
	// the module named by versiongraph_python_module and whose
	// pyproject.toml depends on the distribution named by
	// versiongraph_pypi_dist at [paths] versiongraph_python. The paths
	// resolve against the output root, so the replace in the golden go.mod,
	// the file: spec in the golden package.json and the paths in the golden
	// Cargo.toml and pyproject.toml are the same on every machine.
	graphSchema, graphCfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-version-graph-db"))
	if err != nil {
		t.Fatalf("load fixture-version-graph-db: %v", err)
	}
	graphCfg.Outputs["types"] = map[string]any{
		"go":         map[string]any{"enabled": true},
		"typescript": map[string]any{"enabled": true},
		"python":     map[string]any{"enabled": true},
		"rust":       map[string]any{"enabled": true},
	}
	if _, err := Run(graphSchema, graphCfg, Options{
		OutputRoot: outputRoot,
		Naming:     names,
		Paths:      names.LocalPaths(outputRoot),
		Clock:      fixedClock,
	}); err != nil {
		t.Fatalf("run fixture-version-graph-db: %v", err)
	}
	for _, rel := range []string{"orm/fixture-version-graph-db/versiongraph_recipe.go", "types/go/fixture-version-graph-db/versiongraph/recipe.json", "types/typescript/fixture-version-graph-db/versiongraph/recipe.ts", "types/rust/fixture-version-graph-db/src/versiongraph_recipe.rs", "types/python/fixture-version-graph-db/acme_types_fixture_version_graph_db/versiongraph_recipe.py"} {
		if _, err := os.Stat(filepath.Join(outputRoot, rel)); err != nil {
			t.Errorf("fixture-version-graph-db wrote no %s: %v", rel, err)
		}
	}

	// fixture-env-go is a General service with Go types and an @envVars
	// class: build writes the standalone env-var loader, whose go.mod
	// replaces the scalar library and the schema IR the types module
	// requires with [paths] scalar_go and schema_ir.
	envSchema, envCfg, err := loader.LoadServiceWithConfig(filepath.Join("testdata", "services", "fixture-env-go"))
	if err != nil {
		t.Fatalf("load fixture-env-go: %v", err)
	}
	if _, err := Run(envSchema, envCfg, Options{
		OutputRoot: outputRoot,
		Naming:     names,
		Paths:      names.LocalPaths(outputRoot),
		Clock:      fixedClock,
	}); err != nil {
		t.Fatalf("run fixture-env-go: %v", err)
	}

	if err := filepath.WalkDir(outputRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		got, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if m := defaultCoordinateRE.Find(got); m != nil {
			rel, _ := filepath.Rel(outputRoot, path)
			t.Errorf("%s still carries the default coordinate %q", rel, m)
		}
		return nil
	}); err != nil {
		t.Fatalf("scan generated tree: %v", err)
	}

	// scalar_jsdoc_tag has no default; the fixture's value reaches the
	// TypeScript types.
	tsTypes, err := os.ReadFile(filepath.Join(outputRoot, "types/typescript/fixture-db/types/types.ts"))
	if err != nil {
		t.Fatalf("read generated types.ts: %v", err)
	}
	if !strings.Contains(string(tsTypes), "  /** @"+names.ScalarJSDocTag+" Identity.UUID */\n  id?: IdentityUUID | null;\n") {
		t.Errorf("types.ts does not carry the fixture's scalar JSDoc tag:\n%s", tsTypes)
	}

	// vendor_extension_prefix reaches values-schema.json and SDK tool documents.
	for _, check := range []struct {
		rel  string
		want string
	}{
		{"api/fixture-env-go/values-schema.json", `"` + names.VendorExtensionPrefix + `":`},
		{"sdk/typescript/fixture-api/tools/schema.json", `"` + names.VendorKey("scalar") + `"`},
	} {
		data, err := os.ReadFile(filepath.Join(outputRoot, check.rel))
		if err != nil {
			t.Fatalf("read generated %s: %v", check.rel, err)
		}
		if !strings.Contains(string(data), check.want) {
			t.Errorf("%s does not carry %s:\n%s", check.rel, check.want, data)
		}
	}

	manifests := []string{
		"types/go/fixture-db/go.mod",
		"package.json",
		"types/typescript/fixture-db/package.json",
		"types/python/fixture-db/pyproject.toml",
		"types/rust/fixture-db/Cargo.toml",
		"orm/fixture-db/go.mod",
		"types/go/fixture-version-graph-db/go.mod",
		"orm/fixture-version-graph-db/go.mod",
		"types/typescript/fixture-version-graph-db/package.json",
		"types/rust/fixture-version-graph-db/Cargo.toml",
		"types/python/fixture-version-graph-db/pyproject.toml",
		"api/fixture-env-go/go.mod",
		"api/fixture-api/go.mod",
		"types/typescript/fixture-api/package.json",
		"sdk/typescript/fixture-api/package.json",
		"sdk/go/fixture-api/go.mod",
		"sdk/python/fixture-api/pyproject.toml",
		"sdk/rust/fixture-api/Cargo.toml",
		"typescript-api/api/fixture-api/package.json",
	}
	goldenDir := filepath.Join(namingFixtureDir, "golden")
	for _, rel := range manifests {
		got, err := os.ReadFile(filepath.Join(outputRoot, rel))
		if err != nil {
			t.Errorf("read generated %s: %v", rel, err)
			continue
		}
		goldenPath := filepath.Join(goldenDir, rel)
		if *updateNamingGolden {
			if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
				t.Fatalf("create golden dir: %v", err)
			}
			if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
				t.Fatalf("write golden %s: %v", rel, err)
			}
			continue
		}
		want, err := os.ReadFile(goldenPath)
		if err != nil {
			t.Errorf("read golden %s: %v (run with -update to create)", rel, err)
			continue
		}
		if string(got) != string(want) {
			t.Errorf("%s differs from golden (run with -update to accept):\n--- got ---\n%s", rel, got)
		}
	}
}

func TestVendorExtensionPrefixCallersGoAPI(t *testing.T) {
	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-service-auth-api"))
	if err != nil {
		t.Fatalf("load fixture-service-auth-api: %v", err)
	}
	outputRoot := t.TempDir()
	names := naming.Naming{VendorExtensionPrefix: "x-acme"}
	if _, err := Run(schema, cfg, Options{
		OutputRoot: outputRoot,
		Naming:     names,
		Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}); err != nil {
		t.Fatalf("run fixture-service-auth-api: %v", err)
	}
	valuesPath := filepath.Join(outputRoot, "api/fixture-service-auth-api/values-schema.json")
	data, err := os.ReadFile(valuesPath)
	if err != nil {
		t.Fatalf("read %s: %v", valuesPath, err)
	}
	if !strings.Contains(string(data), `"x-acme":`) {
		t.Errorf("values-schema.json lacks x-acme extension:\n%s", data)
	}
	if strings.Contains(string(data), "x-superschematic") {
		t.Errorf("values-schema.json leaked default prefix:\n%s", data)
	}
}
