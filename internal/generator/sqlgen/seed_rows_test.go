package sqlgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func seedRelationSchema() *ir.Schema {
	s := ir.NewSchema("geo-db", ir.SchemaKindDB)
	s.Scalars["Identity.Slug"] = &ir.ScalarDef{
		Name:              "Identity.Slug",
		LanguagePrimitive: ir.LanguageString,
		TypeMappings:      map[string]string{"sql": "TEXT"},
	}
	// Alphabetically: City < Country < Region, while FK dependency is Region -> Country -> City.
	// Also Category has a self-referencing FK.
	s.Types["City"] = &ir.TypeDef{
		Name: "City",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "code", TypeRef: ir.TypeRef{Name: "Identity.Slug"}, Required: true, Key: true},
			{Name: "country", TypeRef: ir.TypeRef{Name: "Country"}, Required: true, Relation: &ir.RelationDef{Type: "Country"}},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
		SeedRows: &ir.SeedRows{Rows: []map[string]any{
			{"code": "paris", "country": "fr", "name": "Paris"},
		}},
	}
	s.Types["Country"] = &ir.TypeDef{
		Name: "Country",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "code", TypeRef: ir.TypeRef{Name: "Identity.Slug"}, Required: true, Key: true},
			{Name: "region", TypeRef: ir.TypeRef{Name: "Region"}, Required: true, Relation: &ir.RelationDef{Type: "Region"}},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
		SeedRows: &ir.SeedRows{Rows: []map[string]any{
			{"code": "fr", "region": "eu", "name": "France"},
		}},
	}
	s.Types["Region"] = &ir.TypeDef{
		Name: "Region",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "code", TypeRef: ir.TypeRef{Name: "Identity.Slug"}, Required: true, Key: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
		SeedRows: &ir.SeedRows{Rows: []map[string]any{
			{"code": "eu", "name": "Europe"},
		}},
	}
	s.Types["Category"] = &ir.TypeDef{
		Name: "Category",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "code", TypeRef: ir.TypeRef{Name: "Identity.Slug"}, Required: true, Key: true},
			{Name: "parent", TypeRef: ir.TypeRef{Name: "Category"}, Required: false, Relation: &ir.RelationDef{Type: "Category"}},
		},
		SeedRows: &ir.SeedRows{Rows: []map[string]any{
			{"code": "root", "parent": nil},
			{"code": "child", "parent": "root"},
		}},
	}
	return s
}

func TestSeedRowsTopologicalOrdering(t *testing.T) {
	out, err := Generate(seedRelationSchema(), Options{SchemaName: "geo-db"})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	pos := map[string]int{}
	for i, row := range out.SeedRows {
		if _, seen := pos[row.Table]; !seen {
			pos[row.Table] = i
		}
	}
	if pos["region"] >= pos["country"] || pos["country"] >= pos["city"] {
		t.Fatalf("seed row table order violated FK dependencies: region=%d country=%d city=%d", pos["region"], pos["country"], pos["city"])
	}
	// Verify FK column name and values in SQL output.
	outDir := t.TempDir()
	if err := WriteDDL(out, outDir); err != nil {
		t.Fatalf("WriteDDL: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "create.sql"))
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	sql := string(raw)
	regionIdx := strings.Index(sql, "INSERT INTO region ")
	countryIdx := strings.Index(sql, "INSERT INTO country ")
	cityIdx := strings.Index(sql, "INSERT INTO city ")
	if regionIdx < 0 || countryIdx < 0 || cityIdx < 0 {
		t.Fatalf("missing seed INSERTs in create.sql:\n%s", sql)
	}
	if !(regionIdx < countryIdx && countryIdx < cityIdx) {
		t.Errorf("create.sql seed order violated FK dependencies: region=%d country=%d city=%d", regionIdx, countryIdx, cityIdx)
	}
	if !strings.Contains(sql, "INSERT INTO country (code, region_id,") {
		t.Errorf("expected FK column region_id in country seed INSERT:\n%s", sql)
	}
	// Self-referencing Category preserves declaration order (root before child).
	rootIdx := strings.Index(sql, "'root'::TEXT")
	childIdx := strings.Index(sql, "'child'::TEXT")
	if rootIdx < 0 || childIdx < 0 || rootIdx >= childIdx {
		t.Errorf("self-referencing Category rows out of declaration order: root=%d child=%d", rootIdx, childIdx)
	}
}

func TestSeedRowsRefusesCyclicFKDependencies(t *testing.T) {
	s := ir.NewSchema("cycle-db", ir.SchemaKindDB)
	s.Types["Alpha"] = &ir.TypeDef{
		Name: "Alpha",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "code", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
			{Name: "beta", TypeRef: ir.TypeRef{Name: "Beta"}, Required: false, Relation: &ir.RelationDef{Type: "Beta"}},
		},
		SeedRows: &ir.SeedRows{Rows: []map[string]any{{"code": "a1", "beta": "b1"}}},
	}
	s.Types["Beta"] = &ir.TypeDef{
		Name: "Beta",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "code", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
			{Name: "alpha", TypeRef: ir.TypeRef{Name: "Alpha"}, Required: false, Relation: &ir.RelationDef{Type: "Alpha"}},
		},
		SeedRows: &ir.SeedRows{Rows: []map[string]any{{"code": "b1", "alpha": "a1"}}},
	}
	_, err := Generate(s, Options{SchemaName: "cycle-db"})
	if err == nil || !strings.Contains(err.Error(), "cyclic foreign key dependency") {
		t.Fatalf("Generate(cyclic seed FKs) = %v, want cyclic foreign key dependency error", err)
	}
}
