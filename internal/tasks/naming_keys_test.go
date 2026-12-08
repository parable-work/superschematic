package tasks

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// TestConfigKinds: a config's text settles its kind when every `kind` in
// it is a property whose value is a literal, and no other value is spread
// into it.
func TestConfigKinds(t *testing.T) {
	for _, c := range []struct {
		name, file, text string
		want             []string
	}{
		{"an enum member", "schema.config.ts", "export default defineConfig({\n  name: \"ci\",\n  kind: SchemaKind.Tasks,\n  outputs: {}\n});\n", []string{"Tasks"}},
		{"a string", "schema.config.ts", "export default defineConfig({ name: \"shelf\", kind: \"Catalog\" });\n", []string{"Catalog"}},
		{"a type assertion", "schema.config.ts", "export default defineConfig({ kind: SchemaKind.Tasks as SchemaKind, name: \"ci\" });\n", []string{"Tasks"}},
		{"a comment names no kind", "schema.config.ts", "// kind: SchemaKind.API, once\n/* kind */\nexport default defineConfig({ kind: SchemaKind.Tasks });\n", []string{"Tasks"}},
		{"a service reference names its kind too", "schema.config.ts", "export default defineConfig({ kind: SchemaKind.API, authDb: service({ name: \"shop-db\", kind: SchemaKind.DB }) });\n", []string{"API", "DB"}},
		{"JSON", "schema.config.json", `{"name": "ci", "kind": "Tasks", "outputs": {}}`, []string{"Tasks"}},
		{"YAML", "schema.config.yaml", "name: ci\nkind: Tasks # the work of a commit\noutputs: {}\n", []string{"Tasks"}},
		{"quoted YAML", "schema.config.yaml", "name: ci\nkind: \"Tasks\"\n", []string{"Tasks"}},
		{"no kind", "schema.config.ts", "export default defineConfig({ name: \"ci\" });\n", nil},
		{"a spread", "schema.config.ts", "export default defineConfig({ ...base, kind: SchemaKind.Tasks });\n", nil},
		{"a shorthand property", "schema.config.ts", "const kind = SchemaKind.API;\nexport default defineConfig({ kind, other: { kind: SchemaKind.Tasks } });\n", nil},
		{"a computed value", "schema.config.ts", "export default defineConfig({ kind: tasks ? SchemaKind.Tasks : SchemaKind.API });\n", nil},
		{"a value read from elsewhere", "schema.config.ts", "export default defineConfig({ kind: kinds.Tasks });\n", nil},
		{"a string that says kind", "schema.config.ts", "export default defineConfig({ kind: SchemaKind.Tasks, description: \"a kind of check\" });\n", nil},
		{"two words side by side", "schema.config.ts", "export default defineConfig({ kind: SchemaKind.Tasks, x: [kind,kind] });\n", nil},
		{"a YAML merge key", "schema.config.yaml", "base: &base\n  kind: API\nname: ci\n<<: *base\nkind: Tasks\n", nil},
		{"a YAML flow mapping", "schema.config.yaml", "name: ci\nother: { kind: Tasks }\n", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := map[string]MemoryFile{"schemas/services/ci/" + c.file: {Data: []byte(c.text)}}
			tree := MemoryTree(FormatSHA1, files)
			kinds, ok := ConfigKinds(tree, SchemaRoots(tree)[0], "ci")
			require.Equal(t, c.want != nil, ok)
			require.Equal(t, c.want, kinds)
		})
	}

	// Each config of a directory says its kinds.
	files := map[string]MemoryFile{
		"schemas/services/ci/schema.config.ts":   {Data: []byte("export default defineConfig({ kind: SchemaKind.Tasks });\n")},
		"schemas/services/ci/schema.config.yaml": {Data: []byte("kind: General\n")},
	}
	tree := MemoryTree(FormatSHA1, files)
	kinds, ok := ConfigKinds(tree, SchemaRoots(tree)[0], "ci")
	require.True(t, ok)
	require.Equal(t, []string{"General", "Tasks"}, kinds)
}

// namingFiles is testFiles with a Tasks service, repo-tasks, and a naming
// file that says something of every sort.
func namingFiles(namingFile string) map[string]MemoryFile {
	files := testFiles()
	files["schemas/services/repo-tasks/schema.config.yaml"] = MemoryFile{Data: []byte("name: repo-tasks\nkind: Tasks\noutputs:\n  tasks:\n    install: ci/tasks.json\n")}
	files["schemas/services/repo-tasks/src/tasks.schema.yaml"] = MemoryFile{Data: []byte("name: repo-tasks\nkind: Tasks\n")}
	files["schemas/superschematic.toml"] = MemoryFile{Data: []byte(namingFile)}
	return files
}

const tasksNamingFile = `go_module_root = "example.com/shop"
npm_scope = "@acme"

[package_aliases]
"@acme/schema-config" = "@superschematic/schema-config"

[paths]
schema_ir = "../ir"

[extension.forge]
region = "eu"
`

// namingValue resolves the schema input of service and returns the value
// of the naming file it holds and the input's digest.
func namingValue(t *testing.T, reg *registry.Registry, files map[string]MemoryFile, service string) (string, string) {
	t.Helper()
	resolver, ok := reg.TaskResolver(ir.TaskSchemaInput)
	require.True(t, ok)
	tree := MemoryTree(FormatSHA1, files)
	res, err := resolver.Resolve(registry.TaskResolveRequest{Tree: tree, Task: "task", Spec: json.RawMessage(`{"service":"` + service + `","root":"schemas"}`)})
	require.NoError(t, err)
	require.Len(t, res.Values, 1)
	require.Equal(t, NamingValue("schemas/superschematic.toml"), res.Values[0].Name)
	digest, err := InputDigest(tree, res.Paths, res.Values...)
	require.NoError(t, err)
	return string(res.Values[0].Data), digest
}

// TestASchemaInputHoldsTheNamingKeysItsBuildReads: a schema input of a
// Tasks service holds the keys of the naming file a build of a Tasks
// service reads, so an edit to another key leaves its digest as it was,
// and an edit to a key it reads changes it. A service whose kind's reads
// the registry cannot bound, or whose config's text does not settle its
// kind, holds the whole file, and so does a service of a file that does
// not parse.
func TestASchemaInputHoldsTheNamingKeysItsBuildReads(t *testing.T) {
	reg := testRegistry(t)
	value, digest := namingValue(t, reg, namingFiles(tasksNamingFile), "repo-tasks")
	require.JSONEq(t, `{"package_aliases":{"@acme/schema-config":"@superschematic/schema-config"},"extension":{"forge":{"region":"eu"}}}`, value)

	// An edit to keys a Tasks build does not read.
	edited := namingFiles(`go_module_root = "example.com/other"
npm_scope = "@acme"

[package_aliases]
"@acme/schema-config" = "@superschematic/schema-config"

[paths]
schema_ir = "../../ir"
schema_runtime_go = "../runtime"

[extension.forge]
region = "eu"
`)
	value2, digest2 := namingValue(t, reg, edited, "repo-tasks")
	require.Equal(t, value, value2)
	require.Equal(t, digest, digest2, "an edit to a key a Tasks build does not read changes no key of a task that builds it")

	// shop is a General service, whose build reads go_module_root, and
	// shop-db's config names no kind at all, so it holds the whole file:
	// the edit moves both.
	for _, service := range []string{"shop", "shop-db"} {
		whole, wholeDigest := namingValue(t, reg, namingFiles(tasksNamingFile), service)
		require.Contains(t, whole, `"go_module_root":"example.com/shop"`, service)
		whole2, wholeDigest2 := namingValue(t, reg, edited, service)
		require.NotEqual(t, whole, whole2, service)
		require.NotEqual(t, wholeDigest, wholeDigest2, service)
	}
	// An edit to a key a General build does not read, an API's own,
	// leaves shop's input as it was and moves shop-db's.
	apiOnly := namingFiles(tasksNamingFile + `
[go_api]
validation_error_code = "invalid"
`)
	for service, moves := range map[string]bool{"shop": false, "shop-db": true} {
		_, before := namingValue(t, reg, namingFiles(tasksNamingFile), service)
		_, after := namingValue(t, reg, apiOnly, service)
		require.Equal(t, moves, before != after, service)
	}

	// An edit to a key every build reads moves it.
	for name, file := range map[string]string{
		"an extension's table": `[extension.forge]
region = "us"
`,
		"a package alias": `[package_aliases]
"@acme/schema-config" = "@other/schema-config"
`,
		"the sections": `[tasks.sections.forge]
task = "forge/task.schema.json"
`,
		"the auth provider": `auth_provider = "apikey"
`,
	} {
		_, moved := namingValue(t, reg, namingFiles(file), "repo-tasks")
		require.NotEqual(t, digest, moved, name)
	}

	// A file this binary refuses fails every build: the input holds the
	// whole of it.
	refused := "no_such_key = true\n" + tasksNamingFile
	_, err := naming.Parse([]byte(refused), "superschematic.toml")
	require.Error(t, err)
	whole, _ := namingValue(t, reg, namingFiles(refused), "repo-tasks")
	require.Contains(t, whole, `"no_such_key":true`)
	require.Contains(t, whole, `"go_module_root":"example.com/shop"`)

	// With no registry to ask, every input holds the whole file.
	tree := MemoryTree(FormatSHA1, namingFiles(tasksNamingFile))
	set, err := SchemaInputSet(tree, SchemaRoots(tree)[1], "repo-tasks", nil)
	require.NoError(t, err)
	require.Nil(t, set.NamingKeys)
	require.Contains(t, string(set.Values[0].Data), `"go_module_root"`)
	set, err = SchemaInputSet(tree, SchemaRoots(tree)[1], "repo-tasks", reg.NamingKeys)
	require.NoError(t, err)
	require.Equal(t, registry.EveryBuildNamingKeys, set.NamingKeys)
	require.Equal(t, []string{"Tasks"}, set.Kinds)
}

// forgeExtension registers a task section with a Verify, which runs in
// every build of a Tasks service.
type forgeExtension struct{}

func (forgeExtension) Name() string { return "forge" }

func (forgeExtension) Register(r *registry.Registry) error {
	return r.RegisterTaskSection(registry.TaskSectionSpec{
		Name:      "forge",
		Extension: "forge",
		Task:      json.RawMessage(`{"type":"object"}`),
		Verify:    func(registry.TaskSectionRequest, registry.VerifyReporter) {},
	})
}

// readingForgeExtension is forgeExtension, saying it reads go_module_root.
type readingForgeExtension struct{ forgeExtension }

func (readingForgeExtension) NamingKeys() []string { return []string{"go_module_root"} }

// TestASchemaInputHoldsWhatAnExtensionSaysItReads: an extension whose
// code runs in a build of a Tasks service and says nothing of what it
// reads may read any key, so the input holds the whole file; one that
// says what it reads adds those keys.
func TestASchemaInputHoldsWhatAnExtensionSaysItReads(t *testing.T) {
	files := namingFiles(tasksNamingFile)

	reg := registry.New(naming.Default())
	require.NoError(t, reg.Use(forgeExtension{}))
	require.NoError(t, Register(reg))
	value, _ := namingValue(t, reg, files, "repo-tasks")
	require.Contains(t, value, `"go_module_root"`)
	require.Contains(t, value, `"npm_scope"`)

	reg = registry.New(naming.Default())
	require.NoError(t, reg.Use(readingForgeExtension{}))
	require.NoError(t, Register(reg))
	value, _ = namingValue(t, reg, files, "repo-tasks")
	require.JSONEq(t, `{"go_module_root":"example.com/shop","package_aliases":{"@acme/schema-config":"@superschematic/schema-config"},"extension":{"forge":{"region":"eu"}}}`, value)
}
