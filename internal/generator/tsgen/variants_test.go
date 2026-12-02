package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
)

// variantCheck is the file tsc checks fixture-variant-field-db's package
// against, and bun runs (D149): a step's result is typed as the union of
// its members; validateStep holds it to the member its kind names, its
// errors under result, "variant" while the kind names none and "type" for
// a value that is no object; and parseStepFromJSON reads the member the
// kind names, though a review result that also holds passed reads as a
// VerifyResult by its shape.
const variantCheck = `import type { Step, StepResult } from './types';
import { StepKind, Verdict } from './types';
import { parseStepFromJSON, validateStep } from './validators';

const result: StepResult = { verdict: Verdict.Approved };
export const typed: Step = { title: 't', kind: StepKind.Review, result };

function fail(message: string): never {
  throw new Error(message);
}

function rules(value: unknown): string {
  const checked = validateStep(value as Step);
  return checked === true ? '' : JSON.stringify(checked);
}

if (rules({ title: 't', kind: 'verify', result: { passed: true } }) !== '') fail('a verify result is refused');
if (rules({ title: 't', kind: 'note' }) !== '') fail('a note with no result is refused');
if (!rules({ title: 't', kind: 'note', result: { passed: true } }).includes('"variant"')) fail('a note with a result passes');
if (!rules({ title: 't', kind: 'review', result: { passed: true } }).includes('"verdict"')) fail('a review result without its verdict passes');
if (!rules({ title: 't', kind: 'verify', result: 5 }).includes('"type"')) fail('a result that is no object passes');

const review = parseStepFromJSON({ title: 't', kind: 'review', result: { verdict: 'approved', passed: true } });
if (!review.result || !('verdict' in review.result)) fail('the review result is not read as a ReviewResult');
console.log('variant checks passed');
`

// TestVariantFieldPackages generates fixture-variant-field-db's package and
// fixture-variant-field-api's, which names the database's union in its
// views, type-checks both, the database's against variantCheck, and runs
// variantCheck with bun.
func TestVariantFieldPackages(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the variant field's packages in -short mode")
	}
	load := func(service string) *ir.Schema {
		t.Helper()
		schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		return schema
	}
	db := load("fixture-variant-field-db")
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{
		{name: "fixture-variant-field-db", schema: db, extra: map[string]string{"variant.check.ts": variantCheck}},
		{name: "fixture-variant-field-api", schema: load("fixture-variant-field-api"), deps: map[string]*ir.Schema{"fixture-variant-field-db": db}},
	})
	run := exec.Command(bunPath, "run", "variant.check.ts")
	run.Dir = filepath.Join(typesRoot, "fixture-variant-field-db")
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("variant.check.ts: %v\n%s", err, out)
	}
}

// variantORMCases are the cases variants.test.ts runs on each dialect, by name
// without the dialect's suffix.
var variantORMCases = []string{
	"steps round-trip verify, review, and note variant arms",
	"a note with a result is refused by validation and by ck_step_result",
}

// TestVariantFieldORMOnSQLiteAndPostgres generates fixture-variant-field-db's
// TypeScript package with both Postgres and SQLite repositories and runs
// testdata/orm/variants.test.ts with bun on bun:sqlite (always) and on
// Postgres when SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is set.
func TestVariantFieldORMOnSQLiteAndPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the variant ORM end-to-end check in -short mode")
	}
	const fixture = "fixture-variant-field-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: fixture}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("plan %s on SQLite: %v", fixture, err)
	}
	sqliteSQL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"create.sql":        createSQLOf(t, schema, fixture),
		"create.sqlite.sql": sqliteSQL,
	}
	for _, name := range []string{"harness.ts", "variants.test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{
		name:   fixture,
		schema: schema,
		sqlite: true,
	}})
	dir := filepath.Join(typesRoot, fixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, "variants.junit.xml")
	run := exec.Command(bunPath, "test", "./variants.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the variant ORM end-to-end test failed: %v\n%s", err, out)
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
		delete(cases, "(unnamed)")
	}
	for _, dialect := range []string{"bun:sqlite", "Postgres"} {
		for _, name := range variantORMCases {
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
	if want := 2 * len(variantORMCases); len(cases) != want {
		t.Fatalf("bun ran %d cases of variants.test.ts, and the test names %d:\n%s", len(cases), want, junit)
	}
	if !postgres {
		t.Logf("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is not set: the cases ran on bun:sqlite alone")
	}
	t.Logf("bun ran the variant ORM end-to-end test:\n%s", out)
}
