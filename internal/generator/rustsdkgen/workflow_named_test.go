package rustsdkgen

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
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

// TestWorkflowNamedSDKGolden pins every file of the Rust SDK for
// fixture-workflow-named-api, its tool documents included (#817): the
// status's transition is a method of a struct of its own, the field of the
// namespace named for its field, issue.status.transition, whose input
// takes state beside a to that is no longer required, and its tool is
// named issue.status.transition with the method status.transition; and
// create_issue takes the path's team and a body that may hold state_id.
// Regenerate with:
// go test ./internal/generator/rustsdkgen -run TestWorkflowNamedSDKGolden -update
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
		ModulePath:   "example.com/schemas/api/" + namedStatesService,
		TypesModule:  "example.com/schemas/types/go/" + namedStatesService,
		Dependencies: map[string]*ir.Schema{"fixture-workflow-named-db": db},
		Clock:        nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	root := t.TempDir()
	sdkDir := filepath.Join(root, "sdk", "rust", namedStatesService)
	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate(namedStatesService), naming.Default().RustTypesCrate(namedStatesService), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, filepath.Join(root, "types", "rust", namedStatesService), nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	goldentest.Tree(t, sdkDir, filepath.Join("testdata", "golden", namedStatesService))

	var got []string
	for _, ns := range sdkOutput.Namespaces {
		for _, member := range ns.Members {
			for _, ep := range member.Endpoints {
				got = append(got, ns.FieldName+"."+member.FieldName+" "+member.StructName+"::"+ep.MethodName)
			}
		}
	}
	if want := []string{"issue.status IssueStatusOperations::transition"}; !slices.Equal(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}
	tools, err := GenerateTools(sdkOutput, apiOutput, nestedArraysClock)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name+" "+tool.MethodName)
	}
	if want := "issue.status.transition status.transition"; !slices.Contains(names, want) {
		t.Errorf("tools = %v, want %s among them", names, want)
	}
}
