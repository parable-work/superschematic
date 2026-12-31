package verify

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestADefaultIsOfItsColumnsKind: the default of a list or a map that a
// table's JSON column holds is one the column takes. A native list's default,
// which the decoders alone hold, is not judged here.
func TestADefaultIsOfItsColumnsKind(t *testing.T) {
	two := 2
	list := ir.TypeRef{Name: "string", IsArray: true}
	for name, tc := range map[string]struct {
		field ir.FieldDef
		text  string
		want  string
	}{
		"a list":            {ir.FieldDef{TypeRef: list, JsonField: true}, `["a"]`, ""},
		"a map":             {ir.FieldDef{TypeRef: ir.TypeRef{Name: "string", IsMap: true}}, `{"a": "b"}`, ""},
		"a native list":     {ir.FieldDef{TypeRef: list}, `{}`, ""},
		"a list for a map":  {ir.FieldDef{TypeRef: ir.TypeRef{Name: "string", IsMap: true}}, `[]`, `Note.f: its default "[]" is a JSON list, and the column holds a JSON object`},
		"too long a list":   {ir.FieldDef{TypeRef: list, JsonField: true, ValueRules: ir.ValueRules{ValidateListMax: &two}}, `["a","b","c"]`, "has 3 elements, and listMax is 2"},
		"an optional one's": {ir.FieldDef{TypeRef: list, JsonField: true}, `a`, "is not the text of a JSON list"},
		"a map scalar":      {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Generic.StringMap"}}, `{"a":"b"}`, "Generic.StringMap is a JSON object, and takes no Default<T, V>"},
		"a list of them":    {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Generic.StringMap", IsArray: true}, JsonField: true}, `[{"a":"b"}]`, ""},
		"an input's":        {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Generic.StringMap"}}, `{}`, "Draft.f: Generic.StringMap is a JSON object, and takes no Default<T, V>"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.field.Name, tc.field.Default = "f", &tc.text
			note := &ir.TypeDef{Name: "Note", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{&tc.field}}
			schema := &ir.Schema{Name: "notes-db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{"Note": note},
				Scalars: map[string]*ir.ScalarDef{"Generic.StringMap": {Name: "Generic.StringMap", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"json_schema": "object", "sql": "JSONB"}}}}
			if name == "an input's" {
				note.Name, schema.Types, schema.Inputs = "Draft", nil, map[string]*ir.TypeDef{"Draft": note}
			}
			r := &Result{}
			checkJSONDefaults(schema, r)
			err := r.Err()
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("the build says %v, want %q", err, tc.want)
			}
		})
	}
}
