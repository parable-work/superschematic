package ext_test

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

	"github.com/parable-work/superschematic/cli"
	"github.com/parable-work/superschematic/registry"

	"example.com/acme/schematic/ext"
)

// TestShopTasksReadsOnlyTheNamingKeysItsInputHolds: a schema input of
// shop-tasks holds the keys of the naming file the registry says a build
// of a Tasks service reads under this binary, the core's with acme's
// (ext.Extension's NamingKeys), and no other (D203). This builds
// shop-tasks, its TypeScript with the handles of the services it names,
// acme's section and the github workflow, in a copy of the example, under
// its naming file and under the file with each other key changed, two
// ways for each key a field of the naming gives, and holds what the
// build writes to what it wrote first. A change the naming file refuses
// fails every build, and a schema input of a file that does not parse
// holds the whole file.
func TestShopTasksReadsOnlyTheNamingKeysItsInputHolds(t *testing.T) {
	if testing.Short() {
		t.Skip("loads the example's TypeScript once for each key of the naming file")
	}
	reg, _ := assemble(t)
	declared, ok := reg.NamingKeys("Tasks")
	if !ok {
		t.Fatal("the acme binary bounds no keys of a Tasks service's build")
	}
	// The example, with the TypeScript sources its tsconfig resolves the
	// authoring packages to, where the repository holds them.
	root := t.TempDir()
	example := filepath.Join(root, "examples", "acme-schematic")
	for _, name := range []string{"schemas", "packages"} {
		copyTree(t, filepath.Join("..", name), filepath.Join(example, name))
	}
	for _, name := range []string{"packages/api", "packages/db", "packages/schema", "packages/schema-config", "packages/tasks", "third_party/superscalar/bindings/typescript/src"} {
		copyTree(t, filepath.Join("..", "..", "..", filepath.FromSlash(name)), filepath.Join(root, filepath.FromSlash(name)))
	}
	namingFile := filepath.Join(example, "schemas", "superschematic.toml")
	base, err := os.ReadFile(namingFile)
	if err != nil {
		t.Fatal(err)
	}
	var baseDoc map[string]any
	if err := toml.Unmarshal(base, &baseDoc); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(root, "out")
	build := func() string {
		if err := os.RemoveAll(out); err != nil {
			t.Fatal(err)
		}
		cmd := cli.New(cli.Config{Name: "acme-schematic"}, ext.Extension{})
		var log bytes.Buffer
		cmd.SetOut(&log)
		cmd.SetErr(&log)
		cmd.SetArgs([]string{"build", filepath.Join(example, "schemas", "services", "shop-tasks"), "--out", out})
		if err := cmd.Execute(); err != nil {
			return "error: " + err.Error()
		}
		return filesUnder(t, filepath.Join(out, "tasks", "shop-tasks"))
	}
	built := build()
	if strings.HasPrefix(built, "error:") || !strings.Contains(built, "github") {
		t.Fatalf("under the example's own naming file, shop-tasks builds no task file and workflow: %s", built)
	}
	changed := 0
	var read []string
	for _, c := range namingChanges(t, reflect.TypeOf(registry.DefaultNaming()), reflect.ValueOf(registry.DefaultNaming()), nil, declared) {
		if slices.Contains(declared, c.path[0]) {
			continue
		}
		var buf bytes.Buffer
		if err := toml.NewEncoder(&buf).Encode(withKey(baseDoc, c.path, c.value)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(namingFile, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := registry.LoadNaming(filepath.Dir(namingFile)); err != nil {
			continue
		}
		changed++
		if got := build(); got != built {
			read = append(read, fmt.Sprintf("%s = %v", strings.Join(c.path, "."), c.value))
		}
	}
	if changed < 100 {
		t.Fatalf("%d changes the naming file accepts; want most of its keys", changed)
	}
	if len(read) > 0 {
		t.Fatalf("shop-tasks builds otherwise under a key of the naming file its input leaves out (it holds %v):\n%s", declared, strings.Join(read, "\n"))
	}
}

// filesUnder returns every file under dir with its bytes, sorted by path.
func filesUnder(t *testing.T, dir string) string {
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
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel)+"\n"+string(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	return strings.Join(files, "\n---\n")
}

// namingChange is one key of the naming file, by its path of tables, and
// a value it takes.
type namingChange struct {
	path  []string
	value any
}

// namingChanges returns two values other than its default for each key of
// the naming file a field of typ gives, at every depth of its tables. A
// table of tables is one the input holds (held), or the test fails.
func namingChanges(t *testing.T, typ reflect.Type, def reflect.Value, prefix, held []string) []namingChange {
	t.Helper()
	var out []namingChange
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
					out = append(out, namingChange{path: path, value: v})
				}
			}
		}
		switch field.Type.Kind() {
		case reflect.String:
			add("", value.String()+"changed")
		case reflect.Bool:
			add(!value.Bool())
		case reflect.Int, reflect.Int64:
			add(int64(0), value.Int()+1)
		case reflect.Slice:
			if field.Type.Elem().Kind() != reflect.String {
				t.Fatalf("naming key %s: a list of %s", strings.Join(path, "."), field.Type.Elem())
			}
			add([]string{}, append(append([]string{}, value.Interface().([]string)...), "changed"))
		case reflect.Map:
			if field.Type.Elem().Kind() == reflect.String {
				add(map[string]string{}, map[string]string{"changed": "changed"})
			} else if !slices.Contains(held, path[0]) {
				t.Fatalf("naming key %s: a table of %s", strings.Join(path, "."), field.Type.Elem())
			}
		case reflect.Struct:
			out = append(out, namingChanges(t, field.Type, value, path, held)...)
		default:
			t.Fatalf("naming key %s: a %s", strings.Join(path, "."), field.Type)
		}
	}
	return out
}

// withKey returns a copy of doc with the key at path set to value.
func withKey(doc map[string]any, path []string, value any) map[string]any {
	out := make(map[string]any, len(doc)+1)
	for k, v := range doc {
		out[k] = v
	}
	if len(path) == 1 {
		out[path[0]] = value
		return out
	}
	inner, _ := out[path[0]].(map[string]any)
	out[path[0]] = withKey(inner, path[1:], value)
	return out
}
