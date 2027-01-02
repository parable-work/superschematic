package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/sentinel"
	ir "github.com/parable-work/superschematic/ir"
)

const tsreaderTestdata = "../internal/loader/tsreader/testdata/services"

func TestBuildCommand_MissingDir(t *testing.T) {
	root := New(Config{})
	root.SetArgs([]string{"build", "/nonexistent/service"})

	err := root.Execute()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "service directory not found")
}

func TestBuildCommand_Summary(t *testing.T) {
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetArgs([]string{"build", filepath.Join(tsreaderTestdata, "fixture-db"), "--out", t.TempDir()})

	err := root.Execute()
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "Loaded schema fixture-db (kind DB)")
	assert.Contains(t, buf.String(), "types-go written to")
}

func TestBuildCommand_Profile(t *testing.T) {
	out := new(bytes.Buffer)
	errOut := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetArgs([]string{"build", filepath.Join(tsreaderTestdata, "fixture-db"), "--out", t.TempDir(), "--profile"})

	err := root.Execute()
	require.NoError(t, err)

	assert.Contains(t, out.String(), "Loaded schema fixture-db (kind DB)")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=build.load duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=tsreader.program duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=tsreader.program.host duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=tsreader.program.config duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=tsreader.program.create duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=tsreader.program.source-classify duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=generator.output.types-go duration_ms=")
}

func TestBuildCommand_EmitIR(t *testing.T) {
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetArgs([]string{"build", filepath.Join(tsreaderTestdata, "fixture-db"), "--emit-ir"})

	err := root.Execute()
	require.NoError(t, err)

	var ir map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &ir))
	assert.Equal(t, "fixture-db", ir["name"])
	assert.Equal(t, "DB", ir["kind"])

}

func TestBuildCommand_EmitsSentinel(t *testing.T) {
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetArgs([]string{"build", filepath.Join(tsreaderTestdata, "fixture-db"), "--out", t.TempDir()})

	err := root.Execute()
	require.NoError(t, err)
	// The fixture's sentinel is committed; emission must agree byte-for-byte.
	assert.Contains(t, buf.String(), "sentinel up to date")

	data, err := os.ReadFile(filepath.Join(tsreaderTestdata, "fixture-db", "src", "service.generated.ts"))
	require.NoError(t, err)
	assert.Equal(t, sentinel.Content("fixture-db", ir.SchemaKindDB, naming.Default(), nil), string(data))
}

// TestBuildCommand_TypesAnAPISentinelWithItsEnvVarsClass: an API's build
// knows its @envVars class, so the sentinel it writes is the typed handle
// (docs/stack-model.md, section 4.3).
func TestBuildCommand_TypesAnAPISentinelWithItsEnvVarsClass(t *testing.T) {
	// The service sits beside the tsreader fixtures for their tsconfig base.
	dir, err := os.MkdirTemp(tsreaderTestdata, "fixture-envvars-api-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	for rel, content := range map[string]string{
		"package.json":  `{ "name": "@schemas/fixture-envvars-api", "private": true }`,
		"tsconfig.json": `{ "extends": "../../tsconfig.base.json", "include": ["schema.config.ts", "src/**/*.ts"] }`,
		"schema.config.ts": `import { defineConfig, SchemaKind } from "@superschematic/schema-config";

export default defineConfig({ name: "fixture-envvars-api", kind: SchemaKind.API, outputs: {} });
`,
		"src/config.schema.ts": `import { envVars } from "@superschematic/schema-config";

@envVars
export abstract class FixtureEnvvarsApiConfig {
  LOG_LEVEL: string;
}
`,
	} {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	root := New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"build", dir, "--out", t.TempDir()})
	require.NoError(t, root.Execute())

	data, err := os.ReadFile(filepath.Join(dir, "src", "service.generated.ts"))
	require.NoError(t, err)
	want := sentinel.Content("fixture-envvars-api", ir.SchemaKindAPI, naming.Default(), &sentinel.ConfigType{Name: "FixtureEnvvarsApiConfig", Module: "./config.schema"})
	assert.Equal(t, want, string(data))
}

func TestBuildCommand_NoSentinelWithoutTSConfig(t *testing.T) {
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	dataService := "../loader/testdata/services/fixture-db-json"
	root.SetArgs([]string{"build", dataService, "--out", t.TempDir()})

	err := root.Execute()
	require.NoError(t, err)
	// Data-form services without a tsconfig.json have no TypeScript module
	// surface to import a sentinel through, so none is emitted.
	assert.NoFileExists(t, filepath.Join(dataService, "src", "service.generated.ts"))
	assert.NoFileExists(t, filepath.Join(dataService, "src", "index.ts"))
}

// TestBuildCommand_WithDepsBuildsClosureInOrder: one `build --with-deps
// <root>` builds the root's transitive dependencies (here fixture-db,
// reached only through authDb) before the root, and leaves unrelated
// siblings (fixture-general) alone.
func TestBuildCommand_WithDepsBuildsClosureInOrder(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-db", "fixture-api", "fixture-general")
	outDir := t.TempDir()
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build", "--with-deps", filepath.Join(servicesRoot, "fixture-api"), "--out", outDir})

	require.NoError(t, root.Execute())

	out := buf.String()
	assert.Contains(t, out, "Resolved 2 schema services for fixture-api: fixture-db, fixture-api")
	dbBuilt := strings.Index(out, "OK: fixture-db (built)")
	apiBuilt := strings.Index(out, "OK: fixture-api (built)")
	require.Positive(t, dbBuilt, "fixture-db must be built:\n%s", out)
	require.Positive(t, apiBuilt, "fixture-api must be built:\n%s", out)
	assert.Less(t, dbBuilt, apiBuilt, "the authDb builds before the API that depends on it")
	assert.NotContains(t, out, "fixture-general", "siblings outside the closure are not built")
	assert.Contains(t, out, "Built 2 schema services for fixture-api")

	assert.DirExists(t, filepath.Join(outDir, "types", "go", "fixture-db"))
	assert.DirExists(t, filepath.Join(outDir, "api", "fixture-api"))
	assert.NoDirExists(t, filepath.Join(outDir, "types", "typescript", "fixture-general"))
	assert.NoDirExists(t, filepath.Join(outDir, "types", "python", "fixture-general"))
	// The selected output root alone owns the closure's stamps.
	assert.FileExists(t, filepath.Join(outDir, ".build-stamps", "fixture-db"))
	assert.FileExists(t, filepath.Join(outDir, ".build-stamps", "fixture-api"))
	assert.NoFileExists(t, filepath.Join(outDir, ".build-stamps", "fixture-general"))
	assert.NoDirExists(t, filepath.Join(filepath.Dir(servicesRoot), "dist", ".build-stamps"))
}

func TestBuildCommand_WithDepsRejectsEmitIR(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-db")
	root := New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"build", "--with-deps", "--emit-ir", filepath.Join(servicesRoot, "fixture-db")})

	err := root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--emit-ir")
	assert.Contains(t, err.Error(), "--with-deps")
}

func TestBuildCommand_SchemaError(t *testing.T) {
	root := New(Config{})
	root.SetArgs([]string{"build", filepath.Join(tsreaderTestdata, "broken-illegal-import")})

	err := root.Execute()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot import @superschematic/db")
}

// TestBuildCommand_APILanguageOverridesTheTarget: --api-language builds the
// target's API server in another language than its config names (here
// fixture-nested-arrays-api, a Go server with Rust and TypeScript types),
// and accepts any case.
func TestBuildCommand_APILanguageOverridesTheTarget(t *testing.T) {
	// A Rust server's crate points at the http runtime through [paths],
	// which is relative to the repository root, the schemas root's parent.
	schemasRoot, err := filepath.Abs(filepath.Join(tsreaderTestdata, ".."))
	require.NoError(t, err)
	runtimeRust, err := filepath.Abs("../runtime/http/rust")
	require.NoError(t, err)
	rel, err := filepath.Rel(filepath.Dir(schemasRoot), runtimeRust)
	require.NoError(t, err)
	namingFile := filepath.Join(t.TempDir(), "superschematic.toml")
	require.NoError(t, os.WriteFile(namingFile, []byte("[paths]\nhttp_runtime_rust = \""+filepath.ToSlash(rel)+"\"\n"), 0o644))

	for flag, manifest := range map[string]string{"RUST": "Cargo.toml", "typescript": "package.json", "Go": "go.mod"} {
		t.Run(flag, func(t *testing.T) {
			outDir := t.TempDir()
			root := New(Config{})
			root.SetOut(new(bytes.Buffer))
			root.SetArgs([]string{"build", filepath.Join(tsreaderTestdata, "fixture-nested-arrays-api"), "--out", outDir, "--naming", namingFile, "--api-language", flag})

			require.NoError(t, root.Execute())
			assert.FileExists(t, filepath.Join(outDir, "api", "fixture-nested-arrays-api", manifest))
		})
	}
}

// TestBuildCommand_APILanguageNeedsItsTypes: the override is checked as a
// committed language is: a Rust server needs outputs.types.rust.
func TestBuildCommand_APILanguageNeedsItsTypes(t *testing.T) {
	root := New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"build", filepath.Join(tsreaderTestdata, "fixture-api"), "--out", t.TempDir(), "--api-language", "RUST"})

	err := root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "outputs.types")
}

func TestBuildCommand_APILanguageRefusesAnUnknownLanguageOrNoAPI(t *testing.T) {
	root := New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"build", filepath.Join(tsreaderTestdata, "fixture-api"), "--out", t.TempDir(), "--api-language", "COBOL"})
	err := root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `--api-language "COBOL": want GO, RUST or TYPESCRIPT`)

	root = New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"build", filepath.Join(tsreaderTestdata, "fixture-db"), "--out", t.TempDir(), "--api-language", "RUST"})
	err = root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--api-language RUST: fixture-db does not enable outputs.api")
}

// TestBuildCommand_APILanguageWithDepsAppliesToTheTargetOnly: with
// --with-deps the dependencies build as their configs say. fixture-db
// enables no outputs.api, so applying the override to it would refuse the
// build; only the target's server takes the flag.
func TestBuildCommand_APILanguageWithDepsAppliesToTheTargetOnly(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-db", "fixture-api")
	outDir := t.TempDir()
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build", "--with-deps", "--api-language", "go", filepath.Join(servicesRoot, "fixture-api"), "--out", outDir})

	require.NoError(t, root.Execute(), buf.String())
	assert.Contains(t, buf.String(), "Built 2 schema services for fixture-api")
	assert.FileExists(t, filepath.Join(outDir, "api", "fixture-api", "go.mod"))
	assert.DirExists(t, filepath.Join(outDir, "types", "go", "fixture-db"))
}
