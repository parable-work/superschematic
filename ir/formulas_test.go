package ir

import (
	"encoding/json"
	"testing"
)

// FindFormulaSource (#1314) names the first Formulas field that gives its
// source, types in name order and fields in name order; a field that names
// its function, a use of another behavior and a config that does not parse
// give none.
func TestFindFormulaSource(t *testing.T) {
	formulas := func(config string) []BehaviorRef {
		return []BehaviorRef{{Name: "Workflow", Field: "status"}, {Name: FormulasBehavior, Implements: true, Config: json.RawMessage(config)}}
	}
	const (
		named  = `{"permission": "p", "fields": {"total": {"from": ["quantity"], "function": "lines.total"}}}`
		source = `{"permission": "p", "fields": {"total": {"from": ["quantity"], "function": "lines.total"}, "subtotal": {"from": ["quantity"], "source": "({ quantity }) => quantity"}, "tax": {"from": ["quantity"], "source": "() => 1"}}}`
	)
	for _, tc := range []struct {
		name   string
		schema *Schema
		want   string
	}{
		{"no schema", nil, ""},
		{"no behavior", &Schema{Types: map[string]*TypeDef{"Line": {Name: "Line"}}}, ""},
		{"a named function", &Schema{Types: map[string]*TypeDef{"Line": {Name: "Line", Behaviors: formulas(named)}}}, ""},
		{"a config that does not parse", &Schema{Types: map[string]*TypeDef{"Line": {Name: "Line", Behaviors: formulas(`{"fields": 1}`)}}}, ""},
		{"no config", &Schema{Types: map[string]*TypeDef{"Line": {Name: "Line", Behaviors: []BehaviorRef{{Name: FormulasBehavior, Implements: true}}}}}, ""},
		{"a source", &Schema{Types: map[string]*TypeDef{
			"Order": {Name: "Order", Behaviors: formulas(source)},
			"Line":  {Name: "Line", Behaviors: formulas(source)},
			"Batch": {Name: "Batch", Behaviors: formulas(named)},
			"Gone":  nil,
		}}, "Line.subtotal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typeName, field, found := tc.schema.FindFormulaSource()
			got := ""
			if found {
				got = typeName + "." + field
			}
			if got != tc.want {
				t.Errorf("FindFormulaSource = %q, want %q", got, tc.want)
			}
		})
	}
}
