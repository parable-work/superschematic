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
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// graphTablesAPI is the API whose views are @source of the tables
// fixture-version-graph-db's Recipe graph generates, which the database's
// package declares (src/tables.generated.ts, #1031): ReleasedPartView of
// PartReleased and RecipeRefView of RecipeRef, each read by a
// @tableOperation.
const graphTablesAPI = "fixture-graph-tables-api"

// graphTablesFixture is fixture-graph-tables-api with its database and
// apigen's endpoints for it.
func graphTablesFixture(t *testing.T) apiFixture {
	t.Helper()
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, graphDB), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", graphDB, err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, graphTablesAPI), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", graphTablesAPI, err)
	}
	deps := map[string]*ir.Schema{graphDB: db}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     graphTablesAPI,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: graphTablesAPI, schema: schema, deps: deps, endpoints: endpoints, registry: reg, depsInfo: graphDeps}
}

// graphTablesCases are the cases of testdata/graph_tables_runtime.test.ts.
var graphTablesCases = []string{
	"a view of a member's released table lists and reads the rows a release wrote",
	"a view of the ref table reads a ref",
}

// TestGeneratedGraphTablesEndToEnd serves fixture-graph-tables-api's
// generated router under bun over fixture-version-graph-db's generated
// repositories on Postgres, in a schema of its own at
// SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL, and reads the tables the
// Recipe graph generates through its table operations
// (testdata/graph_tables_runtime.test.ts): the rows the graph's facade
// wrote. The package type-checks first, so the views' types are the
// generated tables'. It skips without the database, and without bun
// unless SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestGeneratedGraphTablesEndToEnd(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to read a version graph's generated tables through the generated TypeScript server on Postgres")
	}
	fixture := graphTablesFixture(t)
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)

	ddl, err := sqlgen.Generate(fixture.deps[graphDB], sqlgen.Options{SchemaName: graphDB})
	if err != nil {
		t.Fatalf("generate %s's DDL: %v", graphDB, err)
	}
	ddlDir := filepath.Join(tree.root, "sql", graphDB)
	if err := sqlgen.WriteDDL(ddl, ddlDir); err != nil {
		t.Fatalf("write %s's DDL: %v", graphDB, err)
	}
	createSQL := filepath.Join(ddlDir, "test-create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(ddlDir, "create.sql"), createSQL)

	// The test writes the rows through the graph's facade, over the
	// version-graph package's Postgres client.
	paths := testpaths.Local(t)
	link(t, paths.VersionGraphTypeScript, filepath.Join(tree.apiDir, "node_modules", filepath.FromSlash(naming.Default().VersionGraphNpmPackage)))

	testFile := tree.stage(t, "graph_tables_runtime.test.ts")
	report := filepath.Join(tree.root, "graph_tables.junit.xml")
	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = tree.apiDir
	run.Env = append(os.Environ(), "API_DIR="+tree.apiDir, "CREATE_SQL="+createSQL, "SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL="+dsn)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("graph_tables_runtime.test.ts failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range graphTablesCases {
		tc, ok := cases[name]
		switch {
		case !ok:
			t.Errorf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil || tc.Skipped != nil:
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(graphTablesCases) {
		t.Errorf("bun ran %d cases, and graphTablesCases names %d:\n%s", len(cases), len(graphTablesCases), junit)
	}
}
