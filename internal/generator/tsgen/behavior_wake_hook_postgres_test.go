package tsgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// wakeHookCase is one generated package the behavior wake hook's test runs
// in: the fixture, its test file, whether the package holds the SQLite
// repositories too, and the cases that must pass, by name.
type wakeHookCase struct {
	fixture string
	file    string
	sqlite  bool
	cases   []string
}

// wakeHookCases are the cases of the behavior wake hook (#1095):
// fixture-timers-db's, whose ticket arms Timers deadlines, in
// testdata/orm/wake_hook.test.ts, and fixture-reactions-db's, whose rows'
// writes Reactions hears, in testdata/orm/wake_hook_reactions.test.ts,
// which runs the generated SQLite repositories too.
var wakeHookCases = []wakeHookCase{
	{fixture: "fixture-timers-db", file: "wake_hook.test.ts", cases: []string{
		"a write lowers the wake row in its own transaction, seen by another connection only once it commits, and the hook is called once, after COMMIT, with the schema and the due time the row holds",
		"a rollback leaves no wake row and calls no hook, and a write that arms nothing calls none",
		"what a rolled back savepoint wrote is dropped with it, and what a released one wrote is reported with the transaction",
		"a hook that throws, and one that rejects, leave the write committed",
		"two schemas over one pool each report their own schema, and their own wake rows",
		"a transaction the host holds reports at its own commit, not when an operation in it ends, and what the host takes it reports itself",
		"an ORM bound to no schema reports its queues with no schema, and one with no hook writes as it did",
	}},
	{fixture: "fixture-reactions-db", file: "wake_hook_reactions.test.ts", sqlite: true, cases: []string{
		"a write Reactions hears is a message of its table's change queue: its wake row is lowered in the writer's transaction, and the hook reports the queue once it commits",
		"the hook is called once the transaction has committed, with no schema, and not for one that rolls back",
	}},
}

// wakeCreateSQLOf is the Postgres create.sql of schema written with
// outputs.sql.behaviorWake naming the coordination schema, its extensions
// created in public first (pgtest.CreateSQL).
func wakeCreateSQLOf(t *testing.T, schema *ir.Schema, name, coordination string) string {
	t.Helper()
	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: name, BehaviorWakeSchema: coordination})
	if err != nil {
		t.Fatalf("generate %s's DDL with the wake table: %v", name, err)
	}
	if ddl.BehaviorWake == nil {
		t.Fatalf("%s has no behavior queue for the wake table", name)
	}
	dir := t.TempDir()
	if err := sqlgen.WriteDDL(ddl, dir); err != nil {
		t.Fatalf("write %s's DDL: %v", name, err)
	}
	createSQL, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	return string(pgtest.CreateSQL(createSQL))
}

// TestBehaviorWakeHookOnPostgres holds the repositories' post-commit hook,
// OrmOptions.onBehaviorWake, to the database's wake table (#1095). It
// loads fixture-timers-db and fixture-reactions-db with the core's
// registry, generates each one's TypeScript package and its create.sql
// with outputs.sql.behaviorWake naming a coordination schema of the test's
// own, type-checks the packages, and runs each one's test with bun on the
// Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL (wakeHookCases): a
// behavior write lowers its queue's wake row in its own transaction, which
// another connection sees only once it commits; the hook is called once,
// after COMMIT and after the connection is back in the pool, with the
// schema, the queue's table and the due time the wake row holds; a
// rollback, and a savepoint that is rolled back, leave no row and call no
// hook; a hook that throws leaves the write committed; and two schemas
// over one pool each report their own. fixture-reactions-db's package
// holds its SQLite repositories too, whose hook is called the same way.
// It skips without the database and in -short mode, and without bun unless
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestBehaviorWakeHookOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the behavior wake hook's check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the behavior wake hook against Postgres")
	}
	harness, err := ormTests.ReadFile("testdata/orm/harness.ts")
	if err != nil {
		t.Fatal(err)
	}
	reg := registry.New(naming.Default())
	// A coordination schema for each package, of this run alone: the wake
	// table is the database's, and other tests keep their own.
	run := fmt.Sprintf("%d_%d", os.Getpid(), time.Now().UnixNano())
	var packages []tsPackageCase
	files := map[string]map[string]string{}
	coordination := map[string]string{}
	for i, wc := range wakeHookCases {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, wc.fixture), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", wc.fixture, err)
		}
		coordination[wc.fixture] = fmt.Sprintf("ts_wake_%d_%s", i, run)
		source, err := ormTests.ReadFile("testdata/orm/" + wc.file)
		if err != nil {
			t.Fatal(err)
		}
		files[wc.fixture] = map[string]string{
			"harness.ts": string(harness),
			"create.sql": wakeCreateSQLOf(t, schema, wc.fixture, coordination[wc.fixture]),
			wc.file:      string(source),
		}
		if wc.sqlite {
			model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: wc.fixture}, sqlmigrate.SQLite)
			if err != nil {
				t.Fatalf("plan %s on SQLite: %v", wc.fixture, err)
			}
			sqliteSQL, err := sqlmigrate.CreateSQL(model)
			if err != nil {
				t.Fatal(err)
			}
			files[wc.fixture]["create.sqlite.sql"] = sqliteSQL
		}
		packages = append(packages, tsPackageCase{name: wc.fixture, schema: schema, registry: reg, sqlite: wc.sqlite})
	}
	typesRoot, bunPath := buildTSPackages(t, packages)
	// Written once the packages type-check: bun runs the tests without a
	// check of its own, and tsc has no bun:test.
	for fixture, extra := range files {
		for name, text := range extra {
			if err := os.WriteFile(filepath.Join(typesRoot, fixture, name), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, wc := range wakeHookCases {
		t.Run(wc.fixture, func(t *testing.T) {
			dir := filepath.Join(typesRoot, wc.fixture)
			report := filepath.Join(dir, "wake_hook.junit.xml")
			run := exec.Command(bunPath, "test", "./"+wc.file, "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
			run.Dir = dir
			run.Env = append(os.Environ(), "WAKE_SCHEMA="+coordination[wc.fixture])
			out, err := run.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\n%s", wc.file, err, out)
			}
			junit, err := os.ReadFile(report)
			if err != nil {
				t.Fatalf("read bun's report: %v\n%s", err, out)
			}
			ran, err := junitTestcases(junit)
			if err != nil {
				t.Fatalf("parse bun's report: %v\n%s", err, junit)
			}
			for _, name := range wc.cases {
				tc, ok := ran[name]
				switch {
				case !ok:
					t.Errorf("bun did not run %q:\n%s", name, junit)
				case tc.Failure != nil || tc.Skipped != nil:
					t.Errorf("%q did not pass:\n%s", name, junit)
				}
			}
			if len(ran) != len(wc.cases) {
				t.Errorf("bun ran %d cases of %s, and the test names %d:\n%s", len(ran), wc.file, len(wc.cases), junit)
			}
			if testing.Verbose() {
				t.Logf("%s:\n%s", wc.file, out)
			}
		})
	}
}
