package sqlmigrate

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/loader"
)

// TestPvCoreRevisionsColumns: a table whose Revisions was made before a
// revision had a name, editors or an end (#1360) gains those columns, each
// one a null in the rows it has, and nothing else of it changes.
func TestPvCoreRevisionsColumns(t *testing.T) {
	const service, table = "fixture-pv-core-db", "memo_revisions_revisions"
	added := []string{"updated_at", "editors", "name", "named_by", "named_at", "closed", "restored_from"}
	for _, dialect := range []Dialect{Postgres, SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			build := func() *Model {
				t.Helper()
				schema, err := loader.LoadService(filepath.Join(sqlgenFixtures, service))
				if err != nil {
					t.Fatal(err)
				}
				model, err := BuildModel(schema, sqlgen.Options{SchemaName: service}, dialect)
				if err != nil {
					t.Fatal(err)
				}
				return model
			}
			before, after := build(), build()
			dropped := 0
			for _, at := range before.Tables {
				if at.Name == table {
					had := len(at.Columns)
					at.Columns = slices.DeleteFunc(at.Columns, func(c *Column) bool { return slices.Contains(added, c.Name) })
					dropped = had - len(at.Columns)
				}
			}
			if dropped != len(added) {
				t.Fatalf("%s has %d of the columns %v", table, dropped, added)
			}
			plan, err := Diff(before, after, Options{})
			if err != nil {
				t.Fatal(err)
			}
			var statements []string
			for _, step := range plan.Steps {
				statements = append(statements, step.Statements...)
			}
			if len(statements) != len(added) {
				t.Fatalf("the plan is %q, want one statement for each of %v", statements, added)
			}
			for _, statement := range statements {
				if !strings.Contains(statement, "ADD COLUMN") || strings.Contains(statement, "NOT NULL") {
					t.Errorf("the plan has %q, want a column added that takes a null", statement)
				}
			}
			if hazards := plan.Hazards(); len(hazards) != 0 {
				t.Errorf("the plan has hazards: %+v", hazards)
			}
		})
	}
}
