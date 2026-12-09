package tsrestgen

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// workflowNamedAPI is the API that serves fixture-workflow-named-db's
// tables (#817) for any signed-in caller: IssueActions, the transition of
// Issue's status, a Workflow bound to its team's named states, which takes
// state, a named state's key, in place of to; and table operations that
// create a team, a team's named state and an issue, whose body may name
// the named state it starts in, and read an issue. The router serves its
// MCP tools.
const workflowNamedAPI = "fixture-workflow-named-api"

// workflowNamedDB is fixture-workflow-named-api's database, its one DB
// dependency.
const workflowNamedDB = "fixture-workflow-named-db"

// workflowNamedFixture is fixture-workflow-named-api with its database and
// apigen's endpoints for it, read with one registry, which declares
// Workflow.
func workflowNamedFixture(t *testing.T) apiFixture {
	t.Helper()
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, workflowNamedDB), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", workflowNamedDB, err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, workflowNamedAPI), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", workflowNamedAPI, err)
	}
	deps := map[string]*ir.Schema{workflowNamedDB: db}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     workflowNamedAPI,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: workflowNamedAPI, schema: schema, deps: deps, endpoints: endpoints, registry: reg, mcp: true, depsInfo: workflowNamedDeps}
}

// workflowNamedDeps is fixture-workflow-named-api's Deps as the dispatch
// layer sets it: a pool of its database, which lists postgres first, and
// the repositories its TypeScript types export.
var workflowNamedDeps = DepsInfo{
	Database:             workflowNamedDB,
	Dialect:              "postgres",
	ORM:                  "FixtureWorkflowNamedDbOrm",
	DatabaseTypesPackage: "@schemas/fixture-workflow-named-db-types",
}

// generateWorkflowNamedFixture generates the package for
// fixture-workflow-named-api, its Deps set.
func generateWorkflowNamedFixture(t *testing.T) *APIOutput {
	t.Helper()
	output := generateBehavior(t, workflowNamedFixture(t))
	if err := output.SetDeps(workflowNamedDeps); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	return output
}

// TestWriteAPIGoldenWorkflowNamed pins the package for
// fixture-workflow-named-api (#817): its router mounts the status's
// transition under status, handing the repository state beside to, and
// each table operation with the runtime's handler of its kind, createIssue
// with stateId among its body's members; and its implementation interface
// has no method. Regenerate with
// go test ./internal/generator/tsrestgen -run TestWriteAPIGoldenWorkflowNamed -update
func TestWriteAPIGoldenWorkflowNamed(t *testing.T) {
	checkGolden(t, generateWorkflowNamedFixture(t), workflowNamedAPI)
}

// TestGenerateWorkflowNamedOperations: the one behavior operation of
// fixture-workflow-named-db's Issue calls the repository under its field,
// with from, state and to optional, since a transition names a named state
// or a state (#817); createIssue is the router's, a create of Issue under
// the path's team whose body's members are title and stateId, the relation
// the Workflow names, which a create may set; and no operation is the
// implementation's.
func TestGenerateWorkflowNamedOperations(t *testing.T) {
	output := generateWorkflowNamedFixture(t)
	if !output.HasBehaviors() || !output.HasTableOperations() || !output.RouterNeedsORM() || output.HasBehaviorWorkers() || output.BehaviorsTakePreconditions() || !output.BehaviorsOnFields() {
		t.Errorf("HasBehaviors %t, HasTableOperations %t, RouterNeedsORM %t, HasBehaviorWorkers %t, BehaviorsTakePreconditions %t, BehaviorsOnFields %t", output.HasBehaviors(), output.HasTableOperations(), output.RouterNeedsORM(), output.HasBehaviorWorkers(), output.BehaviorsTakePreconditions(), output.BehaviorsOnFields())
	}
	routes := output.BehaviorRoutes()
	if len(routes) != 1 {
		t.Fatalf("the router mounts %d behavior operations, want Issue's transition alone", len(routes))
	}
	transition := routes[0]
	if transition.Type != "Issue" || transition.Use != "status" || transition.Operation != "transition" || transition.Method() != "issue.status.transition" || transition.Preconditions {
		t.Errorf("the behavior operation = %+v, want Issue.status.transition without preconditions", transition)
	}
	if want := []string{"from", "state", "to"}; !slices.Equal(transition.Optional, want) {
		t.Errorf("transition's optional members = %v, want %v", transition.Optional, want)
	}
	tables := map[string]string{}
	for _, endpoint := range output.Endpoints {
		if table := endpoint.Table; table != nil {
			tables[endpoint.Name] = table.Kind + " " + table.Type + " " + strings.Join(table.Parents, ",") + " [" + strings.Join(table.Body, ",") + "]"
		}
	}
	for name, want := range map[string]string{
		"createTeam":      "create Team  [name]",
		"createTeamState": "create TeamState teamId [name,category,position]",
		"createIssue":     "create Issue teamId [title,stateId]",
		"getIssue":        "read Issue  []",
	} {
		if tables[name] != want {
			t.Errorf("%s = %q, want %q", name, tables[name], want)
		}
	}
	if len(tables) != 4 {
		t.Errorf("the router mounts %d table operations, want 4: %v", len(tables), tables)
	}

	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	router, err := os.ReadFile(filepath.Join(dir, "router.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "requestOrm(ctx, options).issue.status.transition("; !strings.Contains(string(router), want) {
		t.Errorf("router.ts has no %s", want)
	}
	if strings.Contains(string(router), "behaviorPreconditions") {
		t.Errorf("router.ts presents preconditions, which no use of %s takes", workflowNamedDB)
	}
}

// workflowNamedCheck is the file tsc checks the package for
// fixture-workflow-named-api against beside it: the router takes the
// repositories, whose transition takes state, a named state's key, in
// place of to, and answers the named state the row is in.
const workflowNamedCheck = `import type { FixtureWorkflowNamedDbOrm, IssueRow, TeamStateRow } from '@schemas/fixture-workflow-named-db-types/orm';
import { buildRouter, type Implementations } from './index';

declare const implementations: Implementations;
declare const orm: FixtureWorkflowNamedDbOrm;
declare const issue: IssueRow['id'];
declare const state: TeamStateRow['id'];

export const router = buildRouter(implementations, { orm });
export const named = orm.issue.status.transition(issue, { state });
export const moved = orm.issue.status.transition(issue, { to: 'todo' });
export const both = orm.issue.status.transition(issue, { state, to: 'in_progress' });
// @ts-expect-error Issue's status has no state lost.
export const unknownState = orm.issue.status.transition(issue, { to: 'lost' });
export const answered: Promise<string | null | undefined> = named.then(result => result.state);
`

// TestGeneratedWorkflowNamedAPICompiles type-checks the package for
// fixture-workflow-named-api against its type packages,
// fixture-workflow-named-db's repositories among them, the real runtime
// and Hono, with workflowNamedCheck.
func TestGeneratedWorkflowNamedAPICompiles(t *testing.T) {
	tree := materializeAPI(t, workflowNamedFixture(t))
	if err := os.WriteFile(filepath.Join(tree.apiDir, "workflow-named.check.ts"), []byte(workflowNamedCheck), 0o644); err != nil {
		t.Fatal(err)
	}
	tree.typeCheck(t)
}
