package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// batchOpAPI is the API over batchOpDB whose update, delete and workflow
// transition declare a batch (#819) and whose list declares an export
// (#820).
const (
	batchOpAPI = "fixture-batch-op-api"
	batchOpDB  = "fixture-batch-op-db"
)

// batchOpFixture is batchOpAPI with its database and apigen's endpoints for
// it, over the table its database declares for its idempotency keys.
func batchOpFixture(t *testing.T) apiFixture {
	t.Helper()
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, batchOpDB), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", batchOpDB, err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, batchOpAPI), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", batchOpAPI, err)
	}
	table, err := sqlutil.IdempotencyTableOf(db)
	if err != nil {
		t.Fatal(err)
	}
	deps := map[string]*ir.Schema{batchOpDB: db}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:         sessionauth.Provider{},
		SchemaName:       batchOpAPI,
		Dependencies:     deps,
		Clock:            fixedClock,
		ToolInvocation:   reg.ToolInvocationPolicy(),
		IdempotencyTable: table,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: batchOpAPI, schema: schema, deps: deps, endpoints: endpoints, registry: reg, depsInfo: DepsInfo{
		Database:             batchOpDB,
		Dialect:              "postgres",
		ORM:                  "FixtureBatchOpDbOrm",
		DatabaseTypesPackage: "@schemas/fixture-batch-op-db-types",
	}}
}

// TestGeneratedBatchOpEndToEnd serves batchOpAPI's generated router under
// bun over the generated repositories on Postgres: its batches (#819) and
// its export (#820). It skips without the database.
func TestGeneratedBatchOpEndToEnd(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated TypeScript server's batches against Postgres")
	}
	fixture := batchOpFixture(t)
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)
	ddl, err := sqlgen.Generate(fixture.deps[batchOpDB], sqlgen.Options{SchemaName: batchOpDB})
	if err != nil {
		t.Fatalf("generate %s's DDL: %v", batchOpDB, err)
	}
	dir := filepath.Join(tree.root, "sql", batchOpDB)
	if err := sqlgen.WriteDDL(ddl, dir); err != nil {
		t.Fatalf("write %s's DDL: %v", batchOpDB, err)
	}
	createSQL := filepath.Join(dir, "test-create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(dir, "create.sql"), createSQL)
	runBatchOp(t, tree, "CREATE_SQL="+createSQL, "SUPERSCHEMATIC_RULES_TEST_DATABASE_URL="+dsn)
}

// TestGeneratedBatchOpEndToEndOnSQLite is TestGeneratedBatchOpEndToEnd over
// the repositories on SQLite, which needs no database server.
func TestGeneratedBatchOpEndToEndOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated TypeScript server's batches on SQLite in -short mode")
	}
	fixture := batchOpFixture(t)
	fixture.sqlite = true
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)
	model, err := sqlmigrate.BuildModel(fixture.deps[batchOpDB], sqlgen.Options{SchemaName: batchOpDB}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("build %s's SQLite model: %v", batchOpDB, err)
	}
	script, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("write %s's SQLite create.sql: %v", batchOpDB, err)
	}
	createSQL := filepath.Join(tree.root, "create.sqlite.sql")
	if err := os.WriteFile(createSQL, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	runBatchOp(t, tree, "CREATE_SQL="+createSQL, "ORM_DIALECT=sqlite", "SQLITE_FILE="+filepath.Join(tree.root, "batch.sqlite"))
}

// runBatchOp runs batch_op_runtime.test.ts in tree with env. A case of it
// that needs the server's two connections is Postgres's alone.
func runBatchOp(t *testing.T, tree *generatedTree, env ...string) {
	t.Helper()
	testFile := tree.stage(t, "batch_op_runtime.test.ts")
	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000")
	run.Dir = tree.apiDir
	run.Env = append(append(os.Environ(), "API_DIR="+tree.apiDir), env...)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("batch_op_runtime.test.ts failed: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}
