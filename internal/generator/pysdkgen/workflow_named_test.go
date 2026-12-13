package pysdkgen

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// namedStatesService is the API that serves fixture-workflow-named-db's
// tables (#817): the transition of Issue's status, a Workflow bound to its
// team's named states, beside creates of a team, a team's named state and
// an issue, whose body may name the named state it starts in, and a read
// of an issue.
const namedStatesService = "fixture-workflow-named-api"

// TestWorkflowNamedSDKGolden pins every file of the Python SDK for
// fixture-workflow-named-api (#817): the status's transition is a method
// of a class of its own, the property of the namespace named for its
// field, sdk.issue.status.transition, whose input takes state beside a to
// that is no longer required; and create_issue takes the path's team and a
// body that may hold state_id. Regenerate with:
// go test ./internal/generator/pysdkgen -run TestWorkflowNamedSDKGolden -update
func TestWorkflowNamedSDKGolden(t *testing.T) {
	load := func(name string) *ir.Schema {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, name), loader.WithWarnings(func(*verify.Diagnostic) {}))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema
	}
	schema, db := load(namedStatesService), load("fixture-workflow-named-db")
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   namedStatesService,
		Dependencies: map[string]*ir.Schema{"fixture-workflow-named-db": db},
		Clock:        nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	outDir := t.TempDir()
	sdkOutput, err := Generate(apiOutput, "", "", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDK(sdkOutput, outDir); err != nil {
		t.Fatalf("WriteSDK: %v", err)
	}
	goldentest.Tree(t, outDir, filepath.Join("testdata", "golden", namedStatesService))

	var got []string
	for _, ns := range sdkOutput.Namespaces {
		for _, member := range ns.Members {
			for _, ep := range member.Endpoints {
				got = append(got, ns.AccessorName+"."+member.FieldName+" "+member.ClassName+"."+ep.MethodName)
			}
		}
	}
	if want := []string{"issue.status IssueStatusOperations.transition"}; !slices.Equal(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}
}
