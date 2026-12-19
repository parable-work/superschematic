package sqlutil_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	. "github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestOrderedTablesCarryTheirOwnOrder holds the order a page with no sort
// reads a table that composes Ordered in (#1316) to the handler's
// ordered_sort: what within holds, then the position, the key last. A
// sheet's foreign key orders its rows though no sort takes a relation; a
// lane, text, compares bytewise whatever its column's collation, as text
// under "C" on Postgres and under BINARY on SQLite; a term over a column
// that may be null orders its nulls last; a table ordered as a whole has
// the position alone; and a table that composes no Ordered has none.
func TestOrderedTablesCarryTheirOwnOrder(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-ordered-db"), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	byType := map[string]*TableModel{}
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	for _, tc := range []struct {
		table    string
		order    []OrderTerm
		postgres []OrderTermSQL
		sqlite   []OrderTermSQL
		orderBy  string
	}{
		{
			table: "Row",
			order: []OrderTerm{{Column: "sheet_id"}, {Column: "rank"}},
			postgres: []OrderTermSQL{
				{SQL: `"row".sheet_id`, PageKey: "page_key.sheet_id"},
				{SQL: `"row".rank`, PageKey: "page_key.rank", Nulls: true},
			},
			sqlite: []OrderTermSQL{
				{SQL: `"row".sheet_id`, PageKey: "page_key.sheet_id"},
				{SQL: `"row".rank`, PageKey: "page_key.rank", Nulls: true},
			},
			orderBy: `"row".sheet_id ASC, "row".rank ASC NULLS LAST, "row".id ASC`,
		},
		{
			table: "Task",
			order: []OrderTerm{{Column: "lane", Bytewise: true}, {Column: "rank"}},
			postgres: []OrderTermSQL{
				{SQL: `((task.lane)::text COLLATE "C")`, PageKey: `((page_key.lane)::text COLLATE "C")`, Nulls: true},
				{SQL: "task.rank", PageKey: "page_key.rank", Nulls: true},
			},
			sqlite: []OrderTermSQL{
				{SQL: "(task.lane COLLATE BINARY)", PageKey: "(page_key.lane COLLATE BINARY)", Nulls: true},
				{SQL: "task.rank", PageKey: "page_key.rank", Nulls: true},
			},
			orderBy: `((task.lane)::text COLLATE "C") ASC NULLS LAST, task.rank ASC NULLS LAST, task.id ASC`,
		},
		{
			table:    "View",
			order:    []OrderTerm{{Column: "rank"}},
			postgres: []OrderTermSQL{{SQL: `"view".rank`, PageKey: "page_key.rank", Nulls: true}},
			sqlite:   []OrderTermSQL{{SQL: `"view".rank`, PageKey: "page_key.rank", Nulls: true}},
			orderBy:  `"view".rank ASC NULLS LAST, "view".id ASC`,
		},
		{table: "Sheet"},
	} {
		table := byType[tc.table]
		if table == nil {
			t.Fatalf("the fixture has no table of %s", tc.table)
		}
		if !reflect.DeepEqual(table.TableOrder, tc.order) {
			t.Errorf("%s's order = %+v, want %+v", tc.table, table.TableOrder, tc.order)
		}
		postgres := table.TableOrderSQL()
		if !reflect.DeepEqual(postgres, tc.postgres) {
			t.Errorf("%s's order on Postgres = %+v, want %+v", tc.table, postgres, tc.postgres)
		}
		if got := table.SQLiteTableOrderSQL(); !reflect.DeepEqual(got, tc.sqlite) {
			t.Errorf("%s's order on SQLite = %+v, want %+v", tc.table, got, tc.sqlite)
		}
		if got := table.TableOrderBy(postgres); got != tc.orderBy {
			t.Errorf("%s's ORDER BY = %q, want %q", tc.table, got, tc.orderBy)
		}
	}
}
