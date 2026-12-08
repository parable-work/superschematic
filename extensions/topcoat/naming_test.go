package topcoat_test

import (
	"bytes"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/topcoat"
	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/registry"
)

// TestABinaryWithTopcoatBoundsWhatABuildReads checks that the extension
// says what it reads of the naming file (registry.NamingReader), so a
// binary that links it still bounds the keys a build of each kind reads
// (D203), and the API kind, whose builds run its generator, reads no more
// for it than its code does.
func TestABinaryWithTopcoatBoundsWhatABuildReads(t *testing.T) {
	core, err := generator.Assemble(registry.DefaultNaming())
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	linked, err := generator.Assemble(registry.DefaultNaming(), topcoat.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	for _, kind := range []string{"API", "DB", "General", "MemoryStore", "Site", "Bucket", "Stack", "Tasks"} {
		want, ok := core.NamingKeys(kind)
		if !ok {
			t.Fatalf("the core binary does not bound what a build of %s reads", kind)
		}
		got, ok := linked.NamingKeys(kind)
		if !ok {
			t.Errorf("a binary with topcoat does not bound what a build of %s reads", kind)
			continue
		}
		if kind == "API" {
			want = sortedUnion(want, topcoat.Extension{}.NamingKeys())
		}
		if !slices.Equal(got, want) {
			t.Errorf("a build of %s with topcoat reads %v, want %v", kind, got, want)
		}
	}
}

// TestTopcoatReadsOnlyTheNamingKeysItDeclares builds Topcoat's crates
// under each value of each key of the naming file it does not declare
// (topcoat.NamingReads), beside the keys every build reads, and requires
// the crate unchanged: what the extension declares is all of the file its
// crate is written from. [paths] is declared, and the harness locates the
// runtimes as testpaths.Local does, not from the file.
func TestTopcoatReadsOnlyTheNamingKeysItDeclares(t *testing.T) {
	if testing.Short() {
		t.Skip("builds each fixture once per value of each key of the naming file")
	}
	declared := sortedUnion(registry.EveryBuildNamingKeys, topcoat.Extension{}.NamingKeys())
	for _, service := range []string{"fixture-api", consoleService} {
		t.Run(service, func(t *testing.T) {
			root := testpaths.TempDir(t)
			crate := func(names registry.Naming) (map[string][]byte, error) {
				if err := os.RemoveAll(root); err != nil {
					t.Fatal(err)
				}
				if _, err := buildWithNaming(t, names, service, root, outputsOf(service), nil); err != nil {
					return nil, err
				}
				return treeOf(t, topcoat.Dir(root, service)), nil
			}
			baseline, err := crate(registry.DefaultNaming())
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if len(baseline) == 0 {
				t.Fatal("the build wrote no crate")
			}
			var read []string
			tried := map[string]bool{}
			for _, p := range perturbations(reflect.ValueOf(registry.DefaultNaming()), nil) {
				if slices.Contains(declared, p.path[0]) {
					continue
				}
				names := registry.DefaultNaming()
				p.set(reflect.ValueOf(&names).Elem())
				got, err := crate(names)
				if err != nil {
					// A value the core refuses fails every build.
					continue
				}
				tried[p.path[0]] = true
				if !sameTree(got, baseline) {
					read = append(read, fmt.Sprintf("%s = %v", strings.Join(p.path, "."), p.value))
				}
			}
			if len(read) > 0 {
				t.Errorf("the crate changed under keys topcoat does not declare:\n  %s", strings.Join(read, "\n  "))
			}
			var untried []string
			for _, key := range registry.NamingFileKeys() {
				if !slices.Contains(declared, key) && !tried[key] {
					untried = append(untried, key)
				}
			}
			if len(untried) > 0 {
				t.Errorf("no value of these keys was tried: %v", untried)
			}
		})
	}
}

// A perturbation sets the key at path, below the naming file's top level,
// to value.
type perturbation struct {
	path  []string
	index []int
	value any
}

// set sets p's key of the naming file n, a settable value, to p's value.
func (p perturbation) set(n reflect.Value) {
	field := n.FieldByIndex(p.index)
	field.Set(reflect.ValueOf(p.value).Convert(field.Type()))
}

// perturbations are values unlike def's of each key of the naming file
// below prefix.
func perturbations(def reflect.Value, prefix []int) []perturbation {
	var out []perturbation
	typ := def.Type()
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		tag, _, _ := strings.Cut(field.Tag.Get("toml"), ",")
		if !field.IsExported() || tag == "" || tag == "-" {
			continue
		}
		index := append(append([]int{}, prefix...), i)
		path := pathOf(reflect.TypeOf(registry.DefaultNaming()), index)
		value := def.Field(i)
		add := func(values ...any) {
			for _, v := range values {
				out = append(out, perturbation{path: path, index: index, value: v})
			}
		}
		switch field.Type.Kind() {
		case reflect.String:
			add("", value.String()+"perturbed", value.String()+"_PERTURBED")
		case reflect.Bool:
			add(!value.Bool())
		case reflect.Int, reflect.Int64:
			add(int64(0), value.Int()+1)
		case reflect.Slice:
			if field.Type.Elem().Kind() == reflect.String {
				add([]string{}, append(slices.Clone(value.Interface().([]string)), "perturbed"))
			}
		case reflect.Map:
			if field.Type.Key().Kind() == reflect.String && field.Type.Elem().Kind() == reflect.String {
				add(map[string]string{}, map[string]string{"perturbed": "perturbed"})
			}
		case reflect.Struct:
			out = append(out, perturbations(value, index)...)
		}
	}
	return out
}

// pathOf is the toml path of the field at index of typ.
func pathOf(typ reflect.Type, index []int) []string {
	var path []string
	for _, i := range index {
		field := typ.Field(i)
		tag, _, _ := strings.Cut(field.Tag.Get("toml"), ",")
		path = append(path, tag)
		typ = field.Type
	}
	return path
}

func sameTree(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for file, data := range a {
		if other, ok := b[file]; !ok || !bytes.Equal(data, other) {
			return false
		}
	}
	return true
}

func sortedUnion(lists ...[]string) []string {
	var out []string
	for _, list := range lists {
		for _, key := range list {
			if !slices.Contains(out, key) {
				out = append(out, key)
			}
		}
	}
	slices.Sort(out)
	return out
}
