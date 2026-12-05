package cli

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/registry"
	inttasks "github.com/parable-work/superschematic/internal/tasks"
	ir "github.com/parable-work/superschematic/ir"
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
	namingFile := filepath.Join(root, "schemas", naming.FileName)
	base, err := os.ReadFile(namingFile)
	require.NoError(t, err)
	var baseDoc map[string]any
	require.NoError(t, toml.Unmarshal(base, &baseDoc))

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
	baseline := build()
	require.False(t, strings.HasPrefix(baseline, "error:"), baseline)
	require.Contains(t, baseline, "github", "the fixture renders the github workflow")

	declared, ok := registry.New(naming.Default()).NamingKeys(string(ir.SchemaKindTasks))
	require.True(t, ok)
	perturbations := namingPerturbations(t, reflect.TypeOf(naming.Default()), reflect.ValueOf(naming.Default()), nil)
	require.Greater(t, len(perturbations), 100, "every key of the naming file is changed")
	var read []string
	changed := 0
	for _, p := range perturbations {
		if _, found := slices.BinarySearch(declared, p.path[0]); found {
			continue
		}
		doc := withValue(baseDoc, p.path, p.value)
		var buf bytes.Buffer
		require.NoError(t, toml.NewEncoder(&buf).Encode(doc))
		if _, err := naming.Parse(buf.Bytes(), namingFile); err != nil {
			continue
		}
		changed++
		require.NoError(t, os.WriteFile(namingFile, buf.Bytes(), 0o644))
		if got := build(); got != baseline {
			read = append(read, fmt.Sprintf("%s = %v", strings.Join(p.path, "."), p.value))
		}
	}
	require.NoError(t, os.WriteFile(namingFile, base, 0o644))
	require.Greater(t, changed, 100, "most changes are ones the naming file accepts")
	require.Empty(t, read, "a build of a Tasks service reads keys of the naming file its KindSpec.NamingKeys leaves out (declared: %v)", declared)
}

// perturbation is one key of the naming file, by its path of tables, and
// a value it takes.
type perturbation struct {
	path  []string
	value any
}

// namingPerturbations returns two values for each key of the naming file
// a field of typ gives, other than its default: an empty one and another,
// at every depth of its tables. A key of a type it does not know fails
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
			add("", value.String()+"perturbed")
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
	require.Contains(t, namingKeysOutside(narrowed, "API", reg.NamingKeys), "the config loads kind API, whose build may read any key of the naming file, and its text names Tasks")
	fewer := inttasks.SchemaSet{NamingKeys: []string{"extension"}, Kinds: []string{"Other"}}
	require.Contains(t, namingKeysOutside(fewer, "Tasks", reg.NamingKeys), "a build of kind Tasks reads auth_provider, authoring_packages, behaviors, package_aliases, tasks, which the input leaves out")
}
