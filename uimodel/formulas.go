package uimodel

import (
	"encoding/json"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// formulasBehavior is the name of the core's Formulas (#1312), which a
// table implements.
const formulasBehavior = "Formulas"

// formulasMember is the name a view's @computed gives a Formulas use
// (@computed("formulas.errors")): the registry's member of the use
// (registry.BehaviorUseMember), its anchor field or, for the use a table
// implements, the behavior's storage key. It is written out here so this
// package reads the IR alone; a test holds it to the registry's.
func formulasMember(use ir.BehaviorRef) string {
	if use.FieldAnchored() {
		return use.Field
	}
	return "formulas"
}

// FormulaState is one of the values a table's Formulas computes at a read
// of a row (#1312, #1319), which a @source view of the table shows as a
// member of its own (@computed("formulas.errors")).
type FormulaState string

const (
	// FormulaErrors is each failed formula field's error, by field:
	// { class?, message, input? }.
	FormulaErrors FormulaState = "errors"
	// FormulaOverridden is who wrote each formula field a caller typed
	// over, and when, by field: { by, at }.
	FormulaOverridden FormulaState = "overridden"
	// FormulaStale is the names of the stale formula fields, a list in
	// dependency order.
	FormulaStale FormulaState = "stale"
)

// FormulaStates are the states a read computes, in the order a model
// writes them.
var FormulaStates = []FormulaState{FormulaErrors, FormulaOverridden, FormulaStale}

// FormulaCell is where a record holds the state of one formula field of
// its table (#1319): the record's members that hold the formulas' errors,
// overrides and stale names, each nil when the record holds none. A
// display reads the field's own entry of each, so it marks one cell as
// failed, typed over or out of date.
type FormulaCell struct {
	Errors     *RecordField
	Overridden *RecordField
	Stale      *RecordField
}

// Member is the record's field that holds state, or nil.
func (c *FormulaCell) Member(state FormulaState) *RecordField {
	switch state {
	case FormulaErrors:
		return c.Errors
	case FormulaOverridden:
		return c.Overridden
	case FormulaStale:
		return c.Stale
	}
	return nil
}

// formulaCells marks, in the record of a @source view of a table that
// implements Formulas, each member that holds a state of the row's
// formulas (@computed("<use>.errors"), ".overridden" or ".stale", #1319),
// and links each field that reads a formula field of the table to the
// members the record holds. A record that holds no such member is left as
// it is, and so is a field the view fills itself (@virtual), which reads
// no column.
func (b *Records) formulaCells(typeDef *ir.TypeDef, rec *Record) {
	if typeDef.Source == nil {
		return
	}
	for _, use := range b.schemas.sourceType(typeDef.Source.Target).TableBehaviors() {
		if use.Name != formulasBehavior {
			continue
		}
		var config struct {
			Fields map[string]json.RawMessage `json:"fields"`
		}
		if json.Unmarshal(use.Config, &config) != nil {
			continue
		}
		member := formulasMember(use)
		cell := FormulaCell{}
		for _, f := range rec.Fields {
			switch f.Def.Computed {
			case member + "." + string(FormulaErrors):
				f.FormulaState, cell.Errors = FormulaErrors, first(cell.Errors, f)
			case member + "." + string(FormulaOverridden):
				f.FormulaState, cell.Overridden = FormulaOverridden, first(cell.Overridden, f)
			case member + "." + string(FormulaStale):
				f.FormulaState, cell.Stale = FormulaStale, first(cell.Stale, f)
			}
		}
		if cell == (FormulaCell{}) {
			continue
		}
		for _, f := range rec.Fields {
			if _, formula := config.Fields[f.Def.Name]; formula && f.Def.Computed == "" && !f.Def.Virtual {
				link := cell
				f.Formula = &link
			}
		}
	}
}

// first is held, or f when nothing is held yet: a record that shows one
// state twice links its cells to the first member.
func first(held, f *RecordField) *RecordField {
	if held != nil {
		return held
	}
	return f
}

// sourceType finds a @source target ("shop-db.Line") in the schemas: the
// type of the schema the target names, or the API's own, the first
// schema's, for a target with no service. Nil when none declares it.
func (s Schemas) sourceType(target string) *ir.TypeDef {
	service, name := "", target
	if i := strings.LastIndex(target, "."); i >= 0 {
		service, name = target[:i], target[i+1:]
	}
	for i, schema := range s {
		if schema == nil {
			continue
		}
		if service == schema.Name || service == "" && i == 0 {
			return schema.Types[name]
		}
	}
	return nil
}
