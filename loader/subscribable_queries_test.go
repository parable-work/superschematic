package loader

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestDatabaseQueryTables reads the tables a database's queries.lock
// records for its queries (#696): the sibling DB service's file, read when
// the API declares a subscribable operation and the database a query, and
// nothing when either is missing or the file is absent, unreadable or of
// another version, so verification falls back to the query's SQL.
func TestDatabaseQueryTables(t *testing.T) {
	root := t.TempDir()
	apiPath := filepath.Join(root, "shop-api")
	dbPath := filepath.Join(root, "shop-db")
	for _, dir := range []string{apiPath, dbPath} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeLock := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dbPath, "queries.lock"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	api := ir.NewSchema("shop-api", ir.SchemaKindAPI)
	api.Dependencies = []ir.ServiceRef{{Name: "shop-db", Kind: ir.SchemaKindDB}}
	api.OperationSets = []*ir.OperationSet{{
		Name: "Reports",
		Operations: []*ir.FieldDef{{
			Name:         "categoryTotals",
			HTTPMethod:   "GET",
			RestPath:     "reports/categories",
			Subscribable: &ir.SubscribableConfig{},
		}},
	}}
	db := ir.NewSchema("shop-db", ir.SchemaKindDB)
	db.Types["CategoryTotalsQuery"] = &ir.TypeDef{
		Name:  "CategoryTotalsQuery",
		Role:  ir.RoleQuery,
		Query: &ir.QueryDef{Name: "categoryTotals"},
	}

	const lock = `{
  "version": 1,
  "queries": [
    {"name": "categoryTotals", "tables": ["order_line", "product"]},
    {"name": "noTables", "tables": []},
    {"name": "", "tables": ["orphan"]}
  ]
}`
	writeLock(lock)
	want := map[string][]string{"categoryTotals": {"order_line", "product"}}
	if got := databaseQueryTables(apiPath, api, db); !reflect.DeepEqual(got, want) {
		t.Fatalf("databaseQueryTables = %v, want %v", got, want)
	}

	// Nothing to read for: no database, a database without queries, an
	// API without a subscribable operation.
	if got := databaseQueryTables(apiPath, api, nil); got != nil {
		t.Errorf("with no database = %v, want nil", got)
	}
	if got := databaseQueryTables(apiPath, api, ir.NewSchema("shop-db", ir.SchemaKindDB)); got != nil {
		t.Errorf("with a database of no queries = %v, want nil", got)
	}
	plain := ir.NewSchema("shop-api", ir.SchemaKindAPI)
	plain.Dependencies = api.Dependencies
	plain.OperationSets = []*ir.OperationSet{{Name: "Reports", Operations: []*ir.FieldDef{{Name: "categoryTotals", HTTPMethod: "GET"}}}}
	if got := databaseQueryTables(apiPath, plain, db); got != nil {
		t.Errorf("with no subscribable operation = %v, want nil", got)
	}
	// An API whose database is ambiguous names no sibling to read.
	twoDBs := ir.NewSchema("shop-api", ir.SchemaKindAPI)
	twoDBs.Dependencies = []ir.ServiceRef{{Name: "shop-db", Kind: ir.SchemaKindDB}, {Name: "other-db", Kind: ir.SchemaKindDB}}
	twoDBs.OperationSets = api.OperationSets
	if got := databaseQueryTables(apiPath, twoDBs, db); got != nil {
		t.Errorf("with two databases = %v, want nil", got)
	}

	// A lock that is not version 1, or not JSON, or absent, records nothing.
	for name, body := range map[string]string{
		"version 2": `{"version": 2, "queries": [{"name": "categoryTotals", "tables": ["product"]}]}`,
		"not JSON":  `queries`,
		"no tables": `{"version": 1, "queries": [{"name": "categoryTotals", "tables": []}]}`,
	} {
		writeLock(body)
		if got := databaseQueryTables(apiPath, api, db); got != nil {
			t.Errorf("%s: databaseQueryTables = %v, want nil", name, got)
		}
	}
	if err := os.Remove(filepath.Join(dbPath, "queries.lock")); err != nil {
		t.Fatal(err)
	}
	if got := databaseQueryTables(apiPath, api, db); got != nil {
		t.Errorf("with no queries.lock = %v, want nil", got)
	}
}
