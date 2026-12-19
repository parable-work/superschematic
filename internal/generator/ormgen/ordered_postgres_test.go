package ormgen

import (
	_ "embed"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The generated module's tests of fixture-ordered-db (#1316): the cases,
// which run over the repositories' interfaces, and each dialect's opening
// of the database.
var (
	//go:embed testdata/ordered/ordered_cases_test.go
	orderedCasesTest string
	//go:embed testdata/ordered/ordered_postgres_test.go
	orderedPostgresTest string
	//go:embed testdata/ordered/ordered_sqlite_test.go
	orderedSQLiteTest string
)

// orderedORMCases are the cases the generated module's test runs over
// fixture-ordered-db, by name (testdata/ordered/ordered_cases_test.go's
// orderedCases).
var orderedORMCases = []string{
	"a create lands at the end of its sheet",
	"a move and an arrange place a row through the repository",
	"a list with no sort pages through both sheets in the order set",
	"a list with a sort reads as it did",
	"a page key whose row is gone is ErrPageKey in the table's order",
	"tasks page by their lane, bytewise, those of no lane last",
	"views page in the one order of the table, those with no position last",
}

// orderedArchive skips the test when scripts/rules-archive.sh has not
// staged the behaviors' core's static archive, which the generated module
// links.
func orderedArchive(t *testing.T, paths naming.LocalPaths) {
	t.Helper()
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
}

// orderedPassed holds the generated module's output to every case of test.
func orderedPassed(t *testing.T, out, test string) {
	t.Helper()
	for _, name := range orderedORMCases {
		if want := "--- PASS: " + test + "/" + strings.ReplaceAll(name, " ", "_"); !strings.Contains(out, want) {
			t.Errorf("the generated module's test did not pass %q:\n%s", name, out)
		}
	}
}

// TestOrderedTablesOnPostgres holds the generated Go ORM of a database
// whose tables carry Ordered on fields to the rules module's adapter on
// Postgres (#1316): a create lands at the end of its group; moveBefore,
// moveAfter, moveToStart, moveToEnd and arrange place a row through the
// repository; a FindPage that names no sort reads the rows, a page at a
// time, in the order a person set, as a list with no sort reads in
// development and runtime mode (by what within holds, then by position,
// then by key, a row with no value of a term after those that hold one),
// over a sheet's foreign key, over a text compared bytewise whatever the
// column's collation, and over a table with one order; and a FindPage that
// names a sort reads as it did. It loads fixture-ordered-db with the core's
// registry, generates its Go types, its ORM and its DDL into a temporary
// tree, and builds, vets and tests the ORM module, whose every case must
// pass on the Postgres at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL. The
// module links the core's static archive, which scripts/rules-archive.sh
// stages; the test skips without it, and in -short mode.
func TestOrderedTablesOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Ordered ORM's end-to-end check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the generated Ordered ORM against Postgres")
	}
	paths := testpaths.Local(t)
	orderedArchive(t, paths)

	ormDir := generateBehaviorORMModule(t, paths, orderedFixture)
	if _, err := os.Stat(filepath.Join(ormDir, "repository_row_rank_ends.go")); err == nil {
		t.Error("the generated ORM holds a repository of Ordered's shared table, which has none")
	}
	for name, source := range map[string]string{"ordered_cases_test.go": orderedCasesTest, "ordered_postgres_test.go": orderedPostgresTest} {
		if err := os.WriteFile(filepath.Join(ormDir, name), []byte(source), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	orderedPassed(t, runORMModule(t, ormDir), "TestOrderedTablesOnPostgres")
}

// TestOrderedTablesOnSQLite holds the generated Go ORM's repositories on
// SQLite to the same cases (#1316), on a SQLite file over the DDL D27
// plans: no table of the fixture is refused there, and a FindPage that
// names no sort reads in the order the repositories on Postgres read. It
// needs no database; it skips without the core's archive, and in -short
// mode.
func TestOrderedTablesOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Ordered ORM's SQLite check in -short mode")
	}
	paths := testpaths.Local(t)
	orderedArchive(t, paths)

	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, orderedFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", orderedFixture, err)
	}
	output, err := Generate(schema, Options{SchemaName: orderedFixture, ModulePath: "example.com/schemas/orm/" + orderedFixture, TypesModule: "example.com/schemas/types/go/" + orderedFixture, Registry: reg, SQLite: true})
	if err != nil {
		t.Fatalf("the ORM of %s on SQLite: %v", orderedFixture, err)
	}
	for _, repo := range output.Repositories {
		if refusal := refusalOf(repo); refusal != "" {
			t.Errorf("%s on SQLite is refused: %s", repo.TypeName, refusal)
		}
	}
	ormDir := generateBehaviorORMModule(t, paths, orderedFixture, func(o *Options) { o.SQLite = true })
	if err := os.WriteFile(filepath.Join(ormDir, "ordered_cases_test.go"), []byte(orderedCasesTest), 0o644); err != nil {
		t.Fatalf("write the cases: %v", err)
	}
	out := runSQLiteTestIn(t, ormDir, schema, orderedFixture, orderedSQLiteTest, "TestOrderedTablesOnSQLite")
	t.Logf("generated ORM tests:\n%s", out)
	orderedPassed(t, out, "TestOrderedTablesOnSQLite")
}
