package uimodel

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// formulaSchemas is an API whose LineView is a view of its database's
// Line, a table whose Formulas computes subtotal and total: fields are the
// view's, beside its id and its quantity.
func formulaSchemas(fields ...*ir.FieldDef) Schemas {
	number := ir.TypeRef{Name: "number"}
	line := &ir.TypeDef{
		Name: "Line", Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{{Name: "Formulas", Implements: true, Config: json.RawMessage(
			`{"permission":"lines.compute","fields":{"subtotal":{"from":["quantity"],"function":"lines.subtotal","overridable":true},"total":{"from":["subtotal"],"function":"lines.total"}}}`)}},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
			{Name: "quantity", TypeRef: number, Required: true},
			{Name: "subtotal", TypeRef: number},
			{Name: "total", TypeRef: number},
		},
	}
	view := &ir.TypeDef{
		Name: "LineView", Source: &ir.SourceRef{Target: "orders-db.Line"},
		Fields: append([]*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "quantity", TypeRef: number, Required: true},
		}, fields...),
	}
	return Schemas{
		{Name: "orders-api", Kind: ir.SchemaKindAPI, Types: map[string]*ir.TypeDef{"LineView": view}},
		{Name: "orders-db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{"Line": line}},
	}
}

func formulaRecord(schemas Schemas) map[string]*RecordField {
	fields := map[string]*RecordField{}
	for _, f := range NewRecords(schemas).RecordOf(schemas.ObjectType("LineView")).Fields {
		fields[f.Def.Name] = f
	}
	return fields
}

// TestARecordLinksAFormulaFieldToTheMembersOfItsState: in the record of a
// view of a table with Formulas, a member the view computes from the
// formulas says which state it holds, and each field a formula computes
// names the members the record has, so a display marks one cell (#1319).
// A field no formula computes has no link.
func TestARecordLinksAFormulaFieldToTheMembersOfItsState(t *testing.T) {
	number, anyJSON := ir.TypeRef{Name: "number"}, ir.TypeRef{Name: "Generic.JSON"}
	fields := formulaRecord(formulaSchemas(
		&ir.FieldDef{Name: "subtotal", TypeRef: number},
		&ir.FieldDef{Name: "total", TypeRef: number},
		&ir.FieldDef{Name: "failures", TypeRef: anyJSON, Required: true, Computed: "formulas.errors"},
		&ir.FieldDef{Name: "typedOver", TypeRef: anyJSON, Required: true, Computed: "formulas.overridden"},
		&ir.FieldDef{Name: "outOfDate", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true, Computed: "formulas.stale"},
	))
	for name, state := range map[string]FormulaState{
		"failures": FormulaErrors, "typedOver": FormulaOverridden, "outOfDate": FormulaStale,
		"id": "", "quantity": "", "subtotal": "", "total": "",
	} {
		if got := fields[name].FormulaState; got != state {
			t.Errorf("%s holds the state %q, want %q", name, got, state)
		}
	}
	for _, name := range []string{"subtotal", "total"} {
		cell := fields[name].Formula
		if cell == nil || cell.Errors != fields["failures"] || cell.Overridden != fields["typedOver"] || cell.Stale != fields["outOfDate"] {
			t.Errorf("%s: its state's members are %+v, want failures, typedOver and outOfDate", name, cell)
			continue
		}
		for state, member := range map[FormulaState]string{FormulaErrors: "failures", FormulaOverridden: "typedOver", FormulaStale: "outOfDate"} {
			if cell.Member(state) != fields[member] {
				t.Errorf("%s: Member(%s) is not %s", name, state, member)
			}
		}
	}
	for _, name := range []string{"id", "quantity", "failures", "typedOver", "outOfDate"} {
		if fields[name].Formula != nil {
			t.Errorf("%s is no formula's, and has the link %+v", name, fields[name].Formula)
		}
	}
}

// TestAFormulaFieldNamesOnlyTheMembersItsRecordHolds: a record with the
// errors alone links its formula fields to them alone; one with none of
// the members is the record it was, with no link; a member of another
// use, a @uiHidden member and a @virtual field named as a formula field
// link nothing.
func TestAFormulaFieldNamesOnlyTheMembersItsRecordHolds(t *testing.T) {
	number, anyJSON := ir.TypeRef{Name: "number"}, ir.TypeRef{Name: "Generic.JSON"}

	fields := formulaRecord(formulaSchemas(
		&ir.FieldDef{Name: "subtotal", TypeRef: number},
		&ir.FieldDef{Name: "errors", TypeRef: anyJSON, Required: true, Computed: "formulas.errors"},
	))
	if cell := fields["subtotal"].Formula; cell == nil || cell.Errors != fields["errors"] || cell.Overridden != nil || cell.Stale != nil {
		t.Errorf("subtotal's link %+v, want its errors alone", cell)
	}

	fields = formulaRecord(formulaSchemas(
		&ir.FieldDef{Name: "subtotal", TypeRef: number},
		&ir.FieldDef{Name: "total", TypeRef: number},
	))
	for name, f := range fields {
		if f.Formula != nil || f.FormulaState != "" {
			t.Errorf("%s: a record with no member of the formulas' state has %+v, %q", name, f.Formula, f.FormulaState)
		}
	}

	fields = formulaRecord(formulaSchemas(
		&ir.FieldDef{Name: "subtotal", TypeRef: number},
		// Another use's value, and the formulas' errors kept from a display.
		&ir.FieldDef{Name: "progress", TypeRef: anyJSON, Required: true, Computed: "rollups.values"},
		&ir.FieldDef{Name: "errors", TypeRef: anyJSON, Required: true, Computed: "formulas.errors", UIHidden: true},
	))
	if fields["progress"].FormulaState != "" || fields["subtotal"].Formula != nil {
		t.Errorf("a record that shows no state of its formulas marks progress %q and links subtotal %+v", fields["progress"].FormulaState, fields["subtotal"].Formula)
	}

	fields = formulaRecord(formulaSchemas(
		// The implementation fills it: the formula's column is not read.
		&ir.FieldDef{Name: "subtotal", TypeRef: number, Virtual: true},
		&ir.FieldDef{Name: "total", TypeRef: number},
		&ir.FieldDef{Name: "errors", TypeRef: anyJSON, Required: true, Computed: "formulas.errors"},
	))
	if fields["subtotal"].Formula != nil || fields["total"].Formula == nil {
		t.Errorf("a @virtual subtotal links %+v, and total %+v", fields["subtotal"].Formula, fields["total"].Formula)
	}
}

// TestFormulaStatesAreWhatFormulasComputesAtARead holds FormulaStates to
// the core's registry: the fields of Formulas a read computes, which a
// view's @computed names under the use's member. A state the core adds
// needs its place in a FormulaCell.
func TestFormulaStatesAreWhatFormulasComputesAtARead(t *testing.T) {
	for _, use := range []ir.BehaviorRef{{Name: formulasBehavior, Implements: true}, {Name: formulasBehavior, Field: "cells"}} {
		if got, want := formulasMember(use), registry.BehaviorUseMember(use); got != want {
			t.Errorf("the member of %+v is %q, and the registry's is %q", use, got, want)
		}
	}
	declaration, ok := registry.New(naming.Default()).Behavior(formulasBehavior)
	if !ok {
		t.Fatalf("the registry has no %s", formulasBehavior)
	}
	var computed, states []string
	for _, field := range declaration.Fields {
		if registry.ComputedAtRead(formulasBehavior, field) {
			computed = append(computed, field.Name)
		}
	}
	for _, state := range FormulaStates {
		states = append(states, string(state))
	}
	slices.Sort(computed)
	slices.Sort(states)
	if !slices.Equal(computed, states) {
		t.Errorf("Formulas computes %v at a read, and FormulaStates are %v", computed, states)
	}
}
