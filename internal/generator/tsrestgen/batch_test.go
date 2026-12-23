package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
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

// batchOpImportAPI is the API over batchOpImportDB of the import the API
// routes guide writes out (#820).
const (
	batchOpImportAPI = "fixture-batch-op-import-api"
	batchOpImportDB  = "fixture-batch-op-import-db"
)

// batchOpFixture is batchOpAPI over batchOpDB, whose repositories are of
// the type FixtureBatchOpDbOrm.
func batchOpFixture(t *testing.T) apiFixture {
	t.Helper()
	return batchOpFixtureOf(t, batchOpAPI, batchOpDB, "FixtureBatchOpDbOrm")
}

// batchOpFixtureOf is api with its database, whose repositories are of the
// type orm, and apigen's endpoints for it, over the table its database
// declares for its idempotency keys, if it declares one.
func batchOpFixtureOf(t *testing.T, api, database, orm string) apiFixture {
	t.Helper()
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, database), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", database, err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, api), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", api, err)
	}
	var table *ir.IdempotencyTable
	if db.IdempotencyKeysTable() != nil {
		if table, err = sqlutil.IdempotencyTableOf(db); err != nil {
			t.Fatal(err)
		}
	}
	deps := map[string]*ir.Schema{database: db}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:         sessionauth.Provider{},
		SchemaName:       api,
		Dependencies:     deps,
		Clock:            fixedClock,
		ToolInvocation:   reg.ToolInvocationPolicy(),
		IdempotencyTable: table,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: api, schema: schema, deps: deps, endpoints: endpoints, registry: reg, mcp: true, depsInfo: DepsInfo{
		Database:             database,
		Dialect:              "postgres",
		ORM:                  orm,
		DatabaseTypesPackage: naming.Default().NpmTypesPackage(database),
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
	createSQL := batchOpPostgresSQL(t, tree, fixture.deps[batchOpDB])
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

// batchOpPostgresSQL writes the Postgres create.sql of db into tree, as a
// test's own schema takes it, and returns its path.
func batchOpPostgresSQL(t *testing.T, tree *generatedTree, db *ir.Schema) string {
	t.Helper()
	ddl, err := sqlgen.Generate(db, sqlgen.Options{SchemaName: db.Name})
	if err != nil {
		t.Fatalf("generate %s's DDL: %v", db.Name, err)
	}
	dir := filepath.Join(tree.root, "sql", db.Name)
	if err := sqlgen.WriteDDL(ddl, dir); err != nil {
		t.Fatalf("write %s's DDL: %v", db.Name, err)
	}
	createSQL := filepath.Join(dir, "test-create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(dir, "create.sql"), createSQL)
	return createSQL
}

// TestGeneratedBatchOpImport type-checks the import the API routes guide
// writes out (#820), testdata/batch_op_import.ts, against the API and the
// database it is written for, and runs it on Postgres when the database is
// there: an upload's lines become contacts, as whoever uploaded them, once
// each, and a line the database refuses says why.
func TestGeneratedBatchOpImport(t *testing.T) {
	fixture := batchOpFixtureOf(t, batchOpImportAPI, batchOpImportDB, "FixtureBatchOpImportDbOrm")
	tree := materializeAPI(t, fixture)
	tree.stage(t, "batch_op_import.ts")
	tree.typeCheck(t)
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the guide's import against Postgres")
	}
	testFile := tree.stage(t, "batch_op_import.test.ts")
	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000")
	run.Dir = tree.apiDir
	run.Env = append(os.Environ(),
		"CREATE_SQL="+batchOpPostgresSQL(t, tree, fixture.deps[batchOpImportDB]),
		"SUPERSCHEMATIC_RULES_TEST_DATABASE_URL="+dsn,
	)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("batch_op_import.test.ts failed: %v\n%s", err, out)
	}
}

// TestBatchOpImportRecipeIsTheGuides holds each TypeScript snippet of the
// guide's import to the files TestGeneratedBatchOpImport checks and runs,
// but for the names of the reader's own packages.
func TestBatchOpImportRecipeIsTheGuides(t *testing.T) {
	root := testpaths.RepoRoot(t)
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	services := "internal/loader/tsreader/testdata/services/"
	tested := strings.NewReplacer(
		"@schemas/fixture-batch-op-import-db", "@acme/contacts-db",
		"'./index'", "'@acme/contacts-api'",
	).Replace(strings.Join([]string{
		read(services + batchOpImportDB + "/src/contacts.schema.ts"),
		read(services + batchOpImportAPI + "/src/contacts.schema.ts"),
		read("internal/generator/tsrestgen/testdata/batch_op_import.ts"),
	}, "\n"))
	_, section, found := strings.Cut(read("docs/src/content/docs/guides/api-routes.mdx"), "\n### An import you write\n")
	if !found {
		t.Fatal("the API routes guide has no section on an import you write")
	}
	section, _, _ = strings.Cut(section, "\n### ")
	blocks := strings.Split(section, "```ts\n")[1:]
	if len(blocks) == 0 {
		t.Fatal("the guide's import has no snippet")
	}
	for _, block := range blocks {
		snippet, _, _ := strings.Cut(block, "```")
		if !strings.Contains(tested, snippet) {
			t.Errorf("the guide's import quotes code no test runs:\n%s", snippet)
		}
	}
}
