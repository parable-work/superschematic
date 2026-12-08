package tsgen

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

func TestFormatTSDefaultEmptyArray(t *testing.T) {
	got, ok := formatTSDefaultLiteral(
		"[]",
		codegen.DefaultLiteralEmptyArray,
		FieldInfo{Type: "Widget[]"},
	)
	if !ok || got != "[]" {
		t.Fatalf("formatTSDefaultLiteral(empty array) = (%q, %t)", got, ok)
	}
}

func TestFormatTSDefaultEmptyMap(t *testing.T) {
	got, ok := formatTSDefaultLiteral(
		"{}",
		codegen.DefaultLiteralEmptyMap,
		FieldInfo{Type: "Widget", IsMap: true},
	)
	if !ok || got != "{}" {
		t.Fatalf("formatTSDefaultLiteral(empty map) = (%q, %t)", got, ok)
	}
}

// TestFormatTSDefaultJSON: a JSON default is the value its text parses to,
// written as the JSON it is, which is a TypeScript expression (#1055).
func TestFormatTSDefaultJSON(t *testing.T) {
	for raw, want := range map[string]string{
		"[]":                     "[]",
		`{ "a": [1, "x as y"] }`: `{"a":[1,"x as y"]}`,
		`"draft"`:                `"draft"`,
		"draft":                  "",
	} {
		got, ok := formatTSDefaultLiteral(raw, codegen.DefaultLiteralJSON, FieldInfo{Type: "Generic.JSON"})
		if got != want || ok != (want != "") {
			t.Errorf("formatTSDefaultLiteral(JSON, %q) = (%q, %t), want %q", raw, got, ok, want)
		}
	}
}
