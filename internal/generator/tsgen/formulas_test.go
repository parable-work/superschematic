package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// formulasServerFixture is the DB service whose Line composes Formulas
// (#1314): subtotal, total and halved give their source, total reading
// subtotal, and discount names its function.
const formulasServerFixture = "fixture-formulas-db"

// formulasServerCheck is the file tsc checks the fixture's repositories
// against: each dialect's createOrm takes the evaluator and who settles
// among its options, and a formula field of a row is its value or null.
const formulasServerCheck = `import type { OrmPool } from '@superschematic/http-runtime/postgres';
import type { SqlDatabase } from '@superschematic/http-runtime/d1';
import type { FormulaRunner } from '@superschematic/http-runtime/formulas';
import { createOrm, type FixtureFormulasDbOrm, type LineRow } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';

export const onPostgres = (pool: OrmPool, formulas: FormulaRunner): FixtureFormulasDbOrm =>
  createOrm(pool, { formulas, formulasCaller: { subject: 'lines/Formulas' } });
export const onSqlite = (db: SqlDatabase, formulas: FormulaRunner): FixtureFormulasDbOrm => createSqliteOrm(db, { formulas });
export const total = (row: LineRow): number | null => row.total;
`

// formulasServerCases are the cases formulas.test.ts runs on each dialect,
// by name without the dialect's suffix.
var formulasServerCases = []string{
	"a create answers with the values its sources compute, total from the subtotal computed before it, and leaves the named function's field stale",
	"an update answers with the values computed again, and one that moves no input calls no source",
	"a source that throws records the field's error and the write stands, the other fields computed",
	"repositories opened with no evaluator leave the row stale, and the next write through ones with it settles the row",
	"a write and its settle are one transaction's: a rollback leaves neither",
	"recompute gives an overridden field back, and the operation's own unit computes it",
}

// TestFormulasServerRepositoriesSettleSources holds the generated
// repositories to the HTTP runtime's settling of a formula's source
// (#1314). It loads fixture-formulas-db through the TypeScript reader,
// generates its TypeScript package with the core's registry and both
// dialects' repositories, type-checks it against formulasServerCheck, and
// runs testdata/orm/formulas.test.ts in it with bun on each dialect, the
// evaluator the one this checkout's runtime/formulas/typescript builds:
// on bun:sqlite over the SQLite create.sql D27 plans, and on Postgres over
// the generated create.sql in a schema of its own at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL. On both a settle is the write's
// transaction's, which a rollback undoes with the write. Every case must
// pass on bun:sqlite, and on Postgres when the database is set; it skips
// without bun unless SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must
// run.
func TestFormulasServerRepositoriesSettleSources(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated repositories' end-to-end check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, formulasServerFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", formulasServerFixture, err)
	}
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: formulasServerFixture}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("plan %s on SQLite: %v", formulasServerFixture, err)
	}
	sqliteSQL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"create.sql":        createSQLOf(t, schema, formulasServerFixture),
		"create.sqlite.sql": sqliteSQL,
	}
	for _, name := range []string{"harness.ts", "formulas.test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{
		name:     formulasServerFixture,
		schema:   schema,
		registry: reg,
		sqlite:   true,
		extra:    map[string]string{"formulas.check.ts": formulasServerCheck},
	}})
	// The types package depends on no evaluator: a server's package does
	// (#1314). The test reads this checkout's by its path, built as every
	// test builds a package of the checkout.
	evaluator := testpaths.Local(t).FormulasTypeScript
	testpaths.BuildTypeScriptPackage(t, bunPath, evaluator)
	files["formulas.evaluator.ts"] = "export { openFormulaEvaluator } from " + strconv.Quote(filepath.ToSlash(filepath.Join(evaluator, "dist", "node.js"))) + ";\n"
	dir := filepath.Join(typesRoot, formulasServerFixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, "formulas.junit.xml")
	run := exec.Command(bunPath, "test", "./formulas.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the end-to-end test failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	postgres := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != ""
	if !postgres {
		// Bun records skipped beforeAll/afterAll hooks as unnamed cases.
		delete(cases, "(unnamed)")
	}
	for _, dialect := range []string{"bun:sqlite", "Postgres"} {
		for _, name := range formulasServerCases {
			name += ", on " + dialect
			tc, ok := cases[name]
			switch {
			case !ok:
				t.Fatalf("bun did not run %q:\n%s", name, junit)
			case tc.Failure != nil:
				t.Fatalf("%q failed:\n%s", name, junit)
			case tc.Skipped != nil && (dialect != "Postgres" || postgres):
				t.Fatalf("%q was skipped:\n%s", name, junit)
			}
		}
	}
	if want := 2 * len(formulasServerCases); len(cases) != want {
		t.Fatalf("bun ran %d cases of formulas.test.ts, and the test names %d:\n%s", len(cases), want, junit)
	}
	if !postgres {
		t.Logf("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is not set: the cases ran on bun:sqlite alone")
	}
	t.Logf("bun ran the end-to-end test:\n%s", out)
}
