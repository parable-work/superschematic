package pygen

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

func TestPythonFieldDefaultExprEmptyArray(t *testing.T) {
	value := "[]"
	got, ok := pythonFieldDefaultExpr(codegen.FieldInfo{
		Type:     "Widget",
		IsArray:  true,
		Required: true,
		Default:  &value,
	}, nil)
	if !ok || got != "[]" {
		t.Fatalf("pythonFieldDefaultExpr(empty array) = (%q, %t)", got, ok)
	}
}

func TestPythonFieldDefaultExprEmptyMap(t *testing.T) {
	value := "{}"
	got, ok := pythonFieldDefaultExpr(codegen.FieldInfo{
		Type:     "Widget",
		IsMap:    true,
		Required: true,
		Default:  &value,
	}, nil)
	if !ok || got != "{}" {
		t.Fatalf("pythonFieldDefaultExpr(empty map) = (%q, %t)", got, ok)
	}
}

// TestPythonFieldDefaultExprJSON: a JSON default is the Python literal of
// the value its text parses to, its keys in the order written (#1055).
func TestPythonFieldDefaultExprJSON(t *testing.T) {
	anyJSON := &codegen.ScalarInfo{Name: "Generic.JSON", Traits: codegen.ScalarTraits{IsAnyJSON: true}}
	for raw, want := range map[string]string{
		"[]": "[]",
		`{ "b": [1, 2.5, true, false, null], "a": "x" }`: `{"b": [1, 2.5, True, False, None], "a": "x"}`,
		`"draft"`: `"draft"`,
		"draft":   "",
	} {
		value := raw
		got, ok := pythonFieldDefaultExpr(codegen.FieldInfo{
			Type: "Generic.JSON", IsScalar: true, ScalarInfo: anyJSON, Required: true, Default: &value,
		}, nil)
		if got != want || ok != (want != "") {
			t.Errorf("pythonFieldDefaultExpr(JSON, %q) = (%q, %t), want %q", raw, got, ok, want)
		}
	}
}
