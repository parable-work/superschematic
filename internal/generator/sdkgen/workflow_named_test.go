package sdkgen

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
)

// namedStatesAPI is the API that serves fixture-workflow-named-db's
// tables (#817): the transition of Issue's status, a Workflow bound to its
// team's named states, beside creates of a team, a team's named state and
// an issue, whose body may name the named state it starts in, and a read
// of an issue.
const namedStatesAPI = "fixture-workflow-named-api"

// namedStatesAPIGolden is fixture-workflow-named-api's SDK, whose types
// package depends on fixture-workflow-named-db's.
func namedStatesAPIGolden(t *testing.T) goldenSDK {
	schema, db, apiOutput, parseable := loadBehaviorAPI(t, namedStatesAPI, "fixture-workflow-named-db")
	return goldenSDK{
		apiOutput: apiOutput,
		parseable: parseable,
		clock:     nestedArraysClock,
		types: []goldenTypes{
			{name: namedStatesAPI, schema: schema, deps: map[string]*ir.Schema{"fixture-workflow-named-db": db}},
			{name: "fixture-workflow-named-db", schema: db},
		},
	}
}

// TestWorkflowNamedSDKGolden pins every file of the TypeScript SDK for
// fixture-workflow-named-api, its tool documents included (#817): the
// status's transition sits in a class under its field,
// sdk.issue.status.transition(id, { state }), whose input takes state
// beside a to that is no longer required, and its tool is
// issue.status.transition; createIssue takes the path's team and a body
// that may hold stateId. TestEveryGoldenSDKTypeChecks type-checks it.
// Regenerate with:
// go test ./internal/generator/sdkgen -run TestWorkflowNamedSDKGolden -update
func TestWorkflowNamedSDKGolden(t *testing.T) {
	_, _, apiOutput, parseable := loadBehaviorAPI(t, namedStatesAPI, "fixture-workflow-named-db")
	outDir := t.TempDir()
	sdkOutput, err := Generate(apiOutput, parseable, nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	goldentest.Tree(t, outDir, filepath.Join("testdata", "golden", namedStatesAPI))

	var members []string
	for _, ns := range sdkOutput.Namespaces {
		for _, member := range ns.Members {
			for _, ep := range member.Endpoints {
				members = append(members, ns.Name+" "+member.ClassName+"."+ep.MethodPath()+" "+ep.ToolName)
			}
		}
	}
	if want := []string{"issue IssueStatusOperations.status.transition issue.status.transition"}; !slices.Equal(members, want) {
		t.Errorf("members = %v, want %v", members, want)
	}
	for file, wants := range map[string][]string{
		"issue.ts":  {"public readonly status: IssueStatusOperations;", "export class IssueStatusOperations {", "public async transition(", "`/api/issue/${encodeURIComponent(id)}/status/transition`"},
		"issues.ts": {"public async createIssue(", "`/api/teams/${encodeURIComponent(teamId)}/issues`", "public async getIssue("},
		"teams.ts":  {"public async createTeam(", "public async createTeamState(", "`/api/teams/${encodeURIComponent(teamId)}/states`"},
	} {
		source, err := os.ReadFile(filepath.Join(outDir, "namespaces", file))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(source), want) {
				t.Errorf("namespaces/%s lacks %q", file, want)
			}
		}
	}
}
