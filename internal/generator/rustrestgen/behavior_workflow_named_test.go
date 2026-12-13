package rustrestgen

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
)

// The named states fixture (#817): fixture-workflow-named-api serves
// IssueActions, @behaviorOperations of Issue for any signed-in caller,
// beside table operations that create a team, a team's named state and an
// issue and read an issue, over fixture-workflow-named-db, its one DB
// dependency. Its Issue's status is a Workflow bound to its team's named
// states, each a TeamState in one category: transition takes state, a
// named state's key, in place of to, and a create's body may name the
// named state the issue starts in.
var workflowNamedFixture = behaviorFixture{api: "fixture-workflow-named-api", db: "fixture-workflow-named-db"}

// workflowNamedDeps are fixture-workflow-named-api's Deps as the dispatch
// layer sets them: a pool of fixture-workflow-named-db, whose Rust types
// the crate re-exports for the repositories its table operations are
// served from, and the layout and the crates its behaviors run with.
func workflowNamedDeps(t *testing.T) (*APIOutput, DepsInfo) {
	t.Helper()
	_, db, reg := workflowNamedFixture.load(t)
	output := workflowNamedFixture.generate(t, db)
	deps := behaviorDeps(behaviorLayout(t, db, reg))
	deps.Database = workflowNamedFixture.db
	deps.DatabaseTypesCrate = naming.Default().RustTypesCrate(workflowNamedFixture.db)
	deps.DatabaseTypesPath = "../../types/rust/" + workflowNamedFixture.db
	return output, deps
}

// TestWriteRustAPIGoldenWorkflowNamed pins the crate of
// fixture-workflow-named-api (#817): the router mounts the status's
// transition, run through the behaviors' core with run_operation, beside
// the table operations, each served from the database's repositories by
// src/tables.rs, whose createIssue's body holds stateId, the relation the
// Workflow names, and makes no transition of its own; no namespace trait
// has a method; src/behaviors.rs embeds the database's layout, which
// carries the Workflow's named; and the crate's permissions list the
// permission a transition names. Regenerate with:
// go test ./internal/generator/rustrestgen -run TestWriteRustAPIGoldenWorkflowNamed -update
func TestWriteRustAPIGoldenWorkflowNamed(t *testing.T) {
	output, deps := workflowNamedDeps(t)
	if err := output.SetDeps(deps); err != nil {
		t.Fatalf("set deps: %v", err)
	}
	var served []string
	for _, endpoint := range output.Endpoints {
		line := endpoint.Namespace + "." + endpoint.Name + " " + strings.ToUpper(endpoint.Method) + " " + endpoint.Path
		switch {
		case endpoint.Behavior != nil:
			b := endpoint.Behavior
			if b.Preconditions {
				t.Errorf("%s takes the caller's preconditions: no use of %s takes one", line, workflowNamedFixture.db)
			}
			line += " " + b.Type + "." + b.Use + "." + b.Operation
		case endpoint.Table != nil:
			line += " " + endpoint.Table.Kind
		default:
			t.Errorf("%s is neither a behavior operation nor a table operation", line)
		}
		served = append(served, line)
	}
	slices.Sort(served)
	if want := []string{
		"issue.statusTransition POST /api/issue/{id}/status/transition Issue.status.transition",
		"issues.createIssue POST /api/teams/{teamId}/issues create",
		"issues.getIssue GET /api/issues/{id} read",
		"teams.createTeam POST /api/teams create",
		"teams.createTeamState POST /api/teams/{teamId}/states create",
	}; !slices.Equal(served, want) {
		t.Errorf("the operations\n%q, want\n%q", served, want)
	}
	if len(output.ImplementedEndpoints()) != 0 {
		t.Errorf("implemented endpoints %d, want none: every operation is a behavior's or a table's", len(output.ImplementedEndpoints()))
	}
	if len(output.UnservedTables) != 0 {
		t.Errorf("table operations left to the implementation %+v, want none", output.UnservedTables)
	}
	if len(output.Workers) != 0 || len(output.BehaviorWorkers) != 0 {
		t.Errorf("workers %+v and behavior workers %+v, want none", output.Workers, output.BehaviorWorkers)
	}

	generated := writeGoldenAPI(t, workflowNamedFixture.api, output)
	// src/tables.rs, which writeGoldenAPI does not hold, is held here.
	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatalf("write api: %v", err)
	}
	tables, err := os.ReadFile(filepath.Join(dir, "src", TablesFile))
	if err != nil {
		t.Fatalf("read generated %s: %v", TablesFile, err)
	}
	generated["src/"+TablesFile] = string(tables)
	golden := filepath.Join("testdata", "golden", workflowNamedFixture.api, "src", TablesFile)
	if goldentest.Updating() {
		if err := os.WriteFile(golden, tables, 0o644); err != nil {
			t.Fatal(err)
		}
	} else if want, err := os.ReadFile(golden); err != nil || string(tables) != string(want) {
		t.Errorf("%s/src/%s differs from golden (run with -update to accept): %v", workflowNamedFixture.api, TablesFile, err)
	}

	for file, want := range map[string][]string{
		"Cargo.toml": {
			`superschematic-rules-adapter = { path = "../../../../runtime/engine/rust/rules-adapter", features = ["postgres"] }`,
			`superschematic-rules-behaviors = { path = "../../../../runtime/engine/rust/rules-behaviors" }`,
			`schemas-fixture-workflow-named-db-types = { path = "../../types/rust/fixture-workflow-named-db", features = ["postgres"] }`,
		},
		"src/lib.rs": {"pub mod behaviors;", "pub mod tables;", "pub use schemas_fixture_workflow_named_db_types as database_types;"},
		"src/router.rs": {
			"behaviors::run_operation(\n        &state.implementations.behaviors,\n        &ctx,\n        \"Issue\",\n        &args.id,\n        \"status\",\n        \"transition\",",
		},
		"src/behaviors.rs": {
			`pub const RULES_LAYOUT: &str = r#"{`,
			"postgres::run_operation(",
			`"named"`,
			`"state_id"`,
		},
		"src/tables.rs": {
			`r#"{"kind":"create","type":"Issue","name":"createIssue","parents":["teamId"],"view":["id","teamId","title","status","stateId"],"body":["title","stateId"]}"#`,
			`r#"{"kind":"create","type":"TeamState","name":"createTeamState","parents":["teamId"],"view":["id","teamId","name","category","position"],"body":["name","category","position"]}"#`,
		},
	} {
		for _, text := range want {
			if !strings.Contains(generated[file], text) {
				t.Errorf("%s does not contain %q", file, text)
			}
		}
	}
	if strings.Contains(generated["src/router.rs"], "run_operation_with_preconditions") {
		t.Error("src/router.rs names run_operation_with_preconditions: no use takes a precondition")
	}
	if strings.Contains(generated["src/tables.rs"], `"starts"`) {
		t.Error("src/tables.rs gives createIssue a start state: its body names no status, and the core starts the row")
	}
	if !strings.Contains(output.PermissionCatalogJSON, `"issues.start"`) {
		t.Error("the crate's permissions.json does not list issues.start")
	}
}
