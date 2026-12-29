package sdkgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestWriteSDKGoldenWebhookEndpoints pins the TypeScript SDK of
// fixture-webhook-endpoints-api, whose webhook endpoints (#821) are methods
// as any other operation. Regenerate with:
// go test ./internal/generator/sdkgen -run TestWriteSDKGoldenWebhookEndpoints -update
func TestWriteSDKGoldenWebhookEndpoints(t *testing.T) {
	const service, database = "fixture-webhook-endpoints-api", "fixture-webhook-endpoints-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	db, err := loader.LoadService(filepath.Join(fixturesDir, database))
	if err != nil {
		t.Fatalf("load %s: %v", database, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  service,
		ModulePath:  "example.com/schemas/api/" + service,
		TypesModule: "example.com/schemas/types/go/" + service,
		Clock:       nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: service, Clock: nestedArraysClock, Dependencies: map[string]*ir.Schema{database: db}})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, tsgen.ParseableTypeNames(tsOutput), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	goldentest.Tree(t, outDir, filepath.Join("testdata", "golden", service))
}
