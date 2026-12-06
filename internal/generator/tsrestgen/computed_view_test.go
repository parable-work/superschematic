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
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The API whose views hold values the behaviors of their tables compute at
// a read (#812): fixture-steps-view-api over fixture-steps-db, whose
// BatchView's progress is @computed("rollups.values") and StepView's
// blocked @computed("dependencies.blocked").
const (
	computedAPI = "fixture-steps-view-api"
	computedDB  = "fixture-steps-db"
)

// computedDeps is fixture-steps-view-api's Deps as the dispatch layer sets
// it.
var computedDeps = DepsInfo{
	Database:             computedDB,
	Dialect:              "postgres",
	ORM:                  "FixtureStepsDbOrm",
	DatabaseTypesPackage: "@schemas/fixture-steps-db-types",
}

// computedFixture is fixture-steps-view-api with its database and apigen's
// endpoints for it, read with one registry, which declares the behaviors.
func computedFixture(t *testing.T) apiFixture {
	t.Helper()
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, computedDB), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", computedDB, err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, computedAPI), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", computedAPI, err)
	}
	deps := map[string]*ir.Schema{computedDB: db}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     computedAPI,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: computedAPI, schema: schema, deps: deps, endpoints: endpoints, registry: reg, depsInfo: computedDeps}
}

// TestGenerateComputedViewMembers: the router's table holds each view's
// @computed members, by member, the use and field each reads (#812).
func TestGenerateComputedViewMembers(t *testing.T) {
	fixture := computedFixture(t)
	output, err := Generate(fixture.schema, fixture.endpoints, Options{SchemaName: fixture.name, Dependencies: fixture.deps, Clock: fixedClock})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	want := map[string]string{
		"listBatches": "{ kind: 'list', type: 'Batch', repository: 'batch', view: ['id', 'title', 'status', 'progress'], computed: { progress: 'rollups.values' } }",
		"getBatch":    "{ kind: 'read', type: 'Batch', repository: 'batch', key: 'id', view: ['id', 'title', 'status', 'progress'], computed: { progress: 'rollups.values' } }",
		"getStep":     "{ kind: 'read', type: 'Step', repository: 'step', key: 'id', view: ['id', 'batchId', 'title', 'estimate', 'status', 'blocked'], computed: { blocked: 'dependencies.blocked' } }",
	}
	for _, ep := range output.Endpoints {
		literal, ok := want[ep.Name]
		if !ok {
			continue
		}
		delete(want, ep.Name)
		if ep.Table == nil {
			t.Errorf("%s is no table operation of the router", ep.Name)
			continue
		}
		if got := ep.Table.Literal(); got != literal {
			t.Errorf("%s's entry =\n%s\nwant\n%s", ep.Name, got, literal)
		}
	}
	for name := range want {
		t.Errorf("the router has no %s", name)
	}
}

// computedCases are the cases computed_view_runtime.test.ts runs, by name.
var computedCases = []string{
	"a read fills a batch's progress from its rollups, counted at the read",
	"a list reads each row's progress",
	"a create and a delete answer the progress of the row as it is and as it was",
	"a step's blocked is its Dependencies' view",
	"a batch's rollups view answers the values its progress holds",
	"a step deleted leaves the count",
}

// TestGeneratedComputedViewEndToEnd serves fixture-steps-view-api's
// generated router under bun over fixture-steps-db's generated
// repositories and the behaviors' core on Postgres, in a schema of its
// own at SUPERSCHEMATIC_RULES_TEST_DATABASE_URL
// (testdata/computed_view_runtime.test.ts): a read and a list fill each
// @computed member from its use's view, read through the core as the
// caller (#812). Every case of computedCases must pass. It skips without
// the database.
func TestGeneratedComputedViewEndToEnd(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the computed members of a view against Postgres")
	}
	fixture := computedFixture(t)
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)

	ddl, err := sqlgen.Generate(fixture.deps[computedDB], sqlgen.Options{SchemaName: computedDB})
	if err != nil {
		t.Fatalf("generate %s's DDL: %v", computedDB, err)
	}
	ddlDir := filepath.Join(tree.root, "sql", computedDB)
	if err := sqlgen.WriteDDL(ddl, ddlDir); err != nil {
		t.Fatalf("write %s's DDL: %v", computedDB, err)
	}
	createSQL := filepath.Join(ddlDir, "test-create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(ddlDir, "create.sql"), createSQL)

	testFile := tree.stage(t, "computed_view_runtime.test.ts")
	report := filepath.Join(tree.root, "computed_view.junit.xml")
	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = tree.apiDir
	run.Env = append(os.Environ(), "API_DIR="+tree.apiDir, "CREATE_SQL="+createSQL, "SUPERSCHEMATIC_RULES_TEST_DATABASE_URL="+dsn)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("computed_view_runtime.test.ts failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range computedCases {
		tc, ok := cases[name]
		switch {
		case !ok:
			t.Errorf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil || tc.Skipped != nil:
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(computedCases) {
		t.Errorf("bun ran %d cases, and computedCases names %d:\n%s", len(cases), len(computedCases), junit)
	}
	if testing.Verbose() {
		t.Logf("computed_view_runtime.test.ts:\n%s", out)
	}
}
