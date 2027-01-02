package verify

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestLocationFallbacks(t *testing.T) {
	schema := ir.NewSchema("media", ir.SchemaKindAPI)
	schema.Types["Upload"] = &ir.TypeDef{
		Name: "Upload", Owner: "media", Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{{Name: "fileSizeBytes", TypeRef: ir.TypeRef{Name: "Generic.Int64"}}},
	}
	schema.OperationSets = []*ir.OperationSet{
		{Name: "Generated", Operations: []*ir.FieldDef{{Name: "bad method", TypeRef: ir.TypeRef{Name: "string"}}}},
	}
	in := Input{Locations: map[string]SourceLocation{
		"Upload":               {File: "a.schema.ts", Line: 4, Col: 1},
		"Upload.fileSizeBytes": {File: "base.schema.ts", Line: 8, Col: 3},
		"Generated":            {File: "b.schema.yaml", Line: 16, Col: 5},
	}}
	check := func(in Input, wantField, wantMethod SourceLocation) {
		t.Helper()
		r := Run(schema, in)
		at := func(d *Diagnostic) SourceLocation { return SourceLocation{File: d.File, Line: d.Line, Col: d.Col} }
		if len(r.Warnings) != 1 || at(r.Warnings[0]) != wantField {
			t.Errorf("field warning = %v, want position %+v", r.Warnings, wantField)
		}
		if len(r.Errors) != 1 || at(r.Errors[0]) != wantMethod {
			t.Errorf("method error = %v, want position %+v", r.Errors, wantMethod)
		}
	}
	check(in, in.Locations["Upload.fileSizeBytes"], in.Locations["Generated"])
	delete(in.Locations, "Upload.fileSizeBytes")
	check(in, in.Locations["Upload"], in.Locations["Generated"])
	check(Input{}, SourceLocation{File: "media"}, SourceLocation{})
}
