package sqlmigrate

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestAMergeKeepsTheSameRowsWhicheverIndexComesFirst: two unique indexes hold
// deleted rows too. A live row that one of them refuses for good takes no
// deleted row out for the other, whichever of the two the schema names first.
func TestAMergeKeepsTheSameRowsWhicheverIndexComesFirst(t *testing.T) {
	once := func(fields ...string) ir.IndexDef {
		return ir.IndexDef{Keys: ir.IndexKeys(fields...), Unique: true, IncludeDeleted: true}
	}
	person, token := once("label", "subscriber"), once("label", "token")
	id := func(n int) string { return fmt.Sprintf("a0000000-0000-4000-8000-%012d", n) }
	row := func(n, label int, subscriber, token, deleted string) string {
		return fmt.Sprintf("('%s', '%s', '%s', '%s', %s)", id(n), id(label), subscriber, token, deleted)
	}
	for _, dialect := range []Dialect{Postgres, SQLite} {
		for order, indexes := range map[string][]ir.IndexDef{"person first": {person, token}, "token first": {token, person}} {
			t.Run(string(dialect)+" "+order, func(t *testing.T) {
				schema, err := loader.LoadService(filepath.Join(sqlgenFixtures, "fixture-merge-db"))
				if err != nil {
					t.Fatal(err)
				}
				// SQLite has no index that holds two nulls for one value.
				delete(schema.Types, "LabelSlot")
				followed := typeNamed(schema, "Subscription")
				followed.Fields = append(followed.Fields, &ir.FieldDef{Name: "token", TypeRef: stringRef, Required: true})
				followed.Indexes = indexes
				model, err := BuildModel(schema, sqlgen.Options{SchemaName: "fixture-merge-db"}, dialect)
				if err != nil {
					t.Fatal(err)
				}
				create, err := CreateSQL(model)
				if err != nil {
					t.Fatal(err)
				}
				tables, err := sqlutil.TablesOf(schema, nil)
				if err != nil {
					t.Fatal(err)
				}
				planOf := sqlutil.MergePlanOf
				if dialect == SQLite {
					planOf = sqlutil.SQLiteMergePlanOf
				}
				plan, err := planOf(schema, tables, "Label")
				if err != nil {
					t.Fatal(err)
				}
				// Label 1 goes into label 2. The first subscription meets a
				// deleted one of its person, and a live one of its token.
				script := []string{
					fmt.Sprintf("INSERT INTO label (id, name) VALUES ('%s', 'rest'), ('%s', 'api')", id(1), id(2)),
					"INSERT INTO subscription (id, label_id, subscriber, token, deleted_at) VALUES " + strings.Join([]string{
						row(3, 1, "ada", "one", "NULL"), row(4, 2, "ada", "two", "'2026-01-01T00:00:00.000Z'"), row(5, 2, "ben", "one", "NULL"),
						row(6, 1, "eve", "six", "NULL"),
					}, ", "),
				}
				values := strings.NewReplacer("$1", "'"+id(1)+"'", "$2", "'"+id(2)+"'", "$3", "NULL", "?1", "'"+id(1)+"'", "?2", "'"+id(2)+"'", "?3", "NULL")
				for _, step := range plan.Steps {
					if step.Source == "Subscription" {
						for _, statement := range append(step.Collisions, step.Repoint) {
							script = append(script, values.Replace(statement.SQL))
						}
					}
				}
				script = append(script, "SELECT subscriber, token, CASE WHEN deleted_at IS NULL THEN 'live' ELSE 'deleted' END FROM subscription ORDER BY 1;")
				if got, want := plBuildScripts(t, dialect, create, []string{strings.Join(script, ";\n")})[0], "ada|two|deleted\nben|one|live\neve|six|live"; got != want {
					t.Errorf("after the merge label 2 has\n%s\nwant\n%s", got, want)
				}
			})
		}
	}
}
