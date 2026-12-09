package sdkgen

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/loader/behaviorfields"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

func buildCollaborativeSDKSchema(t *testing.T) (*ir.Schema, *ir.Schema, *registry.Registry) {
	t.Helper()
	reg := registry.New(naming.Default())
	db := ir.NewSchema("collab-db", ir.SchemaKindDB)
	db.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID"}
	db.Scalars["Generic.Int64"] = &ir.ScalarDef{Name: "Generic.Int64"}
	db.Scalars["Generic.JSON"] = &ir.ScalarDef{Name: "Generic.JSON"}
	db.Types["Document"] = &ir.TypeDef{
		Name: "Document",
		Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{{
			Name:       "Collaborative",
			Implements: true,
			Config:     json.RawMessage(`{"fields":["title","body"],"autoCommit":true,"history":{"enabled":true,"maxEntries":10}}`),
		}},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "body", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	if _, err := behaviorfields.Expand(db, reg); err != nil {
		t.Fatalf("behaviorfields.Expand: %v", err)
	}
	api := ir.NewSchema("collab-api", ir.SchemaKindAPI)
	api.OperationSets = []*ir.OperationSet{
		{
			Name:               "Documents",
			BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Document"},
		},
	}
	if _, err := behaviorops.Expand(api, db, reg); err != nil {
		t.Fatalf("behaviorops.Expand: %v", err)
	}
	return api, db, reg
}

func TestCollaborativeSDKGenerationAndRuntime(t *testing.T) {
	apiSchema, dbSchema, reg := buildCollaborativeSDKSchema(t)
	deps := map[string]*ir.Schema{dbSchema.Name: dbSchema}

	apiOutput, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   apiSchema.Name,
		ModulePath:   "example.com/schemas/api/" + apiSchema.Name,
		TypesModule:  "example.com/schemas/types/go/" + apiSchema.Name,
		Dependencies: deps,
		Clock:        nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(apiSchema, tsgen.Options{
		SchemaName:         apiSchema.Name,
		Dependencies:       deps,
		DependencyPackages: map[string]string{dbSchema.Name: naming.Default().NpmTypesPackage(dbSchema.Name)},
		Clock:              nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}

	tmp := t.TempDir()
	sdkDir := filepath.Join(tmp, "sdk")
	apiTypesDir := filepath.Join(tmp, "api-types")
	dbTypesDir := filepath.Join(tmp, "db-types")

	dbTSOutput, err := tsgen.Generate(dbSchema, tsgen.Options{
		SchemaName: dbSchema.Name,
		Registry:   reg,
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("tsgen.Generate(db): %v", err)
	}
	if err := tsgen.WriteTypes(dbTSOutput, dbTypesDir); err != nil {
		t.Fatalf("tsgen.WriteTypes(db): %v", err)
	}
	if err := tsgen.WriteTypes(tsOutput, apiTypesDir); err != nil {
		t.Fatalf("tsgen.WriteTypes(api): %v", err)
	}

	sdkOutput, err := Generate(apiOutput, tsgen.ParseableTypeNames(tsOutput), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !sdkOutput.HasCollaborativeEndpoints {
		t.Fatalf("expected HasCollaborativeEndpoints = true")
	}
	if !sdkOutput.HasSubscribableEndpoints {
		t.Fatalf("expected HasSubscribableEndpoints = true (from Collaborative.draft)")
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	// Verify collaborative.ts, index.ts, package.json, types.ts, client.ts, and namespace methods.
	collabBytes, err := os.ReadFile(filepath.Join(sdkDir, "collaborative.ts"))
	if err != nil {
		t.Fatalf("collaborative.ts missing: %v", err)
	}
	if !strings.Contains(string(collabBytes), "export class CollaborativeSession") {
		t.Fatalf("collaborative.ts missing CollaborativeSession")
	}
	nsBytes, err := os.ReadFile(filepath.Join(sdkDir, "namespaces", "documents.ts"))
	if err != nil {
		t.Fatalf("namespaces/documents.ts missing: %v", err)
	}
	nsText := string(nsBytes)
	for _, want := range []string{
		"async applyUpdate(",
		"async readDraft(",
		"async draft(",
		"subscribeDraft(",
		"async commit(",
		"async discardDraft(",
		"async listHistory(",
		"async sendPresence(",
	} {
		if !strings.Contains(nsText, want) {
			t.Fatalf("namespaces/documents.ts missing %q:\n%s", want, nsText)
		}
	}
	typesBytes, err := os.ReadFile(filepath.Join(sdkDir, "types.ts"))
	if err != nil {
		t.Fatalf("read types.ts: %v", err)
	}
	if !strings.Contains(string(typesBytes), "export interface SubscriptionSignalEvent") {
		t.Fatalf("types.ts missing SubscriptionSignalEvent")
	}

	// Wire @schemas/collab-api-types and @schemas/collab-db-types for Bun runtime test.
	scopeDir := filepath.Join(sdkDir, "node_modules", "@schemas")
	if err := os.MkdirAll(scopeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(apiTypesDir, filepath.Join(scopeDir, apiSchema.Name+"-types")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dbTypesDir, filepath.Join(scopeDir, dbSchema.Name+"-types")); err != nil {
		t.Fatal(err)
	}

	bunPath, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not in PATH; skipping CollaborativeSession runtime test")
	}
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve current test file path")
	}
	run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), "test_collaborative.js"))
	run.Env = append(os.Environ(), "SDK_DIR="+sdkDir)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("test_collaborative.js failed: %v\n%s", err, out)
	}
	t.Logf("test_collaborative.js:\n%s", out)
}
