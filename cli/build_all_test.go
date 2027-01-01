package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/sentinel"
	"github.com/parable-work/superschematic/schemadeps"
)

func TestBuildAllCommand_ProfileJSONService(t *testing.T) {
	servicesRoot := prepareJSONServicesRoot(t)
	outDir := t.TempDir()
	out := new(bytes.Buffer)
	errOut := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir, "--profile"})

	err := root.Execute()
	require.NoError(t, err)
	assert.Contains(t, out.String(), "Discovered 1 schema services: fixture-db")
	assert.Contains(t, out.String(), "All 1 schema services built successfully")
	assert.Contains(t, out.String(), "Profile summary (top cumulative phases):")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=build.load duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=generator.output.types-go.generate duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=generator.output.types-go.write duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=generator.codegen.template duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=generator.codegen.format duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=generator.codegen.format.go duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=generator.output.types-go.codegen.format.go duration_ms=")
	assert.Contains(t, errOut.String(), "superschematic-profile service=fixture-db phase=generator.codegen.write duration_ms=")
	assert.DirExists(t, filepath.Join(outDir, "types", "go", "fixture-db"))
}

func TestBuildAllCommand_SkipFormatSuppressesFormatterProfiles(t *testing.T) {
	servicesRoot := prepareJSONServicesRoot(t)
	outDir := t.TempDir()
	out := new(bytes.Buffer)
	errOut := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir, "--profile", "--skip-format"})

	err := root.Execute()
	require.NoError(t, err)
	assert.Contains(t, out.String(), "All 1 schema services built successfully")
	assert.Contains(t, errOut.String(), "phase=generator.codegen.template")
	assert.Contains(t, errOut.String(), "phase=generator.codegen.write")
	assert.NotContains(t, errOut.String(), "phase=generator.codegen.format")
	assert.NotContains(t, errOut.String(), ".codegen.format")
	assert.DirExists(t, filepath.Join(outDir, "types", "go", "fixture-db"))
}

// TestBuildAllCommand_CacheSkipsUpToDateService also pins that the
// .deps.json graph is written from dist: the all-cached run builds nothing
// and still rewrites it.
func TestBuildAllCommand_CacheSkipsUpToDateService(t *testing.T) {
	servicesRoot := prepareJSONServicesRoot(t)
	outDir := t.TempDir()
	cacheRoot := t.TempDir()

	root := New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir, "--cache", "--cache-root", cacheRoot})
	require.NoError(t, root.Execute())

	depsPath := schemadeps.DepsPath(outDir)
	firstDeps, err := os.ReadFile(depsPath)
	require.NoError(t, err, "first build-all wrote no %s", schemadeps.DepsFileName)
	assert.Contains(t, string(firstDeps), "fixture-db")
	require.NoError(t, os.Remove(depsPath))

	out := new(bytes.Buffer)
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir, "--cache", "--cache-root", cacheRoot})

	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "OK: fixture-db (up to date")
	assert.NotContains(t, out.String(), "(built")
	assert.Contains(t, out.String(), "All 1 schema services built successfully")
	secondDeps, err := os.ReadFile(depsPath)
	require.NoError(t, err, "all-cached build-all did not rewrite %s", schemadeps.DepsFileName)
	assert.Equal(t, string(firstDeps), string(secondDeps))
}

// TestBuildAllCommand_CachedRunWritesTypeScriptWorkspaceRoot: the manifest
// that makes the generated TypeScript packages one Bun workspace
// belongs to no single service, so a restore from the cache does not bring
// it back. A run that builds nothing writes it anyway.
func TestBuildAllCommand_CachedRunWritesTypeScriptWorkspaceRoot(t *testing.T) {
	servicesRoot := prepareJSONServicesRoot(t)
	outDir := t.TempDir()
	cacheRoot := t.TempDir()
	// The output root is the Bun workspace root (D51).
	manifest := filepath.Join(outDir, "package.json")
	run := func() string {
		t.Helper()
		out := new(bytes.Buffer)
		root := New(Config{})
		root.SetOut(out)
		root.SetErr(new(bytes.Buffer))
		root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir, "--cache", "--cache-root", cacheRoot})
		require.NoError(t, root.Execute())
		return out.String()
	}

	run()
	want, err := os.ReadFile(manifest)
	require.NoError(t, err, "the first build-all wrote no workspace manifest")

	require.NoError(t, os.Remove(manifest))
	out := run()
	assert.Contains(t, out, "OK: fixture-db (up to date")
	got, err := os.ReadFile(manifest)
	require.NoError(t, err, "an up-to-date build-all did not write the workspace manifest")
	assert.Equal(t, string(want), string(got))

	require.NoError(t, os.RemoveAll(filepath.Join(outDir, "types")))
	require.NoError(t, os.Remove(manifest))
	out = run()
	assert.Contains(t, out, "OK: fixture-db (restored from cache")
	assert.NotContains(t, out, "(built")
	got, err = os.ReadFile(manifest)
	require.NoError(t, err, "a build-all that restored every service did not write the workspace manifest")
	assert.Equal(t, string(want), string(got))
}

// TestBuildAllCommand_DepsCopyFlag: --deps-copy writes the graph a second
// time, byte for byte, and every package in it names the service that
// produced it.
func TestBuildAllCommand_DepsCopyFlag(t *testing.T) {
	servicesRoot := prepareJSONServicesRoot(t)
	outDir := t.TempDir()
	copyPath := filepath.Join(t.TempDir(), "graph", "deps.json")
	out := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir, "--deps-copy", copyPath})

	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "Wrote "+copyPath)
	distBytes, err := os.ReadFile(schemadeps.DepsPath(outDir))
	require.NoError(t, err)
	copyBytes, err := os.ReadFile(copyPath)
	require.NoError(t, err)
	assert.Equal(t, string(distBytes), string(copyBytes))

	graph, err := schemadeps.Read(copyPath)
	require.NoError(t, err)
	require.NotEmpty(t, graph.Packages)
	for _, pkg := range graph.Packages {
		assert.Equal(t, "fixture-db", pkg.Service, "%s/%s at %s", pkg.Language, pkg.ID, pkg.Path)
	}
}

// TestBuildAllCommand_DepsCopyFromNaming: [deps] copy is relative to the
// repository root, the parent of the schemas root.
func TestBuildAllCommand_DepsCopyFromNaming(t *testing.T) {
	servicesRoot := prepareJSONServicesRoot(t)
	schemasRoot := filepath.Dir(servicesRoot)
	require.NoError(t, os.WriteFile(filepath.Join(schemasRoot, "superschematic.toml"), []byte("[deps]\ncopy = \"schemas/deps.json\"\n"), 0o644))
	outDir := t.TempDir()
	root := New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir})

	require.NoError(t, root.Execute())
	distBytes, err := os.ReadFile(schemadeps.DepsPath(outDir))
	require.NoError(t, err)
	copyBytes, err := os.ReadFile(filepath.Join(schemasRoot, "deps.json"))
	require.NoError(t, err, "[deps] copy was not written")
	assert.Equal(t, string(distBytes), string(copyBytes))
	assert.Contains(t, string(copyBytes), `"service": "fixture-db"`)
}

// TestBuildAllCommand_UnownedPackageFails: a package directory under the
// output root that no discovered service writes, such as one left by a
// removed service, fails the build and is named; the graph is not written.
func TestBuildAllCommand_UnownedPackageFails(t *testing.T) {
	servicesRoot := prepareJSONServicesRoot(t)
	outDir := t.TempDir()
	stale := filepath.Join(outDir, "types", "typescript", "removed")
	require.NoError(t, os.MkdirAll(stale, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stale, "package.json"), []byte(`{"name": "@schemas/removed-types"}`), 0o644))
	root := New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir})

	err := root.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not produced by any schema service")
	assert.Contains(t, err.Error(), "typescript/removed-types at types/typescript/removed")
	assert.NoFileExists(t, schemadeps.DepsPath(outDir))
}

// TestBuildAllCommand_PrunesDroppedOutputsAndClearsStaleAPILanguage pins
// issue #810: changing an API service from Go + TypeScript outputs to a
// TypeScript server alone prunes the dropped Go types and SDK directories and
// clears stale Go files from api/<service> while keeping node_modules and
// target, on build-all (cached and uncached) and on build, without wiping
// api/<service> on a same-language rebuild.
func TestBuildAllCommand_PrunesDroppedOutputsAndClearsStaleAPILanguage(t *testing.T) {
	tsOnlyConfig := func(name string) string {
		return fmt.Sprintf(`import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";

export default defineConfig({
  name: %q,
  kind: SchemaKind.API,
  outputs: {
    types: {
      [TargetLanguage.TypeScript]: { enabled: true }
    },
    api: { enabled: true, language: "TYPESCRIPT" },
    sdk: {
      [TargetLanguage.TypeScript]: { enabled: true }
    }
  }
});
`, name)
	}

	assertNoGoFiles := func(t *testing.T, dir string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, entry := range entries {
			assert.NotEqual(t, "go.mod", entry.Name(), "stale go.mod left in %s", dir)
			assert.NotEqual(t, "go.sum", entry.Name(), "stale go.sum left in %s", dir)
			assert.False(t, strings.HasSuffix(entry.Name(), ".go"), "stale Go file %s left in %s", entry.Name(), dir)
		}
	}

	t.Run("build-all without cache after new service", func(t *testing.T) {
		project := initTestProject(t)
		servicesRoot := filepath.Join(project, "schemas", "services")
		dist := filepath.Join(project, "schemas", "dist")

		out, err := runCoreCmd(t, "new", "service", "shop-api", "--kind", "API")
		require.NoError(t, err, out)

		apiDir := filepath.Join(dist, "api", "shop-api")
		assert.FileExists(t, filepath.Join(apiDir, "go.mod"))
		assert.FileExists(t, filepath.Join(apiDir, "routes.go"))
		assert.DirExists(t, filepath.Join(dist, "types", "go", "shop-api"))
		assert.DirExists(t, filepath.Join(dist, "sdk", "go", "shop-api"))

		// Preserve dependency/build caches across a server language switch.
		nodeDep := filepath.Join(apiDir, "node_modules", "pkg", "index.js")
		targetBin := filepath.Join(apiDir, "target", "debug", "artifact")
		require.NoError(t, os.MkdirAll(filepath.Dir(nodeDep), 0o755))
		require.NoError(t, os.WriteFile(nodeDep, []byte("module.exports = 1;\n"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Dir(targetBin), 0o755))
		require.NoError(t, os.WriteFile(targetBin, []byte("bin\n"), 0o644))

		cfgPath := filepath.Join(servicesRoot, "shop-api", "schema.config.ts")
		require.NoError(t, os.WriteFile(cfgPath, []byte(tsOnlyConfig("shop-api")), 0o644))

		out, err = runCoreCmd(t, "build-all", servicesRoot)
		require.NoError(t, err, out)
		assert.Contains(t, out, "pruned stale output sdk/go/shop-api")
		assert.Contains(t, out, "pruned stale output types/go/shop-api")
		assert.Contains(t, out, "cleared stale GO files")
		assert.NoDirExists(t, filepath.Join(dist, "types", "go", "shop-api"))
		assert.NoDirExists(t, filepath.Join(dist, "sdk", "go", "shop-api"))
		assertNoGoFiles(t, apiDir)
		assert.FileExists(t, filepath.Join(apiDir, "package.json"))
		assert.FileExists(t, filepath.Join(apiDir, "router.ts"))
		assert.FileExists(t, nodeDep)
		assert.FileExists(t, targetBin)
		assert.DirExists(t, filepath.Join(dist, "types", "typescript", "shop-api"))
		assert.DirExists(t, filepath.Join(dist, "sdk", "typescript", "shop-api"))

		graph, err := schemadeps.Read(schemadeps.DepsPath(dist))
		require.NoError(t, err)
		for _, pkg := range graph.Packages {
			assert.Equal(t, "typescript", pkg.Language, "unexpected non-typescript package %s/%s at %s", pkg.Language, pkg.ID, pkg.Path)
		}

		// Rebuilding the same language does not wipe api/<service>.
		sentinelFile := filepath.Join(apiDir, "keep-same-lang.txt")
		require.NoError(t, os.WriteFile(sentinelFile, []byte("keep\n"), 0o644))
		out, err = runCoreCmd(t, "build-all", servicesRoot)
		require.NoError(t, err, out)
		assert.NotContains(t, out, "cleared stale")
		assert.FileExists(t, sentinelFile)
		assert.FileExists(t, nodeDep)
		assert.FileExists(t, targetBin)
	})

	t.Run("single build command", func(t *testing.T) {
		project := initTestProject(t)
		serviceDir := filepath.Join(project, "schemas", "services", "shop-api")
		outDir := t.TempDir()

		out, err := runCoreCmd(t, "new", "service", "shop-api", "--kind", "API")
		require.NoError(t, err, out)

		out, err = runCoreCmd(t, "build", serviceDir, "--out", outDir)
		require.NoError(t, err, out)
		apiDir := filepath.Join(outDir, "api", "shop-api")
		assert.FileExists(t, filepath.Join(apiDir, "go.mod"))
		assert.DirExists(t, filepath.Join(outDir, "types", "go", "shop-api"))
		assert.DirExists(t, filepath.Join(outDir, "sdk", "go", "shop-api"))

		nodeDep := filepath.Join(apiDir, "node_modules", "pkg", "index.js")
		targetBin := filepath.Join(apiDir, "target", "debug", "artifact")
		require.NoError(t, os.MkdirAll(filepath.Dir(nodeDep), 0o755))
		require.NoError(t, os.WriteFile(nodeDep, []byte("module.exports = 1;\n"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Dir(targetBin), 0o755))
		require.NoError(t, os.WriteFile(targetBin, []byte("bin\n"), 0o644))

		cfgPath := filepath.Join(serviceDir, "schema.config.ts")
		require.NoError(t, os.WriteFile(cfgPath, []byte(tsOnlyConfig("shop-api")), 0o644))

		out, err = runCoreCmd(t, "build", serviceDir, "--out", outDir)
		require.NoError(t, err, out)
		assert.Contains(t, out, "pruned stale output sdk/go/shop-api")
		assert.Contains(t, out, "pruned stale output types/go/shop-api")
		assert.NoDirExists(t, filepath.Join(outDir, "types", "go", "shop-api"))
		assert.NoDirExists(t, filepath.Join(outDir, "sdk", "go", "shop-api"))
		assertNoGoFiles(t, apiDir)
		assert.FileExists(t, filepath.Join(apiDir, "package.json"))
		assert.FileExists(t, filepath.Join(apiDir, "router.ts"))
		assert.FileExists(t, nodeDep)
		assert.FileExists(t, targetBin)

		// Same-language rebuild via build does not wipe api/<service>.
		sentinelFile := filepath.Join(apiDir, "keep-same-lang.txt")
		require.NoError(t, os.WriteFile(sentinelFile, []byte("keep\n"), 0o644))
		out, err = runCoreCmd(t, "build", serviceDir, "--out", outDir)
		require.NoError(t, err, out)
		assert.FileExists(t, sentinelFile)
	})

	t.Run("build-all with cache across config switch and cache hit", func(t *testing.T) {
		project := initTestProject(t)
		servicesRoot := filepath.Join(project, "schemas", "services")
		dist := filepath.Join(project, "schemas", "dist")
		cacheRoot := t.TempDir()

		out, err := runCoreCmd(t, "new", "service", "shop-api", "--kind", "API")
		require.NoError(t, err, out)
		cfgPath := filepath.Join(servicesRoot, "shop-api", "schema.config.ts")
		goAndTSConfig, err := os.ReadFile(cfgPath)
		require.NoError(t, err)

		// Populate cache with the Go + TypeScript build.
		out, err = runCoreCmd(t, "build-all", servicesRoot, "--cache", "--cache-root", cacheRoot)
		require.NoError(t, err, out)
		assert.Contains(t, out, "OK: shop-api (built, cached)")

		// Switch to TypeScript-only: cache miss builds TS-only and prunes Go outputs.
		require.NoError(t, os.WriteFile(cfgPath, []byte(tsOnlyConfig("shop-api")), 0o644))
		out, err = runCoreCmd(t, "build-all", servicesRoot, "--cache", "--cache-root", cacheRoot)
		require.NoError(t, err, out)
		assert.Contains(t, out, "OK: shop-api (built, cached)")
		assert.NoDirExists(t, filepath.Join(dist, "types", "go", "shop-api"))
		assert.NoDirExists(t, filepath.Join(dist, "sdk", "go", "shop-api"))
		assertNoGoFiles(t, filepath.Join(dist, "api", "shop-api"))
		assert.FileExists(t, filepath.Join(dist, "api", "shop-api", "package.json"))

		// Switch back to Go + TypeScript: restored from cache.
		require.NoError(t, os.WriteFile(cfgPath, goAndTSConfig, 0o644))
		out, err = runCoreCmd(t, "build-all", servicesRoot, "--cache", "--cache-root", cacheRoot)
		require.NoError(t, err, out)
		assert.Contains(t, out, "OK: shop-api (restored from cache)")
		assert.DirExists(t, filepath.Join(dist, "types", "go", "shop-api"))
		assert.DirExists(t, filepath.Join(dist, "sdk", "go", "shop-api"))
		assert.FileExists(t, filepath.Join(dist, "api", "shop-api", "go.mod"))

		// Switch to TypeScript-only again: restored from cache AND prunes Go outputs.
		require.NoError(t, os.WriteFile(cfgPath, []byte(tsOnlyConfig("shop-api")), 0o644))
		out, err = runCoreCmd(t, "build-all", servicesRoot, "--cache", "--cache-root", cacheRoot)
		require.NoError(t, err, out)
		assert.Contains(t, out, "OK: shop-api (restored from cache)")
		assert.Contains(t, out, "pruned stale output sdk/go/shop-api")
		assert.Contains(t, out, "pruned stale output types/go/shop-api")
		assert.NoDirExists(t, filepath.Join(dist, "types", "go", "shop-api"))
		assert.NoDirExists(t, filepath.Join(dist, "sdk", "go", "shop-api"))
		assertNoGoFiles(t, filepath.Join(dist, "api", "shop-api"))
		assert.FileExists(t, filepath.Join(dist, "api", "shop-api", "package.json"))
	})
}

func TestBuildAllCommand_UncachedBuildWritesStamps(t *testing.T) {
	servicesRoot := prepareJSONServicesRoot(t)
	schemasRoot := filepath.Dir(servicesRoot)
	stamp := filepath.Join(schemasRoot, "dist", ".build-stamps", "fixture-db")

	root := New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build-all", servicesRoot})
	require.NoError(t, root.Execute())

	data, err := os.ReadFile(stamp)
	require.NoError(t, err, "a build without --cache must still write the service stamp")
	first := strings.TrimSpace(string(data))
	assert.Regexp(t, `^[0-9a-f]{64}$`, first)

	// The next uncached run clears the stamps and writes the same hash for
	// the same inputs.
	root.SetArgs([]string{"build-all", servicesRoot})
	require.NoError(t, root.Execute())
	data, err = os.ReadFile(stamp)
	require.NoError(t, err)
	assert.Equal(t, first, strings.TrimSpace(string(data)))
}

func TestBuildAllCommand_CacheRestoresEmptyStampedOutput(t *testing.T) {
	servicesRoot := prepareJSONServicesRoot(t)
	outDir := t.TempDir()
	cacheRoot := t.TempDir()

	root := New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir, "--cache", "--cache-root", cacheRoot})
	require.NoError(t, root.Execute())

	goOutput := filepath.Join(outDir, "types", "go", "fixture-db")
	require.NoError(t, os.RemoveAll(goOutput))
	require.NoError(t, os.MkdirAll(goOutput, 0o755))

	out := new(bytes.Buffer)
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir, "--cache", "--cache-root", cacheRoot})

	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "OK: fixture-db (restored from cache)")
	assert.FileExists(t, filepath.Join(goOutput, "go.mod"))
}

func TestBuildAllCommand_CacheIsolatesOutputRoots(t *testing.T) {
	const service = "fixture-db"
	typesFile := func(out string) string { return filepath.Join(out, "types", "go", service, "types.go") }
	stamp := func(out string) string { return filepath.Join(out, ".build-stamps", service) }
	read := func(t *testing.T, path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(data)
	}
	run := func(t *testing.T, services string, args ...string) string {
		t.Helper()
		out, err := runCoreCmd(t, append([]string{"build-all", services}, args...)...)
		require.NoError(t, err, out)
		return out
	}

	t.Run("uncached alternate build after edit", func(t *testing.T) {
		services := prepareJSONServicesRoot(t)
		dist := filepath.Join(filepath.Dir(services), "dist")
		other := t.TempDir()
		cached := []string{"--cache", "--cache-root", t.TempDir()}
		run(t, services, cached...)
		before := read(t, stamp(dist))
		schema := filepath.Join(services, "fixture-db-json", "src", "tenant.schema.json")
		edited := strings.ReplaceAll(read(t, schema), "seatCount", "memberCount")
		require.NoError(t, os.WriteFile(schema, []byte(edited), 0o644))
		run(t, services, "--out", other)
		assert.Contains(t, read(t, typesFile(other)), "MemberCount")
		assert.Contains(t, read(t, typesFile(dist)), "SeatCount")
		assert.Equal(t, before, read(t, stamp(dist)))
		assert.FileExists(t, stamp(other))

		// The new key must never be backfilled from the stale default output.
		assert.Contains(t, run(t, services, cached...), "OK: fixture-db (built, cached)")
		assert.Contains(t, read(t, typesFile(dist)), "MemberCount")
		require.NoError(t, os.RemoveAll(dist))
		assert.Contains(t, run(t, services, cached...), "OK: fixture-db (restored from cache)")
		assert.Contains(t, read(t, typesFile(dist)), "MemberCount")
	})

	t.Run("cached alternate build and restore outside checkout", func(t *testing.T) {
		services := prepareJSONServicesRoot(t)
		dist := filepath.Join(filepath.Dir(services), "dist")
		other := t.TempDir()
		cache := t.TempDir()
		run(t, services, "--cache", "--cache-root", cache)
		// A restore aimed at the wrong root would remove this file.
		marker := filepath.Join(filepath.Dir(typesFile(dist)), "marker")
		require.NoError(t, os.WriteFile(marker, nil, 0o644))
		cached := []string{"--out", other, "--cache", "--cache-root", cache}
		run(t, services, cached...)
		require.FileExists(t, typesFile(other))
		assert.FileExists(t, marker)
		assert.NotEqual(t, read(t, stamp(dist)), read(t, stamp(other)))
		require.NoError(t, os.RemoveAll(other))
		assert.Contains(t, run(t, services, cached...), "OK: fixture-db (restored from cache)")
		assert.FileExists(t, typesFile(other))
		assert.FileExists(t, stamp(other))
		assert.FileExists(t, marker)
	})
}

func TestBuildAllCommand_UsesSharedTypeScriptProgramByDefault(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-db")
	outDir := t.TempDir()
	out := new(bytes.Buffer)
	errOut := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir, "--profile"})

	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "Shared TypeScript program: 1 service(s)")
	assert.Contains(t, errOut.String(), "phase=tsreader.program.workspace-create")
	assert.NotContains(t, errOut.String(), "phase=tsreader.program.create")
}

func TestBuildAllCommand_IsolatedTypeScriptProgramsFallback(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-db")
	outDir := t.TempDir()
	out := new(bytes.Buffer)
	errOut := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(errOut)
	root.SetArgs([]string{"build-all", servicesRoot, "--out", outDir, "--profile", "--isolated-ts-programs"})

	require.NoError(t, root.Execute())
	assert.NotContains(t, out.String(), "Shared TypeScript program")
	assert.Contains(t, errOut.String(), "phase=tsreader.program.create")
	assert.NotContains(t, errOut.String(), "phase=tsreader.program.workspace-create")
}

// TestBuildAllCommand_SharedProgramCoversDataConfigTSService: a service with
// a data-form config and src/*.schema.ts files runs the TypeScript frontend,
// so the shared program build-all and build --with-deps open must cover it.
// Built over the schema.config.ts services alone, the program held none of
// fixture-json-config's schema files, and the service loaded with 0 types
// and no error.
func TestBuildAllCommand_SharedProgramCoversDataConfigTSService(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-db", "fixture-json-config")
	const loaded = "Loaded schema fixture-json-config (kind General): 1 types"

	out := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build-all", servicesRoot, "--out", t.TempDir()})
	require.NoError(t, root.Execute(), out.String())
	assert.Contains(t, out.String(), "Shared TypeScript program: 2 service(s)")
	assert.Contains(t, out.String(), loaded)

	out.Reset()
	root = New(Config{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build", "--with-deps", filepath.Join(servicesRoot, "fixture-json-config"), "--out", t.TempDir()})
	require.NoError(t, root.Execute(), out.String())
	assert.Contains(t, out.String(), "Resolved 2 schema services for fixture-json-config: fixture-db, fixture-json-config")
	assert.Contains(t, out.String(), loaded)
}

// TestBuildAllCommand_AliasedConfigImport: a distribution republishes the
// config package under its own name and maps that name onto it in
// [package_aliases]. build-all and build --with-deps discover services whose
// schema.config.ts imports the aliased name, and the sentinels build-all
// writes import it too.
func TestBuildAllCommand_AliasedConfigImport(t *testing.T) {
	servicesRoot := prepareTSServicesRoot(t, "fixture-db", "fixture-api")
	aliasConfigImports(t, servicesRoot, "@acme/schema-config", "fixture-db", "fixture-api")

	out := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build-all", servicesRoot, "--out", t.TempDir()})
	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "Discovered 2 schema services: fixture-db, fixture-api")
	generated, err := os.ReadFile(filepath.Join(servicesRoot, "fixture-db", "src", "service.generated.ts"))
	require.NoError(t, err)
	assert.Contains(t, string(generated), `from "@acme/schema-config"`)

	out.Reset()
	root = New(Config{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"build", "--with-deps", filepath.Join(servicesRoot, "fixture-api"), "--out", t.TempDir()})
	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "Resolved 2 schema services for fixture-api: fixture-db, fixture-api")
}

// aliasConfigImports rewrites each service's schema.config.ts to import the
// config package as alias, resolves alias to the same sources in the base
// tsconfig, and maps it onto the config package in the schemas root's
// naming file.
func aliasConfigImports(t *testing.T, servicesRoot string, alias string, services ...string) {
	t.Helper()
	schemasRoot := filepath.Dir(servicesRoot)
	basePath := filepath.Join(schemasRoot, "tsconfig.base.json")
	data, err := os.ReadFile(basePath)
	require.NoError(t, err)
	var base map[string]any
	require.NoError(t, json.Unmarshal(data, &base))
	paths := base["compilerOptions"].(map[string]any)["paths"].(map[string]any)
	paths[alias] = paths[sentinel.ConfigPackage]
	data, err = json.MarshalIndent(base, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(basePath, data, 0o644))

	for _, service := range services {
		path := filepath.Join(servicesRoot, service, "schema.config.ts")
		source, err := os.ReadFile(path)
		require.NoError(t, err)
		rewritten := strings.ReplaceAll(string(source), `from "`+sentinel.ConfigPackage+`"`, `from "`+alias+`"`)
		require.NotEqual(t, string(source), rewritten, "%s imports no config package", path)
		require.NoError(t, os.WriteFile(path, []byte(rewritten), 0o644))
	}

	toml := fmt.Sprintf("[package_aliases]\n%q = %q\n", alias, sentinel.ConfigPackage)
	require.NoError(t, os.WriteFile(filepath.Join(schemasRoot, "superschematic.toml"), []byte(toml), 0o644))
}

func prepareJSONServicesRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "schemas")
	servicesRoot := filepath.Join(root, "services")
	copyDir(t, "../loader/testdata/services/fixture-db-json", filepath.Join(servicesRoot, "fixture-db-json"))
	return servicesRoot
}

// prepareTSServicesRoot copies the named tsreader fixtures into a fresh
// schemas/services layout with a base tsconfig whose authoring-package and
// superscalar paths point back at this checkout.
func prepareTSServicesRoot(t *testing.T, fixtures ...string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "schemas")
	servicesRoot := filepath.Join(root, "services")
	for _, fixture := range fixtures {
		copyDir(t, filepath.Join(tsreaderTestdata, fixture), filepath.Join(servicesRoot, fixture))
	}
	baseConfig, err := os.ReadFile("../internal/loader/tsreader/testdata/tsconfig.base.json")
	require.NoError(t, err)
	packagesRoot, err := filepath.Abs("../packages")
	require.NoError(t, err)
	// superscalar resolves to the pinned checkout under third_party, not to a
	// packages member.
	scalarsRoot, err := filepath.Abs("../third_party/superscalar")
	require.NoError(t, err)
	baseConfigText := strings.ReplaceAll(string(baseConfig), "../../../../third_party/superscalar", filepath.ToSlash(scalarsRoot))
	baseConfigText = strings.ReplaceAll(baseConfigText, "../../../../packages", filepath.ToSlash(packagesRoot))
	require.NoError(t, os.WriteFile(filepath.Join(root, "tsconfig.base.json"), []byte(baseConfigText), 0o644))
	return servicesRoot
}

func copyDir(t *testing.T, src string, dst string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dst, 0o755))
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		if entry.IsDir() {
			copyDir(t, srcPath, dstPath)
			continue
		}
		data, err := os.ReadFile(srcPath)
		require.NoError(t, err)
		info, err := entry.Info()
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(dstPath, data, info.Mode()))
	}
}
