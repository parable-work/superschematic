package ir

import (
	"encoding/json"
	"maps"
	"slices"
)

// FormulasBehavior is the name of the core behavior whose fields a
// function computes (#1312), by name or, with a source, in a host that has
// an evaluator (#1314).
const FormulasBehavior = "Formulas"

// FindFormulaSource returns the first Formulas field of the schema's types
// that gives its source (#1314), types in name order and fields in name
// order. A server over the schema needs an evaluator when there is one, so
// its build refuses a host that has none, and generated CI builds the
// evaluator's package. A config that does not parse gives none: the loader
// reports it.
func (s *Schema) FindFormulaSource() (typeName, field string, found bool) {
	if s == nil {
		return "", "", false
	}
	for _, name := range slices.Sorted(maps.Keys(s.Types)) {
		td := s.Types[name]
		if td == nil {
			continue
		}
		for _, ref := range td.Behaviors {
			if ref.Name != FormulasBehavior || len(ref.Config) == 0 {
				continue
			}
			var config struct {
				Fields map[string]struct {
					Source *string `json:"source"`
				} `json:"fields"`
			}
			if json.Unmarshal(ref.Config, &config) != nil {
				continue
			}
			for _, field := range slices.Sorted(maps.Keys(config.Fields)) {
				if config.Fields[field].Source != nil {
					return td.Name, field, true
				}
			}
		}
	}
	return "", "", false
}
