package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

const ptRoutesAPI, ptRoutesDB = "fixture-pt-routes-api", "fixture-pt-routes-db"

// ptRoutesScenario is the cases every language's server runs (#1360).
const ptRoutesScenario = "../testdata/pt_routes_scenario.json"

// TestPtRoutesGeneratedRestoreEndToEnd serves fixture-pt-routes-api's
// generated router under bun over the generated repositories on Postgres:
// its restores and its lists of deleted rows (#1360). It skips without the
// database.
func TestPtRoutesGeneratedRestoreEndToEnd(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated TypeScript server's restores against Postgres")
	}
	fixture := batchOpFixtureOf(t, ptRoutesAPI, ptRoutesDB, "FixturePtRoutesDbOrm")
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)
	ptRoutesRun(t, tree, "CREATE_SQL="+batchOpPostgresSQL(t, tree, fixture.deps[ptRoutesDB]), "SUPERSCHEMATIC_RULES_TEST_DATABASE_URL="+dsn)
}

// TestPtRoutesGeneratedRestoreEndToEndOnSQLite is
// TestPtRoutesGeneratedRestoreEndToEnd over a SQLite file.
func TestPtRoutesGeneratedRestoreEndToEndOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated TypeScript server's restores on SQLite in -short mode")
	}
	fixture := batchOpFixtureOf(t, ptRoutesAPI, ptRoutesDB, "FixturePtRoutesDbOrm")
	fixture.sqlite = true
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)
	model, err := sqlmigrate.BuildModel(fixture.deps[ptRoutesDB], sqlgen.Options{SchemaName: ptRoutesDB}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("build %s's SQLite model: %v", ptRoutesDB, err)
	}
	script, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("write %s's SQLite create.sql: %v", ptRoutesDB, err)
	}
	createSQL := filepath.Join(tree.root, "create.sqlite.sql")
	if err := os.WriteFile(createSQL, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	ptRoutesRun(t, tree, "CREATE_SQL="+createSQL, "ORM_DIALECT=sqlite", "SQLITE_FILE="+filepath.Join(tree.root, "trash.sqlite"))
}

func ptRoutesRun(t *testing.T, tree *generatedTree, env ...string) {
	t.Helper()
	scenario, err := filepath.Abs(ptRoutesScenario)
	if err != nil {
		t.Fatal(err)
	}
	run := exec.Command(tree.bun, "test", tree.stage(t, "pt_routes_runtime.test.ts"), "--timeout=60000")
	run.Dir = tree.apiDir
	run.Env = append(append(os.Environ(), "API_DIR="+tree.apiDir, "SCENARIO="+scenario), env...)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("pt_routes_runtime.test.ts failed: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}
