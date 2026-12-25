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
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// audienceLevelsAPI is the API over audienceLevelsDB, whose tables'
// @audience lists levels (#1324): folders in folders, documents in them
// that hold a conversation and a history, and sheets.
const (
	audienceLevelsAPI = "fixture-audience-levels-api"
	audienceLevelsDB  = "fixture-audience-levels-db"
)

// audienceLevelsCases are the cases audience_levels_runtime.test.ts runs.
var audienceLevelsCases = []string{
	"a reader reads the row and its conversation, and is refused each write with the level it lacks",
	"a commenter comments, resolves a thread and proposes a change, and may not change the row",
	"an editor changes and deletes the row, and may not change whom it is shared with",
	"its owner shares the row, and so does an editor who holds the permission to",
	"a row its caller does not read is not there, whatever the call",
	"a row everyone sees gives everyone the level it names, and the later ones to those it lists",
	"a row that inherits holds its parent's levels, and follows them through every folder between",
	"a create under a row, and a move there, needs its caller to be able to write that row",
	"a proposal asks for what its fields would ask of an update",
	"a project's own permission matcher says who holds the permission to share",
	"an agent run holds the level of whom it acts for, and reads alone where the row says so",
	"a reader reads the row's references and files, and an editor changes them",
	"a table with read and edit alone asks edit for a comment, and keeps its owner to its owner",
}

// audienceLevelsFixture is audienceLevelsAPI with its database and apigen's
// endpoints for it.
func audienceLevelsFixture(t *testing.T) apiFixture {
	t.Helper()
	reg := registry.New(naming.Default())
	load := func(name string) *ir.Schema {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema
	}
	schema, deps := load(audienceLevelsAPI), map[string]*ir.Schema{audienceLevelsDB: load(audienceLevelsDB)}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     audienceLevelsAPI,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: audienceLevelsAPI, schema: schema, deps: deps, endpoints: endpoints, registry: reg, depsInfo: DepsInfo{
		Database:             audienceLevelsDB,
		Dialect:              "postgres",
		ORM:                  "FixtureAudienceLevelsDbOrm",
		DatabaseTypesPackage: "@schemas/fixture-audience-levels-db-types",
		Buckets:              []DepsBucket{{Service: "fixture-references-files", Field: "fixtureReferencesFiles"}},
	}}
}

// TestGeneratedAudienceLevelsEndToEnd serves audienceLevelsAPI's generated
// router under bun over the generated repositories on Postgres, and holds
// each caller to the level it has on a row (#1324). It skips without the
// database.
func TestGeneratedAudienceLevelsEndToEnd(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated TypeScript server's levels against Postgres")
	}
	fixture := audienceLevelsFixture(t)
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)
	ddl, err := sqlgen.Generate(fixture.deps[audienceLevelsDB], sqlgen.Options{SchemaName: audienceLevelsDB})
	if err != nil {
		t.Fatalf("generate %s's DDL: %v", audienceLevelsDB, err)
	}
	dir := filepath.Join(tree.root, "sql", audienceLevelsDB)
	if err := sqlgen.WriteDDL(ddl, dir); err != nil {
		t.Fatalf("write %s's DDL: %v", audienceLevelsDB, err)
	}
	createSQL := filepath.Join(dir, "test-create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(dir, "create.sql"), createSQL)
	runAudienceLevels(t, tree, "CREATE_SQL="+createSQL, "SUPERSCHEMATIC_RULES_TEST_DATABASE_URL="+dsn)
}

// TestGeneratedAudienceLevelsEndToEndOnSQLite is
// TestGeneratedAudienceLevelsEndToEnd over the repositories on SQLite,
// which needs no database server.
func TestGeneratedAudienceLevelsEndToEndOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated TypeScript server's levels on SQLite in -short mode")
	}
	fixture := audienceLevelsFixture(t)
	fixture.sqlite = true
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)
	model, err := sqlmigrate.BuildModel(fixture.deps[audienceLevelsDB], sqlgen.Options{SchemaName: audienceLevelsDB}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("build %s's SQLite model: %v", audienceLevelsDB, err)
	}
	script, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("write %s's SQLite create.sql: %v", audienceLevelsDB, err)
	}
	createSQL := filepath.Join(tree.root, "create.sqlite.sql")
	if err := os.WriteFile(createSQL, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	runAudienceLevels(t, tree, "CREATE_SQL="+createSQL, "ORM_DIALECT=sqlite", "SQLITE_FILE="+filepath.Join(tree.root, "levels.sqlite"))
}

// runAudienceLevels runs audience_levels_runtime.test.ts in tree with env,
// and holds bun's report to audienceLevelsCases: each ran and passed.
func runAudienceLevels(t *testing.T, tree *generatedTree, env ...string) {
	t.Helper()
	testFile := tree.stage(t, "audience_levels_runtime.test.ts")
	report := filepath.Join(tree.root, "levels.junit.xml")
	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = tree.apiDir
	run.Env = append(append(os.Environ(), "API_DIR="+tree.apiDir), env...)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("audience_levels_runtime.test.ts failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range audienceLevelsCases {
		if tc, ok := cases[name]; !ok || tc.Failure != nil || tc.Skipped != nil {
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(audienceLevelsCases) {
		t.Errorf("bun ran %d cases, and audienceLevelsCases names %d:\n%s", len(cases), len(audienceLevelsCases), junit)
	}
}
