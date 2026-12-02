package ormgen

import (
	"go/format"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func sqliteQueriesTestSchema() *ir.Schema {
	return &ir.Schema{
		Name: "report-db",
		Kind: ir.SchemaKindDB,
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID": {Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}},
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
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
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
}

// TestSQLitePagedSortedAndCodecQueriesGenerateValidGo verifies Go ORM code
// generation for SQLite declared queries, paged+sorted queries, and the
// expanded query codecs (maps, T[][], unions, POINT, INTERVAL) (issue #665).
func TestSQLitePagedSortedAndCodecQueriesGenerateValidGo(t *testing.T) {
	out, err := Generate(sqliteQueriesTestSchema(), Options{
		SchemaName:  "report-db",
		ModulePath:  "example.com/report/orm",
		TypesModule: "example.com/report/types",
		SQLite:      true,
	})
	if err != nil {
		t.Fatalf("ormgen.Generate: %v", err)
	}
	if !out.HasQueries() || !out.HasPointQueries() || !out.HasSQLiteQueries() {
		t.Fatalf("flags: HasQueries=%v HasPointQueries=%v HasSQLiteQueries=%v", out.HasQueries(), out.HasPointQueries(), out.HasSQLiteQueries())
	}

	dir := t.TempDir()
	if err := WriteORM(out, dir); err != nil {
		t.Fatalf("ormgen.WriteORM: %v", err)
	}
	queriesBytes, err := os.ReadFile(filepath.Join(dir, "queries.go"))
	if err != nil {
		t.Fatalf("read queries.go: %v", err)
	}
	queriesSrc := string(queriesBytes)
	if _, err := format.Source(queriesBytes); err != nil {
		t.Fatalf("queries.go failed gofmt: %v\n%s", err, queriesSrc)
	}
	for _, want := range []string{
		"\"github.com/jackc/pgx/v5/pgtype\"",
		"type ReportPageKey struct",
		"*float64",
		"*string",
		"runSQLite",
		"querySQLiteValue",
		"scanSQLiteQuery",
		"pgtype.Point",
	} {
		if !strings.Contains(queriesSrc, want) {
			t.Errorf("queries.go missing %q", want)
		}
	}

	sqliteBytes, err := os.ReadFile(filepath.Join(dir, "sqlite.go"))
	if err != nil {
		t.Fatalf("read sqlite.go: %v", err)
	}
	sqliteSrc := string(sqliteBytes)
	if _, err := format.Source(sqliteBytes); err != nil {
		t.Fatalf("sqlite.go failed gofmt: %v\n%s", err, sqliteSrc)
	}
	for _, want := range []string{
		"return &Queries{sqliteRunner: db}",
		"return &Queries{sqliteRunner: tx}",
	} {
		if !strings.Contains(sqliteSrc, want) {
			t.Errorf("sqlite.go missing %q", want)
		}
	}
}
