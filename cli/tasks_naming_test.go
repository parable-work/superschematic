package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
	inttasks "github.com/parable-work/superschematic/internal/tasks"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// TestATasksBuildReadsOnlyTheNamingKeysItDeclares holds the Tasks kind's
// KindSpec.NamingKeys to what a build of a Tasks service reads: a schema
// input of a Tasks service holds those keys of the naming file alone, so
// a key a build reads and the declaration leaves out would let a forge
// reuse a pass the edit should have voided. It builds the fixture's Tasks
// service, with its section and the github renderer, once under the
// fixture's naming file and once under each key of the naming file
// changed, two ways for each key, every key a field of naming.Naming
// gives, so a key added later is changed too. A change the naming file
// refuses fails every build and is no read: the input of a file that does
// not parse holds the whole file. Each other change must leave the build's
// output as it was, or name a key the registry says the kind reads.
func TestATasksBuildReadsOnlyTheNamingKeysItDeclares(t *testing.T) {
	root := prepareTasksRepo(t)
	service := filepath.Join(root, "schemas", "services", "repo-tasks")
	editFile(t, filepath.Join(service, "schema.config.yaml"), "    install: ci/tasks.json\n", "    install: ci/tasks.json\n    ci:\n      github:\n        install: ci/workflows\n")
	editFile(t, filepath.Join(service, "src", "tasks.schema.yaml"), "          tiers: [pr, nightly]\n", "          tiers: [pr, nightly]\n        github:\n          on: { pull_request: { branches: [main] } }\n          imageRepository: ghcr.io/example/ci\n          reuse: { command: [superschematic] }\n")
	output := filepath.Join(root, "schemas", "dist", "tasks", "repo-tasks")
	build := func() string {
		t.Helper()
		require.NoError(t, os.RemoveAll(filepath.Join(root, "schemas", "dist")))
		out, err := runTasks(t, "build", service)
		if err != nil {
			return "error: " + err.Error()
		}
		files := readTree(t, output)
		require.NotEmpty(t, files, out)
		return files
	}
	require.Contains(t, build(), "github", "the fixture renders the github workflow")
	requireBuildReadsOnlyTheNamingKeysItDeclares(t, string(ir.SchemaKindTasks), filepath.Join(root, "schemas", naming.FileName), build)
}

// The YAML services the core kinds' naming tests build: each type
// output's languages, every SDK's and an API in each language.
const (
	namingAllTypes = "  types:\n    go: { enabled: true }\n    typescript: { enabled: true }\n    rust: { enabled: true }\n    python: { enabled: true }\n"
	namingAllSDKs  = "  sdk:\n    go: { enabled: true }\n    typescript: { enabled: true }\n    rust: { enabled: true }\n    python: { enabled: true }\n"
)

// namingKindRoot writes a schemas root under a repository root of its
// own: each service of fixtures a copy of the loader's fixture it names,
// and each of files written as given. It returns the repository root.
func namingKindRoot(t *testing.T, fixtures, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	services := filepath.Join(root, "schemas", "services")
	for name, fixture := range fixtures {
		copyDir(t, filepath.Join("..", "loader", "testdata", "services", fixture), filepath.Join(services, name))
	}
	for name, content := range files {
		target := filepath.Join(services, filepath.FromSlash(name))
		if strings.HasSuffix(name, "schema.config.yaml") {
			require.NoError(t, os.RemoveAll(strings.TrimSuffix(target, "yaml")+"json"))
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(content), 0o644))
	}
	return root
}

// buildOf returns a build of the service at services/name under root, by
// the CLI with exts linked: what the repository holds after it, the
// naming file aside, or the build's error.
func buildOf(t *testing.T, root, name string, exts ...registry.Extension) func() string {
	return func() string {
		t.Helper()
		require.NoError(t, os.RemoveAll(filepath.Join(root, "schemas", "dist")))
		buf := new(bytes.Buffer)
		cmd := New(Config{}, exts...)
		cmd.SetOut(buf)
		cmd.SetErr(buf)
		cmd.SetArgs([]string{"build", filepath.Join(root, "schemas", "services", name), "--skip-format"})
		if err := cmd.Execute(); err != nil {
			return "error: " + err.Error() + "\n" + buf.String()
		}
		return readBuild(t, root)
	}
}

// TestACoreKindsBuildReadsOnlyTheNamingKeysItDeclares holds each core
// kind's KindSpec.NamingKeys to a build of a service of the kind, as
// TestATasksBuildReadsOnlyTheNamingKeysItDeclares holds the Tasks kind's:
// a DB, a General service and an API in each language with every type
// and SDK output, a bucket, a memory store with a payload from a General
// service, a site that calls an API, and a stack over the stack
// fixture's services. A kind that reads every key but some is built
// under each of those changed; a kind that names the keys it reads is
// built under each other key changed.
func TestACoreKindsBuildReadsOnlyTheNamingKeysItDeclares(t *testing.T) {
	t.Run("DB", func(t *testing.T) {
		root := namingKindRoot(t, map[string]string{"fixture-db": "fixture-db-yaml"}, map[string]string{
			"fixture-db/schema.config.yaml": "name: fixture-db\nkind: DB\noutputs:\n" + namingAllTypes,
		})
		requireBuildReadsOnlyTheNamingKeysItDeclares(t, string(ir.SchemaKindDB), filepath.Join(root, "schemas", naming.FileName), buildOf(t, root, "fixture-db"))
	})
	t.Run("General", func(t *testing.T) {
		root := namingKindRoot(t, map[string]string{"fixture-general": "fixture-general-yaml"}, map[string]string{
			"fixture-general/schema.config.yaml": "name: fixture-general\nkind: General\noutputs:\n" + namingAllTypes,
		})
		requireBuildReadsOnlyTheNamingKeysItDeclares(t, string(ir.SchemaKindGeneral), filepath.Join(root, "schemas", naming.FileName), buildOf(t, root, "fixture-general"))
	})
	for _, language := range []string{"GO", "TYPESCRIPT", "RUST"} {
		t.Run("API "+language, func(t *testing.T) {
			root := namingKindRoot(t, map[string]string{"fixture-paged-api": "fixture-paged-api-yaml"}, map[string]string{
				"fixture-paged-api/schema.config.yaml": "name: fixture-paged-api\nkind: API\noutputs:\n" + namingAllTypes + namingAllSDKs + "  api: { enabled: true, language: " + language + " }\n",
			})
			// A Rust server's crate depends on the HTTP runtime's, which
			// [paths] places in a checkout.
			rel, err := filepath.Rel(root, testpaths.Local(t).HTTPRuntimeRust)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(root, "schemas", naming.FileName), []byte(fmt.Sprintf("[paths]\nhttp_runtime_rust = %q\n", filepath.ToSlash(rel))), 0o644))
			requireBuildReadsOnlyTheNamingKeysItDeclares(t, string(ir.SchemaKindAPI), filepath.Join(root, "schemas", naming.FileName), buildOf(t, root, "fixture-paged-api"))
		})
	}
	t.Run("Bucket", func(t *testing.T) {
		root := namingKindRoot(t, nil, map[string]string{"shop-media/schema.config.yaml": "name: shop-media\nkind: Bucket\noutputs: {}\n"})
		requireBuildReadsOnlyTheNamingKeysItDeclares(t, string(ir.SchemaKindBucket), filepath.Join(root, "schemas", naming.FileName), buildOf(t, root, "shop-media"))
	})
	t.Run("MemoryStore", func(t *testing.T) {
		root := namingKindRoot(t, map[string]string{"fixture-general": "fixture-general-yaml"}, map[string]string{
			"fixture-general/schema.config.yaml": "name: fixture-general\nkind: General\noutputs:\n" + namingAllTypes,
			"shop-cache/schema.config.yaml": "name: shop-cache\nkind: MemoryStore\ndependencies:\n  - { name: fixture-general, kind: General }\noutputs:\n" +
				"  types:\n    go: { enabled: true }\n    typescript: { enabled: true }\n    rust: { enabled: true }\n",
			"shop-cache/src/store.schema.yaml": `imports:
  - package: "@schemas/fixture-general"
    types: [RetryPolicy]
memoryStoreDeclarations:
  - name: policy-changed
    symbol: PolicyChanged
    kind: channel
    payload: { name: RetryPolicy }
    parts:
      - name: productId
        type: { name: string }
  - name: views
    symbol: Views
    kind: counter
    maxTtlSeconds: 3600
    parts:
      - name: day
        type: { name: boolean }
`,
		})
		requireBuildReadsOnlyTheNamingKeysItDeclares(t, string(ir.SchemaKindMemoryStore), filepath.Join(root, "schemas", naming.FileName), buildOf(t, root, "shop-cache"))
	})
	t.Run("Site", func(t *testing.T) {
		root := namingKindRoot(t, map[string]string{"fixture-paged-api": "fixture-paged-api-yaml"}, map[string]string{
			"fixture-paged-api/schema.config.yaml": "name: fixture-paged-api\nkind: API\noutputs:\n  types:\n    typescript: { enabled: true }\n  sdk:\n    typescript: { enabled: true }\n",
			"shop-web/schema.config.yaml":          "name: shop-web\nkind: Site\ncalls:\n  - { name: fixture-paged-api, kind: API }\n",
		})
		build := buildOf(t, root, "shop-web")
		require.Contains(t, build(), "config.generated.ts", "the site's build writes its typed config into its package")
		requireBuildReadsOnlyTheNamingKeysItDeclares(t, string(ir.SchemaKindSite), filepath.Join(root, "schemas", naming.FileName), func() string {
			// The scaffold is written once, as a project keeps it.
			require.NoError(t, os.RemoveAll(filepath.Join(root, "web")))
			return build()
		})
	})
	t.Run("Stack", func(t *testing.T) {
		servicesRoot := prepareStackServicesRoot(t)
		root := filepath.Dir(filepath.Dir(servicesRoot))
		requireBuildReadsOnlyTheNamingKeysItDeclares(t, string(ir.SchemaKindStack), filepath.Join(root, "schemas", naming.FileName), buildOf(t, root, "shop-stack", &stacktest.Extension{}))
	})
}

// requireBuildReadsOnlyTheNamingKeysItDeclares holds kind's
// KindSpec.NamingKeys to what build, a build of a service of the kind,
// writes: it builds once under the naming file at namingFile and once
// under each key of the file the kind leaves out changed, two ways or
// more for each key, every key a field of naming.Naming gives, so a key
// added later is changed too. A change the naming file refuses fails
// every build and is no read: the input of a file that does not parse
// holds the whole file. Each other change must leave what build returns
// as it was. Each key left out must be changed at least once the file
// accepts, so no key is held to nothing.
func requireBuildReadsOnlyTheNamingKeysItDeclares(t *testing.T, kind, namingFile string, build func() string) {
	t.Helper()
	base, err := os.ReadFile(namingFile)
	if errors.Is(err, fs.ErrNotExist) {
		base = nil
	} else {
		require.NoError(t, err)
	}
	baseDoc := map[string]any{}
	require.NoError(t, toml.Unmarshal(base, &baseDoc))
	baseline := build()
	require.False(t, strings.HasPrefix(baseline, "error:"), baseline)

	baseNames, err := naming.Parse(base, namingFile)
	require.NoError(t, err)

	declared, ok := registry.New(naming.Default()).NamingKeys(kind)
	require.True(t, ok, "the core bounds what a build of %s reads", kind)
	perturbations := namingPerturbations(t, reflect.TypeOf(naming.Default()), reflect.ValueOf(naming.Default()), nil)
	require.Greater(t, len(perturbations), 100, "every key of the naming file is changed")
	var read []string
	changed := map[string]bool{}
	// try builds under p's key set to value, unless the naming file
	// refuses the value or it changes nothing the file resolves to. A
	// value the file refuses for one it names ("use "a" or "b"") is
	// tried again as each of those.
	var try func(p perturbation, value any, again bool)
	try = func(p perturbation, value any, again bool) {
		var buf bytes.Buffer
		require.NoError(t, toml.NewEncoder(&buf).Encode(withValue(baseDoc, p.path, value)))
		names, err := naming.Parse(buf.Bytes(), namingFile)
		if err != nil {
			if again {
				for _, named := range namedValues(err.Error()) {
					try(p, named, false)
				}
			}
			return
		}
		if reflect.DeepEqual(names, baseNames) {
			return
		}
		changed[p.path[0]] = true
		require.NoError(t, os.WriteFile(namingFile, buf.Bytes(), 0o644))
		if got := build(); got != baseline {
			read = append(read, fmt.Sprintf("%s = %v", strings.Join(p.path, "."), value))
		}
	}
	for _, p := range perturbations {
		if _, found := slices.BinarySearch(declared, p.path[0]); !found {
			try(p, p.value, true)
		}
	}
	if base == nil {
		require.NoError(t, os.Remove(namingFile))
	} else {
		require.NoError(t, os.WriteFile(namingFile, base, 0o644))
	}
	var unchanged []string
	for _, key := range registry.NamingFileKeys() {
		if _, found := slices.BinarySearch(declared, key); !found && !changed[key] {
			unchanged = append(unchanged, key)
		}
	}
	require.Empty(t, unchanged, "keys a build of %s leaves out that no change the naming file accepts reached; give them a perturbation", kind)
	require.Empty(t, read, "a build of a %s service reads keys of the naming file its KindSpec.NamingKeys leaves out (declared: %v)", kind, declared)
}

// namedValues are the values an error of the naming file names in its
// "use ..." clause: "a" and "b" of `x is "y": use "a" or "b"`.
func namedValues(message string) []string {
	_, clause, ok := strings.Cut(message, ": use ")
	if !ok {
		return nil
	}
	var out []string
	for _, match := range quoted.FindAllStringSubmatch(clause, -1) {
		out = append(out, match[1])
	}
	return out
}

var quoted = regexp.MustCompile(`"([^"]*)"`)

// perturbation is one key of the naming file, by its path of tables, and
// a value it takes.
type perturbation struct {
	path  []string
	value any
}

// namingPerturbations returns two values or more for each key of the
// naming file a field of typ gives, other than its default: an empty one
// and others, at every depth of its tables. A key of a type it does not know fails
// the test, so the test is extended with the naming file.
func namingPerturbations(t *testing.T, typ reflect.Type, def reflect.Value, prefix []string) []perturbation {
	t.Helper()
	var out []perturbation
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		tag, _, _ := strings.Cut(field.Tag.Get("toml"), ",")
		if !field.IsExported() || tag == "" || tag == "-" {
			continue
		}
		path := append(append([]string{}, prefix...), tag)
		value := def.Field(i)
		add := func(values ...any) {
			for _, v := range values {
				if !reflect.DeepEqual(v, value.Interface()) {
					out = append(out, perturbation{path: path, value: v})
				}
			}
		}
		switch field.Type.Kind() {
		case reflect.String:
			// The third for a key that takes an upper-case template.
			add("", value.String()+"perturbed", value.String()+"_PERTURBED")
		case reflect.Bool:
			add(!value.Bool())
		case reflect.Int, reflect.Int64:
			add(int64(0), value.Int()+1)
		case reflect.Slice:
			if field.Type.Elem().Kind() != reflect.String {
				t.Fatalf("naming key %s: a list of %s; give it a perturbation", strings.Join(path, "."), field.Type.Elem())
			}
			add([]string{}, append(append([]string{}, value.Interface().([]string)...), "perturbed"))
		case reflect.Map:
			switch field.Type.Elem().Kind() {
			case reflect.String:
				add(map[string]string{}, map[string]string{"perturbed": "perturbed"})
			default:
				// [extension.<name>] and [tasks.sections.<name>]: every
				// build reads both (registry.EveryBuildNamingKeys).
				if !slices.Contains(registry.EveryBuildNamingKeys, path[0]) {
					t.Fatalf("naming key %s: a table of %s; give it a perturbation", strings.Join(path, "."), field.Type.Elem())
				}
			}
		case reflect.Struct:
			out = append(out, namingPerturbations(t, field.Type, value, path)...)
		default:
			t.Fatalf("naming key %s: a %s; give it a perturbation", strings.Join(path, "."), field.Type)
		}
	}
	return out
}

// withValue returns a copy of doc with the key at path set to value.
func withValue(doc map[string]any, path []string, value any) map[string]any {
	out := make(map[string]any, len(doc)+1)
	for k, v := range doc {
		out[k] = v
	}
	if len(path) == 1 {
		out[path[0]] = value
		return out
	}
	inner, _ := out[path[0]].(map[string]any)
	out[path[0]] = withValue(inner, path[1:], value)
	return out
}

// generatedAt is the time a generated file's header stamps, which differs
// from one build to the next.
var generatedAt = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)`)

// readBuild returns every file under root but the naming file with its
// bytes, sorted by path, with the times generated files stamp left out.
func readBuild(t *testing.T, root string) string {
	t.Helper()
	tree := readTree(t, root)
	var files []string
	for _, file := range strings.Split(tree, "\n---\n") {
		if name, _, _ := strings.Cut(file, "\n"); path.Base(name) != naming.FileName {
			files = append(files, file)
		}
	}
	return generatedAt.ReplaceAllString(strings.Join(files, "\n---\n"), "<generated at>")
}

// readTree returns every file under dir with its bytes, sorted by path.
func readTree(t *testing.T, dir string) string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		files = append(files, filepath.ToSlash(rel)+"\n"+string(data))
		return nil
	})
	require.NoError(t, err)
	sort.Strings(files)
	return strings.Join(files, "\n---\n")
}

// TestTasksInputsHoldsTheNamingKeysToTheKindTheConfigLoads: a schema
// input's naming keys come from the kinds its config's text names, and
// `tasks inputs` holds them to the kind the config loads to. An input
// that holds the whole file, or the keys the loaded kind reads, passes.
func TestTasksInputsHoldsTheNamingKeysToTheKindTheConfigLoads(t *testing.T) {
	reg := registry.New(naming.Default())
	tasksKeys, ok := reg.NamingKeys(string(ir.SchemaKindTasks))
	require.True(t, ok)
	narrowed := inttasks.SchemaSet{NamingKeys: tasksKeys, Kinds: []string{"Tasks"}}
	require.Empty(t, namingKeysOutside(narrowed, "Tasks", reg.NamingKeys))
	require.Empty(t, namingKeysOutside(inttasks.SchemaSet{}, "API", reg.NamingKeys))
	require.Contains(t, namingKeysOutside(narrowed, "Other", reg.NamingKeys), "the config loads kind Other, whose build may read any key of the naming file, and its text names Tasks")
	require.Contains(t, namingKeysOutside(narrowed, "API", reg.NamingKeys), "a build of kind API reads derived_fields, formulas_go_module, formulas_npm_package, go, go_api, go_module_root,")
	fewer := inttasks.SchemaSet{NamingKeys: []string{"extension"}, Kinds: []string{"Other"}}
	require.Contains(t, namingKeysOutside(fewer, "Tasks", reg.NamingKeys), "a build of kind Tasks reads auth_provider, authoring_packages, behaviors, imports, package_aliases, tasks, which the input leaves out")
}
