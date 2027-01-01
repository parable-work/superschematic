package behaviorlayout

import (
	"fmt"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func modelSchema(n int) (*ir.Schema, []*ir.TypeDef) {
	schema := &ir.Schema{Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{}}
	tables := make([]*ir.TypeDef, n)
	for i := range tables {
		td := &ir.TypeDef{
			Name: fmt.Sprintf("Record%d", i), Role: ir.RoleDBTable,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Key: true, Required: true},
				{Name: "title", TypeRef: ir.TypeRef{Name: "string"}},
			},
		}
		tables[i] = td
		schema.Types[td.Name] = td
	}
	return schema, tables
}

func TestModelsScopeAndRefusals(t *testing.T) {
	schema, tables := modelSchema(2)
	good, bad := tables[0], tables[1]
	bad.Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("missing"), Unique: true}}
	pass := NewModels(schema)
	if pass.tables != nil || pass.modelOf(nil) != nil || pass.Unmodelled(nil) != nil || NewModels(nil).SpecFields(good) != nil {
		t.Fatal("empty lookup should need no models")
	}
	if err := pass.Unmodelled(bad); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing index key refusal = %v", err)
	}
	if pass.SpecFields(bad) != nil || pass.OwnFields(bad) != nil || pass.AuditFields(bad) != nil || pass.ImageColumns(bad) != nil || pass.LiveColumn(bad) != "" {
		t.Fatal("a refused table supplied columns")
	}
	model := pass.modelOf(good)
	fields := pass.SpecFields(good)
	if model == nil || pass.Unmodelled(good) != nil || len(fields) != 1 || fields[0].Field != "title" {
		t.Fatalf("valid sibling fields = %v, refusal = %v", fields, pass.Unmodelled(good))
	}
	fields[0].Field = "changed"
	if got := pass.SpecFields(good); got[0].Field != "title" {
		t.Fatalf("a caller changed the next lookup: %v", got)
	}
	if got := pass.ImageColumns(good); len(got) != 1 || got[0] != "title" || pass.modelOf(good) != model {
		t.Fatalf("image did not reuse the model: %v", got)
	}

	// A loader pass can add fields or tables on the same schema pointer.
	bad.Fields = append(bad.Fields, &ir.FieldDef{Name: "missing", TypeRef: ir.TypeRef{Name: "string"}})
	extra := &ir.TypeDef{Name: "Extra", Role: ir.RoleDBTable, Fields: good.Fields}
	schema.Types[extra.Name] = extra
	next := NewModels(schema)
	if next.Unmodelled(bad) != nil || len(next.SpecFields(bad)) != 2 || len(next.SpecFields(extra)) != 1 {
		t.Fatalf("new pass missed a schema change: %v, %v, %v", next.Unmodelled(bad), next.SpecFields(bad), next.SpecFields(extra))
	}
}

// Each iteration reads one field list per table in a fresh pass.
func BenchmarkSpecFields(b *testing.B) {
	schema, tables := modelSchema(64)
	b.Run("per_lookup", func(b *testing.B) {
		for b.Loop() {
			for _, td := range tables {
				if len(SpecFields(schema, td)) != 1 {
					b.Fatal(td.Name)
				}
			}
		}
	})
	b.Run("per_pass", func(b *testing.B) {
		for b.Loop() {
			models := NewModels(schema)
			for _, td := range tables {
				if len(models.SpecFields(td)) != 1 {
					b.Fatal(td.Name)
				}
			}
		}
	})
}
