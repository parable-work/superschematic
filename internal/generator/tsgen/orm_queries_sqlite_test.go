package tsgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func sqliteQueriesTSFixture() *ir.Schema {
	return &ir.Schema{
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
}

// TestTSGenSQLitePagedSortedAndCodecQueries verifies TypeScript ORM generation
// for SQLite declared queries, paged+sorted queries, and expanded codecs
// (issue #665).
func TestTSGenSQLitePagedSortedAndCodecQueries(t *testing.T) {
	out, err := Generate(sqliteQueriesTSFixture(), Options{
		SchemaName: "report-db",
		SQLite:     true,
	})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	dir := t.TempDir()
	if err := WriteTypes(out, dir); err != nil {
		t.Fatalf("tsgen.WriteTypes: %v", err)
	}
	pgBytes, err := os.ReadFile(filepath.Join(dir, "orm.ts"))
	if err != nil {
		t.Fatalf("read orm.ts: %v", err)
	}
	pgSrc := string(pgBytes)
	for _, want := range []string{
		"export interface ReportQueryPageKey",
		"readonly id: number;",
		"readonly amount?: number;",
		"readonly title?: string;",
		"point: true",
		"interval: true",
		"options: {",
	} {
		if !strings.Contains(pgSrc, want) {
			t.Errorf("orm.ts missing %q", want)
		}
	}

	sqBytes, err := os.ReadFile(filepath.Join(dir, "orm-sqlite.ts"))
	if err != nil {
		t.Fatalf("read orm-sqlite.ts: %v", err)
	}
	sqSrc := string(sqBytes)
	for _, want := range []string{
		"queries: reportDbQueries",
		"dialect: 'sqlite'",
		"?1",
		"options: {",
		"point: true",
		"interval: true",
	} {
		if !strings.Contains(sqSrc, want) {
			t.Errorf("orm-sqlite.ts missing %q", want)
		}
	}
}
