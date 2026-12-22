package sqlmigrate

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestRichTypeColumns: a RichText field (#1348) is a JSON column in each
// dialect, one the planner adds and drops as it does any other, and a
// @block class and its references make no table, column or foreign key.
func TestRichTypeColumns(t *testing.T) {
	const service = "fixture-rich-type-db"
	for dialect, want := range map[Dialect]struct{ created, added string }{
		Postgres: {"body JSONB NOT NULL", "ADD COLUMN summary JSONB"},
		SQLite:   {"\"body\" TEXT NOT NULL", "ADD COLUMN \"summary\" TEXT"},
	} {
		t.Run(string(dialect), func(t *testing.T) {
			build := func(edit func(*ir.Schema)) *Model {
				t.Helper()
				schema, err := loader.LoadService(filepath.Join(sqlgenFixtures, service))
				if err != nil {
					t.Fatal(err)
				}
				edit(schema)
				model, err := BuildModel(schema, sqlgen.Options{SchemaName: service}, dialect)
				if err != nil {
					t.Fatal(err)
				}
				return model
			}
			whole := build(func(*ir.Schema) {})
			create, err := CreateSQL(whole)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(create, want.created) {
				t.Errorf("the create SQL misses %q:\n%s", want.created, create)
			}
			for _, none := range []string{"invoice_card", "panel", "REFERENCES invoice", "REFERENCES \"invoice\""} {
				if strings.Contains(create, none) {
					t.Errorf("the create SQL has %q, and a block is no table:\n%s", none, create)
				}
			}
			without := build(func(schema *ir.Schema) {
				memo := schema.Types["Memo"]
				memo.Fields = slices.DeleteFunc(memo.Fields, func(f *ir.FieldDef) bool { return f.Name == "summary" })
			})
			plan, err := Diff(without, whole, Options{})
			if err != nil {
				t.Fatal(err)
			}
			var statements []string
			for _, step := range plan.Steps {
				statements = append(statements, step.Statements...)
			}
			if len(statements) != 1 || !strings.Contains(statements[0], want.added) {
				t.Errorf("adding the column is planned as %q, want one statement with %q", statements, want.added)
			}
		})
	}
}
