package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// workflowNamedFixture is the DB service whose Issue's status is a
// Workflow bound to a table of named states (#817): each TeamState a named
// state of one Team, its category one of the Workflow's states.
const workflowNamedFixture = "fixture-workflow-named-db"

// workflowNamedCheck is the file tsc checks the fixture's repositories
// against: transition takes state, a named state's key, in place of to,
// and answers the named state the row is in.
const workflowNamedCheck = `import type { FixtureWorkflowNamedDbOrm, IssueRow, TeamStateRow } from './orm';

export async function start(orm: FixtureWorkflowNamedDbOrm, id: IssueRow['id'], state: TeamStateRow['id']): Promise<string | null | undefined> {
  const moved = await orm.issue.status.transition(id, { state });
  await orm.issue.status.transition(id, { to: 'done' });
  await orm.issue.status.transition(id, { state, to: 'in_progress' });
  // @ts-expect-error Issue's status has no state lost.
  await orm.issue.status.transition(id, { to: 'lost' });
  return moved.state;
}

export const named = (row: IssueRow): IssueRow['stateId'] => row.stateId;
`

// workflowNamedCases are the cases workflow-named.test.ts runs.
var workflowNamedCases = []string{
	"a transition to a named state moves the status to its category and sets the relation in one command",
	"a move between two named states of one category sets the relation alone",
	"to alone takes the category's first named state by position, or none",
	"another team's named state and an update of the relation are refused",
	"a create starts in a named state of the initial category alone, and one that names no state starts in the initial state",
}

// TestWorkflowNamedEndToEnd holds the generator's layout to the HTTP
// runtime's adapter for a Workflow's named states (#817). It loads
// fixture-workflow-named-db through the TypeScript reader, generates its
// TypeScript package with the core's registry, type-checks it against
// workflowNamedCheck, and runs testdata/orm/workflow-named.test.ts in it
// with bun on bun:sqlite, over the SQLite create.sql D27 plans, the adapter
// run on the layout the generated orm.ts embeds, the path a server's routes
// take. Every case must pass; it skips without bun unless
// SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestWorkflowNamedEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated repositories' end-to-end check in -short mode")
	}
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.Join(fixturesDir, workflowNamedFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", workflowNamedFixture, err)
	}
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: workflowNamedFixture}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("plan %s on SQLite: %v", workflowNamedFixture, err)
	}
	sqliteSQL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"create.sqlite.sql": sqliteSQL}
	for _, name := range []string{"harness.ts", "workflow-named.test.ts"} {
		source, err := ormTests.ReadFile("testdata/orm/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(source)
	}
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{
		name:     workflowNamedFixture,
		schema:   schema,
		registry: reg,
		extra:    map[string]string{"workflow-named.check.ts": workflowNamedCheck},
	}})
	dir := filepath.Join(typesRoot, workflowNamedFixture)
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := filepath.Join(dir, "workflow-named.junit.xml")
	run := exec.Command(bunPath, "test", "./workflow-named.test.ts", "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = dir
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("the end-to-end test failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range workflowNamedCases {
		tc, ok := cases[name]
		switch {
		case !ok:
			t.Fatalf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil || tc.Skipped != nil:
			t.Fatalf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(workflowNamedCases) {
		t.Fatalf("bun ran %d cases of workflow-named.test.ts, and the test names %d:\n%s", len(cases), len(workflowNamedCases), junit)
	}
	t.Logf("bun ran the end-to-end test:\n%s", out)
}
