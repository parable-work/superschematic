package behaviorlayout

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// A copy leaves out what a Formulas use computes, whose guard refuses a
// create that holds it, and a counter and a unique field a create may leave
// out (#1360); an overridable formula, a required unique field and an
// index's relation it keeps.
func TestPtTreeUncopiedFields(t *testing.T) {
	td := &ir.TypeDef{
		Name:    "Page",
		Role:    ir.RoleDBTable,
		Fences:  []*ir.Fence{{Field: "revision"}},
		Indexes: []ir.IndexDef{{Keys: ir.IndexKeys("workspace", "number"), Unique: true}, {Keys: ir.IndexKeys("title")}},
		Behaviors: []ir.BehaviorRef{{
			Name: "Formulas", Implements: true,
			Config: json.RawMessage(`{"fields":{"total":{"from":["size"]},"price":{"from":["size"],"overridable":true}}}`),
		}},
	}
	zero := "0"
	column := func(name string, required bool, more func(*sqlutil.ColumnModel)) sqlutil.ColumnModel {
		c := sqlutil.ColumnModel{Field: name, Name: name, Required: required, Def: &ir.FieldDef{Name: name}}
		if more != nil {
			more(&c)
		}
		return c
	}
	model := &sqlutil.TableModel{Columns: []sqlutil.ColumnModel{
		column("title", true, nil),
		column("workspace", true, func(c *sqlutil.ColumnModel) { c.Relation = "Workspace" }),
		column("number", false, nil),
		column("code", true, func(c *sqlutil.ColumnModel) { c.Def.Unique = true }),
		column("slug", false, func(c *sqlutil.ColumnModel) { c.Def.Unique = true }),
		column("revision", true, func(c *sqlutil.ColumnModel) { c.Default = &zero }),
		column("total", false, nil),
		column("price", false, nil),
	}}
	got := slices.Sorted(maps.Keys(uncopiedFields(td, model)))
	if want := []string{"number", "revision", "slug", "total"}; !slices.Equal(got, want) {
		t.Errorf("a copy leaves out %q, want %q", got, want)
	}
}
