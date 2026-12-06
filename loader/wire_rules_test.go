package loader

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/registry"
)

// aliasedRegistry is the core registry of a naming file whose
// [package_aliases] maps specifier to @superschematic/schema.
func aliasedRegistry(specifier string) *registry.Registry {
	n := naming.Default()
	n.PackageAliases = map[string]string{specifier: "@superschematic/schema"}
	return registry.New(n)
}

// TestWireRulesThroughAnAliasedPackage: a schema that imports the rules
// from a package that re-exports the core's, as a distribution's schemas
// do under the distribution's own package name, gets the core's
// decorators: the loader finds a decorator by the package that declares
// it, which a re-export does not change. It does so with the package in
// the naming file's [package_aliases] and without it.
func TestWireRulesThroughAnAliasedPackage(t *testing.T) {
	dir := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services", "fixture-wire-rules-alias")
	for name, opts := range map[string][]Option{
		"aliased":   {WithRegistry(aliasedRegistry("@fixture/schema-alias"))},
		"unaliased": nil,
	} {
		schema, err := LoadService(dir, opts...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		fields := schema.Types["Parcel"].Fields
		if note := fields[0]; note.Name != "note" || !note.WriteNull || note.Required || len(note.Extensions) != 0 {
			t.Errorf("%s: note = %+v, want the core's @writeNull on an optional field", name, note)
		}
		if labels := fields[1]; labels.Name != "labels" || !labels.OmitEmpty || !labels.OrderedKeys || labels.Default == nil || *labels.Default != "{}" {
			t.Errorf("%s: labels = %+v, want the core's @omitEmpty and @orderedKeys on a map with the empty default", name, labels)
		}
	}
}

// TestAPackagesOwnWireRuleIsRefused: a package that declares a decorator
// named writeNull itself, as a distribution did before the core had the
// rule, does not get the core's rule by an alias, and its decorator is not
// read as no rule either. The load fails at the decorator and names it, so
// the field's rule is never dropped without a word. The package re-exports
// the core's declaration instead.
func TestAPackagesOwnWireRuleIsRefused(t *testing.T) {
	dir := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services", "broken-wire-rules-own")
	for _, tc := range []struct {
		name string
		opts []Option
		want string
	}{
		// The alias makes the package an authoring package, whose
		// writeNull is still not the registered one.
		{"aliased", []Option{WithRegistry(aliasedRegistry("@fixture/own-rules"))}, "broken.schema.ts:6:3: decorator @writeNull is not valid on a field"},
		{"unaliased", nil, "broken.schema.ts:6:3: decorator @writeNull does not come from a @superschematic toolchain package"},
	} {
		_, err := LoadService(dir, tc.opts...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", tc.name, tc.want, err)
		}
	}
}

// TestWireRulesReachTheIR: @writeNull, @omitEmpty and @orderedKeys on a
// field of fixture-wire-rules set the field's flags, alone and together,
// and a field without one has none.
func TestWireRulesReachTheIR(t *testing.T) {
	schema, err := LoadService(filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services", "fixture-wire-rules"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := schema.Types["Manifest"]
	if manifest == nil {
		t.Fatal("fixture-wire-rules has no Manifest")
	}
	got := map[string]string{}
	for _, field := range manifest.Fields {
		var rules []string
		if field.WriteNull {
			rules = append(rules, "writeNull")
		}
		if field.OmitEmpty {
			rules = append(rules, "omitEmpty")
		}
		if field.OrderedKeys {
			rules = append(rules, "orderedKeys")
		}
		got[field.Name] = strings.Join(rules, " ")
	}
	want := map[string]string{
		"label": "", "note": "writeNull", "weight": "writeNull", "sealed": "writeNull", "state": "writeNull",
		"tags": "writeNull", "entry": "writeNull", "count": "writeNull",
		"entries": "omitEmpty", "names": "omitEmpty", "extensions": "omitEmpty orderedKeys",
		"digests": "orderedKeys", "payloads": "orderedKeys", "entriesByName": "orderedKeys",
		"codes": "writeNull orderedKeys",
	}
	for name, rules := range want {
		if got[name] != rules {
			t.Errorf("%s declares %q, want %q", name, got[name], rules)
		}
	}
	if len(got) != len(want) {
		t.Errorf("Manifest's fields: %v, want %v", got, want)
	}
}

// TestWireRulesAreRefusedOnAShapeThatCannotCarryThem: the loader reports
// every field of broken-wire-rules, each with what to declare.
func TestWireRulesAreRefusedOnAShapeThatCannotCarryThem(t *testing.T) {
	_, err := LoadService(filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services", "broken-wire-rules"))
	if err == nil {
		t.Fatal("broken-wire-rules loaded")
	}
	for _, want := range []string{
		"Parcel.label: @writeNull needs an optional field: declare it Nullable<T>",
		"Parcel.weight: @writeNull takes no default: a reader would read an absent key as the default and a null as no value",
		"Parcel.tags: @omitEmpty needs the empty default, so a reader reads an absent key as empty: declare it Default<T, '[]'>",
		"Parcel.note: @omitEmpty needs a list or a map",
		"Parcel.names: @orderedKeys needs a map: declare it Record<string, T>",
		"ParcelInput.note: @writeNull is not valid on a field of an input type, whose reader keeps an absent key apart from a null",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the load does not report %q; got:\n%v", want, err)
		}
	}
}

// TestWriteNullOnAnyJSONIsRefused: null is a value of an optional single
// Generic.JSON, apart from an absent key, which the check after hydration
// knows from the scalar's metadata. The rule reaches the IR from the JSON
// data form here. A map of Generic.JSON, whose null is absent, loads.
func TestWriteNullOnAnyJSONIsRefused(t *testing.T) {
	stage := func(t *testing.T, field string) string {
		t.Helper()
		dir := t.TempDir()
		files := map[string]string{
			"schema.config.json": `{"name": "parcels", "kind": "General", "outputs": {}}`,
			filepath.Join("src", "parcel.schema.json"): `{
  "scalars": {"Generic.JSON": {"name": "Generic.JSON", "languagePrimitive": "object"}},
  "types": {
    "Parcel": {"name": "Parcel", "role": "EmbeddedStruct", "fields": [` + field + `]}
  }
}`,
		}
		for name, contents := range files {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	_, err := LoadService(stage(t, `{"name": "payload", "typeRef": {"name": "Generic.JSON"}, "writeNull": true}`))
	want := "Parcel.payload: @writeNull is not valid on an optional Generic.JSON, whose null is a value apart from an absent key"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want %q, got %v", want, err)
	}
	schema, err := LoadService(stage(t, `{"name": "payloads", "typeRef": {"name": "Generic.JSON", "isMap": true}, "writeNull": true, "orderedKeys": true}`))
	if err != nil {
		t.Fatal(err)
	}
	if field := schema.Types["Parcel"].Fields[0]; !field.WriteNull || !field.OrderedKeys {
		t.Fatalf("the JSON form's rules did not reach the IR: %+v", field)
	}
}
