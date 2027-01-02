package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/buildcache"
	"github.com/parable-work/superschematic/internal/generator/sitegen"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"
)

func TestClosureStamps(t *testing.T) {
	services := prepareTSServicesRoot(t, "fixture-db", "fixture-api")
	dist := filepath.Join(filepath.Dir(services), "dist")
	api := filepath.Join(services, "fixture-api")
	// Keep the auth DB link but use operations both routers support.
	grid, err := os.ReadFile(filepath.Join(tsreaderTestdata, "fixture-nested-arrays-api", "src", "grid-api.schema.ts"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(api, "src", "tenant-api.schema.ts"), grid, 0o644))
	build := func(flags ...string) string {
		t.Helper()
		return runCLI(t, append([]string{"build", "--with-deps", api}, flags...)...)
	}
	runCLI(t, "build-all", services)
	out := build()
	require.Contains(t, out, "OK: fixture-db (up to date)")
	require.Contains(t, out, "OK: fixture-api (up to date)")
	require.NotContains(t, out, "Loaded schema")
	defaultKey := buildcache.ReadStamp(dist, "fixture-api")
	require.NotEmpty(t, defaultKey)

	// A language override affects only the root and must be reversible.
	out = build("--api-language", "typescript")
	require.Contains(t, out, "OK: fixture-api (built)")
	require.Contains(t, out, "OK: fixture-db (up to date)")
	require.NotEqual(t, defaultKey, buildcache.ReadStamp(dist, "fixture-api"))
	require.FileExists(t, filepath.Join(dist, "api", "fixture-api", "package.json"))
	require.Contains(t, build("--api-language", "typescript"), "OK: fixture-api (up to date)")
	require.Contains(t, build(), "OK: fixture-api (built)")
	require.Equal(t, defaultKey, buildcache.ReadStamp(dist, "fixture-api"))
	require.FileExists(t, filepath.Join(dist, "api", "fixture-api", "go.mod"))

	// A standalone build also changes the output, but writes no stamp.
	runCLI(t, "build", api, "--api-language", "typescript")
	require.Empty(t, buildcache.ReadStamp(dist, "fixture-api"))
	require.Contains(t, build(), "OK: fixture-api (built)")

	// Even a warm stamp cannot substitute for missing generated output.
	dir := filepath.Join(dist, "types", "go", "fixture-db")
	require.NoError(t, os.RemoveAll(dir))
	out = build()
	require.Contains(t, out, "OK: fixture-db (built)")
	require.Contains(t, out, "OK: fixture-api (up to date)")
	require.FileExists(t, filepath.Join(dir, "types.go"))

	// An auth DB change invalidates both it and the API.
	require.NoError(t, os.WriteFile(filepath.Join(services, "fixture-db", "README.md"), []byte("changed"), 0o644))
	out = build()
	require.Contains(t, out, "OK: fixture-db (built)")
	require.Contains(t, out, "OK: fixture-api (built)")
	require.Contains(t, build(), "OK: fixture-api (up to date)")
}

func TestClosureScaffoldAndFailedStage(t *testing.T) {
	repo, services := prepareDepsServicesRoot(t)
	dir := filepath.Join(services, "deps-orders")
	args := []string{"build", "--with-deps", dir}
	runCLI(t, args...)
	out := runCLI(t, append(args, "--scaffold")...)
	require.Contains(t, out, "OK: deps-db (up to date)")
	require.Contains(t, out, "OK: deps-catalog (built)")
	require.FileExists(t, filepath.Join(repo, "go", "deps-catalog", "implementation.go"))
	require.NotContains(t, runCLI(t, args...), "(built)")

	// Force a write failure in a split service and then revert the input.
	// The old stamp must not make a partially written service look current.
	dist := filepath.Join(filepath.Dir(services), "dist")
	catalog := "deps-catalog"
	input := filepath.Join(services, catalog, "README.md")
	require.NoError(t, os.WriteFile(input, []byte("change"), 0o644))
	output := filepath.Join(dist, "api", catalog)
	require.NoError(t, os.RemoveAll(output))
	require.NoError(t, os.WriteFile(output, []byte("blocked"), 0o644))
	_, _, err := runCommand(t, args...)
	require.Error(t, err)
	require.Empty(t, buildcache.ReadStamp(dist, catalog))
	require.NoError(t, os.Remove(input))
	require.NoError(t, os.Remove(output))
	require.NoError(t, os.Mkdir(output, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(output, "partial.go"), []byte("package partial\n"), 0o644))
	require.Contains(t, runCLI(t, args...), "OK: deps-catalog (built)")
}

func TestStackClosureReusesVersion(t *testing.T) {
	services := prepareStackServicesRoot(t)
	repo := filepath.Dir(filepath.Dir(services))
	a := &app{exts: []registry.Extension{&stacktest.Extension{}}}
	build := func(output string, workers bool) (*schemaVersion, string) {
		t.Helper()
		cmd := New(Config{})
		var log bytes.Buffer
		cmd.SetOut(&log)
		cmd.SetErr(&log)
		p, err := openStackProject(cmd, a, filepath.Join(services, "shop-stack"), output, "")
		require.NoError(t, err)
		version, err := p.openVersion()
		require.NoError(t, err)
		t.Cleanup(version.close)
		schema, cfg, err := version.load("shop-stack")
		require.NoError(t, err)
		program := version.programs
		require.NotNil(t, program)
		require.NoError(t, p.build(cmd, version, workers), log.String())
		require.Same(t, program, version.programs)
		require.Same(t, schema, version.schemas["shop-stack"])
		require.Same(t, cfg, version.configs["shop-stack"])
		return version, log.String()
	}
	models := func(version *schemaVersion) {
		t.Helper()
		env := &ir.ResolvedEnvironment{Deployables: []*ir.ResolvedDeployable{{
			Kind: ir.DeployableDatabase, Dialect: "postgres", Services: []ir.ServiceRef{{Name: "shop-db"}},
		}}}
		hosted, err := version.writeModels(env, t.TempDir())
		require.NoError(t, err)
		require.Same(t, version.schemas["shop-db"], hosted["shop-db"].Schema)
		require.NotNil(t, hosted["shop-db"].Model)
		version.close()
	}
	version, _ := build("", false)
	db := version.schemas["shop-db"]
	require.NotNil(t, db)
	models(version)
	require.Same(t, db, version.schemas["shop-db"])

	version, out := build("", false)
	require.NotContains(t, out, "(built)")
	require.Nil(t, version.schemas["shop-db"], "unchanged DB loads on demand for its model")
	models(version)
	_, out = build("", true)
	require.Contains(t, out, "OK: shop-stack (built)")
	require.Contains(t, out, "OK: shop-db (up to date)")
	_, out = build("", true)
	require.Contains(t, out, "OK: shop-stack (up to date)")

	// One missing environment must be repaired even with others present.
	// Unrelated files added by tools do not make the service stale.
	env := stack.EnvironmentPath(filepath.Join(repo, "schemas", "dist"), "shop-stack", "Preview")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(env), "extra.txt"), []byte("extra"), 0o644))
	_, out = build("", true)
	require.Contains(t, out, "OK: shop-stack (up to date)")
	require.NoError(t, os.Remove(env))
	_, out = build("", true)
	require.Contains(t, out, "OK: shop-stack (built)")
	require.FileExists(t, env)

	// Site config and implementation scaffolds live outside generated output.
	config := filepath.Join(repo, "web", "shop-web", sitegen.ConfigFile)
	require.NoError(t, os.Remove(config))
	impl := filepath.Join(repo, "go", "shop-api")
	require.NoError(t, os.RemoveAll(impl))
	_, out = build("", true)
	require.Contains(t, out, "OK: shop-web (built)")
	require.Contains(t, out, "OK: shop-stack (built)")
	require.FileExists(t, config)
	require.FileExists(t, filepath.Join(impl, "implementation.go"))

	alternate := t.TempDir()
	build(alternate, false)
	_, out = build(alternate, false)
	require.Contains(t, out, "OK: shop-web (built)")
	require.Contains(t, out, "OK: shop-api (up to date)")
}

func TestStackClosureRefreshesImplementationMirrors(t *testing.T) {
	for _, tc := range []struct {
		name, stack, api, source, file string
		services                       map[string]string
	}{
		{"Rust", "rq-stack", "rq-stock", "rust", "src/lib.rs", rqServices(5410, 5411, 5412)},
		{"TypeScript", "tq-stack", "tq-shop", "typescript", "index.ts", tqServices(5420, 5421, 5422)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			services := filepath.Join(repo, "schemas", "services")
			writeFiles(t, services, tc.services)
			output := filepath.Join(repo, "schemas", "dist")
			if tc.name == "TypeScript" {
				output = t.TempDir() // Only alternate Bun workspaces use a mirror.
			} else {
				writeRustRuntimePaths(t, filepath.Dir(services))
			}
			runCLI(t, "build-all", services, "--out", output)
			impl := filepath.Join(repo, tc.source, tc.api, tc.file)
			original, err := os.ReadFile(impl)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(impl, append(original, []byte("\n// implementation edit\n")...), 0o644))

			cmd := New(Config{})
			var log bytes.Buffer
			cmd.SetOut(&log)
			cmd.SetErr(&log)
			p, err := openStackProject(cmd, &app{}, filepath.Join(services, tc.stack), output, "")
			require.NoError(t, err)
			version, err := p.openVersion()
			require.NoError(t, err)
			defer version.close()
			require.NoError(t, p.build(cmd, version, false), log.String())
			require.Contains(t, log.String(), "OK: "+tc.api+" (up to date)")
			mirror, err := os.ReadFile(filepath.Join(output, "impl", tc.api, tc.file))
			require.NoError(t, err)
			require.Contains(t, string(mirror), "// implementation edit")
		})
	}
}
