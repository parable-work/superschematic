package tsrestgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// webhookEndpointsAPI declares a @webhookEndpointOperations set (#821) over
// webhookEndpointsDB, beside table operations and an MCP event set.
const (
	webhookEndpointsDB  = "fixture-webhook-endpoints-db"
	webhookEndpointsAPI = "fixture-webhook-endpoints-api"
)

// generateWebhookEndpointsFixture generates the package for
// fixture-webhook-endpoints-api, its Deps set as the dispatch layer sets them.
func generateWebhookEndpointsFixture(t *testing.T) *APIOutput {
	t.Helper()
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, webhookEndpointsDB), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", webhookEndpointsDB, err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, webhookEndpointsAPI), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", webhookEndpointsAPI, err)
	}
	deps := map[string]*ir.Schema{webhookEndpointsDB: db}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     webhookEndpointsAPI,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	info := DepsInfo{
		Database:             webhookEndpointsDB,
		Dialect:              "postgres",
		ORM:                  "FixtureWebhookEndpointsDbOrm",
		DatabaseTypesPackage: "@schemas/fixture-webhook-endpoints-db-types",
	}
	output := generateBehavior(t, apiFixture{name: webhookEndpointsAPI, schema: schema, deps: deps, endpoints: endpoints, registry: reg, mcp: true, depsInfo: info})
	if err := output.SetDeps(info); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	return output
}

// TestWriteAPIGoldenWebhookEndpoints pins the package for
// fixture-webhook-endpoints-api: its router runs the thirteen operations on
// RouterOptions.webhookEndpoints, which it refuses to be built without, and its
// implementation interface has none of them. Regenerate with
// go test ./internal/generator/tsrestgen -run TestWriteAPIGoldenWebhookEndpoints -update
func TestWriteAPIGoldenWebhookEndpoints(t *testing.T) {
	checkGolden(t, generateWebhookEndpointsFixture(t), webhookEndpointsAPI)
}

// TestGenerateWebhookEndpointRoutes: every operation of the set is mounted on
// the runtime's operation of its name, with the permission that manages
// others' endpoints, and none is a method of the implementation.
func TestGenerateWebhookEndpointRoutes(t *testing.T) {
	output := generateWebhookEndpointsFixture(t)
	routes := map[string]string{}
	for _, ep := range output.Endpoints {
		if ep.WebhookEndpoint == nil {
			continue
		}
		routes[ep.WebhookEndpoint.Operation] = ep.WebhookEndpoint.Set
	}
	for _, op := range ir.WebhookEndpointOperationNames {
		if routes[op] != "Webhooks" {
			t.Errorf("%s is mounted for the set %q, want Webhooks", op, routes[op])
		}
	}
	if len(routes) != len(ir.WebhookEndpointOperationNames) {
		t.Errorf("mounted %v, want the %d operations", routes, len(ir.WebhookEndpointOperationNames))
	}
	if got := output.WebhookEndpointManagePermission(); got != "webhooks.manage" {
		t.Errorf("the permission that manages others' endpoints = %q, want webhooks.manage", got)
	}
}
