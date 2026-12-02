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

// blueprintFixture is the DB service whose Batch stamps Job children through
// Blueprint (D149).
const blueprintFixture = "fixture-blueprint-db"

// blueprintCheck is the file tsc checks fixture-blueprint-db's package
// against: Batch's Blueprint creates child rows in the create's change set, so
// Batch has no upsertOne; Job carries status and dependencies operations.
const blueprintCheck = `import type { BatchRow, FixtureBlueprintDbOrm, JobRow } from './orm';
import { fixtureBlueprintDbRules } from './orm';

export async function run(orm: FixtureBlueprintDbOrm, batchId: BatchRow['id'], jobId: JobRow['id']): Promise<unknown> {
  await orm.batch.status.transition(batchId, { to: 'done' });
  await orm.job.status.transition(jobId, { to: 'running' });
  return orm.job.dependencies.listBlockers(jobId, {});
}

// @ts-expect-error A table implementing Blueprint creates child rows and has no upserts.
export const upsert = (orm: FixtureBlueprintDbOrm) => orm.batch.upsertOne;
export const hasBlueprint: boolean = fixtureBlueprintDbRules.types.Batch.uses.some(use => use.behavior === 'Blueprint');
`

// blueprintCases are the cases blueprint.test.ts runs on each dialect, by name
// without the dialect's suffix.
var blueprintCases = []string{
	"creating a batch without audit stamps three jobs with transitive dependencies and copied topic",
	"creating a batch with the audit flag stamps all four jobs",
}

// TestBlueprintTablesEndToEnd generates fixture-blueprint-db's TypeScript
// package, type-checks it against blueprintCheck, and runs
// testdata/orm/blueprint.test.ts with bun on bun:sqlite (always) and on
// Postgres when SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is set.
func TestBlueprintTablesEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Blueprint repositories' end-to-end check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, blueprintFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", blueprintFixture, err)
	}
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: blueprintFixture}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("plan %s on SQLite: %v", blueprintFixture, err)
	}
	sqliteSQL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"create.sql":        createSQLOf(t, schema, blueprintFixture),
		"create.sqlite.sql": sqliteSQL,
	}
	for _, name := range []string{"harness.ts", "blueprint.test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{
		name:     blueprintFixture,
		schema:   schema,
		registry: reg,
		sqlite:   true,
		extra:    map[string]string{"blueprint.check.ts": blueprintCheck},
	}})
	dir := filepath.Join(typesRoot, blueprintFixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, "blueprint.junit.xml")
	run := exec.Command(bunPath, "test", "./blueprint.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the Blueprint end-to-end test failed: %v\n%s", err, out)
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
		for _, name := range blueprintCases {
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
	if want := 2 * len(blueprintCases); len(cases) != want {
		t.Fatalf("bun ran %d cases of blueprint.test.ts, and the test names %d:\n%s", len(cases), want, junit)
	}
	if !postgres {
		t.Logf("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is not set: the cases ran on bun:sqlite alone")
	}
	t.Logf("bun ran the Blueprint end-to-end test:\n%s", out)
}
