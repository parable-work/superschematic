package generator

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/mcptools"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/standalonegen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The standalone package's fixtures (#1098): fixture-tracker-api, whose
// operations the build serves from the tables of fixture-tracker-db and
// whose every operation is a tool, built as a TypeScript API that serves
// its MCP endpoint.
const (
	standaloneAPI = "fixture-tracker-api"
	standaloneDB  = "fixture-tracker-db"
)

// standaloneServices loads db and api, a DB service and the API over it,
// with the API's outputs a TypeScript server that serves its MCP endpoint
// and, with standalone, writes its standalone package.
func standaloneServices(t *testing.T, db, api string, standalone bool) (map[string]*ir.Schema, map[string]*schemaconfig.SchemaConfig) {
	t.Helper()
	schemas := map[string]*ir.Schema{}
	configs := map[string]*schemaconfig.SchemaConfig{}
	for _, name := range []string{db, api} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		schemas[name], configs[name] = schema, cfg
	}
	server := map[string]any{"enabled": true, "language": APILanguageTypeScript, "mcp": true}
	if standalone {
		server["standalone"] = true
	}
	configs[api].Outputs = map[string]any{
		"types": map[string]any{LangTypeScript: map[string]any{"enabled": true}},
		"api":   server,
	}
	return schemas, configs
}

// runStandalone runs the generators of services, in order, into
// outputRoot.
func runStandalone(t *testing.T, outputRoot string, schemas map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig, opts Options, services ...string) {
	t.Helper()
	opts.OutputRoot = outputRoot
	opts.Naming = naming.Default()
	if opts.Clock == nil {
		opts.Clock = codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	}
	opts.LoadDependency = func(name string) (*ir.Schema, error) {
		if schema, ok := schemas[name]; ok {
			return schema, nil
		}
		return nil, fmt.Errorf("no fixture %s", name)
	}
	opts.DependencyConfig = func(name string) (*schemaconfig.SchemaConfig, bool) {
		cfg, ok := configs[name]
		return cfg, ok
	}
	for _, service := range services {
		if _, err := Run(schemas[service], configs[service], opts); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}
}

// treeOf reads every file under root, by its path from it.
func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestStandaloneIsOptIn: an API without outputs.api.standalone writes no
// standalone package and its output root's workspace lists none; with it,
// the build writes the package's five files beside the API's, which do
// not change, and the root lists the package; and with it off again the
// package goes and the output root is byte for byte what it was (#1098).
func TestStandaloneIsOptIn(t *testing.T) {
	outputRoot := filepath.Join(t.TempDir(), "schemas", "dist")
	dir := StandaloneDir(outputRoot, standaloneAPI)
	if want := filepath.Join(outputRoot, "standalone", standaloneAPI); dir != want {
		t.Fatalf("StandaloneDir = %s, want %s", dir, want)
	}

	schemas, off := standaloneServices(t, standaloneDB, standaloneAPI, false)
	runStandalone(t, outputRoot, schemas, off, Options{}, standaloneAPI)
	before := treeOf(t, outputRoot)
	if _, err := os.Stat(filepath.Join(outputRoot, standalonegen.Root)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an API without outputs.api.standalone has a standalone directory: %v", err)
	}
	if strings.Contains(before["package.json"], tsgen.StandalonePackagePattern) {
		t.Errorf("the workspace of an output root with no standalone package lists %s:\n%s", tsgen.StandalonePackagePattern, before["package.json"])
	}

	_, on := standaloneServices(t, standaloneDB, standaloneAPI, true)
	runStandalone(t, outputRoot, schemas, on, Options{}, standaloneAPI)
	with := treeOf(t, outputRoot)
	var written []string
	for name := range with {
		if rel, ok := strings.CutPrefix(name, standalonegen.Root+"/"+standaloneAPI+"/"); ok {
			written = append(written, rel)
			continue
		}
		if name == "package.json" {
			continue
		}
		if with[name] != before[name] {
			t.Errorf("outputs.api.standalone changed %s", name)
		}
	}
	slices.Sort(written)
	if want := []string{standalonegen.BundleScriptFile, standalonegen.EntryFile, standalonegen.ManifestFile, standalonegen.OpenAPIFile, standalonegen.PackageFile}; !slices.Equal(written, want) {
		t.Errorf("the standalone package holds %v, want %v", written, want)
	}
	if len(with) != len(before)+len(written) {
		t.Errorf("outputs.api.standalone added %d files, and its package holds %d", len(with)-len(before), len(written))
	}
	var root struct {
		Workspaces []string `json:"workspaces"`
	}
	if err := json.Unmarshal([]byte(with["package.json"]), &root); err != nil || !slices.Contains(root.Workspaces, tsgen.StandalonePackagePattern) {
		t.Errorf("the workspace does not list %s: %v\n%s", tsgen.StandalonePackagePattern, err, with["package.json"])
	}

	// The build cache's surface holds the package while the switch is on.
	for _, cfg := range []*schemaconfig.SchemaConfig{off[standaloneAPI], on[standaloneAPI]} {
		dirs, err := ExpectedOutputDirs(outputRoot, cfg, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if standalone := cfg == on[standaloneAPI]; slices.Contains(dirs, dir) != standalone {
			t.Errorf("ExpectedOutputDirs with standalone %v = %v", standalone, dirs)
		}
	}

	runStandalone(t, outputRoot, schemas, off, Options{}, standaloneAPI)
	if after := treeOf(t, outputRoot); !maps.Equal(after, before) {
		t.Errorf("with outputs.api.standalone off again the output root holds %v, and held %v", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
	}
	if _, err := os.Stat(filepath.Join(outputRoot, standalonegen.Root)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("with outputs.api.standalone off again the output root keeps its standalone directory: %v", err)
	}
}

// catalogExtension is a test-only extension, a host's catalog: it adds its
// metadata to each tool and to each operation through the registry's two
// hooks, as a downstream gateway would without a change to the core.
type catalogExtension struct{}

func (catalogExtension) Name() string { return "catalog" }

func (catalogExtension) Register(r *registry.Registry) error {
	err := r.RegisterToolHook(registry.ToolHook{
		Name:      "catalog-tools",
		Extension: "catalog",
		// A _meta entry of each visible tool, which tools/list answers.
		Edit: func(_ *ir.Schema, tools *registry.ToolSet) error {
			for i := range tools.Tools {
				mcp := tools.Tools[i].MCP
				if mcp == nil || mcp.Hidden {
					continue
				}
				meta := maps.Clone(mcp.Meta)
				if meta == nil {
					meta = map[string]any{}
				}
				meta["acme/catalog"] = map[string]any{"section": tools.Tools[i].Namespace}
				mcp.Meta = meta
			}
			return nil
		},
		// Keys of each tool's entries in the tool documents.
		Entry: func(_ *ir.Schema, tool registry.ToolEntry) (registry.ToolEntryKeys, error) {
			keys := registry.ToolEntryKeys{
				Tool:  []registry.ToolKeyValue{{Key: "x-acme-normalizer", Value: map[string]any{"version": 2, "tool": tool.Name}}},
				Audit: []registry.ToolKeyValue{{Key: "x-acme-audited", Value: true}},
			}
			if tool.MCP != nil {
				keys.MCP = []registry.ToolKeyValue{{Key: "x-acme-tier", Value: "standard"}}
			}
			return keys, nil
		},
	})
	if err != nil {
		return err
	}
	return r.RegisterOpenAPIHook(registry.OpenAPIHook{
		Name:      "catalog-openapi",
		Extension: "catalog",
		Edit: func(_ *ir.Schema, doc map[string]any) error {
			doc["x-acme-gateway"] = map[string]any{"catalog": "tracker"}
			paths, _ := doc["paths"].(map[string]any)
			for _, item := range paths {
				methods, _ := item.(map[string]any)
				for _, operation := range methods {
					if op, ok := operation.(map[string]any); ok && op["operationId"] != nil {
						op["x-acme-catalog"] = map[string]any{"owner": "tracker-team", "operation": op["operationId"]}
					}
				}
			}
			return nil
		},
	})
}

// TestStandaloneManifestCarriesTheHooks: what an extension's tool hook and
// OpenAPI hook add reaches mcp-manifest.json (#1098): a tool's _meta entry,
// which the table the router serves carries too; the keys the hook adds to
// the tool's entries in the tool documents; and the x- keys the OpenAPI
// hook writes on the tool's operation and at the document's root. The
// manifest of a build with no extension has none of them.
func TestStandaloneManifestCarriesTheHooks(t *testing.T) {
	manifestOf := func(reg *registry.Registry) (mcptools.Manifest, string) {
		outputRoot := filepath.Join(t.TempDir(), "dist")
		schemas, configs := standaloneServices(t, standaloneDB, standaloneAPI, true)
		runStandalone(t, outputRoot, schemas, configs, Options{Registry: reg}, standaloneAPI)
		data, err := os.ReadFile(filepath.Join(StandaloneDir(outputRoot, standaloneAPI), standalonegen.ManifestFile))
		if err != nil {
			t.Fatal(err)
		}
		var manifest mcptools.Manifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			t.Fatal(err)
		}
		return manifest, outputRoot
	}

	plain, _ := manifestOf(nil)
	if len(plain.Tools) == 0 || len(plain.OpenAPIExtensions) != 0 {
		t.Fatalf("the core's manifest has %d tools and the root keys %v", len(plain.Tools), plain.OpenAPIExtensions)
	}
	for _, tool := range plain.Tools {
		if tool.Meta["acme/catalog"] != nil || len(tool.Extensions.Tool)+len(tool.Extensions.MCP)+len(tool.Extensions.Audit) != 0 || tool.OpenAPIExtensions["x-acme-catalog"] != nil {
			t.Fatalf("%s carries an extension's metadata with no extension: %+v", tool.Name, tool)
		}
	}

	reg, err := Assemble(naming.Default(), catalogExtension{})
	if err != nil {
		t.Fatal(err)
	}
	hooked, outputRoot := manifestOf(reg)
	if len(hooked.Tools) != len(plain.Tools) {
		t.Fatalf("the manifest has %d tools with the extension and %d without", len(hooked.Tools), len(plain.Tools))
	}
	if want := map[string]any{"x-acme-gateway": map[string]any{"catalog": "tracker"}}; !jsonEqual(hooked.OpenAPIExtensions, want) {
		t.Errorf("the document's x- keys = %v, want %v", hooked.OpenAPIExtensions, want)
	}
	for _, tool := range hooked.Tools {
		// The hook's _meta entry names the tool's namespace, and the key
		// its Entry derives from the tool's name in the tool documents:
		// the namespace, a dot and the operation.
		section, _ := tool.Meta["acme/catalog"].(map[string]any)
		namespace, _ := section["section"].(string)
		if namespace == "" || len(section) != 1 {
			t.Errorf("%s's _meta lacks the tool hook's entry: %v", tool.Name, tool.Meta)
			continue
		}
		if want := map[string]any{"x-acme-normalizer": map[string]any{"version": 2, "tool": namespace + "." + tool.Operation.Key}}; !jsonEqual(tool.Extensions.Tool, want) {
			t.Errorf("%s's tool keys = %v, want %v", tool.Name, tool.Extensions.Tool, want)
		}
		if want := map[string]any{"x-acme-tier": "standard"}; !jsonEqual(tool.Extensions.MCP, want) {
			t.Errorf("%s's mcp record keys = %v, want %v", tool.Name, tool.Extensions.MCP, want)
		}
		if want := map[string]any{"x-acme-audited": true}; !jsonEqual(tool.Extensions.Audit, want) {
			t.Errorf("%s's audit keys = %v, want %v", tool.Name, tool.Extensions.Audit, want)
		}
		if want := map[string]any{"owner": "tracker-team", "operation": tool.Operation.OperationID}; !jsonEqual(tool.OpenAPIExtensions["x-acme-catalog"], want) {
			t.Errorf("%s's operation keys = %v, want x-acme-catalog %v", tool.Name, tool.OpenAPIExtensions, want)
		}
	}

	// The table the router serves carries the same _meta, and openapi.json
	// the same keys: the manifest reads both, it does not make them.
	table, err := os.ReadFile(filepath.Join(APIDir(outputRoot, standaloneAPI), tsrestgen.MCPFile))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(table), `"acme/catalog"`); got != len(hooked.Tools) {
		t.Errorf("mcp.ts carries the tool hook's _meta entry on %d of %d tools", got, len(hooked.Tools))
	}
	document, err := os.ReadFile(filepath.Join(StandaloneDir(outputRoot, standaloneAPI), standalonegen.OpenAPIFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"x-acme-gateway"`, `"x-acme-catalog"`} {
		if !bytes.Contains(document, []byte(key)) {
			t.Errorf("openapi.json lacks %s", key)
		}
	}
}

// jsonEqual reports whether got and want encode as the same JSON.
func jsonEqual(got, want any) bool {
	a, errA := json.Marshal(got)
	b, errB := json.Marshal(want)
	return errA == nil && errB == nil && string(a) == string(b)
}

// standaloneTools are the tools the bundle's tests run: Bun, which
// installs the workspace and bundles, and whether it is the Bun the build
// pins; and Node 24 or later, which imports the bundle. A missing tool
// skips the test, or fails it under SUPERSCHEMATIC_REQUIRE_TS_CHECKS=1.
type standaloneTools struct {
	bun, node   string
	bunVersion  string
	nodeVersion string
	paths       naming.LocalPaths
}

// bundleArgs are bundle.ts's arguments for out. A Bun other than the
// pinned one bundles with --any-bun where the gates may skip, so the
// tests run on a developer's Bun, and without it where they must run, so
// CI builds with the pinned Bun or fails.
func (s standaloneTools) bundleArgs(out string) []string {
	args := []string{standalonegen.BundleScriptFile}
	if s.bunVersion != servergen.BunVersion && os.Getenv(testpaths.RequireTSChecksEnv) != "1" {
		args = append(args, "--any-bun")
	}
	return append(args, out)
}

func requireStandaloneTools(t *testing.T) standaloneTools {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the standalone bundle in -short mode")
	}
	var tools standaloneTools
	var err error
	if tools.bun, err = exec.LookPath("bun"); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	if tools.node, err = exec.LookPath("node"); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("node not available: %v", err))
	}
	version := func(name string) string {
		out, err := exec.Command(name, "--version").Output()
		if err != nil {
			testpaths.RequireOrSkipTS(t, fmt.Sprintf("%s --version: %v", name, err))
		}
		return strings.TrimPrefix(strings.TrimSpace(string(out)), "v")
	}
	tools.bunVersion, tools.nodeVersion = version(tools.bun), version(tools.node)
	if major, err := strconv.Atoi(strings.SplitN(tools.nodeVersion, ".", 2)[0]); err != nil || major < standalonegen.NodeVersion {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("node %s is older than %d, which the standalone bundle runs on", tools.nodeVersion, standalonegen.NodeVersion))
	}
	tools.paths = testpaths.Local(t)
	// The workspace overrides the runtime with its checkout, which a
	// consumer reads from its dist/.
	testpaths.BuildHTTPRuntime(t, tools.bun, tools.paths)
	// bundle.ts resolves the scalar library to the build that imports its
	// WebAssembly module as a file.
	if _, err := os.Stat(filepath.Join(tools.paths.ScalarTypeScript, "dist", standalonegen.WasmCondition, "superscalar_wasm_bg.wasm")); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("superscalar's workerd build is not built (scripts/superscalar-dep.sh builds it): %v", err))
	}
	t.Logf("bun %s (the build pins %s), node %s", tools.bunVersion, servergen.BunVersion, tools.nodeVersion)
	return tools
}

// standaloneBuild is one build of an API's standalone artifacts: the
// directory the build is under, its output root, the API's standalone
// package there, and the directory bundle.ts wrote the artifacts into.
type standaloneBuild struct {
	root, outputRoot, pkg, out string
}

// buildStandalone builds db and api under a fresh temporary directory,
// nested as nest says so that two builds sit at different depths, at the
// time clock says, installs the output root's workspace and runs the
// API's bundle.ts with env beside the environment.
func (s standaloneTools) buildStandalone(t *testing.T, db, api, nest string, clock time.Time, env ...string) standaloneBuild {
	t.Helper()
	temp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	build := standaloneBuild{root: filepath.Join(temp, filepath.FromSlash(nest))}
	build.outputRoot = filepath.Join(build.root, "schemas", "dist")
	build.pkg = StandaloneDir(build.outputRoot, api)
	build.out = filepath.Join(build.root, "artifacts")
	schemas, configs := standaloneServices(t, db, api, true)
	runStandalone(t, build.outputRoot, schemas, configs, Options{Paths: s.paths, Clock: codegen.FixedClock(clock)}, db, api)

	install := exec.Command(s.bun, "install")
	install.Dir = build.outputRoot
	if out, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, out))
	}
	bundle := exec.Command(s.bun, s.bundleArgs(build.out)...)
	bundle.Dir = build.pkg
	bundle.Env = append(os.Environ(), env...)
	if out, err := bundle.CombinedOutput(); err != nil {
		t.Fatalf("bun %s in %s: %v\n%s", strings.Join(bundle.Args[1:], " "), build.pkg, err, out)
	}
	return build
}

// artifactsList is artifacts.json.
type artifactsList struct {
	ArtifactsVersion int    `json:"artifactsVersion"`
	Service          string `json:"service"`
	Node             string `json:"node"`
	Bundler          struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"bundler"`
	Bundle struct {
		artifactFile
		Exports []string `json:"exports"`
	} `json:"bundle"`
	OpenAPI  artifactFile   `json:"openapi"`
	Manifest artifactFile   `json:"manifest"`
	Assets   []artifactFile `json:"assets"`
}

type artifactFile struct {
	File   string `json:"file"`
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

func (a artifactsList) files() []artifactFile {
	return append([]artifactFile{a.Bundle.artifactFile, a.OpenAPI, a.Manifest}, a.Assets...)
}

// readArtifacts reads the artifacts of dir: each file's bytes by its name,
// and artifacts.json, which must list every other file with the size and
// the digest it has.
func readArtifacts(t *testing.T, dir string) (map[string][]byte, artifactsList) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = data
	}
	var list artifactsList
	if err := json.Unmarshal(files[standalonegen.ArtifactsFile], &list); err != nil {
		t.Fatalf("%s: %v\n%s", standalonegen.ArtifactsFile, err, files[standalonegen.ArtifactsFile])
	}
	listed := map[string]bool{standalonegen.ArtifactsFile: true}
	for _, file := range list.files() {
		data, ok := files[file.File]
		if !ok {
			t.Errorf("%s lists %s, which is not beside it", standalonegen.ArtifactsFile, file.File)
			continue
		}
		listed[file.File] = true
		if digest := sha256.Sum256(data); file.Bytes != len(data) || file.SHA256 != hex.EncodeToString(digest[:]) {
			t.Errorf("%s lists %s as %d bytes with digest %s, and it is %d bytes with digest %x", standalonegen.ArtifactsFile, file.File, file.Bytes, file.SHA256, len(data), digest)
		}
	}
	for name := range files {
		if !listed[name] {
			t.Errorf("%s does not list %s", standalonegen.ArtifactsFile, name)
		}
	}
	if list.ArtifactsVersion != standalonegen.ArtifactsVersion || list.Bundle.File != standalonegen.BundleFile || list.OpenAPI.File != standalonegen.OpenAPIFile || list.Manifest.File != standalonegen.ManifestFile {
		t.Errorf("%s = %+v", standalonegen.ArtifactsFile, list)
	}
	if !slices.IsSortedFunc(list.Assets, func(a, b artifactFile) int { return strings.Compare(a.File, b.File) }) || !slices.IsSorted(list.Bundle.Exports) {
		t.Errorf("%s lists its assets or the bundle's exports out of order: %+v", standalonegen.ArtifactsFile, list)
	}
	return files, list
}

// copyArtifacts copies the artifacts of from into a new directory under
// another temporary directory, and returns it.
func copyArtifacts(t *testing.T, from string) string {
	t.Helper()
	temp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(temp, "loaded")
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	return to
}

// runUnderNode runs script, one of testdata/standalone, under Node on the
// artifacts of dir, on the Postgres the variable databaseEnv names when it
// names one, with createSQL the database's create.sql.
func (s standaloneTools) runUnderNode(t *testing.T, script, dir, createSQL, databaseEnv string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("testdata", "standalone", script))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(s.node, path, dir)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	if dsn := os.Getenv(databaseEnv); dsn != "" {
		prepared := filepath.Join(t.TempDir(), "create.sql")
		pgtest.WriteCreateSQL(t, createSQL, prepared)
		cmd.Env = append(cmd.Env, "DATABASE_URL="+dsn, "CREATE_SQL="+prepared)
	} else {
		t.Logf("%s is unset: %s serves the routes that read no database alone", databaseEnv, script)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node %s %s: %v\n%s", script, dir, err, out)
	}
	t.Logf("node %s:\n%s", script, out)
	if want := "ok: node " + s.nodeVersion; !strings.Contains(string(out), want) {
		t.Errorf("%s did not run under node %s:\n%s", script, s.nodeVersion, out)
	}
	return string(out)
}

// TestStandaloneBundleIsDeterministicAndServesUnderNode builds
// fixture-tracker-api's standalone artifacts twice, each from its own
// generation of the schema in its own temporary directory, at another
// depth, at another time and in another environment, and holds them to
// #1098's acceptance: the two builds' bundle.mjs, openapi.json,
// mcp-manifest.json, artifacts.json and WebAssembly module are the same
// bytes with the same SHA-256 digests; no artifact names a directory of
// either build, the checkout or the home directory; and the bundle, copied
// out of the directory it was built in, which is then moved away, loads
// under Node 24 by a dynamic import() and serves a declared route, its
// OpenAPI document and its MCP endpoint, whose tools are the manifest's
// (testdata/standalone/tracker.mjs), on Postgres too when
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL names one. bundle.ts refuses a
// Bun other than the pinned one and a directory that is not empty. It
// skips in -short mode and without Bun or Node 24, unless
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestStandaloneBundleIsDeterministicAndServesUnderNode(t *testing.T) {
	tools := requireStandaloneTools(t)
	first := tools.buildStandalone(t, standaloneDB, standaloneAPI, "one", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "TZ=UTC")
	second := tools.buildStandalone(t, standaloneDB, standaloneAPI, "another/deeper/place", time.Date(2031, 7, 8, 9, 10, 11, 0, time.UTC), "TZ=Pacific/Auckland", "NODE_ENV=production", "LANG=C")
	firstFiles, list := readArtifacts(t, first.out)
	secondFiles, _ := readArtifacts(t, second.out)

	t.Run("two builds are byte-identical", func(t *testing.T) {
		names := slices.Sorted(maps.Keys(firstFiles))
		if other := slices.Sorted(maps.Keys(secondFiles)); !slices.Equal(names, other) {
			t.Fatalf("one build wrote %v and the other %v", names, other)
		}
		for _, want := range []string{standalonegen.BundleFile, standalonegen.OpenAPIFile, standalonegen.ManifestFile, standalonegen.ArtifactsFile} {
			if !slices.Contains(names, want) {
				t.Errorf("the build wrote no %s: %v", want, names)
			}
		}
		if len(list.Assets) == 0 {
			t.Errorf("the bundle reads no WebAssembly module, and its types validate with the scalar library's: %+v", list)
		}
		for _, name := range names {
			a, b := sha256.Sum256(firstFiles[name]), sha256.Sum256(secondFiles[name])
			if !bytes.Equal(firstFiles[name], secondFiles[name]) || a != b {
				t.Errorf("%s differs between the two builds: %d bytes with digest %x, and %d bytes with digest %x", name, len(firstFiles[name]), a, len(secondFiles[name]), b)
				continue
			}
			t.Logf("%s: %d bytes, sha256 %x", name, len(firstFiles[name]), a)
		}
		// The files the build itself writes, before any bundling.
		for _, name := range []string{standalonegen.EntryFile, standalonegen.BundleScriptFile, standalonegen.PackageFile, standalonegen.OpenAPIFile, standalonegen.ManifestFile} {
			a, errA := os.ReadFile(filepath.Join(first.pkg, name))
			b, errB := os.ReadFile(filepath.Join(second.pkg, name))
			if errA != nil || errB != nil || !bytes.Equal(a, b) {
				t.Errorf("the standalone package's %s differs between the two builds: %v, %v", name, errA, errB)
			}
		}
	})

	t.Run("no artifact names a path of the build", func(t *testing.T) {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		// Each build's own temporary directory, whatever sits under it.
		builds := []string{filepath.Dir(first.root), filepath.Dir(filepath.Dir(filepath.Dir(second.root)))}
		machine := []string{testpaths.RepoRoot(t), home}
		for name, data := range firstFiles {
			paths := builds
			// A WebAssembly module is its package's build, copied as it
			// is: the Rust toolchain that built it names its own sources.
			if !strings.HasSuffix(name, ".wasm") {
				paths = append(slices.Clone(builds), machine...)
			}
			for _, path := range paths {
				// A path as short as /root says nothing when it is found.
				if len(path) >= 8 && bytes.Contains(data, []byte(path)) {
					t.Errorf("%s holds the path %s", name, path)
				}
			}
			// No source map, whose sources are the build's files.
			if bytes.Contains(data, []byte("sourceMappingURL")) {
				t.Errorf("%s names a source map", name)
			}
		}
		if got := list.Bundler.Version; got != tools.bunVersion || list.Bundler.Name != "bun" {
			t.Errorf("artifacts.json names the bundler %+v, and it was bun %s", list.Bundler, tools.bunVersion)
		}
	})

	t.Run("the bundle exports the API's package and its namespaces", func(t *testing.T) {
		want := []string{"buildRouter", "hono", "loadEnvConfig", "matcherOptionsOf", "operationSpecs", "orm", "postgres", "runtime", "tableOperations", "worker"}
		for _, name := range want {
			if !slices.Contains(list.Bundle.Exports, name) {
				t.Errorf("the bundle does not export %s: %v", name, list.Bundle.Exports)
			}
		}
		t.Logf("bundle.mjs exports %v", list.Bundle.Exports)
	})

	t.Run("bundle.ts refuses a directory that is not empty", func(t *testing.T) {
		cmd := exec.Command(tools.bun, tools.bundleArgs(first.out)...)
		cmd.Dir = first.pkg
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "is not empty") {
			t.Errorf("bundle.ts into the directory of the first build: %v\n%s", err, out)
		}
	})

	t.Run("bundle.ts refuses a Bun other than the pinned one", func(t *testing.T) {
		if tools.bunVersion == servergen.BunVersion {
			t.Skipf("this is Bun %s, the one the build pins", servergen.BunVersion)
		}
		out := filepath.Join(first.root, "unpinned")
		cmd := exec.Command(tools.bun, standalonegen.BundleScriptFile, out)
		cmd.Dir = first.pkg
		output, err := cmd.CombinedOutput()
		want := fmt.Sprintf("this is Bun %s, and the bundle is built with Bun %s", tools.bunVersion, servergen.BunVersion)
		if err == nil || !strings.Contains(string(output), want) {
			t.Errorf("bundle.ts under Bun %s: %v\n%s", tools.bunVersion, err, output)
		}
		if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("bundle.ts wrote %s under a Bun it refuses: %v", out, err)
		}
	})

	// Last: it moves both builds away, so that a bundle that named a file
	// of its build would not find it.
	t.Run("the bundle serves under Node from another directory", func(t *testing.T) {
		loaded := copyArtifacts(t, second.out)
		createSQL := filepath.Join(t.TempDir(), "create.sql")
		data, err := os.ReadFile(filepath.Join(SQLDir(second.outputRoot, standaloneDB), "create.sql"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(createSQL, data, 0o644); err != nil {
			t.Fatal(err)
		}
		for _, build := range []standaloneBuild{first, second} {
			if err := os.Rename(build.root, build.root+".moved"); err != nil {
				t.Fatal(err)
			}
		}
		out := tools.runUnderNode(t, "tracker.mjs", loaded, createSQL, behaviorServerDatabaseEnv)
		for _, want := range []string{"ok: served GET /api/teams/{id}/summary", "ok: served the OpenAPI document of openapi.json", "ok: tools/list answers the manifest's"} {
			if !strings.Contains(out, want) {
				t.Errorf("tracker.mjs did not print %q:\n%s", want, out)
			}
		}
		if os.Getenv(behaviorServerDatabaseEnv) != "" && !strings.Contains(out, "ok: served table operations and a tool call on Postgres") {
			t.Errorf("tracker.mjs did not serve table operations on Postgres:\n%s", out)
		}

		// The bundle reads its WebAssembly modules beside itself: alone
		// in a directory, it names the file it lacks there.
		alone := filepath.Join(filepath.Dir(loaded), "alone")
		if err := os.MkdirAll(alone, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(alone, standalonegen.BundleFile), secondFiles[standalonegen.BundleFile], 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(tools.node, "--input-type=module", "-e", "await import(process.argv[1]);", "file://"+filepath.ToSlash(filepath.Join(alone, standalonegen.BundleFile)))
		output, err := cmd.CombinedOutput()
		if want := filepath.Join(alone, list.Assets[0].File); err == nil || !strings.Contains(string(output), want) {
			t.Errorf("the bundle with no file beside it: %v, want it to fail on %s\n%s", err, want, output)
		}
		if strings.Contains(string(output), second.root) {
			t.Errorf("the bundle looked for a file of its build:\n%s", output)
		}
	})
}

// TestStandaloneBundleCarriesTheBehaviorsCore: the standalone artifacts of
// an API whose database's tables compose behaviors (fixture-approvals-api)
// hold the behaviors' core, a second WebAssembly module, which the bundle
// reads beside itself under Node from another directory, and on which its
// repositories run a create, a refused update and a behavior's operation
// on Postgres when SUPERSCHEMATIC_RULES_TEST_DATABASE_URL names one
// (testdata/standalone/approvals.mjs). It skips in -short mode and without
// Bun or Node 24, unless SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate
// must run.
func TestStandaloneBundleCarriesTheBehaviorsCore(t *testing.T) {
	const db, api = "fixture-approvals-db", "fixture-approvals-api"
	tools := requireStandaloneTools(t)
	// orm.ts of a table whose fields are behaviors imports the rules
	// package, whose wasm module is its dist/ (D103).
	testpaths.BuildRulesPackage(t, tools.bun, tools.paths)
	build := tools.buildStandalone(t, db, api, "build", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	files, list := readArtifacts(t, build.out)
	var assets []string
	for _, asset := range list.Assets {
		assets = append(assets, asset.File)
	}
	if want := []string{"superscalar_wasm_bg.wasm", "superschematic_rules_wasm.wasm"}; !slices.Equal(assets, want) {
		t.Fatalf("the assets are %v, want %v", assets, want)
	}
	rules, err := os.ReadFile(filepath.Join(tools.paths.RulesTypeScript, "dist", "superschematic_rules_wasm.wasm"))
	if err != nil || !bytes.Equal(rules, files["superschematic_rules_wasm.wasm"]) {
		t.Errorf("the behaviors' core beside the bundle is not the rules package's module: %v", err)
	}
	for _, path := range []string{build.root, testpaths.RepoRoot(t)} {
		if bytes.Contains(files[standalonegen.BundleFile], []byte(path)) {
			t.Errorf("%s holds the path %s", standalonegen.BundleFile, path)
		}
	}

	loaded := copyArtifacts(t, build.out)
	createSQL := filepath.Join(SQLDir(build.outputRoot, db), "create.sql")
	out := tools.runUnderNode(t, "approvals.mjs", loaded, createSQL, behaviorServerDatabaseEnv)
	if !strings.Contains(out, "ok: tools/list answers the manifest's") {
		t.Errorf("approvals.mjs did not list the manifest's tools:\n%s", out)
	}
	if os.Getenv(behaviorServerDatabaseEnv) != "" && !strings.Contains(out, "ok: ran the behaviors through the core on Postgres") {
		t.Errorf("approvals.mjs did not run the behaviors on Postgres:\n%s", out)
	}
}

// TestStandaloneBundleCarriesTheVersionGraphCore: the standalone artifacts
// of an API that serves a version graph's operations (fixture-graph-api)
// hold the version graph's core, a WebAssembly module, which the bundle
// reads beside itself under Node from another directory; the bundle
// exports each graph's facade and the client it is built over, and the
// facade runs on the core, on Postgres too when
// SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL names one
// (testdata/standalone/graph.mjs). It skips in -short mode, without Bun or
// Node 24 and without the version-graph package's dist/, which a test
// never builds in place, unless SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the
// gate must run.
func TestStandaloneBundleCarriesTheVersionGraphCore(t *testing.T) {
	const db, api = "fixture-version-graph-db", "fixture-graph-api"
	const module = "superschematic_versiongraph.wasm"
	tools := requireStandaloneTools(t)
	for _, file := range []string{"facade.d.ts", module} {
		if _, err := os.Stat(filepath.Join(tools.paths.VersionGraphTypeScript, "dist", file)); err != nil {
			testpaths.RequireOrSkipTS(t, fmt.Sprintf("build %s (bun install && bun run build) for the version graph's core: %v", tools.paths.VersionGraphTypeScript, err))
		}
	}
	build := tools.buildStandalone(t, db, api, "build", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	files, list := readArtifacts(t, build.out)
	core, err := os.ReadFile(filepath.Join(tools.paths.VersionGraphTypeScript, "dist", module))
	if err != nil || !bytes.Equal(core, files[module]) {
		t.Fatalf("the version graph's core beside the bundle is not the version-graph package's module: %v (the assets are %+v)", err, list.Assets)
	}
	for _, name := range []string{"graphs", "versiongraph", "orm", "postgres"} {
		if !slices.Contains(list.Bundle.Exports, name) {
			t.Errorf("the bundle does not export %s: %v", name, list.Bundle.Exports)
		}
	}
	for _, path := range []string{build.root, testpaths.RepoRoot(t)} {
		if bytes.Contains(files[standalonegen.BundleFile], []byte(path)) {
			t.Errorf("%s holds the path %s", standalonegen.BundleFile, path)
		}
	}

	loaded := copyArtifacts(t, build.out)
	createSQL := filepath.Join(SQLDir(build.outputRoot, db), "create.sql")
	out := tools.runUnderNode(t, "graph.mjs", loaded, createSQL, graphServerDatabaseEnv)
	for _, want := range []string{"ok: the version graph core made order keys", "ok: tools/list answers the manifest's"} {
		if !strings.Contains(out, want) {
			t.Errorf("graph.mjs did not print %q:\n%s", want, out)
		}
	}
	if os.Getenv(graphServerDatabaseEnv) != "" && !strings.Contains(out, "ok: ran the version graph on Postgres") {
		t.Errorf("graph.mjs did not run the version graph on Postgres:\n%s", out)
	}
}

// TestFormulasWorkersStandaloneBundleCarriesTheEvaluator (#1314): the
// standalone artifacts of an API whose database's formulas give their
// source (fixture-formulas-api) hold the formula evaluator's engine, a
// WebAssembly module, which the bundle reads beside itself under Node from
// another directory, and with which its repositories settle a create and
// an update on Postgres when SUPERSCHEMATIC_RULES_TEST_DATABASE_URL names
// one (testdata/standalone/formulas.mjs). The package's formulas.ts
// type-checks. It skips in -short mode and without Bun or Node 24, unless
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestFormulasWorkersStandaloneBundleCarriesTheEvaluator(t *testing.T) {
	const db, api = "fixture-formulas-db", "fixture-formulas-api"
	const module = "superschematic_formulas_quickjs.wasm"
	tools := requireStandaloneTools(t)
	testpaths.BuildRulesPackage(t, tools.bun, tools.paths)
	testpaths.BuildFormulasPackage(t, tools.bun, tools.paths)
	build := tools.buildStandalone(t, db, api, "build", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	files, list := readArtifacts(t, build.out)
	engine, err := os.ReadFile(filepath.Join(tools.paths.FormulasTypeScript, "engine", "quickjs.wasm"))
	if err != nil || !bytes.Equal(engine, files[module]) {
		t.Fatalf("the engine beside the bundle is not the evaluator's package's: %v (the assets are %+v)", err, list.Assets)
	}
	if !slices.Contains(list.Bundle.Exports, "formulas") {
		t.Errorf("the bundle does not export formulas: %v", list.Bundle.Exports)
	}
	for _, path := range []string{build.root, testpaths.RepoRoot(t)} {
		if bytes.Contains(files[standalonegen.BundleFile], []byte(path)) {
			t.Errorf("%s holds the path %s", standalonegen.BundleFile, path)
		}
	}
	tsc := exec.Command(filepath.Join(tools.paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc"),
		"--noEmit", "--strict", "--skipLibCheck", "--target", "ES2022", "--module", "ESNext", "--moduleResolution", "Bundler", "--lib", "ES2022,DOM", "--types", "", standalonegen.FormulasFile)
	tsc.Dir = build.pkg
	if output, err := tsc.CombinedOutput(); err != nil {
		t.Errorf("tsc of %s: %v\n%s", standalonegen.FormulasFile, err, output)
	}

	loaded := copyArtifacts(t, build.out)
	createSQL := filepath.Join(SQLDir(build.outputRoot, db), "create.sql")
	out := tools.runUnderNode(t, "formulas.mjs", loaded, createSQL, behaviorServerDatabaseEnv)
	for _, want := range []string{"ok: the evaluator ran a TypeScript source", "ok: tools/list answers the manifest's"} {
		if !strings.Contains(out, want) {
			t.Errorf("formulas.mjs did not print %q:\n%s", want, out)
		}
	}
	if os.Getenv(behaviorServerDatabaseEnv) != "" && !strings.Contains(out, "ok: a create and an update answered the computed values on Postgres") {
		t.Errorf("formulas.mjs did not settle the sources on Postgres:\n%s", out)
	}
}
