package rustgen

import (
	"path/filepath"
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// A member can carry deletedBy even though it cannot be soft-deleted.
// Like createdBy and updatedBy, it is read back but omitted from upserts.
func TestGraphMemberDeletedByIsReadOnly(t *testing.T) {
	const service = "fixture-version-graph-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatal(err)
	}
	step := schema.Types["Step"]
	step.Fields = append(step.Fields, &ir.FieldDef{Name: "deletedBy", TypeRef: ir.TypeRef{Name: "Identity.UUID"}})
	output, err := Generate(schema, Options{SchemaName: service})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range output.VersionGraphs {
		for _, kind := range g.Kinds {
			if kind.TypeName != "Step" {
				continue
			}
			deletedBy := VersionGraphColumnInfo{Column: "deleted_by", Field: "deletedBy"}
			if !slices.Contains(kind.Columns, deletedBy) || !slices.Contains(kind.Reads, deletedBy) || slices.Contains(kind.Writes, deletedBy) {
				t.Errorf("deletedBy must be a read-only column, got %+v", kind)
			}
			if !slices.Contains(kind.Writes, VersionGraphColumnInfo{Column: "instruction", Field: "instruction"}) {
				t.Errorf("missing content write in %+v", kind.Writes)
			}
			return
		}
	}
	t.Fatal("missing Step kind")
}
