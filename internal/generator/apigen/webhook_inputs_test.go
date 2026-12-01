package apigen_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

const webhooksAPI = "fixture-webhooks-api"

// TestWebhookInputsAllowUnknownFields holds which endpoints of
// fixture-webhooks-api decode their input dropping the keys its type does
// not declare (D87): a @webhook's input, receivePlaidEvent's and
// receiveStripeEvent's, unless its type is @strictJSON, as
// receiveLedgerEvent's is. receiveGithubEvent takes no input type.
func TestWebhookInputsAllowUnknownFields(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, webhooksAPI))
	if err != nil {
		t.Fatalf("load %s: %v", webhooksAPI, err)
	}
	if !schema.Types["PlaidError"].AllowUnknownFields || schema.Types["PlaidItemEvent"].AllowUnknownFields {
		t.Fatalf("@allowUnknownFields did not reach the IR as declared: PlaidError=%v PlaidItemEvent=%v",
			schema.Types["PlaidError"].AllowUnknownFields, schema.Types["PlaidItemEvent"].AllowUnknownFields)
	}
	output, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  webhooksAPI,
		ModulePath:  "example.com/schemas/api/" + webhooksAPI,
		TypesModule: "example.com/schemas/types/go/" + webhooksAPI,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"receivePlaidEvent":  true,
		"receiveStripeEvent": true,
		"receiveLedgerEvent": false,
		"receiveGithubEvent": false,
		"getEvent":           false,
	}
	for _, endpoint := range output.Endpoints {
		if expected, ok := want[endpoint.Name]; ok {
			if endpoint.InputAllowsUnknownFields != expected {
				t.Errorf("%s: InputAllowsUnknownFields = %v, want %v", endpoint.Name, endpoint.InputAllowsUnknownFields, expected)
			}
			if (endpoint.InputShape != nil) != expected {
				t.Errorf("%s: InputShape present = %v, want %v", endpoint.Name, endpoint.InputShape != nil, expected)
			}
		}
	}
}

// TestWebhookRoutesDropUndeclaredKeys generates the Go types and API
// modules of fixture-webhooks-api (extended with nested open, closed
// @strictJSON/@denyUnknownFields, array, 2D array, map, union, variant,
// and cyclic types), copies testdata/webhook_inputs_routes_test.go into
// the API module and runs it (D87, #666).
func TestWebhookRoutesDropUndeclaredKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, webhooksAPI))
	if err != nil {
		t.Fatalf("load %s: %v", webhooksAPI, err)
	}
	addNestedWebhookFixtures(t, schema)
	apiDir := writeGoAPIModule(t, schema, webhooksAPI)
	content, err := os.ReadFile(filepath.Join("testdata", "webhook_inputs_routes_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "webhook_inputs_routes_test.go"), content, 0o644); err != nil {
		t.Fatal(err)
	}
	runGoAPIModule(t, apiDir)
}

func addNestedWebhookFixtures(t *testing.T, schema *ir.Schema) {
	t.Helper()
	kindOpen, kindStrict, kindDeny := "open", "strict", "deny"
	schema.Enums["VariantMode"] = &ir.EnumDef{
		Name: "VariantMode",
		Values: []ir.EnumValueDef{
			{Name: "Open", SerializedAs: "open"},
			{Name: "Strict", SerializedAs: "strict"},
			{Name: "Deny", SerializedAs: "deny"},
		},
	}
	schema.Types["OpenDetail"] = &ir.TypeDef{
		Name: "OpenDetail",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "code", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "label", TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	schema.Types["StrictDetail"] = &ir.TypeDef{
		Name:       "StrictDetail",
		Role:       ir.RoleEmbeddedStruct,
		StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "inner", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
		},
	}
	schema.Types["DenyDetail"] = &ir.TypeDef{
		Name:              "DenyDetail",
		Role:              ir.RoleEmbeddedStruct,
		DenyUnknownFields: true,
		Fields: []*ir.FieldDef{
			{Name: "token", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "inner", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
		},
	}
	schema.Types["DiscOpen"] = &ir.TypeDef{
		Name: "DiscOpen",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &kindOpen},
			{Name: "value", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "detail", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
		},
	}
	schema.Types["DiscStrict"] = &ir.TypeDef{
		Name:       "DiscStrict",
		Role:       ir.RoleEmbeddedStruct,
		StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &kindStrict},
			{Name: "strict_val", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["DiscDeny"] = &ir.TypeDef{
		Name:              "DiscDeny",
		Role:              ir.RoleEmbeddedStruct,
		DenyUnknownFields: true,
		Fields: []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &kindDeny},
			{Name: "deny_val", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Unions["DiscPayload"] = &ir.UnionDef{
		Name:  "DiscPayload",
		Types: []string{"DiscOpen", "DiscStrict", "DiscDeny"},
	}
	schema.Types["UntaggedDeny"] = &ir.TypeDef{
		Name:              "UntaggedDeny",
		Role:              ir.RoleEmbeddedStruct,
		DenyUnknownFields: true,
		Fields: []*ir.FieldDef{
			{Name: "deny_key", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["UntaggedOpen"] = &ir.TypeDef{
		Name: "UntaggedOpen",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "open_key", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "detail", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
		},
	}
	schema.Types["UntaggedStrict"] = &ir.TypeDef{
		Name:       "UntaggedStrict",
		Role:       ir.RoleEmbeddedStruct,
		StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "strict_key", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Unions["UntaggedPayload"] = &ir.UnionDef{
		Name:  "UntaggedPayload",
		Types: []string{"UntaggedDeny", "UntaggedOpen", "UntaggedStrict"},
	}
	schema.Unions["StepVariant"] = &ir.UnionDef{
		Name:  "StepVariant",
		Types: []string{"OpenDetail", "StrictDetail", "DenyDetail"},
		By:    "variant_mode",
		Arms: map[string]string{
			"open":   "OpenDetail",
			"strict": "StrictDetail",
			"deny":   "DenyDetail",
		},
	}
	schema.Types["TreeNode"] = &ir.TypeDef{
		Name: "TreeNode",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "next", TypeRef: ir.TypeRef{Name: "TreeNode"}},
			{Name: "children", TypeRef: ir.TypeRef{Name: "TreeNode", IsArray: true}},
		},
	}
	schema.Types["CycleA"] = &ir.TypeDef{
		Name: "CycleA",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "a", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "b", TypeRef: ir.TypeRef{Name: "CycleB"}},
		},
	}
	schema.Types["CycleB"] = &ir.TypeDef{
		Name: "CycleB",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "b", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "a", TypeRef: ir.TypeRef{Name: "CycleA"}},
		},
	}
	schema.Types["ComplexWebhookEvent"] = &ir.TypeDef{
		Name: "ComplexWebhookEvent",
		Role: ir.RoleAPIInput,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "open", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
			{Name: "strict_child", TypeRef: ir.TypeRef{Name: "StrictDetail"}},
			{Name: "deny_child", TypeRef: ir.TypeRef{Name: "DenyDetail"}},
			{Name: "items", TypeRef: ir.TypeRef{Name: "OpenDetail", IsArray: true}},
			{Name: "strict_items", TypeRef: ir.TypeRef{Name: "StrictDetail", IsArray: true}},
			{Name: "matrix", TypeRef: ir.TypeRef{Name: "OpenDetail", IsArray: true, IsArrayOfArrays: true}},
			{Name: "by_key", TypeRef: ir.TypeRef{Name: "OpenDetail", IsMap: true}},
			{Name: "disc", TypeRef: ir.TypeRef{Name: "DiscPayload"}},
			{Name: "untagged", TypeRef: ir.TypeRef{Name: "UntaggedPayload"}},
			{Name: "variant_mode", TypeRef: ir.TypeRef{Name: "VariantMode"}, Required: true, Default: &kindOpen},
			{Name: "variant_data", TypeRef: ir.TypeRef{Name: "StepVariant"}},
			{Name: "tree", TypeRef: ir.TypeRef{Name: "TreeNode"}},
			{Name: "cycle", TypeRef: ir.TypeRef{Name: "CycleA"}},
		},
	}
	found := false
	for _, set := range schema.OperationSets {
		if set.Name == "WebhookMutations" {
			set.Operations = append(set.Operations, &ir.FieldDef{
				Name:       "receiveComplexEvent",
				TypeRef:    ir.TypeRef{Name: "EventReceipt"},
				Required:   true,
				HTTPMethod: "POST",
				RestPath:   "webhooks/complex",
				Webhook:    true,
				Public:     true,
				Arguments: []*ir.ArgumentDef{
					{Name: "event", TypeRef: ir.TypeRef{Name: "ComplexWebhookEvent"}, Required: true},
				},
			})
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("schema %s has no WebhookMutations operation set", schema.Name)
	}
}
