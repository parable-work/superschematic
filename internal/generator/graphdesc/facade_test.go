package graphdesc_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

func TestFacadeKind(t *testing.T) {
	schema, err := loader.LoadService(filepath.FromSlash(columnsFixture))
	if err != nil {
		t.Fatal(err)
	}
	// The relation names the declared key even when id comes first.
	schema.Types["Editor"] = &ir.TypeDef{Name: "Editor", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "string"}},
		{Name: "handle", TypeRef: ir.TypeRef{Name: "string"}, Key: true},
	}}
	section := schema.Types["Section"]
	section.Fields = append(section.Fields,
		&ir.FieldDef{Name: "editor", TypeRef: ir.TypeRef{Name: "Editor"}},
		&ir.FieldDef{Name: "editors", TypeRef: ir.TypeRef{Name: "Editor", IsArray: true}},
		&ir.FieldDef{Name: "snapshot", TypeRef: ir.TypeRef{Name: "Editor"}, JsonField: true},
		&ir.FieldDef{Name: "deletedBy", TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
	)
	graphs, err := graphdesc.Graphs(schema)
	if err != nil {
		t.Fatal(err)
	}
	g := graphs[0]
	if slices.Contains(g.Descriptor.Kinds[0].Excluded, "deleted_by") {
		t.Error("deletedBy must keep its D17 content semantics")
	}
	kind, err := g.FacadeKind(schema, 0, "sections", "rowVersion")
	if err != nil {
		t.Fatal(err)
	}
	if kind.Kind != "section" || kind.Member != "sections" || kind.TypeName != "Section" {
		t.Errorf("unexpected kind %+v", kind)
	}
	want := []graphdesc.FacadeColumn{
		{Column: "section_uuid", Field: "id"},
		{Column: "owning_shelf", Field: "shelf", RelationKey: "id"},
		{Column: "parent_section", Field: "parentKey", Write: true},
		{Column: "sort_key", Field: "rank", Write: true},
		{Column: "heading_text", Field: "heading", Write: true},
		{Column: "updated_at", Field: "updatedAt"},
		{Column: "updated_by", Field: "updatedBy"},
		{Column: "entity_key", Field: "entityKey", Write: true},
		{Column: "ref_id", Field: "ref", RelationKey: "id"},
		{Column: "deleted_on_ref", Field: "deletedOnRef"},
		{Column: "editor_id", Field: "editor", RelationKey: "handle", Write: true},
		{Column: "snapshot", Field: "snapshot", Write: true},
		{Column: "deleted_by", Field: "deletedBy"},
		{Column: "_version", Field: "rowVersion"},
	}
	if !slices.Equal(kind.Columns, want) {
		t.Errorf("columns = %+v, want %+v", kind.Columns, want)
	}
	without, err := g.FacadeKind(schema, 0, "sections", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(without.Columns, want[:len(want)-1]) {
		t.Errorf("columns without version = %+v", without.Columns)
	}
}

func TestIsAuditField(t *testing.T) {
	for _, name := range []string{"createdAt", "createdBy", "updatedAt", "updatedBy", "deletedAt", "deletedBy"} {
		if !graphdesc.IsAuditField(name) {
			t.Errorf("%s is an audit field", name)
		}
	}
	if graphdesc.IsAuditField("deletedOnRef") {
		t.Error("a graph tombstone is a role field")
	}
}
