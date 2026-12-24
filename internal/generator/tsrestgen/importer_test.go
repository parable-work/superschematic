package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/importplan"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/importtest"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// importerAPI declares the @importer classes (#820) over importerDB, whose
// files importerFiles holds.
const (
	importerAPI   = "fixture-importer-api"
	importerDB    = "fixture-importer-db"
	importerFiles = "fixture-importer-files"
)

func importerFixture(t *testing.T) apiFixture {
	t.Helper()
	fixture := batchOpFixtureOf(t, importerAPI, importerDB, "FixtureImporterDbOrm")
	fixture.sqlite = true
	plan, err := importplan.Of(fixture.schema, fixture.deps[importerDB], []string{"postgres", "sqlite"})
	if err != nil {
		t.Fatal(err)
	}
	fixture.importers = plan
	fixture.depsInfo.Routes.ImportQueue = plan.Queue
	fixture.depsInfo.Buckets = []DepsBucket{{Field: "files", Service: importerFiles}}
	return fixture
}

// TestGeneratedImporters runs importtest's cases against the generated
// TypeScript server of importerAPI on Postgres, once its package compiles.
func TestGeneratedImporters(t *testing.T) {
	fixture := importerFixture(t)
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the importers against Postgres")
	}
	runImporters(t, tree, "CREATE_SQL="+batchOpPostgresSQL(t, tree, fixture.deps[importerDB]), "DATABASE_URL="+dsn)
}

// TestGeneratedImportersOnSQLite is TestGeneratedImporters over a SQLite
// file (D116), which needs no database server.
func TestGeneratedImportersOnSQLite(t *testing.T) {
	fixture := importerFixture(t)
	tree := materializeAPI(t, fixture)
	model, err := sqlmigrate.BuildModel(fixture.deps[importerDB], sqlgen.Options{SchemaName: importerDB}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("build %s's SQLite model: %v", importerDB, err)
	}
	script, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("write %s's SQLite create.sql: %v", importerDB, err)
	}
	createSQL := filepath.Join(tree.root, "create.sqlite.sql")
	if err := os.WriteFile(createSQL, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	runImporters(t, tree, "CREATE_SQL="+createSQL, "SQLITE_FILE="+filepath.Join(tree.root, "importers.sqlite"))
}

// runImporters runs importtest's cases against testdata/importer_server.ts
// in tree with env.
func runImporters(t *testing.T, tree *generatedTree, env ...string) {
	t.Helper()
	server := exec.Command(tree.bun, "run", tree.stage(t, "importer_server.ts"))
	server.Dir = tree.apiDir
	server.Env = importtest.Require(append(env, "API_DIR="+tree.apiDir)...)
	importtest.Run(t, importtest.Start(t, server))
}
