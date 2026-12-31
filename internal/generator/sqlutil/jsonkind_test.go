package sqlutil

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestJSONKindOfATypedColumn holds each form of a type to the kind of JSON
// its column holds, with the check it gets on either dialect.
func TestJSONKindOfATypedColumn(t *testing.T) {
	schema := &ir.Schema{
		Types:   map[string]*ir.TypeDef{"Address": {Name: "Address", JsonField: true}, "Line": {Name: "Line"}},
		Enums:   map[string]*ir.EnumDef{"Size": {Name: "Size"}},
		Unions:  map[string]*ir.UnionDef{"Shape": {Name: "Shape", Types: []string{"Address", "Line"}}},
		Scalars: map[string]*ir.ScalarDef{},
	}
	for name, jsonSchema := range map[string]string{"Generic.JSON": ir.JSONSchemaAnyType, "Generic.StringMap": ir.JSONSchemaObjectType, "Local.Path": ir.JSONSchemaArrayType} {
		schema.Scalars[name] = &ir.ScalarDef{Name: name, LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "JSONB", "json_schema": jsonSchema}}
	}
	// Postgres's type JSON keeps the text of a value, with functions of its own.
	for name, jsonSchema := range map[string]string{"Local.KeptMap": ir.JSONSchemaObjectType, "Local.KeptList": ir.JSONSchemaArrayType} {
		schema.Scalars[name] = &ir.ScalarDef{Name: name, LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "JSON", "json_schema": jsonSchema}}
	}
	list := func(name string) ir.TypeRef { return ir.TypeRef{Name: name, IsArray: true} }
	one, three := 1, 3
	for name, tc := range map[string]struct {
		field            ir.FieldDef
		kind             JSONKind
		postgres, sqlite string
	}{
		"a list of texts as JSON":    {ir.FieldDef{TypeRef: list("string"), JsonField: true}, JSONArray, "jsonb_typeof(f) = 'array'", "json_type(f) = 'array'"},
		"a list of a class":          {ir.FieldDef{TypeRef: list("Address")}, JSONArray, "jsonb_typeof(f) = 'array'", "json_type(f) = 'array'"},
		"a list of a class as JSON":  {ir.FieldDef{TypeRef: list("Line"), JsonField: true}, JSONArray, "jsonb_typeof(f) = 'array'", "json_type(f) = 'array'"},
		"a list of lists":            {ir.FieldDef{TypeRef: ir.TypeRef{Name: "number", IsArray: true, IsArrayOfArrays: true}}, JSONArray, "jsonb_typeof(f) = 'array'", "json_type(f) = 'array'"},
		"a list of any JSON as JSON": {ir.FieldDef{TypeRef: list("Generic.JSON"), JsonField: true}, JSONArray, "jsonb_typeof(f) = 'array'", "json_type(f) = 'array'"},
		"a list of one to three":     {ir.FieldDef{TypeRef: list("string"), JsonField: true, ValueRules: ir.ValueRules{ValidateListMin: &one, ValidateListMax: &three}}, JSONArray, "f IS NULL OR CASE WHEN jsonb_typeof(f) = 'array' THEN jsonb_array_length(f) >= 1 AND jsonb_array_length(f) <= 3 ELSE false END", "json_type(f) = 'array' AND json_array_length(f) >= 1 AND json_array_length(f) <= 3"},
		"a map":                      {ir.FieldDef{TypeRef: ir.TypeRef{Name: "number", IsMap: true}}, JSONObject, "jsonb_typeof(f) = 'object'", "json_type(f) = 'object'"},
		"a map of lists":             {ir.FieldDef{TypeRef: ir.TypeRef{Name: "number", IsMap: true, IsArray: true}, ValueRules: ir.ValueRules{ValidateListMin: &one}}, JSONObject, "jsonb_typeof(f) = 'object'", "json_type(f) = 'object'"},
		"one value of a class":       {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Address"}}, JSONObject, "jsonb_typeof(f) = 'object'", "json_type(f) = 'object'"},
		"a scalar that is an object": {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Generic.StringMap"}}, JSONObject, "jsonb_typeof(f) = 'object'", "json_type(f) = 'object'"},
		"a scalar that is a list":    {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Local.Path"}}, JSONArray, "jsonb_typeof(f) = 'array'", "json_type(f) = 'array'"},
		"an object kept as text":     {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Local.KeptMap"}}, JSONObject, "json_typeof(f) = 'object'", "json_type(f) = 'object'"},
		"a list kept as text":        {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Local.KeptList"}}, JSONArray, "json_typeof(f) = 'array'", "json_type(f) = 'array'"},
		"any JSON":                   {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Generic.JSON"}}, "", "", ""},
		"a native list of any JSON":  {ir.FieldDef{TypeRef: list("Generic.JSON")}, "", "", ""},
		"a native list":              {ir.FieldDef{TypeRef: list("string")}, "", "", ""},
		"a text as JSON":             {ir.FieldDef{TypeRef: ir.TypeRef{Name: "string"}, JsonField: true}, "", "", ""},
		"an enum as JSON":            {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Size"}, JsonField: true}, "", "", ""},
		"a member of a union":        {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Shape"}}, "", "", ""},
		"a document":                 {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Generic.JSON"}, RichText: &ir.RichTextDef{}}, "", "", ""},
		"an encrypted value":         {ir.FieldDef{TypeRef: ir.TypeRef{Name: "Address"}, EncryptedAtRest: true}, "", "", ""},
		"a text":                     {ir.FieldDef{TypeRef: ir.TypeRef{Name: "string"}}, "", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			columnType := ColumnType(schema, &tc.field, ScalarSQLTypes(schema))
			kind := JSONKindIn(schema, &tc.field, columnType)
			if kind != tc.kind {
				t.Fatalf("a column of %s holds %q, want %q", columnType, kind, tc.kind)
			}
			check, _ := ColumnCheck(&tc.field, "f", columnType, nil, nil, kind)
			if got := check.Expression(QuoteIdentifier); got != tc.postgres {
				t.Errorf("on Postgres its check is %q, want %q", got, tc.postgres)
			}
			if got := check.SQLiteExpression(QuoteIdentifier); got != tc.sqlite {
				t.Errorf("on SQLite its check is %q, want %q", got, tc.sqlite)
			}
		})
	}
	if _, ok := (DDLPolicy{NoColumnChecks: true}).ColumnCheck(&ir.FieldDef{TypeRef: list("Address")}, "f", "JSONB", nil, nil, JSONArray); ok {
		t.Error("column_checks = \"off\" keeps the check of a kind")
	}
}

// TestJSONKindDefaults holds the default of a list or a map to the column's
// kind and to the list's bounds, and writes it as the column's DEFAULT.
func TestJSONKindDefaults(t *testing.T) {
	one, two := 1, 2
	for name, tc := range map[string]struct {
		text             string
		kind             JSONKind
		listMin, listMax *int
		want, refusal    string
	}{
		"a list":               {`["b", "a"]`, JSONArray, nil, nil, `'["b","a"]'::jsonb`, ""},
		"an empty list":        {`[]`, JSONArray, nil, nil, `'[]'::jsonb`, ""},
		"a map's keys sorted":  {`{"b": {"d": 1.50, "c": 1}, "a": "it's"}`, JSONObject, nil, nil, `'{"a":"it''s","b":{"c":1,"d":1.50}}'::jsonb`, ""},
		"a list of one or two": {`[1]`, JSONArray, &one, &two, `'[1]'::jsonb`, ""},
		"too short a list":     {`[]`, JSONArray, &one, nil, "", "has 0 elements, and listMin is 1"},
		"too long a list":      {`[1, 2, 3]`, JSONArray, nil, &two, "", "has 3 elements, and listMax is 2"},
		"a map for a list":     {`{}`, JSONArray, nil, nil, "", "is a JSON object, and the column holds a JSON list"},
		"a list for a map":     {`[]`, JSONObject, nil, nil, "", "is a JSON list, and the column holds a JSON object"},
		"null":                 {`null`, JSONArray, nil, nil, "", "is not the text of a JSON list"},
		"a text":               {`"a"`, JSONObject, nil, nil, "", "is not the text of a JSON object"},
		"no JSON":              {`a, b`, JSONArray, nil, nil, "", "is not the text of a JSON list"},
		"two values":           {`[] []`, JSONArray, nil, nil, "", "is not the text of a JSON list"},
	} {
		t.Run(name, func(t *testing.T) {
			field := ir.FieldDef{Name: "f", TypeRef: ir.TypeRef{Name: "string", IsArray: tc.kind == JSONArray, IsMap: tc.kind == JSONObject}, JsonField: true, Required: true, Default: &tc.text,
				ValueRules: ir.ValueRules{ValidateListMin: tc.listMin, ValidateListMax: tc.listMax}}
			_, err := JSONKindDefault(tc.text, tc.kind, tc.listMin, tc.listMax)
			got, ok := ColumnDefault(&field, "JSONB", false, tc.kind)
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) || ok {
					t.Fatalf("the default %s gives %v and %q, want the refusal %q", tc.text, err, got, tc.refusal)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("the default %s is %q (%v), want %q", tc.text, got, err, tc.want)
			}
			field.Required = false
			if got, ok := ColumnDefault(&field, "JSONB", false, tc.kind); ok {
				t.Errorf("an optional field's column defaults to %s", got)
			}
		})
	}
}
