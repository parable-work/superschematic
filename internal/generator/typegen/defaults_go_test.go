package typegen

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

func TestFormatGoDefaultEmptyArray(t *testing.T) {
	got, ok := formatGoDefaultLiteral(
		"[]",
		codegen.DefaultLiteralEmptyArray,
		FieldInfo{GoType: "[]Widget"},
	)
	if !ok || got != "[]Widget{}" {
		t.Fatalf("formatGoDefaultLiteral(empty array) = (%q, %t)", got, ok)
	}
}

// TestFormatGoDefaultEmptyMap: `{}` on a map field is the empty map of the
// field's Go type; on a field that is no map it has no literal.
func TestFormatGoDefaultEmptyMap(t *testing.T) {
	for goType, want := range map[string]string{
		"map[string]Widget":   "map[string]Widget{}",
		"map[string][]string": "map[string][]string{}",
		"[]Widget":            "",
	} {
		got, ok := formatGoDefaultLiteral("{}", codegen.DefaultLiteralEmptyMap, FieldInfo{GoType: goType})
		if got != want || ok != (want != "") {
			t.Errorf("formatGoDefaultLiteral(empty map, %s) = (%q, %t), want %q", goType, got, ok, want)
		}
	}
}
