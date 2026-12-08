package verify

import (
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// versionSchema is an API, pantry, whose ShelfView is @source(pantry-db.Shelf)
// and lists _version, the row's version, as version says it; the external
// is pantry-db's Shelf, as the TypeScript reader flattens it, changed by
// table. A table declares no _version field: its version is a column the
// build adds.
func versionSchema(version *ir.FieldDef, table func(*ir.TypeDef)) (*ir.Schema, Input) {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	schema := ir.NewSchema("pantry", ir.SchemaKindAPI)
	schema.Types["ShelfView"] = &ir.TypeDef{Name: "ShelfView", Owner: "src/pantry.schema.ts", Role: ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "pantry-db.Shelf"}, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true},
			{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			version,
		}}
	shelf := &ir.TypeDef{Name: "Shelf", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: uuid, Required: true, Key: true},
		{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	if table != nil {
		table(shelf)
	}
	return schema, Input{ExternalTypes: map[string]*ir.TypeDef{"pantry-db.Shelf": shelf}, DependencySchemas: map[string]*ir.Schema{}}
}

func rowVersion() *ir.FieldDef {
	return &ir.FieldDef{Name: "_version", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true}
}

// A view of an @optimistic or a @versioned table may list _version (#1054):
// it reads the version the table keeps, needs no @virtual, and is neither a
// @virtual field of the view nor one the view leaves out of its source.
func TestAViewReadsTheRowsVersion(t *testing.T) {
	for name, table := range map[string]func(*ir.TypeDef){
		"@optimistic": func(td *ir.TypeDef) { td.Optimistic = true },
		"@versioned":  func(td *ir.TypeDef) { td.Versioned = true },
	} {
		schema, in := versionSchema(rowVersion(), table)
		errs, warnings := sourceDiagnostics(schema, in)
		if len(errs) != 0 || len(warnings) != 0 {
			t.Errorf("%s: errors = %q, warnings = %q", name, errs, warnings)
		}
		view := schema.Types["ShelfView"]
		if len(view.Source.Virtual) != 0 || len(view.Source.OmittedFromSource) != 0 {
			t.Errorf("%s: virtual = %v, omitted = %v, want neither", name, view.Source.Virtual, view.Source.OmittedFromSource)
		}
	}

	// The table as the API's database declares it says whether it keeps a
	// version, when the type the view's @source resolved to does not: a
	// table that composes behaviors is @optimistic once the loader has
	// expanded it.
	schema, in := versionSchema(rowVersion(), nil)
	db := ir.NewSchema("pantry-db", ir.SchemaKindDB)
	db.Types["Shelf"] = &ir.TypeDef{Name: "Shelf", Role: ir.RoleDBTable, Optimistic: true}
	in.Database = db
	if errs, _ := sourceDiagnostics(schema, in); len(errs) != 0 {
		t.Errorf("the database's Shelf is @optimistic: errors = %q", errs)
	}
}

// The source must keep a version, and the field holds one Generic.Int64.
func TestAViewsRowVersionIsHeldToItsTable(t *testing.T) {
	list := rowVersion()
	list.TypeRef.IsArray = true
	text := rowVersion()
	text.TypeRef.Name = "string"
	for name, tc := range map[string]struct {
		version *ir.FieldDef
		table   func(*ir.TypeDef)
		want    string
	}{
		"a table that keeps no version": {
			rowVersion(), nil,
			"ShelfView._version reads a row's version, which a @versioned or @optimistic table keeps, and pantry-db.Shelf is neither; mark the table @optimistic, or leave the field out of the view",
		},
		"a list of versions": {
			list, func(td *ir.TypeDef) { td.Optimistic = true },
			"ShelfView._version holds Generic.Int64[]; the version of a row of pantry-db.Shelf is one Generic.Int64",
		},
		"a version that is text": {
			text, func(td *ir.TypeDef) { td.Optimistic = true },
			"ShelfView._version holds string; the version of a row of pantry-db.Shelf is one Generic.Int64",
		},
	} {
		schema, in := versionSchema(tc.version, tc.table)
		errs, _ := sourceDiagnostics(schema, in)
		if len(errs) != 1 || !strings.Contains(errs[0], tc.want) {
			t.Errorf("%s: errors = %q, want one holding %q", name, errs, tc.want)
		}
	}
}

// A _version marked @virtual is a @virtual field like any other, which the
// implementation fills, on a table that keeps a version and on one that
// keeps none, as it was before a view could read the row's.
func TestAVirtualVersionStaysVirtual(t *testing.T) {
	for name, table := range map[string]func(*ir.TypeDef){
		"@optimistic":   func(td *ir.TypeDef) { td.Optimistic = true },
		"a plain table": nil,
	} {
		version := rowVersion()
		version.Virtual = true
		version.TypeRef.Name = "string"
		schema, in := versionSchema(version, table)
		errs, _ := sourceDiagnostics(schema, in)
		if len(errs) != 0 {
			t.Errorf("%s: errors = %q", name, errs)
		}
		if got := schema.Types["ShelfView"].Source.Virtual; !slices.Equal(got, []string{"_version"}) {
			t.Errorf("%s: virtual = %v, want _version", name, got)
		}
	}
}
