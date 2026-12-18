package verify

import (
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// formulasViewSchema is a general schema whose LineView reads orders-db's
// Line, which composes Formulas over subtotal and total: its errors and
// its overridden are @computed, each of the type the caller gives it.
func formulasViewSchema(errors, overridden ir.TypeRef) (*ir.Schema, Input) {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	text := ir.TypeRef{Name: "string"}
	number := ir.TypeRef{Name: "number"}
	schema := ir.NewSchema("orders", ir.SchemaKindGeneral)
	schema.Types["LineView"] = &ir.TypeDef{Name: "LineView", Owner: "src/orders.schema.ts", Role: ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "orders-db.Line"}, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true},
			{Name: "errors", TypeRef: errors, Required: true, Computed: "formulas.errors"},
			{Name: "overridden", TypeRef: overridden, Required: true, Computed: "formulas.overridden"},
		}}
	// What a view names for the two records: an error or an override by
	// formula field, none of them required, since a field that did not fail
	// and one no caller wrote are absent.
	schema.Types["FormulaError"] = &ir.TypeDef{Name: "FormulaError", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "class", TypeRef: text},
		{Name: "message", TypeRef: text, Required: true},
		{Name: "input", TypeRef: text},
	}}
	schema.Types["LineErrors"] = &ir.TypeDef{Name: "LineErrors", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "subtotal", TypeRef: ir.TypeRef{Name: "FormulaError"}},
		{Name: "total", TypeRef: ir.TypeRef{Name: "FormulaError"}},
	}}
	schema.Types["Override"] = &ir.TypeDef{Name: "Override", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "by", TypeRef: text, Required: true},
		{Name: "at", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
	}}
	schema.Types["LineOverrides"] = &ir.TypeDef{Name: "LineOverrides", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "subtotal", TypeRef: ir.TypeRef{Name: "Override"}},
		{Name: "total", TypeRef: ir.TypeRef{Name: "Override"}},
	}}
	line := &ir.TypeDef{Name: "Line", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: uuid, Required: true, Key: true},
		{Name: "quantity", TypeRef: number},
		{Name: "subtotal", TypeRef: number},
		{Name: "total", TypeRef: number},
	}, Behaviors: []ir.BehaviorRef{
		{Name: "Formulas", Implements: true, Config: []byte(`{"fields":{"subtotal":{"from":["quantity"],"function":"lines.subtotal","overridable":true},"total":{"from":["subtotal"],"function":"lines.total"}},"permission":"lines.compute"}`)},
	}}
	db := ir.NewSchema("orders-db", ir.SchemaKindDB)
	db.Types["Line"] = line
	return schema, Input{
		ExternalTypes:     map[string]*ir.TypeDef{"orders-db.Line": line},
		DependencySchemas: map[string]*ir.Schema{"orders-db": db},
	}
}

// A view shows a row's failed formulas and the fields a person wrote over
// their functions (#1319) as @computed fields: formulas.errors and
// formulas.overridden are each a record by the config's formula fields,
// which a view types as a type of its own or as Generic.JSON, and a type
// that is not that record is refused with the record named.
func TestAViewTypesFormulasErrorsAndOverridesByTheConfigsFields(t *testing.T) {
	ref := func(name string) ir.TypeRef { return ir.TypeRef{Name: name} }
	for _, fits := range []struct {
		name               string
		errors, overridden ir.TypeRef
	}{
		{"Generic.JSON holds each", ref("Generic.JSON"), ref("Generic.JSON")},
		{"a record by formula field", ref("LineErrors"), ref("LineOverrides")},
	} {
		schema, in := formulasViewSchema(fits.errors, fits.overridden)
		if errs, warnings := sourceDiagnostics(schema, in); len(errs) != 0 || len(warnings) != 0 {
			t.Errorf("%s: errors = %q, warnings = %q, want none", fits.name, errs, warnings)
		}
	}

	const override = "a type of the members { subtotal?: a type of the members { at: Generic.Int64; by: string }; total?: a type of the members { at: Generic.Int64; by: string } }"
	schema, in := formulasViewSchema(ref("Generic.JSON"), ref("string"))
	want := `src/orders.schema.ts: LineView.overridden is @computed("formulas.overridden") and declares string, and orders-db.Line's formulas, Formulas, computes overridden as ` + override + `: declare it ` + override + `, or Generic.JSON, which holds any value (#1008)`
	if errs, _ := sourceDiagnostics(schema, in); !slices.Equal(errs, []string{want}) {
		t.Errorf("errors =\n%q\nwant\n%q", errs, want)
	}
	// An error's type is held member by member too: one with no message is
	// not the record.
	schema, in = formulasViewSchema(ref("LineOverrides"), ref("LineOverrides"))
	if errs, _ := sourceDiagnostics(schema, in); len(errs) != 1 {
		t.Errorf("errors = %q, want the one that names errors' record", errs)
	}
}
