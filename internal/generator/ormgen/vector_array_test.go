package ormgen

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestGenerateTableWithVectorListColumn(t *testing.T) {
	dims := 3
	schema := &ir.Schema{
		Name: "vector-list-db",
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID": {
				Name:              "Identity.UUID",
				LanguagePrimitive: ir.LanguageString,
				Primitive:         "String",
				Format:            "uuid",
				TypeMappings:      map[string]string{"sql": "UUID", "go": "IdentityUUID"},
			},
			ir.VectorScalarName: {
				Name:              ir.VectorScalarName,
				LanguagePrimitive: ir.LanguageString,
				Primitive:         "String",
				TypeMappings:      map[string]string{"go": "EmbeddingVector", "json_schema": ir.JSONSchemaArrayType},
			},
		},
		Types: map[string]*ir.TypeDef{
			"Document": {
				Name:      "Document",
				Role:      ir.RoleDBTable,
				Versioned: true,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "chunks", TypeRef: ir.TypeRef{Name: ir.VectorScalarName, IsArray: true}, Required: true, ValueRules: ir.ValueRules{ValidateDimensions: &dims}},
					{Name: "optionalChunks", TypeRef: ir.TypeRef{Name: ir.VectorScalarName, IsArray: true}, ValueRules: ir.ValueRules{ValidateDimensions: &dims}},
				},
			},
		},
	}

	out, err := Generate(schema, Options{
		SchemaName:  "vector-list-db",
		ModulePath:  "example.com/vector-list-db/orm",
		TypesModule: "example.com/vector-list-db/types",
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !out.HasVectors || !out.HasVectorLists {
		t.Fatalf("expected HasVectors=true and HasVectorLists=true, got %v / %v", out.HasVectors, out.HasVectorLists)
	}
	if out.HasNearest {
		t.Fatalf("expected HasNearest=false for table with only vector(n)[] columns")
	}

	dir := t.TempDir()
	if err := WriteORM(out, dir); err != nil {
		t.Fatalf("WriteORM: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var nearestSrc, repoSrc string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		if _, err := parser.ParseFile(fset, entry.Name(), raw, parser.AllErrors); err != nil {
			t.Errorf("parse %s: %v", entry.Name(), err)
		}
		switch entry.Name() {
		case "nearest.go":
			nearestSrc = string(raw)
		case "repository_document.go":
			repoSrc = string(raw)
		}
	}
	if nearestSrc == "" {
		t.Fatal("expected nearest.go to be written for vector(n)[] helpers")
	}
	if strings.Contains(nearestSrc, "type VectorMetric") {
		t.Error("nearest.go must not emit VectorMetric when HasNearest is false")
	}
	if !strings.Contains(nearestSrc, "func vectorListValue(") || !strings.Contains(nearestSrc, "type vectorListScanner struct") {
		t.Error("nearest.go missing vectorListValue or vectorListScanner")
	}
	if !strings.Contains(repoSrc, "vectorListValue(") || !strings.Contains(repoSrc, "vectorListScanner{") {
		t.Error("repository_document.go missing vectorListValue or vectorListScanner")
	}
	if strings.Contains(repoSrc, "func (r *DocumentRepository) Nearest(") {
		t.Error("repository_document.go must not generate Nearest for vector(n)[]")
	}
}
