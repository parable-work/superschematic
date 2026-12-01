package typegen

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// wireRulesOutput is fixture-wire-rules under a value of go.optional_zero,
// with a @jsonField type and its input twin added: Slip's note writes null,
// and SlipInput converts to it.
func wireRulesOutput(t *testing.T, optionalZero string) *ModuleOutput {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-wire-rules"))
	if err != nil {
		t.Fatal(err)
	}
	schema.Types["Slip"] = &ir.TypeDef{Name: "Slip", Role: ir.RoleEmbeddedStruct, JsonField: true, Fields: []*ir.FieldDef{
		{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, WriteNull: true},
		{Name: "weight", TypeRef: ir.TypeRef{Name: "number"}, WriteNull: true},
	}}
	schema.Types["SlipInput"] = &ir.TypeDef{Name: "SlipInput", Role: ir.RoleAPIInput, Fields: []*ir.FieldDef{
		{Name: "note", TypeRef: ir.TypeRef{Name: "string"}},
		{Name: "weight", TypeRef: ir.TypeRef{Name: "number"}},
	}}
	output, err := Generate(schema, Options{
		SchemaName: "fixture-wire-rules",
		ModulePath: "example.com/schemas/types/go/fixture-wire-rules",
		Naming:     naming.Naming{Go: naming.GoConfig{OptionalZero: optionalZero}},
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// TestWireRuleFieldShapes pins the Go field of each rule and shape of
// fixture-wire-rules' Manifest, under both values of go.optional_zero. The
// rules decide the same field either way:
//
//   - @writeNull: no omitempty, and a type with a nil. Text and a number
//     become pointers, which "omit" holds as values and "keep" holds text
//     as. A list keeps omitzero, and MarshalJSON, whose receiver is then a
//     value, writes its null.
//   - @omitEmpty: omitempty on the required list or map.
//   - @orderedKeys: nothing, since encoding/json sorts a map's keys.
func TestWireRuleFieldShapes(t *testing.T) {
	want := map[string]string{
		"Label":         "string `json:\"label\"`",
		"Note":          "*string `json:\"note\"`",
		"Weight":        "*float64 `json:\"weight\"`",
		"Sealed":        "*bool `json:\"sealed\"`",
		"State":         "*ManifestState `json:\"state\"`",
		"Tags":          "[]string `json:\"tags,omitzero\"`",
		"Entry":         "*ManifestEntry `json:\"entry\"`",
		"Count":         "*GenericInt64 `json:\"count\"`",
		"Entries":       "[]ManifestEntry `json:\"entries,omitempty\"`",
		"Names":         "[]string `json:\"names,omitempty\"`",
		"Extensions":    "map[string]GenericJSON `json:\"extensions,omitempty\"`",
		"Digests":       "map[string]string `json:\"digests\"`",
		"Payloads":      "map[string]GenericJSON `json:\"payloads\"`",
		"EntriesByName": "map[string]*ManifestEntry `json:\"entriesByName,omitempty\"`",
		"Codes":         "map[string]*GenericInt64 `json:\"codes\"`",
	}
	space := regexp.MustCompile(`\s+`)
	for _, optionalZero := range []string{naming.GoOptionalOmit, naming.GoOptionalKeep} {
		dir := t.TempDir()
		if err := WriteTypes(wireRulesOutput(t, optionalZero), dir); err != nil {
			t.Fatal(err)
		}
		written, err := os.ReadFile(filepath.Join(dir, "types.go"))
		if err != nil {
			t.Fatal(err)
		}
		structBody := regexp.MustCompile(`(?s)type Manifest struct \{(.*?)\n\}`).FindSubmatch(written)
		if structBody == nil {
			t.Fatalf("optional_zero = %q: types.go has no Manifest struct", optionalZero)
		}
		got := map[string]string{}
		for _, line := range strings.Split(string(structBody[1]), "\n") {
			name, rest, ok := strings.Cut(strings.TrimSpace(line), " ")
			if ok && strings.Contains(rest, "`json:") {
				got[name] = space.ReplaceAllString(strings.TrimSpace(rest), " ")
			}
		}
		for name, field := range want {
			if got[name] != field {
				t.Errorf("optional_zero = %q: Manifest.%s is %s, want %s", optionalZero, name, got[name], field)
			}
		}
		if len(got) != len(want) {
			t.Errorf("optional_zero = %q: Manifest's fields are %v, want %v", optionalZero, got, want)
		}
		// The input type's required list and map are left out when empty
		// too; its optional text takes no rule and stays an InputField.
		for _, line := range []string{
			"Names []string `json:\"names,omitempty\"`",
			"Labels map[string]string `json:\"labels,omitempty\"`",
			"Note InputField[string] `json:\"note,omitzero\"`",
		} {
			pattern := regexp.MustCompile(strings.ReplaceAll(regexp.QuoteMeta(line), " ", `\s+`))
			input := regexp.MustCompile(`(?s)type DispatchInput struct \{(.*?)\n\}`).FindSubmatch(written)
			if input == nil || !pattern.Match(input[1]) {
				t.Errorf("optional_zero = %q: DispatchInput lacks %s:\n%s", optionalZero, line, input)
			}
		}
	}
}

// TestWireRulesWriteTheBytes builds fixture-wire-rules' Go module under
// both values of go.optional_zero and holds what it writes to the rules:
// a @writeNull field with no value is null, and its "", 0, false and empty
// list are written as themselves; an empty @omitEmpty list or map is left
// out and reads back as empty; a map is written in key order. A Manifest a
// Shipment holds as a value, behind a pointer, in a list or in a map is
// written the same way, with its nil list as null, whether the Shipment is
// encoded through a pointer or as a value, and the value passed in keeps
// its nil. An input twin converts to the null too.
func TestWireRulesWriteTheBytes(t *testing.T) {
	for _, optionalZero := range []string{naming.GoOptionalOmit, naming.GoOptionalKeep} {
		t.Run(optionalZero, func(t *testing.T) {
			runGeneratedModuleTest(t, wireRulesOutput(t, optionalZero), "wire_rules", wireRulesModuleTest)
		})
	}
}

// wireRulesModuleTest runs in the generated module.
const wireRulesModuleTest = `package types

import (
	"encoding/json"
	"testing"
)

func wire(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

const digests = ` + "`" + `"digests":{"e":"5","b":"2","d":"4","a":"1","c":"3"}` + "`" + `
const sorted = ` + "`" + `"digests":{"a":"1","b":"2","c":"3","d":"4","e":"5"}` + "`" + `

func TestWireRules(t *testing.T) {
	for _, vector := range []struct{ name, payload, written string }{
		{
			name:    "absent",
			payload: ` + "`" + `{"label":"a",` + "`" + ` + digests + ` + "`" + `}` + "`" + `,
			written: ` + "`" + `{"label":"a","note":null,"weight":null,"sealed":null,"state":null,"tags":null,"entry":null,"count":null,` + "`" + ` + sorted + ` + "`" + `,"payloads":{},"codes":null}` + "`" + `,
		},
		{
			name:    "null",
			payload: ` + "`" + `{"label":"a","note":null,"weight":null,"sealed":null,"state":null,"tags":null,"entry":null,"count":null,` + "`" + ` + digests + ` + "`" + `,"entriesByName":null,"codes":null}` + "`" + `,
			written: ` + "`" + `{"label":"a","note":null,"weight":null,"sealed":null,"state":null,"tags":null,"entry":null,"count":null,` + "`" + ` + sorted + ` + "`" + `,"payloads":{},"codes":null}` + "`" + `,
		},
		{
			name:    "empty",
			payload: ` + "`" + `{"label":"a","note":"","weight":0,"sealed":false,"tags":[],"count":0,"entries":[],"names":[],"extensions":{},"digests":{},"payloads":{},"codes":{}}` + "`" + `,
			written: ` + "`" + `{"label":"a","note":"","weight":0,"sealed":false,"state":null,"tags":[],"entry":null,"count":0,"digests":{},"payloads":{},"codes":{}}` + "`" + `,
		},
		{
			name:    "set",
			payload: ` + "`" + `{"label":"a","note":"n","weight":1.5,"sealed":true,"state":"sealed","tags":["x"],"entry":{"name":"e"},"count":3,"entries":[{"name":"e1"}],"names":["n1"],"extensions":{"z":{"k":1},"m":"v","a":[true]},` + "`" + ` + digests + ` + "`" + `,"payloads":{"y":"p","d":4,"b":2},"entriesByName":{"z":{"name":"z"},"c":{"name":"c"},"a":{"name":"a"}},"codes":{"q":2,"b":1}}` + "`" + `,
			written: ` + "`" + `{"label":"a","note":"n","weight":1.5,"sealed":true,"state":"sealed","tags":["x"],"entry":{"name":"e"},"count":3,"entries":[{"name":"e1"}],"names":["n1"],"extensions":{"a":[true],"m":"v","z":{"k":1}},` + "`" + ` + sorted + ` + "`" + `,"payloads":{"b":2,"d":4,"y":"p"},"entriesByName":{"a":{"name":"a"},"c":{"name":"c"},"z":{"name":"z"}},"codes":{"b":1,"q":2}}` + "`" + `,
		},
	} {
		var value Manifest
		if err := json.Unmarshal([]byte(vector.payload), &value); err != nil {
			t.Fatalf("%s: %v", vector.name, err)
		}
		if errs := value.Validate(); errs.HasErrors() {
			t.Fatalf("%s: %v", vector.name, errs)
		}
		// An absent @omitEmpty list or map reads as empty, from its default.
		if value.Entries == nil || value.Names == nil || value.Extensions == nil {
			t.Fatalf("%s: entries %#v, names %#v, extensions %#v", vector.name, value.Entries, value.Names, value.Extensions)
		}
		if got := wire(t, &value); got != vector.written {
			t.Errorf("%s: wrote\n  %s\nwant\n  %s", vector.name, got, vector.written)
		}
		// What is written reads back to what writes the same bytes.
		var again Manifest
		if err := json.Unmarshal([]byte(vector.written), &again); err != nil {
			t.Fatalf("%s: read what was written: %v", vector.name, err)
		}
		if got := wire(t, &again); got != vector.written {
			t.Errorf("%s: wrote\n  %s\nafter reading it back, want\n  %s", vector.name, got, vector.written)
		}
	}
}

// A Manifest that was never decoded has nil lists and maps: the @writeNull
// list is null, the @omitEmpty ones are left out, and the value keeps its
// nil list after the write.
func TestANilListIsWrittenAsNullWhereverTheTypeIsHeld(t *testing.T) {
	const bare = ` + "`" + `{"label":"m","note":null,"weight":null,"sealed":null,"state":null,"tags":null,"entry":null,"count":null,"digests":{},"payloads":{},"codes":null}` + "`" + `
	manifest := func() Manifest {
		return Manifest{Label: "m", Digests: map[string]string{}, Payloads: map[string]GenericJSON{}}
	}
	alone := manifest()
	if got := wire(t, &alone); got != bare {
		t.Fatalf("a manifest wrote\n  %s\nwant\n  %s", got, bare)
	}
	// A value, which encoding/json cannot take the address of, is written
	// the same way: MarshalJSON's receiver is a value.
	if got := wire(t, alone); got != bare {
		t.Fatalf("a manifest held as a value wrote\n  %s\nwant\n  %s", got, bare)
	}
	if alone.Tags != nil {
		t.Fatalf("the write made the nil list %#v", alone.Tags)
	}
	previous := manifest()
	shipment := Shipment{Manifest: manifest(), Previous: &previous, History: []Manifest{manifest()}, ByDock: map[string]Manifest{"d": manifest()}}
	want := ` + "`" + `{"manifest":` + "`" + ` + bare + ` + "`" + `,"previous":` + "`" + ` + bare + ` + "`" + `,"history":[` + "`" + ` + bare + ` + "`" + `],"byDock":{"d":` + "`" + ` + bare + ` + "`" + `}}` + "`" + `
	if got := wire(t, &shipment); got != want {
		t.Fatalf("a shipment wrote\n  %s\nwant\n  %s", got, want)
	}
	if got := wire(t, shipment); got != want {
		t.Fatalf("a shipment held as a value wrote\n  %s\nwant\n  %s", got, want)
	}
	if shipment.Manifest.Tags != nil || shipment.Previous.Tags != nil || shipment.History[0].Tags != nil {
		t.Fatal("the write made a nil list empty")
	}
}

func TestAnInputTypeLeavesItsEmptyListAndMapOut(t *testing.T) {
	var input DispatchInput
	if err := json.Unmarshal([]byte(` + "`" + `{"dock":"d"}` + "`" + `), &input); err != nil {
		t.Fatal(err)
	}
	if input.Names == nil || input.Labels == nil {
		t.Fatalf("names %#v, labels %#v", input.Names, input.Labels)
	}
	if got, want := wire(t, &input), ` + "`" + `{"dock":"d"}` + "`" + `; got != want {
		t.Fatalf("wrote %s, want %s", got, want)
	}
	input.Names, input.Labels = []string{"n"}, map[string]string{"z": "1", "a": "2"}
	if got, want := wire(t, &input), ` + "`" + `{"dock":"d","names":["n"],"labels":{"a":"2","z":"1"}}` + "`" + `; got != want {
		t.Fatalf("wrote %s, want %s", got, want)
	}
}

func TestAnInputTwinConvertsToTheNull(t *testing.T) {
	for payload, want := range map[string]string{
		` + "`" + `{}` + "`" + `:                       ` + "`" + `{"note":null,"weight":null}` + "`" + `,
		` + "`" + `{"note":null,"weight":null}` + "`" + `: ` + "`" + `{"note":null,"weight":null}` + "`" + `,
		` + "`" + `{"note":"","weight":0}` + "`" + `:      ` + "`" + `{"note":"","weight":0}` + "`" + `,
		` + "`" + `{"note":"n","weight":2}` + "`" + `:     ` + "`" + `{"note":"n","weight":2}` + "`" + `,
	} {
		var input SlipInput
		if err := json.Unmarshal([]byte(payload), &input); err != nil {
			t.Fatal(err)
		}
		if got := wire(t, input.ToSlip()); got != want {
			t.Errorf("input %s converted to %s, want %s", payload, got, want)
		}
	}
}
`
