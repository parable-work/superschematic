package apigen_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
)

// workflowNamedFixtures are the fixtures of a Workflow that binds a table
// of named states (#817): fixture-workflow-named-api serves the status
// operations of fixture-workflow-named-db's Issue from a
// @behaviorOperations set, beside table operations that create a team, a
// team's named state and an issue, whose body may name the named state it
// starts in, and read an issue.
var workflowNamedFixtures = behaviorFixtures{"fixture-workflow-named-api", "fixture-workflow-named-db"}

// TestWriteAPIGoldenWorkflowNamed generates the Go API module of
// fixture-workflow-named-api and holds the files a Workflow's named states
// reach to their golden copies: the routes, whose handler of the status's
// transition runs it with runBehaviorOperation; tables.go, whose
// createIssue sets the row's named state from its body and makes no
// transition; the interfaces, which have no method; behaviors.go and
// deps.go; the OpenAPI document, whose transition takes state beside a to
// that is no longer required and answers the named state; and the
// permission catalog, which lists the permission a transition names.
// Regenerate with:
// go test ./internal/generator/apigen -run TestWriteAPIGoldenWorkflowNamed -update
func TestWriteAPIGoldenWorkflowNamed(t *testing.T) {
	api, db := loadFixturePair(t, workflowNamedFixtures)
	output := generatePairAPI(t, workflowNamedFixtures, api, db)

	var served []string
	for _, ep := range output.Endpoints {
		line := ep.Method + " " + ep.Path
		switch {
		case ep.BehaviorOperation() != nil:
			if ep.BehaviorPreconditions {
				t.Errorf("%s carries the caller's preconditions: no use of %s takes them", line, workflowNamedFixtures.db)
			}
			line += " " + ep.BehaviorRepositoryCall()
		case ep.TableOperation() != nil:
			line += " " + ep.TableOperation().Kind + " " + ep.TableOperation().Type
		default:
			t.Errorf("%s is neither a behavior operation nor a table operation", line)
		}
		served = append(served, line)
	}
	slices.Sort(served)
	want := []string{
		"GET /api/issues/{id} read Issue",
		"POST /api/issue/{id}/status/transition GetIssueRepository().Status().Transition",
		"POST /api/teams create Team",
		"POST /api/teams/{teamId}/issues create Issue",
		"POST /api/teams/{teamId}/states create TeamState",
	}
	if !slices.Equal(served, want) {
		t.Fatalf("the endpoints = %q, want %q", served, want)
	}
	if output.Deps.Database != workflowNamedFixtures.db || !output.Deps.Rules {
		t.Fatalf("Deps = %+v, want the ORM of %s, which requires the rules module", output.Deps, workflowNamedFixtures.db)
	}

	paths := naming.LocalPaths{
		ScalarGo:        "/repo/third_party/superscalar/go",
		SchemaIR:        "/repo/ir",
		SchemaRuntimeGo: "/repo/runtime/schema/go",
		HTTPRuntimeGo:   "/repo/runtime/http/go",
		RulesGo:         "/repo/runtime/rules/go",
	}
	if err := apigen.SetReplacePaths(output, paths, "/repo/schemas/dist/api/"+workflowNamedFixtures.api); err != nil {
		t.Fatalf("set replace paths: %v", err)
	}
	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("write api: %v", err)
	}
	goldenDir := filepath.Join("testdata", "golden", workflowNamedFixtures.api)
	for _, name := range []string{"go.mod", "routes.go", "tables.go", "interfaces.go", "behaviors.go", "deps.go", "openapi.json", "permissions.json"} {
		got, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatalf("read generated %s: %v", name, err)
		}
		goldenPath := filepath.Join(goldenDir, name)
		if goldentest.Updating() {
			if err := os.MkdirAll(goldenDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(goldenPath)
		if err != nil {
			t.Fatalf("read golden %s: %v", name, err)
		}
		if string(got) != string(want) {
			t.Errorf("%s differs from golden (run with -update to accept)", name)
		}
	}

	// The create route hands the body's named state to the ORM's create as
	// it is, and so to the behaviors' core: it makes no transition.
	tables, err := os.ReadFile(filepath.Join(outDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"row.State.Id = input.StateId", "created, err := repo.CreateOne(ctx, row)"} {
		if !strings.Contains(string(tables), want) {
			t.Errorf("tables.go holds no %q", want)
		}
	}
	if strings.Contains(string(tables), "Status().Transition(") {
		t.Error("tables.go makes a transition, and createIssue's body names no status")
	}
}
