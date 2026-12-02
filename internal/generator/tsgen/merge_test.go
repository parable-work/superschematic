package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// mergeFixture is the DB service whose Label and Customer implement
// Mergeable (D147), with the tables that reference them.
const (
	mergeFixture       = "fixture-merge-db"
	mergeSQLiteFixture = "fixture-merge-sqlite-db"
)

// mergeCheck is the file tsc checks the fixture's repositories against: a
// table that implements Mergeable has mergeInto, which takes the two keys
// and answers the rows it repointed and deleted by table, and a table that
// does not has none.
const mergeCheck = `import type { MergeResult } from '@superschematic/http-runtime/postgres';
import type { FixtureMergeDbOrm, LabelRow } from './orm';
import { labelTable, documentTable } from './orm';

export async function fold(orm: FixtureMergeDbOrm, from: LabelRow['id'], into: LabelRow['id']): Promise<MergeResult> {
  const result = await orm.label.mergeInto({ from, into });
  const repointed: number | undefined = result.repointed.DocumentLabel;
  return repointed === undefined ? result : orm.customer.mergeInto({ from, into });
}

// @ts-expect-error A table that does not implement Mergeable has no mergeInto.
export const none = (orm: FixtureMergeDbOrm) => orm.document.mergeInto;
export const steps: readonly string[] = labelTable.merge!.steps.map(step => step.source + '.' + step.field);
export const plain: undefined = documentTable.merge as undefined;
`

// mergeCases are the cases merge.test.ts runs on Postgres, by name without
// the dialect's suffix.
var mergeCases = []string{
	"a merge repoints every relation that references the row and deletes it softly",
	"a row a unique index would refuse is deleted, and the rest repointed",
	"on a soft-deletable table the refused row is stamped deleted where the index holds live rows alone",
	"a unique index over an expression that reads the relation's column finds its collisions",
	"a table that deletes for good loses the row merged away, through the core",
	"a merge of a row into itself, of a row that is gone, and into a row that references it is refused and writes nothing",
	"a merge in a transaction rolls back with it",
	"a @manyToMany's join table has its pairs repointed, and one that would repeat deleted",
	"two relations of one table, a partial index and an index that holds nulls alike each find their collisions",
	"a merge that stamps a row deleted needs an acting user before it writes, and one that stamps none does not",
	"two merges of one pair at once: one folds, and the other finds its row gone",
}

// TestMergeIntoOnPostgres holds the merge the generator writes into a
// Mergeable table's definition to the HTTP runtime's mergeInto (D147). It
// loads fixture-merge-db through the TypeScript reader, generates its
// TypeScript package with the core's registry, type-checks it against
// mergeCheck, and runs testdata/orm/merge.test.ts in it with bun over the
// generated create.sql in a schema of its own at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL. Every case must pass when the
// database is set; without it the package is still generated and
// type-checked. It skips without bun unless SUPERSCHEMATIC_REQUIRE_TS_CHECKS
// says the gate must run.
func TestMergeIntoOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated repositories' merge end-to-end check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, mergeFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", mergeFixture, err)
	}
	files := map[string]string{"create.sql": createSQLOf(t, schema, mergeFixture)}
	for _, name := range []string{"harness.ts", "merge.test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{
		name:     mergeFixture,
		schema:   schema,
		registry: reg,
		extra:    map[string]string{"merge.check.ts": mergeCheck},
	}})
	dir := filepath.Join(typesRoot, mergeFixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, "merge.junit.xml")
	run := exec.Command(bunPath, "test", "./merge.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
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
	for _, name := range mergeCases {
		name += ", on Postgres"
		tc, ok := cases[name]
		switch {
		case !ok:
			t.Fatalf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil:
			t.Fatalf("%q failed:\n%s", name, junit)
		case tc.Skipped != nil && postgres:
			t.Fatalf("%q was skipped:\n%s", name, junit)
		}
	}
	if len(cases) != len(mergeCases) {
		t.Fatalf("bun ran %d cases of merge.test.ts, and the test names %d:\n%s", len(cases), len(mergeCases), junit)
	}
	if !postgres {
		t.Logf("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is not set: the cases were skipped")
	}
}

const mergeSQLiteCheck = `import type { MergeResult, SqlDatabase } from '@superschematic/http-runtime/d1';
import type { LabelRow } from './orm';
import { createOrm, labelTable, customerTable, documentTable } from './orm-sqlite';

export async function fold(db: SqlDatabase, from: LabelRow['id'], into: LabelRow['id']): Promise<MergeResult> {
  const orm = createOrm(db);
  const result = await orm.label.mergeInto({ from, into });
  const repointed: number | undefined = result.repointed.DocumentLabel;
  return repointed === undefined ? result : orm.customer.mergeInto({ from, into });
}

export const labelSteps: readonly string[] = labelTable.merge!.steps.map(step => step.source + '.' + step.field);
export const customerSteps: readonly string[] = customerTable.merge!.steps.map(step => step.source + '.' + step.field);
export const plain: undefined = documentTable.merge as undefined;
`

var mergeSQLiteCases = []string{
	"a merge repoints every relation that references the row and deletes it softly, on SQLite",
	"a row a unique index would refuse is deleted, and the rest repointed, on SQLite",
	"on a soft-deletable table the refused row is stamped deleted where the index holds live rows alone, on SQLite",
	"a unique index over an expression that reads the relation's column finds its collisions, on SQLite",
	"a table that deletes for good loses the row merged away, through the core, on SQLite",
	"a merge of a row into itself, of a row that is gone, and into a row that references it is refused and writes nothing, on SQLite",
	"a merge in a transaction rolls back with it, on SQLite",
	"a @manyToMany's join table has its pairs repointed, and one that would repeat deleted, on SQLite",
	"two relations of one table each find their collisions, on SQLite",
	"a merge that stamps a row deleted needs an acting user before it writes, and one that stamps none does not, on SQLite",
	"two merges of one pair at once: one folds, and the other finds its row gone, on SQLite",
	"on D1 (no interactive transactions) mergeInto is refused before writing anything",
}

// TestMergeIntoOnSQLite holds the SQLite merge plan written into orm-sqlite.ts
// to the HTTP runtime's mergeInto on bun:sqlite (D147, D182, #611), and checks
// that D1 refuses mergeInto cleanly.
func TestMergeIntoOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated repositories' SQLite merge end-to-end check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, mergeSQLiteFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", mergeSQLiteFixture, err)
	}
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: mergeSQLiteFixture}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("build %s's SQLite model: %v", mergeSQLiteFixture, err)
	}
	sqliteDDL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("write %s's SQLite create.sql: %v", mergeSQLiteFixture, err)
	}
	files := map[string]string{"create.sqlite.sql": sqliteDDL}
	for _, name := range []string{"harness.ts", "merge_sqlite.test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{
		name:     mergeSQLiteFixture,
		schema:   schema,
		registry: reg,
		sqlite:   true,
		extra:    map[string]string{"merge-sqlite.check.ts": mergeSQLiteCheck},
	}})
	dir := filepath.Join(typesRoot, mergeSQLiteFixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, "merge-sqlite.junit.xml")
	run := exec.Command(bunPath, "test", "./merge_sqlite.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the SQLite merge end-to-end test failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range mergeSQLiteCases {
		tc, ok := cases[name]
		switch {
		case !ok:
			t.Fatalf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil || tc.Skipped != nil:
			t.Fatalf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(mergeSQLiteCases) {
		t.Fatalf("bun ran %d cases of merge_sqlite.test.ts, and the test names %d:\n%s", len(cases), len(mergeSQLiteCases), junit)
	}
}
