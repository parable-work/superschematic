package sdkgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
)

const webhookEndpointsAPI = "fixture-webhook-endpoints-api"

// webhookEndpointsAPIGolden is fixture-webhook-endpoints-api's SDK, whose
// types package depends on its database's.
func webhookEndpointsAPIGolden(t *testing.T) goldenSDK {
	t.Helper()
	const database = "fixture-webhook-endpoints-db"
	schema, db := loadFixtureSchema(t, webhookEndpointsAPI), loadFixtureSchema(t, database)
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  webhookEndpointsAPI,
		ModulePath:  "example.com/schemas/api/" + webhookEndpointsAPI,
		TypesModule: "example.com/schemas/types/go/" + webhookEndpointsAPI,
		Clock:       nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	deps := map[string]*ir.Schema{database: db}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: webhookEndpointsAPI, Clock: nestedArraysClock, Dependencies: deps})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	return goldenSDK{
		apiOutput: apiOutput,
		parseable: tsgen.ParseableTypeNames(tsOutput),
		clock:     nestedArraysClock,
		types: []goldenTypes{
			{name: webhookEndpointsAPI, schema: schema, deps: deps},
			{name: database, schema: db},
		},
	}
}

// TestWriteSDKGoldenWebhookEndpoints pins the TypeScript SDK of
// fixture-webhook-endpoints-api, whose webhook endpoints (#821) are methods
// as any other operation. TestEveryGoldenSDKTypeChecks type-checks it.
// Regenerate with:
// go test ./internal/generator/sdkgen -run TestWriteSDKGoldenWebhookEndpoints -update
func TestWriteSDKGoldenWebhookEndpoints(t *testing.T) {
	golden := webhookEndpointsAPIGolden(t)
	sdkOutput, err := Generate(golden.apiOutput, golden.parseable, golden.clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, golden.apiOutput, outDir, golden.clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	goldentest.Tree(t, outDir, filepath.Join("testdata", "golden", webhookEndpointsAPI))
}
