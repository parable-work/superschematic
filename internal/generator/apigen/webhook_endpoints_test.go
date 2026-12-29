package apigen_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestOpenAPIWebhookEndpointsGolden pins the OpenAPI document of
// fixture-webhook-endpoints-api: each operation of the webhook endpoints
// (#821) is described at its route, with its @docs record and the permission
// it needs. Regenerate with:
// go test ./internal/generator/apigen -run TestOpenAPIWebhookEndpointsGolden -update
func TestOpenAPIWebhookEndpointsGolden(t *testing.T) {
	const service = "fixture-webhook-endpoints-api"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	output, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  service,
		ModulePath:  "example.com/schemas/api/" + service,
		TypesModule: "example.com/schemas/types/go/" + service,
		Clock:       goModuleClock,
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	golden := filepath.Join("testdata", "golden", service, "openapi.json")
	if goldentest.Updating() {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(output.OpenAPISpecRaw), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("missing golden (run with -update): %v", err)
	}
	if string(want) != output.OpenAPISpecRaw {
		t.Fatal("the OpenAPI document changed; run with -update and review the diff")
	}

	var document struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
			Docs        struct {
				Capability string `json:"capability"`
			} `json:"x-superschematic-docs"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(want, &document); err != nil {
		t.Fatal(err)
	}
	for _, op := range schema.WebhookEndpointSet().Operations {
		described := document.Paths["/api/"+op.RestPath][strings.ToLower(op.HTTPMethod)]
		if !strings.EqualFold(described.OperationID, "Webhooks"+op.Name+"Handler") || described.Docs.Capability != op.Docs.Capability {
			t.Errorf("%s %s is described as %+v, want %s with the capability %s", op.HTTPMethod, op.RestPath, described, op.Name, op.Docs.Capability)
		}
	}
	if len(ir.WebhookEndpointOperationNames) != len(schema.WebhookEndpointSet().Operations) {
		t.Error("the set lacks an operation")
	}
}
