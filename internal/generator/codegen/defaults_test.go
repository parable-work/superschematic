package codegen

import (
	"slices"
	"testing"
)

func TestClassifyDefaultEmptyArray(t *testing.T) {
	value := "[]"
	field := FieldInfo{
		Type:     "Widget",
		IsArray:  true,
		Required: true,
		Default:  &value,
	}
	if got := ClassifyDefault(field, nil); got != DefaultLiteralEmptyArray {
		t.Fatalf("ClassifyDefault(empty array) = %v, want DefaultLiteralEmptyArray", got)
	}
}

// TestClassifyDefaultEmptyMap: `{}` on a map field is an empty map, also on
// a map of lists; any other text on a map, and `{}` on a field that is no
// map, has no literal.
func TestClassifyDefaultEmptyMap(t *testing.T) {
	empty, other := "{}", "{\"a\": 1}"
	for _, tc := range []struct {
		name  string
		field FieldInfo
		want  DefaultLiteralKind
	}{
		{"a map", FieldInfo{Type: "Widget", IsMap: true, Default: &empty}, DefaultLiteralEmptyMap},
		{"a map of lists", FieldInfo{Type: "Widget", IsMap: true, IsArray: true, Default: &empty}, DefaultLiteralEmptyMap},
		{"a map with entries", FieldInfo{Type: "Widget", IsMap: true, Default: &other}, DefaultLiteralUnknown},
		{"a list", FieldInfo{Type: "Widget", IsArray: true, Default: &empty}, DefaultLiteralUnknown},
		{"a string", FieldInfo{Type: "string", Default: &empty}, DefaultLiteralString},
	} {
		if got := ClassifyDefault(tc.field, nil); got != tc.want {
			t.Errorf("ClassifyDefault(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestClassifyDefaultJSON: on a single value of a scalar that holds any
// JSON value, text that is JSON is that value (#1055), compact as
// JSONDefault writes it; text that is no JSON, and null, have no literal,
// and a list or a map of the scalar keeps the list's and the map's rule.
func TestClassifyDefaultJSON(t *testing.T) {
	anyJSON := &ScalarInfo{Name: "Generic.JSON", Primitive: "string", Traits: ScalarTraits{IsAnyJSON: true}}
	text := &ScalarInfo{Name: "Generic.Text", Primitive: "string"}
	field := func(value string, scalar *ScalarInfo) FieldInfo {
		return FieldInfo{Type: scalar.Name, IsScalar: true, ScalarInfo: scalar, Required: true, Default: &value}
	}
	list, mapped := field("[]", anyJSON), field("{}", anyJSON)
	list.IsArray, mapped.IsMap = true, true
	for _, tc := range []struct {
		name  string
		field FieldInfo
		want  DefaultLiteralKind
	}{
		{"a list", field("[]", anyJSON), DefaultLiteralJSON},
		{"an object", field(`{ "a": [1, true, null] }`, anyJSON), DefaultLiteralJSON},
		{"a string in its quotes", field(`"draft"`, anyJSON), DefaultLiteralJSON},
		{"a number", field("3", anyJSON), DefaultLiteralJSON},
		{"text that is no JSON", field("draft", anyJSON), DefaultLiteralUnknown},
		{"two values", field("[] []", anyJSON), DefaultLiteralUnknown},
		{"null", field(" null ", anyJSON), DefaultLiteralUnknown},
		{"a list of JSON values", list, DefaultLiteralEmptyArray},
		{"a map of JSON values", mapped, DefaultLiteralEmptyMap},
		{"a scalar that holds text", field("[]", text), DefaultLiteralString},
	} {
		if got := ClassifyDefault(tc.field, nil); got != tc.want {
			t.Errorf("ClassifyDefault(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
	for raw, want := range map[string]string{
		"{ \"a\": [1, 2.50, \"x y\"],\n \"b\": {} }": `{"a":[1,2.50,"x y"],"b":{}}`,
		" [] ":  "[]",
		"null":  "",
		"draft": "",
		"":      "",
	} {
		if got, ok := JSONDefault(raw); got != want || ok != (want != "") {
			t.Errorf("JSONDefault(%q) = %q, %v; want %q", raw, got, ok, want)
		}
	}
}

func TestEnumLookupAndPrimitiveDefaults(t *testing.T) {
	lookup := BuildEnumLookup([]EnumInfo{{Name: "Status"}}, slices.Values([]string{"Region", "Status"}))
	if !lookup("Status") || !lookup("Region") || lookup("status") || lookup("Other") {
		t.Fatal("lookup should include the local and imported names exactly")
	}

	for _, tc := range []struct {
		kind      DefaultLiteralKind
		raw, want string
	}{
		{DefaultLiteralBool, " True ", "true"},
		{DefaultLiteralBool, "FALSE", "false"},
		{DefaultLiteralBool, "1", ""},
		{DefaultLiteralInt, " -42 ", "-42"},
		{DefaultLiteralInt, "9223372036854775808", ""},
		{DefaultLiteralInt, "3.5", ""},
		{DefaultLiteralFloat, " -1.50e+3 ", "-1.50e+3"},
		{DefaultLiteralFloat, "bad", ""},
	} {
		if got, ok := PrimitiveDefault(tc.raw, tc.kind); got != tc.want || ok != (tc.want != "") {
			t.Errorf("PrimitiveDefault(%q, %d) = (%q, %t), want %q", tc.raw, tc.kind, got, ok, tc.want)
		}
	}
}
