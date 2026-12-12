package gosdkgen

import (
	"os"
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

// TestWorkflowNamedSDKGolden pins every file of the Go SDK for
// fixture-workflow-named-api (#817): the status's transition is a method
// of a struct of its own, the field of the namespace named for its field
// (IssueNamespace.Status.Transition), whose input takes State beside a To
// that is no longer required; and CreateIssue takes the path's team and a
// body that may hold StateId. TestWorkflowNamedGoServer, in the generator
// package, builds it and calls a server through it. Regenerate with:
// go test ./internal/generator/gosdkgen -run TestWorkflowNamedSDKGolden -update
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
	sdkDir := filepath.Join(root, "sdk", "go", namedStatesService)
	typesDir := filepath.Join(root, "types", "go", namedStatesService)
	if err := os.MkdirAll(typesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sdkOutput, err := Generate(apiOutput, "example.com/schemas/sdk/go/"+namedStatesService, "sdk", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	goldentest.Tree(t, sdkDir, filepath.Join("testdata", "golden", namedStatesService))

	var got []string
	for _, ns := range sdkOutput.Namespaces {
		for _, member := range ns.Members {
			for _, ep := range member.Endpoints {
				got = append(got, ns.StructName+"."+member.FieldName+" *"+member.StructName+"."+ep.MethodName)
			}
		}
	}
	if want := []string{"IssueNamespace.Status *IssueStatusOperations.Transition"}; !slices.Equal(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}
}
