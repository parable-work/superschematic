package verify

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// formulasBehavior is the name of the core's Formulas (#1312), which a
// table implements.
const formulasBehavior = "Formulas"

// checkFormulasConfig holds the config of a Formulas use the table td
// implements to the table (#1312, #1313), each problem `type <T>: behavior
// Formulas config: <reason>` and the first reported, in the core's words
// and order (superschematic_rules_behaviors::formulas): each formula
// field, in the config's order, an own field of the table that no behavior
// anchors, Constants does not keep and the table does not require, each
// input an own field of the table other than the field itself, and no
// fields that read one another in a circle, and each field with a
// function's name or its source (#1314), never both. What only the IR shows is the
// build's: an input that is Secret<T>, which pending would answer, and a
// secret is in no operation's result. A config the configSchema refuses is
// reported by checkTypeBehaviors and left alone here.
func checkFormulasConfig(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef, r *Result) {
	var config struct {
		Fields json.RawMessage `json:"fields"`
	}
	if len(ref.Config) == 0 || json.Unmarshal(ref.Config, &config) != nil {
		return
	}
	names, fields, err := orderedDerived(config.Fields)
	if err != nil {
		return
	}
	var given map[string]formulaGiven
	if json.Unmarshal(config.Fields, &given) != nil {
		return
	}
	from := make([][]string, len(fields))
	for i, field := range fields {
		from[i] = field.From
	}
	if why := formulasProblem(schema, td, names, from, given); why != "" {
		r.errorf(td.Owner, "type %s: behavior %s config: %s", td.Name, ref.Name, why)
	}
}

// formulaGiven is what a formula field gives of its function: its name, or
// its source (#1314).
type formulaGiven struct {
	Function *string `json:"function"`
	Source   *string `json:"source"`
}

// formulasProblem is the first problem of a table's Formulas config, or "".
func formulasProblem(schema *ir.Schema, td *ir.TypeDef, names []string, from [][]string, given map[string]formulaGiven) string {
	own := specFieldNames(schema, td)
	kept := constantsFields(td)
	for i, name := range names {
		if !slices.Contains(own, name) {
			return fmt.Sprintf("fields: %s has no field %s", td.Name, name)
		}
		for _, anchored := range td.FieldBehaviors() {
			if anchored.Field == name {
				return fmt.Sprintf("fields: %s is %s's field, which only its operations change", name, anchored.Name)
			}
		}
		if slices.Contains(kept, name) {
			return fmt.Sprintf("fields: %s is a field Constants keeps, which no function may write after the create", name)
		}
		for _, fd := range td.Fields {
			if fd != nil && !fd.Owned() && fd.Name == name && fd.Required {
				return fmt.Sprintf("fields: %s is required, and a formula's field holds no value until its function is settled", name)
			}
		}
		switch one := given[name]; {
		case one.Function == nil && one.Source == nil:
			return fmt.Sprintf("fields: %s names no function and gives no source", name)
		case one.Function != nil && one.Source != nil:
			return fmt.Sprintf("fields: %s names a function and gives a source: a formula has one or the other", name)
		}
		for _, input := range from[i] {
			switch {
			case strings.Contains(input, "."):
				return fmt.Sprintf("fields: %s reads %s: a formula reads its row's own fields, and none through a relation", name, input)
			case input == name:
				return fmt.Sprintf("fields: %s reads itself", name)
			case !slices.Contains(own, input):
				return fmt.Sprintf("fields: %s reads %s, which %s does not have", name, input, td.Name)
			}
		}
	}
	if why := formulasCircle(names, from); why != "" {
		return why
	}
	secret := secretFields(td)
	for i, name := range names {
		for _, input := range from[i] {
			if secret[input] {
				return fmt.Sprintf("fields: %s reads %s, which is secret: a secret is in no operation's result", name, input)
			}
		}
	}
	return ""
}

// formulasCircle names a circle among a config's formula fields, as the
// core's dependency order finds it: it places, again and again, the first
// field in the config's order whose formula inputs are all placed, and
// when none can be, follows the first field left through each one's first
// unplaced input until a field repeats. "" for a config with an order.
func formulasCircle(names []string, from [][]string) string {
	placed := map[string]bool{}
	left := slices.Clone(names)
	reads := func(name string) []string {
		var out []string
		for _, input := range from[slices.Index(names, name)] {
			if slices.Contains(names, input) {
				out = append(out, input)
			}
		}
		return out
	}
	for len(left) > 0 {
		next := slices.IndexFunc(left, func(name string) bool {
			for _, input := range reads(name) {
				if !placed[input] {
					return false
				}
			}
			return true
		})
		if next < 0 {
			break
		}
		placed[left[next]] = true
		left = slices.Delete(left, next, next+1)
	}
	if len(left) == 0 {
		return ""
	}
	var path []string
	at := left[0]
	for {
		if start := slices.Index(path, at); start >= 0 {
			ring := append(slices.Clone(path[start:]), at)
			return fmt.Sprintf("fields: %s: formulas that read one another in a circle have no order to compute in", strings.Join(ring, " reads "))
		}
		path = append(path, at)
		next := ""
		for _, input := range reads(at) {
			if !placed[input] {
				next = input
				break
			}
		}
		if next == "" {
			return fmt.Sprintf("fields: %s cannot be ordered", at)
		}
		at = next
	}
}
