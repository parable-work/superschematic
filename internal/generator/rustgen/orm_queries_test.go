package rustgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// TestRustGenFixtureQueries verifies Rust ORM generation for fixture-queries-db:
// typed Postgres query wrappers, QueryPageKey structs, returns one/optional/many,
// and embedded query definitions (issue #665).
func TestRustGenFixtureQueries(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-queries-db"))
	if err != nil {
		t.Fatalf("load fixture-queries-db: %v", err)
	}
	out, err := Generate(schema, Options{SchemaName: "fixture-queries-db"})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if out.ORM == nil {
		t.Fatal("expected ORM output for fixture-queries-db")
	}
	dir := t.TempDir()
	if err := WriteTypes(out, dir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}
	srcBytes, err := os.ReadFile(filepath.Join(dir, "src", ORMFile))
	if err != nil {
		t.Fatalf("read src/%s: %v", ORMFile, err)
	}
	src := string(srcBytes)
	for _, want := range []string{
		"pub struct TransactionListPageKey",
		"pub struct Queries<'r, 'a, C>",
		"pub fn queries(&self) -> Queries<'_, 'a, C>",
		"pub async fn category_totals(",
		"pub async fn dashboard_totals(",
		"pub async fn matching_line(",
		"pub async fn transaction_list(",
		"self.0.query_one(",
		"self.0.query_optional(",
		"self.0.query_many(",
		"self.0.query_page(",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("orm.rs missing %q", want)
		}
	}
	if !strings.Contains(out.ORM.Postgres, `"queries": [`) || !strings.Contains(out.ORM.Postgres, `"name": "categoryTotals"`) {
		t.Errorf("POSTGRES definition JSON missing embedded queries")
	}
}

// TestRustGenSQLitePagedSortedAndCodecQueries verifies Rust ORM generation for
// SQLite declared queries, paged+sorted queries (with optional non-shared key
// fields), and maps/T[][]/unions/POINT/INTERVAL codecs (issue #665).
func TestRustGenSQLitePagedSortedAndCodecQueries(t *testing.T) {
	schema := &ir.Schema{
		Name: "report-db",
		Kind: ir.SchemaKindDB,
		Scalars: map[string]*ir.ScalarDef{
			"Geo.Location":  {Name: "Geo.Location", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "POINT"}},
			"Time.Duration": {Name: "Time.Duration", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "INTERVAL"}},
		},
		Enums: map[string]*ir.EnumDef{
			"ItemOrder": {
				Name: "ItemOrder",
				Values: []ir.EnumValueDef{
					{Name: "Amount", SerializedAs: "amount"},
					{Name: "Title", SerializedAs: "title"},
				},
			},
		},
		Unions: map[string]*ir.UnionDef{
			"Payload": {
				Name:  "Payload",
				Types: []string{"PayloadA"},
			},
		},
		Types: map[string]*ir.TypeDef{
			"PayloadA": {
				Name:   "PayloadA",
				Role:   ir.RoleEmbeddedStruct,
				Fields: []*ir.FieldDef{{Name: "a", TypeRef: ir.TypeRef{Name: "string"}, Required: true}},
			},
			"Item": {
				Name: "Item",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "number"}, Required: true, Key: true},
					{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					{Name: "amount", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
				},
			},
			"ReportParams": {
				Name: "ReportParams",
				Role: ir.RoleEmbeddedStruct,
				Fields: []*ir.FieldDef{
					{Name: "minAmount", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
					{Name: "order", TypeRef: ir.TypeRef{Name: "ItemOrder"}, Required: false},
					{Name: "meta", TypeRef: ir.TypeRef{Name: "string", IsMap: true}, Required: false},
					{Name: "grid", TypeRef: ir.TypeRef{Name: "number", IsArray: true, IsArrayOfArrays: true}, Required: false},
					{Name: "payload", TypeRef: ir.TypeRef{Name: "Payload"}, Required: false},
					{Name: "spot", TypeRef: ir.TypeRef{Name: "Geo.Location"}, Required: false},
					{Name: "span", TypeRef: ir.TypeRef{Name: "Time.Duration"}, Required: false},
				},
			},
			"ReportRow": {
				Name: "ReportRow",
				Role: ir.RoleEmbeddedStruct,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
					{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					{Name: "amount", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
					{Name: "meta", TypeRef: ir.TypeRef{Name: "string", IsMap: true}, Required: true},
					{Name: "grid", TypeRef: ir.TypeRef{Name: "number", IsArray: true, IsArrayOfArrays: true}, Required: true},
					{Name: "payload", TypeRef: ir.TypeRef{Name: "Payload"}, Required: true},
					{Name: "spot", TypeRef: ir.TypeRef{Name: "Geo.Location"}, Required: true},
					{Name: "span", TypeRef: ir.TypeRef{Name: "Time.Duration"}, Required: true},
				},
			},
			"Report": {
				Name: "Report",
				Role: ir.RoleQuery,
				Query: &ir.QueryDef{
					Name:     "report",
					Params:   "ReportParams",
					Row:      "ReportRow",
					Dialects: []string{"postgres", "sqlite"},
					SQL:      "SELECT id, title, amount, meta, grid, payload, spot, span FROM item WHERE amount >= :minAmount AND :meta IS NULL AND :grid IS NULL AND :payload IS NULL AND :spot IS NULL AND :span IS NULL",
					Page:     &ir.QueryPage{Key: []string{"id"}},
					OrderBy: &ir.QueryOrderBy{
						Param:   "order",
						Default: "amount",
						PageOptions: map[string]ir.QueryPageOrder{
							"amount": {Key: []string{"amount", "id"}, Desc: true},
							"title":  {Key: []string{"title", "id"}},
						},
					},
				},
			},
		},
	}

	out, err := Generate(schema, Options{SchemaName: "report-db", SQLite: true})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if out.ORM == nil || out.ORM.SQLite == "" {
		t.Fatal("expected ORM + SQLite definition output")
	}
	dir := t.TempDir()
	if err := WriteTypes(out, dir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}
	srcBytes, err := os.ReadFile(filepath.Join(dir, "src", ORMFile))
	if err != nil {
		t.Fatalf("read src/%s: %v", ORMFile, err)
	}
	src := string(srcBytes)
	for _, want := range []string{
		"pub struct ReportPageKey",
		"pub id: f64,",
		"pub amount: Option<f64>,",
		"pub title: Option<String>,",
		"pub struct Queries<'r, 'a>",
		"pub fn queries(&self) -> Queries<'_, 'a>",
		"pub fn report(",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("orm.rs missing %q", want)
		}
	}
	if !strings.Contains(out.ORM.SQLite, `"queries": [`) || !strings.Contains(out.ORM.SQLite, `?1`) || !strings.Contains(out.ORM.SQLite, `"options": {`) {
		t.Errorf("SQLITE definition JSON missing queries, ?1 placeholders, or page options:\n%s", out.ORM.SQLite)
	}
}
