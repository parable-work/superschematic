package rustgen

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

func TestFormatRustDefaultEmptyArray(t *testing.T) {
	got, ok := formatRustDefaultLiteral(
		"[]",
		codegen.DefaultLiteralEmptyArray,
		FieldInfo{RustType: "Vec<Widget>", Required: true},
		nil,
	)
	if !ok || got != "Vec::new()" {
		t.Fatalf("formatRustDefaultLiteral(empty array) = (%q, %t)", got, ok)
	}
}

// TestFormatRustDefaultJSON: a JSON default is the serde_json::Value its
// text parses to (#1055), in Some for a field that may be absent; a field
// of another Rust type has no literal.
func TestFormatRustDefaultJSON(t *testing.T) {
	const parsed = `serde_json::from_str::<serde_json::Value>("{\"a\":[1,\"x\"]}").expect("the schema's default is JSON")`
	for _, tc := range []struct {
		field FieldInfo
		want  string
	}{
		{FieldInfo{RustType: "GenericJSON", ScalarRustType: "serde_json::Value", Required: true}, parsed},
		{FieldInfo{RustType: "Option<GenericJSON>", ScalarRustType: "serde_json::Value"}, "Some(" + parsed + ")"},
		{FieldInfo{RustType: "String", Required: true}, ""},
	} {
		got, ok := formatRustDefaultLiteral(`{ "a": [1, "x"] }`, codegen.DefaultLiteralJSON, tc.field, nil)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("formatRustDefaultLiteral(JSON, %s) = (%q, %t), want %q", tc.field.RustType, got, ok, tc.want)
		}
	}
}
