package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// tenancyBehaviorsCases are the cases tenancy_behaviors.test.ts runs: on
// bun:sqlite always, and on Postgres when the database is set.
var tenancyBehaviorsCases = []string{
	"a tenant's row answers its tenant's behaviors, updates and deletes, and is not found for another's, on bun:sqlite",
	"a tenant's row answers its tenant's behaviors, updates and deletes, and is not found for another's, on Postgres",
	"a tenant's row answers its tenant's behaviors, updates and deletes, and is not found for another's, on Postgres as a role no policy holds",
}

// tenancyMergeCases are the cases tenancy_merge.test.ts runs, as
// tenancyBehaviorsCases are tenancy_behaviors.test.ts's.
var tenancyMergeCases = []string{
	"a merge folds a tenant's rows, and finds another tenant's not there, on bun:sqlite",
	"a merge folds a tenant's rows, and finds another tenant's not there, on Postgres",
	"a merge folds a tenant's rows, and finds another tenant's not there, on Postgres as a role no policy holds",
}

// TestTenantScopedBehaviorsEndToEnd holds a @tenantScoped table that
// composes behaviors to its tenant in the generated TypeScript package
// (#923, D103), as ormgen's
// TestBehaviorIfVersionOnSQLiteKeepsTheTenantAndListOps holds Go's. It
// loads fixture-workflow-db, makes its Order a Workspace's, generates the
// TypeScript package for both dialects, type-checks it, and runs
// testdata/orm/tenancy_behaviors.test.ts in it with bun: on bun:sqlite,
// over the SQLite create.sql D27 plans, where the repository's statements
// alone keep a row to its tenant; and on Postgres, over the generated
// create.sql in a schema of its own at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, as a role row-level security
// holds and as the database's own, a superuser no policy holds. A Workflow
// transition, an update and a delete of a row answer the tenant the row is
// in, are not found for another tenant, in the words of a key no row
// holds, and are NoTenantError with none. The Postgres cases skip without
// the database.
func TestTenantScopedBehaviorsEndToEnd(t *testing.T) {
	runTenantScoped(t, workflowFixture, func(schema *ir.Schema) {
		schema.Tenancy = &ir.TenancyConfig{Table: "Workspace"}
		schema.Types["Order"].TenantScoped = true
	}, "tenancy_behaviors", tenancyBehaviorsCases)
}

// TestTenantScopedMergeEndToEnd holds a merge of a @tenantScoped table's
// rows to their tenant in the generated TypeScript package (#923, D147).
// It loads fixture-merge-sqlite-db, makes each of its tables a Workspace's
// (tenancy.defaultScoped), and runs testdata/orm/tenancy_merge.test.ts as
// TestTenantScopedBehaviorsEndToEnd runs its cases: a merge folds two rows
// of one tenant, and one that names another tenant's row, as the row
// merged away or as the row that stays, is not found, in the words of a
// key no row holds, and writes nothing.
func TestTenantScopedMergeEndToEnd(t *testing.T) {
	runTenantScoped(t, mergeSQLiteFixture, func(schema *ir.Schema) {
		schema.Tenancy = &ir.TenancyConfig{Table: "Workspace", DefaultScoped: true}
	}, "tenancy_merge", tenancyMergeCases)
}

var tenancyRowFeaturesCases = []string{
	"references and search answer the rows of the tenant alone, on bun:sqlite",
	"references and search outside a transaction answer the rows of the tenant alone, on Postgres",
	"references and search outside a transaction answer the rows of the tenant alone, on Postgres as a role no policy holds",
	"a reindex reads the rows row-level security holds, and an embedding is written, on Postgres",
}

// TestTenantScopedRowFeaturesEndToEnd holds what the runtime reads across
// tables by statements of its own, orm.references and searchTables, to the
// tenant under row-level security: outside a transaction each reads the
// tenant's rows, as a repository's read does, and none of another's. It
// generates app-db, whose Project is searched and references Task, and runs
// testdata/orm/tenancy_rowfeatures.test.ts as runTenantScoped runs a test.
func TestTenantScopedRowFeaturesEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated repositories' end-to-end check in -short mode")
	}
	runTenantSchema(t, "app-db", loadTenancyDBFixture(t), registry.New(naming.Default()), "tenancy_rowfeatures", tenancyRowFeaturesCases)
}

// runTenantScoped loads fixture, adds it a Workspace, the @tenant table,
// has scope say which of its tables are a tenant's, expands the tenancy as
// the loader does, generates the TypeScript package for both dialects,
// type-checks it, and runs testdata/orm/<test>.test.ts in it with bun over
// the DDL of each dialect. Each of cases must pass; those on Postgres skip
// without SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL.
func runTenantScoped(t *testing.T, fixture string, scope func(*ir.Schema), test string, cases []string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated repositories' end-to-end check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	schema.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true, AutoGenerated: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	scope(schema)
	tenancy.Expand(schema)
	runTenantSchema(t, fixture, schema, reg, test, cases)
}

// runTenantSchema is runTenantScoped over a schema whose tenancy is
// already expanded, named fixture.
func runTenantSchema(t *testing.T, fixture string, schema *ir.Schema, reg *registry.Registry, test string, cases []string) {
	t.Helper()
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
	for _, name := range []string{"harness.ts", test + ".test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{
		name:     fixture,
		schema:   schema,
		registry: reg,
		sqlite:   true,
	}})
	dir := filepath.Join(typesRoot, fixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, test+".junit.xml")
	run := exec.Command(bunPath, "test", "./"+test+".test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the end-to-end test failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	ran, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	postgres := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != ""
	if !postgres {
		delete(ran, "(unnamed)")
	}
	for _, name := range cases {
		tc, ok := ran[name]
		onPostgres := strings.Contains(name, ", on Postgres")
		switch {
		case !ok:
			t.Errorf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil:
			t.Errorf("%q failed:\n%s", name, junit)
		case tc.Skipped != nil && (!onPostgres || postgres):
			t.Errorf("%q was skipped:\n%s", name, junit)
		}
	}
	if len(ran) != len(cases) {
		t.Errorf("bun ran %d cases, and the test names %d:\n%s", len(ran), len(cases), junit)
	}
	if !postgres {
		t.Logf("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is not set: the cases ran on bun:sqlite alone")
	}
}
