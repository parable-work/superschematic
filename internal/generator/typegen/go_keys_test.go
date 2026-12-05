package typegen

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// goKeysService is the schema the tests of the [go] keys of JSON scalars,
// decode state and JSON nulls generate: Doc holds a JSON-object scalar held
// as a struct (Geo.Location) and as a map (Generic.StringMap) in several
// shapes, a duration, a required builtin string, an optional Generic.JSON,
// lists and a list of lists of Generic.JSON, and a list of strings.
// DocInput pairs with Doc through ToDoc.
const goKeysService = "go-keys"

// goKeysOutput loads goKeysService and generates its Go types under n.
func goKeysOutput(t *testing.T, n naming.Naming) *ModuleOutput {
	t.Helper()
	dir := filepath.Join(t.TempDir(), goKeysService)
	field := func(name, typeName string, required bool, shape map[string]any) map[string]any {
		typeRef := map[string]any{"name": typeName}
		for key, value := range shape {
			typeRef[key] = value
		}
		return map[string]any{"name": name, "typeRef": typeRef, "required": required}
	}
	list := map[string]any{"isArray": true}
	files := map[string]any{
		"schema.config.json": map[string]any{
			"name":    goKeysService,
			"kind":    "General",
			"outputs": map[string]any{"types": map[string]any{"go": map[string]any{"enabled": true}}},
		},
		filepath.Join("src", "docs.schema.json"): map[string]any{
			"scalars": map[string]any{
				"Geo.Location":      map[string]any{"name": "Geo.Location", "languagePrimitive": "string"},
				"Generic.StringMap": map[string]any{"name": "Generic.StringMap", "languagePrimitive": "string"},
				"Generic.JSON":      map[string]any{"name": "Generic.JSON", "languagePrimitive": "string"},
				"Temporal.Duration": map[string]any{"name": "Temporal.Duration", "languagePrimitive": "string"},
			},
			"types": map[string]any{
				"Doc": map[string]any{"name": "Doc", "role": "EmbeddedStruct", "jsonField": true, "fields": []any{
					field("at", "Geo.Location", true, nil),
					field("near", "Geo.Location", false, nil),
					field("route", "Geo.Location", false, list),
					field("tags", "Generic.StringMap", true, nil),
					field("byName", "Generic.StringMap", false, map[string]any{"isMap": true}),
					field("wait", "Temporal.Duration", true, nil),
					field("title", "string", true, nil),
					field("body", "Generic.JSON", false, nil),
					field("items", "Generic.JSON", false, list),
					field("grid", "Generic.JSON", false, map[string]any{"isArray": true, "isArrayOfArrays": true}),
					field("names", "string", false, list),
				}},
				"DocInput": map[string]any{"name": "DocInput", "role": "APIInput", "fields": []any{
					field("title", "string", true, nil),
					field("body", "Generic.JSON", false, nil),
				}},
			},
		},
	}
	for rel, doc := range files {
		data, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatalf("load %s: %v", goKeysService, err)
	}
	output, err := Generate(schema, Options{
		SchemaName: goKeysService,
		ModulePath: "example.com/schemas/types/go/" + goKeysService,
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
		Naming:     n,
	})
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// goKeysFiles writes output and returns its files by name.
func goKeysFiles(t *testing.T, output *ModuleOutput) map[string]string {
	t.Helper()
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		files[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// goKeysNaming is the naming file whose [go] table sets key to value.
func goKeysNaming(t *testing.T, key, value string) naming.Naming {
	t.Helper()
	n, err := naming.Parse([]byte("[go]\n"+key+" = \""+value+"\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// goKeyDefaults are the [go] keys of JSON scalars, decode state and JSON
// nulls at their defaults, and their other values.
var goKeyDefaults = []struct{ key, def, other string }{
	{"validate_json_scalars", "on", "off"},
	{"decode_state_fields", "on", "off"},
	{"json_list_null_elements", "refuse", "keep"},
	{"list_null_elements", "refuse", "zero"},
	{"optional_json_null", "value", "absent"},
}

// TestGoKeysAtTheirDefaultsWriteTheCoreTypes: a naming file that writes
// each key out at its default generates the same files, byte for byte, as
// one without the [go] table.
func TestGoKeysAtTheirDefaultsWriteTheCoreTypes(t *testing.T) {
	core := goKeysFiles(t, goKeysOutput(t, naming.Naming{}))
	var table strings.Builder
	table.WriteString("[go]\n")
	for _, k := range goKeyDefaults {
		table.WriteString(k.key + " = \"" + k.def + "\"\n")
	}
	n, err := naming.Parse([]byte(table.String()), "test")
	if err != nil {
		t.Fatal(err)
	}
	written := goKeysFiles(t, goKeysOutput(t, n))
	if len(written) != len(core) {
		t.Errorf("the defaults written out give %d files, the core %d", len(written), len(core))
	}
	for name, text := range core {
		if written[name] != text {
			t.Errorf("%s differs with the defaults written out", name)
		}
	}
}

// TestGoKeysChangeTypesGo: each key's other value changes types.go as its
// docs say, and leaves the rest of the module's files as they are.
func TestGoKeysChangeTypesGo(t *testing.T) {
	core := goKeysFiles(t, goKeysOutput(t, naming.Naming{}))
	for _, tc := range []struct {
		key, value string
		// present are in the core's types.go and not the key's; added are
		// in the key's and not the core's.
		present, added []string
	}{
		{
			key: "validate_json_scalars", value: "off",
			present: []string{
				"jsonObjects *jsonObjectDecode",
				"t.jsonObjects = decodeJSONObjects(data",
				`t.jsonObjects.report(errors, "at", t.At)`,
				"t.Tags.ValidateRequired()",
			},
			added: []string{
				`if value := reflect.ValueOf(t.At); value.Kind() != reflect.Struct && value.IsZero() {`,
				`if value := reflect.ValueOf(t.Tags); value.Kind() != reflect.Struct && value.IsZero() {`,
			},
		},
		{
			key: "decode_state_fields", value: "off",
			present: []string{
				"jsonObjects *jsonObjectDecode",
				"\tdurations *durationDecode\n",
				"requiredStrings *requiredStringDecode",
				"t.jsonObjects = decodeJSONObjects(data",
				"t.requiredStrings = decodeRequiredStrings(data",
				`t.requiredStrings.missing("title", t.Title)`,
				`t.durations.report(errors, "wait", t.Wait)`,
				"func decodeJSONObjects(",
				"func decodeRequiredStrings(",
			},
			added: []string{
				"var durations *durationDecode",
				`decodeDurationField(&durations, "wait"`,
			},
		},
		{
			key: "json_list_null_elements", value: "keep",
			present: []string{`{name: "items", depth: 1},`, `{name: "grid", depth: 2},`},
		},
		{
			key: "list_null_elements", value: "zero",
			present: []string{`{name: "items", depth: 1},`, `{name: "grid", depth: 2},`, `{name: "names", depth: 1},`, "func rejectNullListElements("},
		},
		{
			key: "optional_json_null", value: "absent",
			present: []string{"nulls := nullJSONMembers(data", "func nullJSONMembers("},
		},
	} {
		t.Run(tc.key, func(t *testing.T) {
			keyed := goKeysFiles(t, goKeysOutput(t, goKeysNaming(t, tc.key, tc.value)))
			for name, text := range core {
				if name != "types.go" && keyed[name] != text {
					t.Errorf("%s = %q changes %s", tc.key, tc.value, name)
				}
			}
			coreTypes, keyedTypes := core["types.go"], keyed["types.go"]
			if coreTypes == keyedTypes {
				t.Fatalf("%s = %q does not change types.go", tc.key, tc.value)
			}
			for _, text := range tc.present {
				if !strings.Contains(coreTypes, text) {
					t.Errorf("the core's types.go lacks %q", text)
				}
				if strings.Contains(keyedTypes, text) {
					t.Errorf("%s = %q keeps %q", tc.key, tc.value, text)
				}
			}
			for _, text := range tc.added {
				if strings.Contains(coreTypes, text) {
					t.Errorf("the core's types.go has %q", text)
				}
				if !strings.Contains(keyedTypes, text) {
					t.Errorf("%s = %q lacks %q", tc.key, tc.value, text)
				}
			}
		})
	}
	// A list of any other element type keeps its null check under "keep".
	keep := goKeysFiles(t, goKeysOutput(t, goKeysNaming(t, "json_list_null_elements", "keep")))["types.go"]
	if !strings.Contains(keep, `{name: "names", depth: 1},`) {
		t.Error(`json_list_null_elements = "keep" drops the null check of a list of strings`)
	}
	// "off" of decode_state_fields leaves no unexported field in Doc.
	off := goKeysFiles(t, goKeysOutput(t, goKeysNaming(t, "decode_state_fields", "off")))["types.go"]
	_, doc, _ := strings.Cut(off, "\ntype Doc struct {")
	doc, _, _ = strings.Cut(doc, "\n}")
	for _, line := range strings.Split(doc, "\n") {
		if name := strings.TrimSpace(line); name != "" && !strings.HasPrefix(name, "//") && name[0] >= 'a' && name[0] <= 'z' {
			t.Errorf(`decode_state_fields = "off" leaves the unexported field %q in Doc`, name)
		}
	}
}

// TestGeneratedGoKeys builds the module under each key's other value and
// under none, and runs goKeysModuleTest inside each: the test checks each
// key's behavior where it is set and the core's where it is not.
func TestGeneratedGoKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-module builds in -short mode")
	}
	paths := testpaths.Local(t)
	cases := append([]struct{ key, def, other string }{{"", "", ""}}, goKeyDefaults...)
	for _, k := range cases {
		name := k.key
		if name == "" {
			name = "core"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := naming.Naming{}
			if k.key != "" {
				n = goKeysNaming(t, k.key, k.other)
			}
			output := goKeysOutput(t, n)
			dir := filepath.Join(t.TempDir(), goKeysService)
			if err := SetReplacePaths(output, paths, dir); err != nil {
				t.Fatal(err)
			}
			if err := WriteTypes(output, dir); err != nil {
				t.Fatal(err)
			}
			code := strings.Replace(strings.Replace(goKeysModuleTest, "PACKAGE", output.PackageName, 1), "KEY", k.key, 1)
			if err := os.WriteFile(filepath.Join(dir, "go_keys_test.go"), []byte(code), 0o644); err != nil {
				t.Fatal(err)
			}
			tidy := exec.Command("go", "mod", "tidy")
			tidy.Dir = dir
			if out, err := tidy.CombinedOutput(); err != nil {
				t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, out)
			}
			vet := exec.Command("go", "vet", ".")
			vet.Dir = dir
			if out, err := vet.CombinedOutput(); err != nil {
				t.Fatalf("generated module does not vet: %v\n%s", err, out)
			}
			run := exec.Command("go", "test", "-count=1", ".")
			run.Dir = dir
			if out, err := run.CombinedOutput(); err != nil {
				t.Errorf("generated module test failed: %v\n%s", err, out)
			}
		})
	}
}

// goKeysModuleTest runs inside the generated module; PACKAGE is its
// package name and KEY the [go] key set to its other value, or "" for
// none. Payloads spell JSON quotes as ', which q turns into ".
const goKeysModuleTest = `package PACKAGE

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const key = "KEY"

func q(payload string) []byte { return []byte(strings.ReplaceAll(payload, "'", "\"")) }

// base is a Doc every configuration decodes and Validate passes.
const base = "'at': {'lat': 1, 'lon': 2}, 'tags': {'k': 'v'}, 'wait': '1s', 'title': 'x'"

func decodeDoc(t *testing.T, payload string) Doc {
	t.Helper()
	var doc Doc
	if err := json.Unmarshal(q(payload), &doc); err != nil {
		t.Fatalf("decode %s: %v", payload, err)
	}
	return doc
}

func reported(errs ValidationErrors) map[string]bool {
	paths := map[string]bool{}
	for path := range errs {
		paths[path] = true
	}
	return paths
}

func TestTheBaseDocPasses(t *testing.T) {
	doc := decodeDoc(t, "{"+base+"}")
	if errs := doc.Validate(); errs.HasErrors() {
		t.Fatalf("the base Doc: %v", errs)
	}
}

func TestValidateJSONScalars(t *testing.T) {
	off := key == "validate_json_scalars"
	// A location out of range, decoded and built in Go, alone, in a list
	// and as a map's value's peer: Geo.Location's validator refuses it.
	doc := decodeDoc(t, "{'at': {'lat': 91, 'lon': 0}, 'route': [{'lat': 0, 'lon': 200}], 'tags': {'k': 'v'}, 'wait': '1s', 'title': 'x'}")
	got := reported(doc.Validate())
	for _, path := range []string{"at", "route[0]"} {
		if got[path] == off {
			t.Errorf("%s out of range: reported %t, want %t (%v)", path, got[path], !off, got)
		}
	}
	built := Doc{At: GeoLocation{Lat: 91}, Tags: GenericStringMap{}, Title: "x"}
	if got := reported(built.Validate()); got["at"] == off {
		t.Errorf("a location out of range built in Go: reported %t, want %t", got["at"], !off)
	}
	// Presence still applies: a required Generic.StringMap left out is
	// "required" under either value.
	missing := decodeDoc(t, "{'at': {'lat': 1, 'lon': 2}, 'wait': '1s', 'title': 'x'}")
	if errs := missing.Validate(); len(errs.GetFieldErrors("tags")) != 1 || errs.GetFieldErrors("tags")[0].Validator != "required" {
		t.Errorf("a missing tags: %v", errs)
	}
	// A key superscalar refuses, which the Go value cannot show, is
	// reported only by the decode check, which either key turns off.
	extra := decodeDoc(t, "{'at': {'lat': 1, 'lon': 2, 'alt': 3}, 'tags': {'k': 'v'}, 'wait': '1s', 'title': 'x'}")
	wantExtra := key != "validate_json_scalars" && key != "decode_state_fields"
	if got := reported(extra.Validate()); got["at"] != wantExtra {
		t.Errorf("a location with an extra key: reported %t, want %t", got["at"], wantExtra)
	}
}

func TestDecodeStateFields(t *testing.T) {
	off := key == "decode_state_fields"
	// Every field of Doc is exported under "off", and Interface on each,
	// as code that reads a struct through reflect calls it, does not panic.
	doc := decodeDoc(t, "{'at': {'lat': 1, 'lon': 2, 'alt': 3}, 'tags': {'k': 'v'}, 'wait': '+1s', 'body': {'a': 1}, 'items': [1], 'names': ['n']}")
	value := reflect.ValueOf(doc)
	panicked := false
	for i := 0; i < value.NumField(); i++ {
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = value.Field(i).Interface()
		}()
	}
	if panicked == off {
		t.Errorf("Interface on every field of Doc panicked: %t, want %t", panicked, !off)
	}
	// Doc round-trips through its JSON.
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var again Doc
	if err := json.Unmarshal(encoded, &again); err != nil {
		t.Fatalf("decode %s: %v", encoded, err)
	}
	reencoded, err := json.Marshal(again)
	if err != nil || string(reencoded) != string(encoded) {
		t.Errorf("Doc round-trips as %s, want %s (%v)", reencoded, encoded, err)
	}
	if off && !reflect.DeepEqual(again, doc) {
		t.Errorf("a decoded Doc differs from the one it was written from: %#v vs %#v", again, doc)
	}
	// What "off" gives up: an absent required string, and a duration text
	// the scalar's rules refuse ("+1s", whose sign the pattern refuses) and
	// Go's parser reads (1s), which only the decode record shows.
	got := reported(doc.Validate())
	if got["title"] == off {
		t.Errorf("an absent title: reported %t, want %t", got["title"], !off)
	}
	if got["wait"] == off {
		t.Errorf("a duration text the rules refuse: reported %t, want %t", got["wait"], !off)
	}
}

func TestJSONListNullElements(t *testing.T) {
	keep := key == "json_list_null_elements"
	if key == "list_null_elements" {
		return // TestListNullElements
	}
	for _, tc := range []struct{ payload, list string }{
		{"{" + base + ", 'items': [1, null, 'x']}", "[1,null,\"x\"]"},
		{"{" + base + ", 'grid': [[1, null], []]}", "[[1,null],[]]"},
	} {
		var doc Doc
		err := json.Unmarshal(q(tc.payload), &doc)
		if keep != (err == nil) {
			t.Errorf("%s: decode error %v, want one: %t", tc.payload, err, !keep)
			continue
		}
		if !keep {
			continue
		}
		if errs := doc.Validate(); errs.HasErrors() {
			t.Errorf("%s: %v", tc.payload, errs)
		}
		encoded, err := json.Marshal(doc)
		if err != nil || !strings.Contains(string(encoded), tc.list) {
			t.Errorf("%s is written back as %s, want it to hold %s (%v)", tc.payload, encoded, tc.list, err)
		}
	}
	if !keep {
		return
	}
	doc := decodeDoc(t, "{"+base+", 'items': [null]}")
	if len(doc.Items) != 1 || string(doc.Items[0]) != "null" {
		t.Errorf("items = %q, want the JSON null token", doc.Items)
	}
	// A list of strings refuses a null element under either value.
	var names Doc
	if err := json.Unmarshal(q("{"+base+", 'names': ['a', null]}"), &names); err == nil {
		t.Error("a null element of a list of strings was decoded")
	}
}

// TestListNullElements: under list_null_elements = "zero" a null element of
// any list decodes as the element type's zero value; under every other
// configuration a list of strings refuses one and names it.
func TestListNullElements(t *testing.T) {
	var doc Doc
	err := json.Unmarshal(q("{"+base+", 'names': ['a', null], 'items': [null], 'grid': [['x', null]]}"), &doc)
	if key != "list_null_elements" {
		if err == nil || !strings.Contains(err.Error(), "null element") {
			t.Errorf("decode error %v, want a null element refused", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Names) != 2 || doc.Names[0] != "a" || doc.Names[1] != "" {
		t.Errorf("names = %q, want [a, \"\"]", doc.Names)
	}
	if len(doc.Items) != 1 || len(doc.Grid) != 1 || len(doc.Grid[0]) != 2 {
		t.Errorf("items = %q, grid = %q, want one element and a row of two", doc.Items, doc.Grid)
	}
}

func TestOptionalJSONNull(t *testing.T) {
	absent := key == "optional_json_null"
	doc := decodeDoc(t, "{"+base+", 'body': null}")
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &members); err != nil {
		t.Fatal(err)
	}
	raw, written := members["body"]
	if absent {
		if doc.Body != nil || written {
			t.Errorf("body = %v, written as %s (%t); want nil, left out", doc.Body, raw, written)
		}
	} else if doc.Body == nil || string(*doc.Body) != "null" || string(raw) != "null" {
		t.Errorf("body = %v, written as %s; want the JSON null token, written as null", doc.Body, raw)
	}
	// An absent body is nil and left out under either value.
	if bare := decodeDoc(t, "{"+base+"}"); bare.Body != nil {
		t.Errorf("an absent body = %q", *bare.Body)
	}
	// An input keeps null apart from absent; ToDoc follows the key.
	var input DocInput
	if err := json.Unmarshal(q("{'title': 'x', 'body': null}"), &input); err != nil {
		t.Fatal(err)
	}
	if !input.Body.IsNull() {
		t.Errorf("an input's null body is not set to null: %+v", input.Body)
	}
	if converted := input.ToDoc().Body; (converted == nil) != absent {
		t.Errorf("ToDoc of a null body = %v, want nil: %t", converted, absent)
	}
}
`
