package sqlmigrate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// writeVersion7Case writes a case whose table fills made_id with the default
// of an AutoGenerate<Identity.UUID, { version: 7 }> column, and holds it to
// what a version 7 UUID is: the digits' places, the version and the
// variant, and the milliseconds of its row in the first twelve digits.
func writeVersion7Case(t *testing.T, dir, create string) {
	t.Helper()
	at := filepath.Join(dir, "version7")
	writeFile(t, filepath.Join(at, "create.sql"), []byte(create))
	writeFile(t, filepath.Join(at, "drop.sql"), []byte("DROP TABLE made;\n"))
	row := func(name string, ok bool, values map[string]*string) map[string]any {
		return map[string]any{"name": name, "values": values, "ok": ok}
	}
	writeJSON(t, filepath.Join(at, "rows.json"), map[string]any{
		"table": "made", "casts": map[string]string{"made_id": "UUID", "note": "TEXT"}, "constraint": "ck_made_id",
		"insert": map[string]string{},
		"rows": []map[string]any{
			row("the database makes the id", true, map[string]*string{"note": text("a")}),
			row("and another", true, map[string]*string{"note": text("b")}),
			row("a random id is none", false, map[string]*string{"made_id": text("7d9f2c1a-0b3e-4f55-8c1d-2e3f4a5b6c7d")}),
		},
	})
}

func TestVersion7UUIDsOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to make ids on Postgres")
	}
	cases := t.TempDir()
	// The default and the check each read the clock.
	writeVersion7Case(t, cases, `CREATE TABLE made (
  id UUID,
  made_id UUID NOT NULL PRIMARY KEY DEFAULT `+sqlutil.PostgresNewUUIDv7+`,
  note TEXT,
  CONSTRAINT ck_made_id CHECK (
    made_id::text ~ '^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'
    AND abs(('x' || lpad(replace(left(made_id::text, 13), '-', ''), 16, '0'))::bit(64)::bigint - extract(epoch FROM clock_timestamp()) * 1000) < 1000
  )
);
`)
	runRows(t, "pgconverge", "PGCONVERGE_DATABASE_URL="+dsn, "PGCONVERGE_ROWS="+cases)
}

func TestVersion7UUIDsOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: builds the SQLite checks")
	}
	cases := t.TempDir()
	// A check cannot read the clock on SQLite, so the row keeps its time.
	digits := func(n int) string { return strings.Repeat("[0-9a-f]", n) }
	writeVersion7Case(t, cases, `CREATE TABLE made (
  id TEXT,
  made_id TEXT NOT NULL PRIMARY KEY DEFAULT `+sqlutil.SQLiteNewUUIDv7+`,
  note TEXT,
  made_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
  CONSTRAINT ck_made_id CHECK (
    made_id GLOB '`+digits(8)+"-"+digits(4)+"-7"+digits(3)+"-[89ab]"+digits(3)+"-"+digits(12)+`'
    AND replace(substr(made_id, 1, 13), '-', '') = printf('%012x', CAST(strftime('%s', made_at) AS INTEGER) * 1000 + CAST(substr(made_at, 21, 3) AS INTEGER))
  )
);
`)
	runRows(t, "sqliteconverge", "CGO_ENABLED=0", "SQLITECONVERGE_ROWS="+cases)
}

// TestVersion7Plan: a table's ids become version 7, or random again, with
// one step on Postgres that sets the column's default. The rows it has
// keep their ids. The model names no other difference.
func TestVersion7Plan(t *testing.T) {
	version := func(version int, dialect Dialect) *Model {
		t.Helper()
		schema := planCase{base: checksFixture}.load(t, func(s *ir.Schema) {
			for _, field := range s.Types["Grant"].Fields {
				if field.Name == "id" {
					field.UUIDVersion = version
				}
			}
		})
		model, err := BuildModel(schema, sqlgen.Options{SchemaName: "fixture-checks-db"}, dialect)
		if err != nil {
			t.Fatal(err)
		}
		return model
	}
	for _, change := range [][2]int{{0, 7}, {7, 0}} {
		plan, err := Diff(version(change[0], Postgres), version(change[1], Postgres), Options{})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Steps) != 1 || len(plan.Steps[0].Hazards) != 0 || !strings.Contains(strings.Join(plan.Steps[0].Statements, "\n"), "ALTER COLUMN id SET DEFAULT") {
			t.Errorf("from version %d to %d the plan is %+v", change[0], change[1], plan.Steps)
		}
	}
}
