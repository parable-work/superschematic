package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

const vectorsFixture = "fixture-vectors-db"

// vectorsSQLiteCases are the cases vectors_sqlite.test.ts runs.
var vectorsSQLiteCases = []string{
	"a vector reads and writes as its numbers, held as its JSON text, and nearest finds the neighbours by each metric",
	"the cosine distance from a vector of zeros is NaN, which orders last",
	"a @halfvec vector and list of vectors are JSON text at full precision, and nearest orders by them",
	"a table @table and @column name, with a sealed note beside its vector: nearest orders by the renamed column and opens each note",
}

// TestVectorsEndToEndOnSQLite generates fixture-vectors-db's TypeScript
// package with its ./orm/sqlite entry, writes the database's SQLite
// create.sql beside it and runs testdata/orm/vectors_sqlite.test.ts with
// bun over openSqlite (#662): vectors and lists of them write and read back
// through the repositories as their JSON text, and nearest orders the rows
// by each metric, as pgvector does. It needs no database server.
func TestVectorsEndToEndOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated repositories' SQLite vectors end-to-end check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, vectorsFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", vectorsFixture, err)
	}
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: vectorsFixture}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("build %s's SQLite model: %v", vectorsFixture, err)
	}
	sqliteDDL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("write %s's SQLite create.sql: %v", vectorsFixture, err)
	}
	files := map[string]string{"create.sqlite.sql": sqliteDDL}
	for _, name := range []string{"harness.ts", "vectors_sqlite.test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{
		name:     vectorsFixture,
		schema:   schema,
		registry: reg,
		sqlite:   true,
	}})
	dir := filepath.Join(typesRoot, vectorsFixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, "vectors-sqlite.junit.xml")
	run := exec.Command(bunPath, "test", "./vectors_sqlite.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the SQLite vectors end-to-end test failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range vectorsSQLiteCases {
		tc, ok := cases[name]
		switch {
		case !ok:
			t.Errorf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil || tc.Skipped != nil:
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(vectorsSQLiteCases) {
		t.Errorf("bun ran %d cases of vectors_sqlite.test.ts, and the test names %d:\n%s", len(cases), len(vectorsSQLiteCases), junit)
	}
}
