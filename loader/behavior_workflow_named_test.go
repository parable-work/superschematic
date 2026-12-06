package loader

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
)

// The fixtures of a Workflow that binds a table of named states (#817): a
// database whose Issue's status names TeamState, each a named state of one
// Team in one category, and an API that serves Issue's behavior operations
// beside creates of its three tables and a read of an issue.
const (
	workflowNamedDBFixture  = "../internal/loader/tsreader/testdata/services/fixture-workflow-named-db"
	workflowNamedAPIFixture = "../internal/loader/tsreader/testdata/services/fixture-workflow-named-api"
)

// TestWorkflowNamedFixturesLoad: both fixtures load with no warning; the
// API's transition takes state, a named state's key, beside a to that is
// no longer required and the from every Workflow's takes, and answers the
// named state the row is in; its createIssue's body sets the relation the
// Workflow names, which a create may; and the expanded IR of both is held
// to its golden (#817).
func TestWorkflowNamedFixturesLoad(t *testing.T) {
	var warnings []string
	warn := WithWarnings(func(d *verify.Diagnostic) { warnings = append(warnings, d.Msg) })
	db, err := LoadService(filepath.FromSlash(workflowNamedDBFixture), warn)
	if err != nil {
		t.Fatal(err)
	}
	issue := db.Types["Issue"]
	if issue == nil || len(issue.TypeBehaviors()) > 0 || len(issue.FieldBehaviors()) != 1 {
		t.Fatalf("Issue = %s", marshal(t, issue))
	}
	compareExpanded(t, db, "fixture-workflow-named-db.expanded.json")

	api, err := LoadService(filepath.FromSlash(workflowNamedAPIFixture), warn)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) > 0 {
		t.Errorf("the fixtures' warnings = %q, want none", warnings)
	}
	fieldsOf := func(name string) []string {
		t.Helper()
		td := api.Types[name]
		if td == nil {
			t.Fatalf("the API has no %s", name)
		}
		var fields []string
		for _, fd := range td.Fields {
			fields = append(fields, fd.Name+":"+fd.TypeRef.Name+":"+map[bool]string{true: "required", false: "optional"}[fd.Required])
		}
		return fields
	}
	for name, want := range map[string][]string{
		"IssueStatusTransitionInput":  {"from:IssueStatusState:optional", "state:string:optional", "to:IssueStatusState:optional"},
		"IssueStatusTransitionResult": {"from:IssueStatusState:required", "state:string:optional", "to:IssueStatusState:required", "unchanged:boolean:optional"},
		"CreateIssueInput":            {"title:string:required", "stateId:Identity.UUID:optional"},
	} {
		if got := fieldsOf(name); !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	var served []string
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			switch {
			case op.BehaviorOperation != nil:
				served = append(served, set.Name+"."+op.Name+" "+op.BehaviorOperation.Type+"."+op.BehaviorOperation.Use)
			case op.TableOperation != nil:
				served = append(served, set.Name+"."+op.Name+" "+op.TableOperation.Kind+" "+op.TableOperation.Type)
			}
		}
	}
	if want := []string{
		"IssueActions.statusTransition Issue.status",
		"Teams.createTeam create Team",
		"Teams.createTeamState create TeamState",
		"Issues.createIssue create Issue",
		"Issues.getIssue read Issue",
	}; !slices.Equal(served, want) {
		t.Errorf("the API's operations = %q, want %q", served, want)
	}
	compareExpanded(t, api, "fixture-workflow-named-api.expanded.json")
}
