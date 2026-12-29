package gosdkgen

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/loader"
)

// TestWriteSDKGoldenWebhookEndpoints pins the Go SDK of
// fixture-webhook-endpoints-api, whose webhook endpoints (#821) are methods
// as any other operation. Regenerate with:
// go test ./internal/generator/gosdkgen -run TestWriteSDKGoldenWebhookEndpoints -update
func TestWriteSDKGoldenWebhookEndpoints(t *testing.T) {
	const service = "fixture-webhook-endpoints-api"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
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
	root := t.TempDir()
	sdkDir, typesDir := filepath.Join(root, "sdk", "go", service), filepath.Join(root, "types", "go", service)
	if err := os.MkdirAll(typesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sdkOutput, err := Generate(apiOutput, "example.com/schemas/sdk/go/"+service, "sdk", nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, typesDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	goldentest.Tree(t, sdkDir, filepath.Join("testdata", "golden", service))
}
