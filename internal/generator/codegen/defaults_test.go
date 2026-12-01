package codegen

import "testing"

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
