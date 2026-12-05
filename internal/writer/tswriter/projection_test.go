package tswriter

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

func TestEmitMaterializedProjection(t *testing.T) {
	reg := registry.New(naming.Default())
	doc := &schemafile.Document{
		Name: "shop-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Product": {
				Name: "Product",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
					{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
			"ProductSummary": {
				Name: "ProductSummary",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Source:       "Product",
					Name:         "product_summary",
					Migration:    "20260902120000",
					Materialized: true,
				},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
			"PlainSummary": {
				Name: "PlainSummary",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Source:    "Product",
					Name:      "plain_summary",
					Migration: "20260902120000",
				},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				},
			},
		},
	}

	gotBytes, err := WriteContext(doc, &Context{Registry: reg})
	if err != nil {
		t.Fatalf("WriteContext: %v", err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, "  materialized: true,\n") {
		t.Fatalf("expected materialized: true in emitted TypeScript:\n%s", got)
	}
	if strings.Count(got, "materialized:") != 1 {
		t.Fatalf("expected materialized only on ProductSummary, not PlainSummary:\n%s", got)
	}
}
