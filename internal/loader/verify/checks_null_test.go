package verify

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestTheNullACheckReadsAsNoValue: a check reads the null of a document, and
// that of any JSON in a column that may be null, as no value, for the table
// and for each class made of it. Anywhere else any JSON keeps its null: in a
// column that requires a value, in a shape a JSON column holds and in a
// class of an API's own (#1260).
func TestTheNullACheckReadsAsNoValue(t *testing.T) {
	anyJSON := ir.TypeRef{Name: "Generic.JSON"}
	key := &ir.FieldDef{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true}
	held := func() []*ir.FieldDef {
		return []*ir.FieldDef{{Name: "held", TypeRef: anyJSON}}
	}
	view := func(target string, fields []*ir.FieldDef) *ir.TypeDef {
		return &ir.TypeDef{Role: ir.RoleAPIView, Source: &ir.SourceRef{Target: target}, Fields: fields}
	}
	schemaOf := func(name string, kind ir.SchemaKind, types map[string]*ir.TypeDef) *ir.Schema {
		schema := ir.NewSchema(name, kind)
		schema.Scalars["Generic.JSON"] = &ir.ScalarDef{Name: "Generic.JSON", LanguagePrimitive: ir.LanguageObject, TypeMappings: map[string]string{"json_schema": "any"}}
		schema.Types = types
		present := false
		for name, td := range types {
			td.Name = name
			td.Checks = []*ir.CheckDef{{Name: "given", Message: "Give it.",
				Require: &ir.CheckCondition{Fields: map[string]*ir.CheckTest{"held": {IsNull: &present}}}}}
		}
		return schema
	}
	want := func(t *testing.T, schema *ir.Schema, in Input, kinds map[string]ir.CheckKind) {
		t.Helper()
		r := &Result{}
		checkChecks(schema, in, r)
		if err := r.Err(); err != nil {
			t.Fatal(err)
		}
		for name, kind := range kinds {
			if got := schema.Types[name].Checks[0].Kinds["held"]; got != kind {
				t.Errorf("%s holds a %s, want %s", name, got, kind)
			}
		}
	}

	required := held()
	required[0].Required = true
	db := schemaOf("shop-db", ir.SchemaKindDB, map[string]*ir.TypeDef{
		"Row":     {Role: ir.RoleDBTable, Fields: append(held(), key)},
		"Keyless": {Role: ir.RoleDBTable, Fields: held()},
		"Always":  {Role: ir.RoleDBTable, Fields: append(required, key)},
		"Shape":   {Role: ir.RoleDBTable, JsonField: true, Fields: held()},
	})
	want(t, db, Input{}, map[string]ir.CheckKind{"Row": ir.CheckPresence, "Keyless": ir.CheckPresence, "Always": ir.CheckJSON, "Shape": ir.CheckJSON})

	// The classes of an API, which reads the database's from the loaded
	// schema, and with a hand-written route alone from what its compiler
	// resolved, whose types have no role. Such a class with no key may be a
	// shape as well as a table, so the loader reads its database too.
	resolved := map[string]*ir.TypeDef{}
	for name, td := range db.Types {
		resolved["shop-db."+name] = &ir.TypeDef{Name: name, Fields: td.Fields}
	}
	for _, of := range []struct {
		say     string
		in      Input
		keyless ir.CheckKind
	}{
		{"a loaded database", Input{Database: db}, ir.CheckPresence},
		{"a resolved class", Input{ExternalTypes: resolved}, ir.CheckJSON},
		{"a dependency read", Input{ExternalTypes: resolved, DependencySchemas: map[string]*ir.Schema{"shop-db": db}}, ir.CheckPresence},
	} {
		t.Run(of.say, func(t *testing.T) {
			virtual, document := held(), held()
			virtual[0].Virtual = true
			document[0].RichText = &ir.RichTextDef{}
			api := schemaOf("shop-api", ir.SchemaKindAPI, map[string]*ir.TypeDef{
				"RowView":     view("shop-db.Row", held()),
				"RowPart":     view("RowView", held()),
				"RowNote":     view("shop-db.Row", virtual),
				"KeylessView": view("shop-db.Keyless", held()),
				"AlwaysInput": view("shop-db.Always", held()),
				"ShapeView":   view("shop-db.Shape", held()),
				"Plain":       {Role: ir.RoleAPIInput, Fields: held()},
				"Document":    {Role: ir.RoleAPIInput, Fields: document},
				"Round":       view("Trip", held()),
				"Trip":        view("Round", held()),
			})
			want(t, api, of.in, map[string]ir.CheckKind{
				"KeylessView": of.keyless, "RowView": ir.CheckPresence, "RowPart": ir.CheckPresence, "Document": ir.CheckPresence,
				"RowNote": ir.CheckJSON, "AlwaysInput": ir.CheckJSON, "ShapeView": ir.CheckJSON, "Plain": ir.CheckJSON,
				"Round": ir.CheckJSON, "Trip": ir.CheckJSON,
			})
		})
	}
}
