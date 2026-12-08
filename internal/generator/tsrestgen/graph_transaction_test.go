package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestDepsHoldsTheGraphsOfItsDatabase: Deps of an API whose database
// declares a version graph holds the graph's facade, by graph (#1033),
// typed by the class the database's types package exports from its
// ./versiongraph entry. An API whose Deps holds none has no member.
func TestDepsHoldsTheGraphsOfItsDatabase(t *testing.T) {
	fixture := graphFixture(t)
	graphs, err := DepsGraphsOf(fixture.deps[graphDB])
	if err != nil {
		t.Fatal(err)
	}
	if len(graphs) != 1 || graphs[0] != (DepsGraph{Member: "recipe", Facade: "RecipeGraph"}) {
		t.Fatalf("DepsGraphsOf(%s) = %+v, want the Recipe graph's facade as recipe", graphDB, graphs)
	}

	deps := func(info DepsInfo) string {
		t.Helper()
		output := generateGraph(t, fixture)
		if err := output.SetDeps(info); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
		dir := t.TempDir()
		if err := WriteAPI(output, dir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		text, err := os.ReadFile(filepath.Join(dir, "deps.ts"))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	with := deps(graphDeps)
	for _, want := range []string{
		"import type { RecipeGraph } from '@schemas/fixture-version-graph-db-types/versiongraph';\n",
		"  readonly graphs: {\n    readonly recipe: RecipeGraph;\n  };\n",
		"graphs.recipe.inTransaction(tx)",
	} {
		if !strings.Contains(with, want) {
			t.Errorf("deps.ts lacks %q:\n%s", want, with)
		}
	}
	without := graphDeps
	without.Graphs = nil
	if text := deps(without); strings.Contains(text, "graphs") || strings.Contains(text, "RecipeGraph") {
		t.Errorf("deps.ts of a Deps with no graph names one:\n%s", text)
	}

	// A member a graph's facades take is no client's, bucket's or store's.
	clash := graphDeps
	clash.Calls = []DepsCall{{Service: "graphs-api", Field: "graphs"}}
	if err := generateGraph(t, fixture).SetDeps(clash); err == nil || !strings.Contains(err.Error(), "Deps.graphs") {
		t.Errorf("SetDeps with a client named graphs = %v, want a refusal that names Deps.graphs", err)
	}
}

// graphTransactionCases are the cases of
// testdata/graph_transaction_runtime.test.ts.
var graphTransactionCases = []string{
	"a graph commit and a table write in one transaction are both kept",
	"a table write that fails rolls the graph commit back with it",
	"a graph write that fails rolls the table write back with it",
}

// TestGeneratedGraphTransactionEndToEnd: a hand-written operation of
// fixture-graph-api runs a graph write and a table write in one
// transaction, through the facade its Deps holds (#1033). The operation
// (testdata/graph_transaction_implementation.ts) is staged in the generated
// package before it is type-checked, so Deps.graphs.recipe, its
// inTransaction and the repositories' transaction it takes are the
// generated types'. Under bun, on the Postgres at
// SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL in a schema of its own,
// testdata/graph_transaction_runtime.test.ts then checks that both writes
// are kept when both succeed, that the graph's commit is rolled back when
// the table write after it fails, and that the table write is rolled back
// when the graph's write after it fails. It skips without the database,
// and without bun unless SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate
// must run.
func TestGeneratedGraphTransactionEndToEnd(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to run a graph write and a table write in one transaction on Postgres")
	}
	fixture := graphFixture(t)
	tree := materializeAPI(t, fixture)
	// The facade is built over the version-graph package's Postgres client.
	paths := testpaths.Local(t)
	link(t, paths.VersionGraphTypeScript, filepath.Join(tree.apiDir, "node_modules", filepath.FromSlash(naming.Default().VersionGraphNpmPackage)))
	tree.stage(t, "graph_transaction_implementation.ts")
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

	testFile := tree.stage(t, "graph_transaction_runtime.test.ts")
	report := filepath.Join(tree.root, "graph_transaction.junit.xml")
	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = tree.apiDir
	run.Env = append(os.Environ(), "API_DIR="+tree.apiDir, "CREATE_SQL="+createSQL, "SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL="+dsn)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("graph_transaction_runtime.test.ts failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range graphTransactionCases {
		tc, ok := cases[name]
		switch {
		case !ok:
			t.Errorf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil || tc.Skipped != nil:
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(graphTransactionCases) {
		t.Errorf("bun ran %d cases, and graphTransactionCases names %d:\n%s", len(cases), len(graphTransactionCases), junit)
	}
}
