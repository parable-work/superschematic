package writer

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// TestWireRulesRoundTrip: the wire rules of fixture-wire-rules go from
// TypeScript to IR to JSON and YAML and back to equal IR, every field of
// it. The corpus skips the TypeScript leg of a TypeScript fixture, so this
// test also writes TypeScript: each rule as its decorator above the field,
// imported from the schema package. The TypeScript writer has no form for
// a map field or for the empty default of a list of objects, so that leg
// runs without them, and @orderedKeys, a map's rule, is not in it.
func TestWireRulesRoundTrip(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-wire-rules")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	for _, format := range []Format{FormatJSON, FormatYAML} {
		if got, want := normalizeIR(t, writeAndReload(t, schema, format)), normalizeIR(t, schema); got != want {
			t.Errorf("IR changed after a TypeScript -> %s round trip\nwant:\n%s\ngot:\n%s", format, want, got)
		}
	}

	// trimmed is the schema without what the TypeScript writer has no form
	// for, and the number of fields with a rule it keeps.
	trimmed := func() (*ir.Schema, int) {
		data, err := json.Marshal(schema)
		if err != nil {
			t.Fatal(err)
		}
		var clone ir.Schema
		if err := json.Unmarshal(data, &clone); err != nil {
			t.Fatal(err)
		}
		rules := 0
		for _, td := range clone.Types {
			td.Fields = slices.DeleteFunc(td.Fields, func(field *ir.FieldDef) bool {
				return field.TypeRef.IsMap || field.Name == "entries"
			})
			for _, field := range td.Fields {
				if field.WriteNull || field.OmitEmpty {
					rules++
				}
			}
		}
		// Only the maps held Generic.JSON.
		delete(clone.Scalars, "Generic.JSON")
		return &clone, rules
	}
	want, rules := trimmed()
	if rules != 9 {
		t.Fatalf("the TypeScript leg holds %d fields with a rule, want the seven of @writeNull and two of @omitEmpty", rules)
	}
	// The writer has no form for the APIInput role, which the reader infers
	// from the type's name: it writes a plain class, and the reload is
	// compared with the roles as loaded.
	written := writableAsTS(t, want)
	ts := writtenSource(t, written, FormatTS)
	for _, text := range []string{
		"omitEmpty, writeNull } from \"@superschematic/schema\";",
		"  @writeNull\n  note: Nullable<string>;\n",
		"  @writeNull\n  tags: Nullable<string[]>;\n",
		"  @omitEmpty\n  names: Default<string[], \"[]\">;\n",
	} {
		if !strings.Contains(ts, text) {
			t.Errorf("TS output misses %q:\n%s", text, ts)
		}
	}
	if got, want := normalizeIR(t, writeAndReload(t, written, FormatTS)), normalizeIR(t, want); got != want {
		t.Errorf("IR changed after a TypeScript -> TypeScript round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
}
