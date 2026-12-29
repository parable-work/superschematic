package rustsdkgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/loader"
)

// TestWriteSDKGoldenWebhookEndpoints pins the Rust SDK of
// fixture-webhook-endpoints-api, whose webhook endpoints (#821) are methods
// as any other operation. Regenerate with:
// go test ./internal/generator/rustsdkgen -run TestWriteSDKGoldenWebhookEndpoints -update
func TestWriteSDKGoldenWebhookEndpoints(t *testing.T) {
	const service = "fixture-webhook-endpoints-api"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: service,
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	sdkOutput, err := Generate(apiOutput, naming.Default().RustSDKCrate(service), naming.Default().RustTypesCrate(service), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	root := t.TempDir()
	sdkDir := filepath.Join(root, "sdk", "rust", service)
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, filepath.Join(root, "types", "rust", service), nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	goldentest.Tree(t, sdkDir, filepath.Join("testdata", "golden", service))
}
