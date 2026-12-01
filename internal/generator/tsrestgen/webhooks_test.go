package tsrestgen

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

const webhooksAPI = "fixture-webhooks-api"

// webhooksFixture is fixture-webhooks-api with apigen's endpoints for it:
// webhook.receiveStripeEvent (@hmacVerified stripe, @rateLimit),
// webhook.receiveGithubEvent (@hmacVerified github, @requirePermission),
// webhook.receiveRawGithubEvent (@hmacVerified github,
// @manualRouteRegistration) and event.getEvent, which is not a webhook.
func webhooksFixture(t *testing.T) apiFixture {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, webhooksAPI))
	if err != nil {
		t.Fatalf("load %s: %v", webhooksAPI, err)
	}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: webhooksAPI,
		Clock:      fixedClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: webhooksAPI, schema: schema, endpoints: endpoints}
}

// TestWriteAPIGoldenWebhooks pins the package for fixture-webhooks-api.
// Regenerate with
// go test ./internal/generator/tsrestgen -run TestWriteAPIGoldenWebhooks -update
func TestWriteAPIGoldenWebhooks(t *testing.T) {
	checkGolden(t, generateFixture(t, webhooksFixture(t)), webhooksAPI)
}

// TestGenerateWebhooksShape: each @hmacVerified operation, the manual one
// included, carries its provider, and Implementations needs a verifier for
// each provider once.
func TestGenerateWebhooksShape(t *testing.T) {
	output := generateFixture(t, webhooksFixture(t))
	if want := []string{"github", "stripe"}; !slices.Equal(output.WebhookProviders, want) {
		t.Errorf("WebhookProviders = %v, want %v", output.WebhookProviders, want)
	}
	byName := endpointsByName(output)
	for name, want := range map[string]string{
		"receiveStripeEvent":    "stripe",
		"receiveGithubEvent":    "github",
		"receiveRawGithubEvent": "github",
		"getEvent":              "",
	} {
		if got := byName[name].WebhookProvider; got != want {
			t.Errorf("%s WebhookProvider = %q, want %q", name, got, want)
		}
	}
}

// TestGeneratedWebhooksRouter type-checks the generated package for
// fixture-webhooks-api and drives it under bun over HTTP: buildRouter
// throws without a verifier for each provider, a provider's verifier runs
// before the rate limit, the body limit and the permission check of its
// routes, the manual one included, the route reads the body the verifier
// read, and a route that is not a webhook runs no verifier. The runtime's
// jwtBodyHashVerifier is a provider's verifier as it is (D81).
func TestGeneratedWebhooksRouter(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, webhooksAPI))
	if err != nil {
		t.Fatalf("load %s: %v", webhooksAPI, err)
	}
	addNestedWebhookFixtures(t, schema)
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: webhooksAPI,
		Clock:      fixedClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tree := materializeAPI(t, apiFixture{name: webhooksAPI, schema: schema, endpoints: endpoints})
	tree.typeCheck(t)
	tree.runTest(t, "webhooks_runtime.test.ts")
}

// addNestedWebhookFixtures extends fixture-webhooks-api in memory with a
// webhook operation whose input reaches nested open, closed (@strictJSON
// and @denyUnknownFields), array, 2D array, map, map-of-arrays,
// discriminated union, untagged union, variant, and cyclic types, plus a
// non-webhook @allowUnknownFields operation to verify @allowUnknownFields
// stays scoped to its own type (D87, #666).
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
			{Name: "groups", TypeRef: ir.TypeRef{Name: "OpenDetail", IsMap: true, IsArray: true}},
			{Name: "disc", TypeRef: ir.TypeRef{Name: "DiscPayload"}},
			{Name: "untagged", TypeRef: ir.TypeRef{Name: "UntaggedPayload"}},
			{Name: "variant_mode", TypeRef: ir.TypeRef{Name: "VariantMode"}},
			{Name: "variant_data", TypeRef: ir.TypeRef{Name: "StepVariant"}},
			{Name: "tree", TypeRef: ir.TypeRef{Name: "TreeNode"}},
			{Name: "cycle", TypeRef: ir.TypeRef{Name: "CycleA"}},
		},
	}
	schema.Types["LenientNonWebhookInput"] = &ir.TypeDef{
		Name:               "LenientNonWebhookInput",
		Role:               ir.RoleAPIInput,
		AllowUnknownFields: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "detail", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
		},
	}
	addedWebhook := false
	addedEvent := false
	for _, set := range schema.OperationSets {
		switch set.Name {
		case "WebhookMutations":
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
			addedWebhook = true
		case "EventQueries":
			set.Operations = append(set.Operations, &ir.FieldDef{
				Name:       "submitLenientEvent",
				TypeRef:    ir.TypeRef{Name: "EventReceipt"},
				Required:   true,
				HTTPMethod: "POST",
				RestPath:   "events/lenient",
				Public:     true,
				Arguments: []*ir.ArgumentDef{
					{Name: "event", TypeRef: ir.TypeRef{Name: "LenientNonWebhookInput"}, Required: true},
				},
			})
			addedEvent = true
		}
	}
	if !addedWebhook || !addedEvent {
		t.Fatalf("schema %s missing expected operation sets (webhook=%v event=%v)", schema.Name, addedWebhook, addedEvent)
	}
}
