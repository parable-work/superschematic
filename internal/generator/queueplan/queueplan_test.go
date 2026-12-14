package queueplan

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// TestFieldShapes: a JSON field carries the kind of JSON value its type
// holds, which a claim holds the row to as Go's and Rust's types do: an
// object for a @jsonField type, a struct or a map, a list for a list of
// them or a list of lists, and none for a JSON scalar, which holds any
// value, or a column that is not JSON.
func TestFieldShapes(t *testing.T) {
	schema := ir.NewSchema("shapes-db", ir.SchemaKindDB)
	schema.Types["Address"] = &ir.TypeDef{Name: "Address", Role: ir.RoleEmbeddedStruct, JsonField: true}
	sqlTypes := map[string]string{"Generic.JSON": "JSONB", "string": "TEXT"}
	for _, tc := range []struct {
		field *ir.FieldDef
		json  bool
		shape string
	}{
		{&ir.FieldDef{Name: "shipTo", TypeRef: ir.TypeRef{Name: "Address"}}, true, "object"},
		{&ir.FieldDef{Name: "stops", TypeRef: ir.TypeRef{Name: "Address", IsArray: true}}, true, "list"},
		{&ir.FieldDef{Name: "labels", TypeRef: ir.TypeRef{Name: "string", IsMap: true}}, true, "object"},
		{&ir.FieldDef{Name: "grid", TypeRef: ir.TypeRef{Name: "string", IsArray: true, IsArrayOfArrays: true}}, true, "list"},
		{&ir.FieldDef{Name: "detail", TypeRef: ir.TypeRef{Name: "Generic.JSON"}}, true, ""},
		{&ir.FieldDef{Name: "note", TypeRef: ir.TypeRef{Name: "string"}}, false, ""},
	} {
		field, unsupported := planField(schema, tc.field, sqlTypes, sqlutil.ColumnType(schema, tc.field, sqlTypes))
		if unsupported != "" || field.JSON != tc.json || field.Shape != tc.shape {
			t.Errorf("field %s: JSON %v, shape %q (%s); want JSON %v, shape %q", tc.field.Name, field.JSON, field.Shape, unsupported, tc.json, tc.shape)
		}
	}
}

// TestTenantScopeNeedsTenancy: a @tenantScoped queue is scoped, and its
// statements with it, only in a schema with tenancy, as every language
// writes it; the loader refuses the class without a @tenant table, so this
// guards a schema built in code.
func TestTenantScopeNeedsTenancy(t *testing.T) {
	queue := func() *ir.TypeDef {
		return &ir.TypeDef{
			Name:         "Ping",
			Role:         ir.RoleEmbeddedStruct,
			Queue:        &ir.QueueDef{},
			TenantScoped: true,
			Fields:       []*ir.FieldDef{{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Required: true}},
		}
	}
	plain := ir.NewSchema("plain-db", ir.SchemaKindDB)
	plain.Types["Ping"] = queue()
	tenanted := ir.NewSchema("tenanted-db", ir.SchemaKindDB)
	tenanted.Types["Ping"] = queue()
	tenanted.Types["Org"] = &ir.TypeDef{Name: "Org", Role: ir.RoleDBTable, Tenant: &ir.TenantDef{}}

	for _, tc := range []struct {
		schema *ir.Schema
		want   bool
	}{{plain, false}, {tenanted, true}} {
		plans, err := Plan(tc.schema, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(plans) != 1 {
			t.Fatalf("%s: %d queues, want 1", tc.schema.Name, len(plans))
		}
		p := plans[0]
		if p.TenantScoped != tc.want || p.Spec.TenantScoped != tc.want {
			t.Errorf("%s: TenantScoped %v, spec %v; want %v", tc.schema.Name, p.TenantScoped, p.Spec.TenantScoped, tc.want)
		}
		if p.SQLiteStatements == nil {
			t.Errorf("%s: no SQLite statements", tc.schema.Name)
		}
	}
}
