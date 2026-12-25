package registry

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// namingTestExtension registers what register gives under its name and
// says nothing of what it reads of the naming file.
type namingTestExtension struct {
	name     string
	register func(r *Registry) error
}

func (e namingTestExtension) Name() string { return e.name }

func (e namingTestExtension) Register(r *Registry) error { return e.register(r) }

// declaringTestExtension is a namingTestExtension that says it reads
// reads (NamingReader).
type declaringTestExtension struct {
	namingTestExtension
	reads []string
}

func (e declaringTestExtension) NamingKeys() []string { return e.reads }

// TestNamingKeysBoundsWhatABuildOfAKindReads: a kind that declares its
// keys reads them and what every build reads; a kind that declares none,
// or that the registry does not hold, may read any key; and an extension
// whose code runs for the kind adds what it says it reads, or, saying
// nothing, leaves the kind unbounded. An extension whose code runs for
// another kind alone changes nothing.
func TestNamingKeysBoundsWhatABuildOfAKindReads(t *testing.T) {
	reg := New(naming.Default())
	keys, ok := reg.NamingKeys("Tasks")
	require.True(t, ok)
	require.Equal(t, EveryBuildNamingKeys, keys)
	_, ok = reg.NamingKeys("Catalog")
	require.False(t, ok, "a kind the registry does not hold may read any key")

	// A generator on DB and a resolver run in no build of a Tasks
	// service, whatever their extension says.
	reg = New(naming.Default())
	require.NoError(t, reg.Use(namingTestExtension{name: "db-only", register: func(r *Registry) error {
		if err := r.RegisterGenerator(GeneratorSpec{Name: "dbdoc", Extension: "db-only", Kinds: []string{"DB"}, Generate: func(GenerateContext) error { return nil }}); err != nil {
			return err
		}
		return r.RegisterTaskResolver(TaskResolverSpec{Kind: "unit", Extension: "db-only", Resolve: func(TaskResolveRequest) (TaskResolution, error) { return TaskResolution{}, nil }})
	}}))
	keys, ok = reg.NamingKeys("Tasks")
	require.True(t, ok)
	require.Equal(t, EveryBuildNamingKeys, keys)

	// A section with a Verify runs in every build of a Tasks service.
	section := func(r *Registry) error {
		return r.RegisterTaskSection(TaskSectionSpec{
			Name:      "forge",
			Extension: "forge",
			Task:      json.RawMessage(`{"type":"object"}`),
			Verify:    func(TaskSectionRequest, VerifyReporter) {},
		})
	}
	reg = New(naming.Default())
	require.NoError(t, reg.Use(namingTestExtension{name: "forge", register: section}))
	_, ok = reg.NamingKeys("Tasks")
	require.False(t, ok, "an extension that says nothing of what it reads may read any key")

	reg = New(naming.Default())
	require.NoError(t, reg.Use(declaringTestExtension{namingTestExtension{name: "forge", register: section}, []string{"go_module_root"}}))
	keys, ok = reg.NamingKeys("Tasks")
	require.True(t, ok)
	require.Equal(t, []string{"auth_provider", "authoring_packages", "behaviors", "extension", "go_module_root", "imports", "package_aliases", "tasks"}, keys)

	// A check on every kind, and a scalar catalog, run in it too.
	for name, register := range map[string]func(r *Registry) error{
		"check": func(r *Registry) error {
			return r.RegisterCheck(CheckSpec{Name: "everywhere", Extension: "check", Verify: func(*ir.Schema, VerifyReporter) {}})
		},
		"scalars": func(r *Registry) error { return r.RegisterScalars("scalars", CoreScalars()) },
	} {
		reg = New(naming.Default())
		require.NoError(t, reg.Use(namingTestExtension{name: name, register: register}))
		_, ok = reg.NamingKeys("Tasks")
		require.False(t, ok, name)
		reg = New(naming.Default())
		require.NoError(t, reg.Use(declaringTestExtension{namingTestExtension{name: name, register: register}, []string{}}))
		keys, ok = reg.NamingKeys("Tasks")
		require.True(t, ok, name)
		require.Equal(t, EveryBuildNamingKeys, keys, name)
	}
}

// TestTheCoreKindsBoundTheirNamingKeys: every core kind bounds what a
// build of it reads of the naming file. Bucket reads what every build
// reads; Site the keys its package and the Bun workspace's root name;
// DB, General and MemoryStore every key but build-all's and an API's
// own; API and Stack every key but build-all's. A key the naming file
// gains later is read by the kinds that read every key but some.
func TestTheCoreKindsBoundTheirNamingKeys(t *testing.T) {
	reg := New(naming.Default())
	all := NamingFileKeys()
	require.Contains(t, all, "go_module_root")
	require.Contains(t, all, "tasks")
	but := func(excluded ...string) []string {
		return slices.DeleteFunc(slices.Clone(all), func(key string) bool { return slices.Contains(excluded, key) })
	}
	union := func(keys ...string) []string {
		out := slices.Concat(EveryBuildNamingKeys, keys)
		slices.Sort(out)
		return slices.Compact(out)
	}
	for kind, want := range map[string][]string{
		"Bucket":      EveryBuildNamingKeys,
		"Site":        union("formulas_npm_package", "http_runtime_npm_package", "implementation_paths", "npm_scope", "paths", "rules_npm_package", "scalar_npm_package", "versiongraph_npm_package"),
		"DB":          but("cache", "deps", "go_api", "model_input_schema_budget", "python_sdk_module_prefix", "python_sdk_module_suffix", "rust_api", "tool_any_json_null"),
		"General":     but("cache", "deps", "go_api", "model_input_schema_budget", "python_sdk_module_prefix", "python_sdk_module_suffix", "rust_api", "tool_any_json_null"),
		"MemoryStore": but("cache", "deps", "go_api", "model_input_schema_budget", "python_sdk_module_prefix", "python_sdk_module_suffix", "rust_api", "tool_any_json_null"),
		"API":         but("cache", "deps"),
		"Stack":       but("cache", "deps"),
		"Tasks":       EveryBuildNamingKeys,
	} {
		keys, ok := reg.NamingKeys(kind)
		require.True(t, ok, kind)
		require.Equal(t, want, keys, kind)
	}
}

// TestNamingWithKeysResetsTheOtherKeys: the naming the build cache
// digests for a kind keeps the keys the kind reads and resets the rest,
// tables whole.
func TestNamingWithKeysResetsTheOtherKeys(t *testing.T) {
	n := naming.Default()
	n.Cache.Root = "/tmp/cache"
	n.GoAPI.ValidationErrorCode = "invalid"
	got := NamingWithKeys(n, []string{"go_module_root", "go_api"})
	require.Equal(t, n.GoModuleRoot, got.GoModuleRoot)
	require.Equal(t, "invalid", got.GoAPI.ValidationErrorCode)
	require.Empty(t, got.NpmScope)
	require.Equal(t, naming.CacheConfig{}, got.Cache)
	require.Equal(t, "/tmp/cache", n.Cache.Root, "n is left as it was")
}
