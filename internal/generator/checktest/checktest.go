// Package checktest gives the generators' tests tables whose rows a @check
// refuses, among them one that composes a behavior, which the rules' core
// writes.
package checktest

import ir "github.com/parable-work/superschematic/ir"

// Fixture is the service that Forbid changes: its Sheet is a plain table,
// and its Row composes Ordered.
const Fixture = "fixture-ordered-db"

// Forbidden is the text that no row of Forbid's tables may hold.
const Forbidden = "forbidden"

// Forbid adds a @check to Fixture's Sheet and Row, as the loader would read
// it: allowed_name on Sheet.name and allowed_title on Row.title.
func Forbid(schema *ir.Schema) {
	for name, field := range map[string]string{"Sheet": "name", "Row": "title"} {
		schema.Types[name].Checks = []*ir.CheckDef{{
			Name:    "allowed_" + field,
			Message: "Choose another " + field + ".",
			Kinds:   map[string]ir.CheckKind{field: ir.CheckText},
			Require: &ir.CheckCondition{Fields: map[string]*ir.CheckTest{field: {Ne: &ir.CheckOperand{Literal: Forbidden}}}},
		}}
	}
}
