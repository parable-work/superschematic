package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

// runCoreCmd runs the core binary with args and no terminal.
func runCoreCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetErr(buf)
	root.SetIn(strings.NewReader(""))
	root.SetArgs(args)
	err := root.Execute()
	return buf.String(), err
}

// repoCheckout is this checkout, which init's tests build against: the
// parent of this file's directory, whatever the working directory is.
func repoCheckout(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(filepath.Dir(file))
}

// initTestProject runs init into a project of its own, made the working
// directory, and returns the project's directory.
func initTestProject(t *testing.T) string {
	t.Helper()
	project := t.TempDir()
	t.Chdir(project)
	out, err := runCoreCmd(t, "init", "--superschematic", repoCheckout(t), "--go-module-root", "example.com/notes", "--npm-scope", "@notes")
	require.NoError(t, err, out)
	return project
}

// TestInitWritesASchemasRoot: init writes the naming file, the base
// tsconfig, the ignore rules and an empty services directory, with paths
// relative to the files that hold them, and names the next command.
func TestInitWritesASchemasRoot(t *testing.T) {
	checkout := repoCheckout(t)
	project := t.TempDir()
	t.Chdir(project)
	out, err := runCoreCmd(t, "init", "--superschematic", checkout, "--go-module-root", "example.com/notes", "--npm-scope", "@notes")
	require.NoError(t, err, out)

	schemasRoot := filepath.Join(project, "schemas")
	assert.DirExists(t, filepath.Join(schemasRoot, "services"))
	entries, err := os.ReadDir(filepath.Join(schemasRoot, "services"))
	require.NoError(t, err)
	assert.Empty(t, entries)

	fromRoot, err := filepath.Rel(schemasRoot, checkout)
	require.NoError(t, err)
	base := readFile(t, filepath.Join(schemasRoot, "tsconfig.base.json"))
	assert.Contains(t, base, `"experimentalDecorators": true,`)
	assert.Contains(t, base, `"strict": true,`)
	assert.Contains(t, base, `"@superschematic/*": ["`+filepath.ToSlash(fromRoot)+`/packages/*/src/index.ts"],`)
	assert.Contains(t, base, `"superscalar": ["`+filepath.ToSlash(fromRoot)+`/third_party/superscalar/bindings/typescript/src/index.ts"],`)
	assert.Contains(t, base, `"@notes/*": ["./services/*/src/index.ts"]`)

	assert.Equal(t, "!/dist/\n/dist/*\n!/dist/bun.lock\n!/dist/Cargo.lock\n", lastLines(readFile(t, filepath.Join(schemasRoot, ".gitignore")), 4))

	names, err := naming.Load(schemasRoot)
	require.NoError(t, err)
	assert.Equal(t, "example.com/notes", names.GoModuleRoot)
	assert.Equal(t, "@notes", names.NpmScope)
	fromRepo, err := filepath.Rel(project, checkout)
	require.NoError(t, err)
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/schema/go")), names.Paths.SchemaRuntimeGo)
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "third_party/superscalar/go")), names.Paths.ScalarGo)
	// The behaviors' core's modules (D103), which a table that composes a
	// behavior needs in each language, whenever the project adds one.
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/rules/go")), names.Paths.RulesGo)
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/rules/typescript")), names.Paths.RulesTypeScript)
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/engine/rust/rules-adapter")), names.Paths.RulesAdapterRust)
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/engine/rust/rules-behaviors")), names.Paths.RulesBehaviorsRust)
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/engine/rust/formulas")), names.Paths.FormulasRust)
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/formulas/go")), names.Paths.FormulasGo)
	// The version graph's runtime in each language (D19), which a schema
	// that declares a graph needs whenever the project adds one: unset, a
	// generated package names the published one (#1032).
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/versiongraph/go")), names.Paths.VersionGraphGo)
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/versiongraph/typescript")), names.Paths.VersionGraphTypeScript)
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/versiongraph/rust-engine")), names.Paths.VersionGraphRust)
	assert.Equal(t, filepath.ToSlash(filepath.Join(fromRepo, "runtime/versiongraph/python")), names.Paths.VersionGraphPython)
	assert.Empty(t, names.Paths.BuildContext, "the checkout does not hold the project")

	assert.Contains(t, out, "Wrote the schemas root ./schemas:\n  superschematic.toml\n  tsconfig.base.json\n  .gitignore\n  services/\n")
	assert.Contains(t, out, "Go modules under example.com/notes, npm packages under @notes")
	assert.True(t, strings.HasSuffix(out, "\nNext, add a service:\n  superschematic new service <name> --kind DB|API|General|Bucket|Site|MemoryStore|Tasks\n"), out)
}

// TestInitSetsEveryPathsKey: each key of the naming file's [paths] table is
// one init sets from the checkout, to a directory this checkout has, or
// one it leaves to the project: ptr, which names a module only a project
// that splits it from the schema runtime has, and build_context, which
// init writes when the checkout holds the project. A runtime module's key
// init does not write leaves a new project to the published package,
// which holds no code before the first release (#1032).
func TestInitSetsEveryPathsKey(t *testing.T) {
	initUnsetPathKeys := []string{"ptr", "build_context"}
	set := map[string]bool{}
	for _, p := range initPathKeys {
		assert.False(t, set[p.key], "initPathKeys names %s twice", p.key)
		set[p.key] = true
		assert.DirExists(t, filepath.Join(repoCheckout(t), filepath.FromSlash(p.dir)), "[paths] %s", p.key)
	}
	paths := reflect.TypeFor[naming.PathsConfig]()
	for i := range paths.NumField() {
		key := paths.Field(i).Tag.Get("toml")
		require.NotEmpty(t, key, "PathsConfig.%s has no toml key", paths.Field(i).Name)
		if !set[key] && !slices.Contains(initUnsetPathKeys, key) {
			t.Errorf("init writes no [paths] %s: name its directory in initPathKeys, or the key here with why init leaves it out", key)
		}
	}
}

// TestInitDefaults: without a terminal, the module root and the scope come
// from the project's directory, and the checkout is the one that holds the
// schemas root; a schemas root outside any checkout needs the flag.
func TestInitDefaults(t *testing.T) {
	t.Run("outside a checkout", func(t *testing.T) {
		t.Chdir(t.TempDir())
		_, err := runCoreCmd(t, "init")
		require.EqualError(t, err, "init needs a superschematic checkout to build against while nothing is published; name one with --superschematic")
		assert.NoDirExists(t, "schemas")
	})
	t.Run("from the project", func(t *testing.T) {
		project := filepath.Join(t.TempDir(), "Notes App")
		require.NoError(t, os.MkdirAll(project, 0o755))
		t.Chdir(project)
		out, err := runCoreCmd(t, "init", "--superschematic", repoCheckout(t))
		require.NoError(t, err, out)
		names, err := naming.Load("schemas")
		require.NoError(t, err)
		assert.Equal(t, "example.com/notes-app", names.GoModuleRoot)
		assert.Equal(t, "@notes-app", names.NpmScope)
	})
	t.Run("inside the checkout", func(t *testing.T) {
		// A project inside the checkout takes it, and its server images
		// build from it.
		project, err := os.MkdirTemp(repoCheckout(t), "init-test-")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(project) })
		t.Chdir(project)
		out, err := runCoreCmd(t, "init")
		require.NoError(t, err, out)
		names, err := naming.Load("schemas")
		require.NoError(t, err)
		assert.Equal(t, "..", names.Paths.BuildContext)
		assert.Equal(t, "../ir", names.Paths.SchemaIR)
		assert.Contains(t, readFile(t, filepath.Join("schemas", "tsconfig.base.json")), `"@superschematic/*": ["../../packages/*/src/index.ts"],`)
	})
}

// TestInitAsks: at a terminal, init asks for each value no flag gives,
// with the defaults, and asks again after an answer that does not hold.
func TestInitAsks(t *testing.T) {
	checkout := repoCheckout(t)
	project := filepath.Join(t.TempDir(), "notes")
	require.NoError(t, os.MkdirAll(project, 0o755))
	t.Chdir(project)
	p := &scriptedPrompter{answers: []string{
		"",       // example.com/notes
		"acme",   // refused: no @
		"@acme",  // the scope
		"",       // refused: no checkout holds the project
		project,  // refused: no checkout
		checkout, // the checkout
	}}
	withTerminal(t, p, nil)
	out, err := runCoreCmd(t, "init", "./schemas")
	require.NoError(t, err, out)
	assert.Equal(t, []string{
		"Go module root of the generated packages [example.com/notes]: ",
		"npm scope of the generated packages [@notes]: ",
		"npm scope of the generated packages [@notes]: ",
		"superschematic checkout: ",
		"superschematic checkout: ",
		"superschematic checkout: ",
	}, p.prompts)
	require.Len(t, p.said, 3)
	assert.Contains(t, p.said[0], `npm_scope "acme"`)
	assert.Contains(t, p.said[1], "name one with --superschematic")
	assert.Contains(t, p.said[2], "is no superschematic checkout ready to build against")
	names, err := naming.Load("schemas")
	require.NoError(t, err)
	assert.Equal(t, "example.com/notes", names.GoModuleRoot)
	assert.Equal(t, "@acme", names.NpmScope)
}

// TestInitRefuses: init writes no file that exists, and writes nothing
// when one does; a value that does not hold is an error.
func TestInitRefuses(t *testing.T) {
	checkout := repoCheckout(t)
	t.Run("an existing file", func(t *testing.T) {
		t.Chdir(t.TempDir())
		require.NoError(t, os.MkdirAll("schemas", 0o755))
		require.NoError(t, os.WriteFile(filepath.Join("schemas", ".gitignore"), []byte("node_modules/\n"), 0o644))
		_, err := runCoreCmd(t, "init", "--superschematic", checkout)
		require.EqualError(t, err, "init writes no file that exists, and ./schemas/.gitignore exists; move it aside or write the schemas root elsewhere")
		assert.NoFileExists(t, filepath.Join("schemas", "superschematic.toml"))
		assert.NoDirExists(t, filepath.Join("schemas", "services"))
		assert.Equal(t, "node_modules/\n", readFile(t, filepath.Join("schemas", ".gitignore")))
	})
	t.Run("a second run", func(t *testing.T) {
		initTestProject(t)
		_, err := runCoreCmd(t, "init", "--superschematic", checkout)
		require.EqualError(t, err, "init writes no file that exists, and ./schemas/superschematic.toml, ./schemas/tsconfig.base.json and ./schemas/.gitignore exist; move them aside or write the schemas root elsewhere")
	})
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"scope", []string{"--npm-scope", "acme"}, `npm_scope "acme": want @ then`},
		{"module root", []string{"--go-module-root", "example.com/acme/"}, `go_module_root "example.com/acme/": want a module path`},
		{"checkout", []string{"--superschematic", "."}, "is no superschematic checkout ready to build against: it has no packages/schema-config/src/index.ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			args := append([]string{"init", "--superschematic", checkout}, tc.args...)
			_, err := runCoreCmd(t, args...)
			require.ErrorContains(t, err, tc.want)
			assert.NoDirExists(t, "schemas")
		})
	}
}

// TestNewServiceEachKind: new service writes each kind's files, with an
// outputs block that loads, and builds it once so its handle exists; the
// tree init and new service wrote then builds whole with build-all.
func TestNewServiceEachKind(t *testing.T) {
	project := initTestProject(t)
	services := filepath.Join(project, "schemas", "services")
	for _, tc := range []struct {
		name, kind string
		files      []string
		config     []string
		index      string
		// noHandle is true for a kind nothing names, which has no
		// service.generated.ts.
		noHandle bool
	}{
		{
			name: "notes-db", kind: "DB",
			files:  []string{"src/notes-db.schema.ts"},
			config: []string{"kind: SchemaKind.DB,", "[TargetLanguage.Go]: { enabled: true }"},
			index:  "export { Item } from \"./notes-db.schema\";\nexport * from \"./service.generated\";\n",
		},
		{
			name: "notes-api", kind: "api",
			files:  []string{"src/notes-api.schema.ts"},
			config: []string{"kind: SchemaKind.API,", "api: { enabled: true },", "sdk: {"},
			index:  "export { ItemQueries, ItemView } from \"./notes-api.schema\";\nexport * from \"./service.generated\";\n",
		},
		{
			name: "notes-common", kind: "General",
			files:  []string{"src/notes-common.schema.ts"},
			config: []string{"kind: SchemaKind.General,", "[TargetLanguage.TypeScript]: { enabled: true }"},
			index:  "export { Item } from \"./notes-common.schema\";\nexport * from \"./service.generated\";\n",
		},
		{
			name: "notes-media", kind: "Bucket",
			config: []string{"kind: SchemaKind.Bucket,", "outputs: {}"},
			index:  "export * from \"./service.generated\";\n",
		},
		{
			name: "notes-web", kind: "Site",
			config: []string{"kind: SchemaKind.Site\n"},
			index:  "export * from \"./service.generated\";\n",
		},
		{
			name: "notes-cache", kind: "memorystore",
			files:  []string{"src/notes-cache.schema.ts"},
			config: []string{"kind: SchemaKind.MemoryStore,", "[TargetLanguage.Go]: { enabled: true }", "[TargetLanguage.TypeScript]: { enabled: true }"},
			index:  "export { ItemChanged, ItemNoticeSent } from \"./notes-cache.schema\";\nexport * from \"./service.generated\";\n",
		},
		{
			name: "notes-tasks", kind: "Tasks",
			files:    []string{"src/notes-tasks.schema.ts"},
			config:   []string{"kind: SchemaKind.Tasks,", "outputs: {}", `tasks: { install: "ci/tasks.json" }`},
			index:    "export { Check } from \"./notes-tasks.schema\";\n",
			noHandle: true,
		},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			out, err := runCoreCmd(t, "new", "service", tc.name, "--kind", tc.kind)
			require.NoError(t, err, out)
			dir := filepath.Join(services, tc.name)
			written := []string{"schema.config.ts", "package.json", "tsconfig.json", "src/index.ts"}
			if tc.noHandle {
				assert.NoFileExists(t, filepath.Join(dir, "src", "service.generated.ts"))
			} else {
				written = append(written, "src/service.generated.ts")
			}
			for _, f := range append(written, tc.files...) {
				assert.FileExists(t, filepath.Join(dir, filepath.FromSlash(f)))
			}
			if len(tc.files) == 0 {
				matches, err := filepath.Glob(filepath.Join(dir, "src", "*.schema.ts"))
				require.NoError(t, err)
				assert.Empty(t, matches, "a %s declares nothing in schema files", tc.kind)
			}
			config := readFile(t, filepath.Join(dir, "schema.config.ts"))
			assert.Contains(t, config, `name: "`+tc.name+`",`)
			for _, want := range tc.config {
				assert.Contains(t, config, want)
			}
			assert.JSONEq(t, `{"name": "@notes/`+tc.name+`", "private": true}`, readFile(t, filepath.Join(dir, "package.json")))
			assert.Equal(t, newServiceTSConfig, readFile(t, filepath.Join(dir, "tsconfig.json")))
			assert.Equal(t, tc.index, readFile(t, filepath.Join(dir, "src", "index.ts")))
			assert.Contains(t, out, "Wrote the ")
			assert.Contains(t, out, "\nNext:\n")
			assert.True(t, strings.HasSuffix(out, "  superschematic build-all ./schemas/services\n"), out)
		})
	}

	// Another service imports a handle new service's first build wrote.
	apiConfig := filepath.Join(services, "notes-api", "schema.config.ts")
	config := readFile(t, apiConfig)
	config = strings.Replace(config, "import {", "import { NotesCache } from \"@notes/notes-cache\";\nimport { NotesDb } from \"@notes/notes-db\";\nimport { NotesMedia } from \"@notes/notes-media\";\nimport {", 1)
	config = strings.Replace(config, "  kind: SchemaKind.API,\n", "  kind: SchemaKind.API,\n  authDb: NotesDb,\n  buckets: [NotesMedia],\n  memoryStores: [NotesCache],\n", 1)
	require.NoError(t, os.WriteFile(apiConfig, []byte(config), 0o644))

	dist := t.TempDir()
	out, err := runCoreCmd(t, "build-all", services, "--out", dist)
	require.NoError(t, err, out)
	assert.Contains(t, out, "All 7 schema services built successfully")
	// The Tasks starter declares one task, which is not hermetic.
	taskFile := readFile(t, filepath.Join(dist, "tasks", "notes-tasks", "tasks.json"))
	assert.JSONEq(t, `{"version": 2, "tasks": {"check": {"run": ["true"], "hermetic": false}}}`, taskFile)
	// The memory store's starter lists Go and TypeScript types, so its
	// first build writes its definitions in both.
	assert.FileExists(t, filepath.Join(dist, "types", "go", "notes-cache", "definitions.go"))
	assert.FileExists(t, filepath.Join(dist, "types", "typescript", "notes-cache", "index.ts"))
}

// TestNewServiceFindsTheRoot: in the schemas root, new service writes
// there without --root; elsewhere --root names it.
func TestNewServiceFindsTheRoot(t *testing.T) {
	project := initTestProject(t)
	t.Chdir(filepath.Join(project, "schemas"))
	out, err := runCoreCmd(t, "new", "service", "notes-common", "--kind", "General")
	require.NoError(t, err, out)
	assert.FileExists(t, filepath.Join(project, "schemas", "services", "notes-common", "src", "service.generated.ts"))

	t.Chdir(t.TempDir())
	out, err = runCoreCmd(t, "new", "service", "notes-db", "--kind", "DB", "--root", filepath.Join(project, "schemas"))
	require.NoError(t, err, out)
	assert.FileExists(t, filepath.Join(project, "schemas", "services", "notes-db", "src", "service.generated.ts"))
}

// TestNewServiceRefuses: a file that exists, a name or a kind that does
// not hold, a name another service has, and a directory with no schemas
// root.
func TestNewServiceRefuses(t *testing.T) {
	project := initTestProject(t)
	services := filepath.Join(project, "schemas", "services")

	_, err := runCoreCmd(t, "new", "service", "Notes DB", "--kind", "DB")
	require.EqualError(t, err, `service name "Notes DB": want lower-case letters and digits in words joined by hyphens, such as shop-db`)
	_, err = runCoreCmd(t, "new", "service", "notes-stack", "--kind", "Stack")
	require.EqualError(t, err, "--kind Stack: want one of DB, API, General, Bucket, Site, MemoryStore, Tasks; superschematic stack init writes a Stack service over the tree's APIs")
	_, err = runCoreCmd(t, "new", "service", "notes-db")
	require.EqualError(t, err, `required flag(s) "kind" not set`)

	dir := filepath.Join(services, "notes-db")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "src", "index.ts"), []byte("export {};\n"), 0o644))
	_, err = runCoreCmd(t, "new", "service", "notes-db", "--kind", "DB")
	require.EqualError(t, err, "new service writes no file that exists, and ./schemas/services/notes-db/src/index.ts exists; name the service another way or move it aside")
	assert.NoFileExists(t, filepath.Join(dir, "schema.config.ts"))
	assert.Equal(t, "export {};\n", readFile(t, filepath.Join(dir, "src", "index.ts")))
	require.NoError(t, os.RemoveAll(dir))

	out, err := runCoreCmd(t, "new", "service", "notes-db", "--kind", "DB")
	require.NoError(t, err, out)
	require.NoError(t, os.Rename(dir, filepath.Join(services, "db")))
	_, err = runCoreCmd(t, "new", "service", "notes-db", "--kind", "DB")
	require.EqualError(t, err, "the service in ./schemas/services/db is named notes-db already")

	t.Chdir(t.TempDir())
	_, err = runCoreCmd(t, "new", "service", "notes-db", "--kind", "DB")
	require.ErrorContains(t, err, "/schemas has no tsconfig.base.json for the service's tsconfig.json to extend; superschematic init writes a schemas root, or --root names one")
}

// TestNewServiceAPILanguage verifies --language on `new service --kind API`:
// typescript and rust scaffold only that language's server, types and SDK;
// go (and omitted) keep the default Go server with Go and TypeScript types
// and SDKs; invalid languages and non-API kinds are refused.
func TestNewServiceAPILanguage(t *testing.T) {
	project := initTestProject(t)
	services := filepath.Join(project, "schemas", "services")
	dist := filepath.Join(project, "schemas", "dist")

	t.Run("typescript", func(t *testing.T) {
		out, err := runCoreCmd(t, "new", "service", "ts-api", "--kind", "API", "--language", "typescript")
		require.NoError(t, err, out)
		cfg := readFile(t, filepath.Join(services, "ts-api", "schema.config.ts"))
		assert.Contains(t, cfg, `api: { enabled: true, language: "TYPESCRIPT" },`)
		assert.Contains(t, cfg, "[TargetLanguage.TypeScript]: { enabled: true }")
		assert.NotContains(t, cfg, "TargetLanguage.Go")
		assert.NotContains(t, cfg, "TargetLanguage.Rust")
		assert.FileExists(t, filepath.Join(services, "ts-api", "src", "service.generated.ts"))
		assert.FileExists(t, filepath.Join(dist, "api", "ts-api", "package.json"))
		assert.FileExists(t, filepath.Join(dist, "api", "ts-api", "router.ts"))
		assert.NoFileExists(t, filepath.Join(dist, "api", "ts-api", "go.mod"))
		assert.FileExists(t, filepath.Join(dist, "types", "typescript", "ts-api", "package.json"))
		assert.FileExists(t, filepath.Join(dist, "sdk", "typescript", "ts-api", "package.json"))
		assert.NoDirExists(t, filepath.Join(dist, "types", "go", "ts-api"))
		assert.NoDirExists(t, filepath.Join(dist, "sdk", "go", "ts-api"))
	})

	t.Run("rust", func(t *testing.T) {
		out, err := runCoreCmd(t, "new", "service", "rs-api", "--kind", "API", "--language", "rust")
		require.NoError(t, err, out)
		cfg := readFile(t, filepath.Join(services, "rs-api", "schema.config.ts"))
		assert.Contains(t, cfg, `api: { enabled: true, language: "RUST" },`)
		assert.Contains(t, cfg, "[TargetLanguage.Rust]: { enabled: true }")
		assert.NotContains(t, cfg, "TargetLanguage.Go")
		assert.NotContains(t, cfg, "TargetLanguage.TypeScript")
		assert.FileExists(t, filepath.Join(services, "rs-api", "src", "service.generated.ts"))
		assert.FileExists(t, filepath.Join(dist, "api", "rs-api", "Cargo.toml"))
		assert.FileExists(t, filepath.Join(dist, "api", "rs-api", "src", "lib.rs"))
		assert.NoFileExists(t, filepath.Join(dist, "api", "rs-api", "go.mod"))
		assert.FileExists(t, filepath.Join(dist, "types", "rust", "rs-api", "Cargo.toml"))
		assert.FileExists(t, filepath.Join(dist, "sdk", "rust", "rs-api", "Cargo.toml"))
		assert.NoDirExists(t, filepath.Join(dist, "types", "go", "rs-api"))
		assert.NoDirExists(t, filepath.Join(dist, "types", "typescript", "rs-api"))
	})

	t.Run("explicit go matches default", func(t *testing.T) {
		out, err := runCoreCmd(t, "new", "service", "go-api", "--kind", "API", "--language", "GO")
		require.NoError(t, err, out)
		outDefault, err := runCoreCmd(t, "new", "service", "default-api", "--kind", "API")
		require.NoError(t, err, outDefault)

		goCfg := readFile(t, filepath.Join(services, "go-api", "schema.config.ts"))
		defCfg := readFile(t, filepath.Join(services, "default-api", "schema.config.ts"))
		assert.Equal(t, strings.ReplaceAll(defCfg, "default-api", "go-api"), goCfg)
		assert.FileExists(t, filepath.Join(dist, "api", "go-api", "go.mod"))
		assert.FileExists(t, filepath.Join(dist, "types", "go", "go-api", "go.mod"))
		assert.FileExists(t, filepath.Join(dist, "types", "typescript", "go-api", "package.json"))
		assert.FileExists(t, filepath.Join(dist, "sdk", "go", "go-api", "go.mod"))
		assert.FileExists(t, filepath.Join(dist, "sdk", "typescript", "go-api", "package.json"))
	})

	t.Run("refusals", func(t *testing.T) {
		_, err := runCoreCmd(t, "new", "service", "bad-lang", "--kind", "API", "--language", "python")
		require.EqualError(t, err, `--language "python": want go, typescript or rust`)
		assert.NoDirExists(t, filepath.Join(services, "bad-lang"))

		_, err = runCoreCmd(t, "new", "service", "empty-lang", "--kind", "API", "--language", "")
		require.EqualError(t, err, `--language "": want go, typescript or rust`)
		assert.NoDirExists(t, filepath.Join(services, "empty-lang"))

		_, err = runCoreCmd(t, "new", "service", "bad-kind", "--kind", "DB", "--language", "typescript")
		require.EqualError(t, err, "--language applies only to --kind API, not DB")
		assert.NoDirExists(t, filepath.Join(services, "bad-kind"))
	})

	// All four API services build cleanly together with build-all.
	out, err := runCoreCmd(t, "build-all", services)
	require.NoError(t, err, out)
	assert.Contains(t, out, "All 4 schema services built successfully")
}
