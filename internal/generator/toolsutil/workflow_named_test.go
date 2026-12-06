package toolsutil_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestToolSchemasGoldenWorkflowNamed pins the tool schemas of
// fixture-workflow-named-api (#817): Issue's namespace holds the member
// status, a field use; its transition's tool takes state, a named state's
// key, beside to and from, each the enum of the Workflow's states, and
// requires the row's key alone, since a transition names a named state or
// a state; createIssue's tool takes the path's team, a title and a
// stateId it does not require; and no tool takes preconditions, since no
// use takes one. Regenerate with:
// go test ./internal/generator/toolsutil -run TestToolSchemasGoldenWorkflowNamed -update
func TestToolSchemasGoldenWorkflowNamed(t *testing.T) {
	const fixture, database = "fixture-workflow-named-api", "fixture-workflow-named-db"
	quiet := loader.WithWarnings(func(*verify.Diagnostic) {})
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), quiet)
	if err != nil {
		t.Fatalf("load %s: %v", fixture, err)
	}
	db, err := loader.LoadService(filepath.Join(fixturesDir, database), quiet)
	if err != nil {
		t.Fatalf("load %s: %v", database, err)
	}
	output, err := apigen.Generate(schema, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   fixture,
		Dependencies: map[string]*ir.Schema{database: db},
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	var endpoints []apigen.EndpointInfo
	for _, ep := range output.Endpoints {
		if bo := ep.BehaviorOperation(); bo != nil && codegen.ToCamelCase(bo.Type) == "issue" {
			endpoints = append(endpoints, ep)
		}
	}
	members, err := toolsutil.BehaviorMembers("issue", endpoints)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, member := range members {
		got = append(got, member.Use+" "+member.Behavior+" "+map[bool]string{true: "true", false: "false"}[member.Implemented()])
	}
	if want := []string{"status Workflow false"}; !slices.Equal(got, want) {
		t.Errorf("issue's members = %v, want %v", got, want)
	}

	tools := buildToolSchemas(t, output)
	byName := map[string]toolSchema{}
	for _, tool := range tools {
		byName[tool.Name] = tool
	}
	if want := []string{"issue.statusTransition", "issues.createIssue", "issues.getIssue", "teams.createTeam", "teams.createTeamState"}; !slices.Equal(keysOf(byName), want) {
		t.Errorf("tools = %v, want %v", keysOf(byName), want)
	}
	for name, tool := range byName {
		if _, ok := tool.Parameters.Properties["preconditions"]; ok {
			t.Errorf("%s takes preconditions, and no use of its table takes one", name)
		}
	}
	transition := byName["issue.statusTransition"].Parameters
	states := []string{"backlog", "todo", "in_progress", "done", "canceled"}
	for _, name := range []string{"to", "from"} {
		if property := transition.Properties[name]; !slices.Equal(property.Enum, states) {
			t.Errorf("issue.statusTransition's %s = %+v, want the Workflow's states", name, property)
		}
	}
	if _, ok := transition.Properties["state"]; !ok {
		t.Errorf("issue.statusTransition takes no state: %v", keysOf(transition.Properties))
	}
	if want := []string{"id"}; !slices.Equal(transition.Required, want) {
		t.Errorf("issue.statusTransition requires %v, want %v", transition.Required, want)
	}
	create := byName["issues.createIssue"].Parameters
	if _, ok := create.Properties["stateId"]; !ok || slices.Contains(create.Required, "stateId") || !slices.Contains(create.Required, "title") || !slices.Contains(create.Required, "teamId") {
		t.Errorf("issues.createIssue's parameters = %v, requiring %v, want a stateId it does not require beside teamId and title", keysOf(create.Properties), create.Required)
	}
	compareToolSchemasGolden(t, fixture, tools)
}
