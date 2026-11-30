package sdkgen

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/sdkgen/sdktest"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
)

// TestIdempotentOperationsSendOneKeyACall type-checks the TypeScript SDK
// of fixture-idempotent-api against its generated types package, then runs
// test_idempotency.js (D140): a method of an @idempotent operation sends
// an Idempotency-Key, its options' idempotencyKey or a UUID it makes for
// each call; a method of any other operation sends none.
func TestIdempotentOperationsSendOneKeyACall(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	schema, table, err := sdktest.LoadIdempotentService()
	if err != nil {
		t.Fatalf("load %s: %v", sdktest.IdempotentService, err)
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:         sessionauth.Provider{},
		SchemaName:       sdktest.IdempotentService,
		Clock:            nestedArraysClock,
		IdempotencyTable: table,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: sdktest.IdempotentService, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	typesDir := writeTypesPackage(t, bunPath, schema, sdktest.IdempotentService, tempRoot)
	sdkOutput, err := Generate(apiOutput, tsgen.ParseableTypeNames(tsOutput), nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	sdkDir := filepath.Join(tempRoot, "sdk", "typescript", sdktest.IdempotentService)
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	if err := CompileSDK(sdkDir, typesDir); err != nil {
		t.Fatalf("generated SDK does not type-check: %v", err)
	}

	// Verify tools/schema.json exposes idempotencyKey for @idempotent operations
	// (optional when not required, required when required, absent otherwise) (#594).
	schemaBytes, err := os.ReadFile(filepath.Join(sdkDir, "tools", "schema.json"))
	if err != nil {
		t.Fatalf("read tools/schema.json: %v", err)
	}
	var toolDoc struct {
		Tools []struct {
			Name       string `json:"name"`
			Parameters struct {
				Properties map[string]struct {
					Type      string `json:"type"`
					MinLength *int   `json:"minLength"`
					MaxLength *int   `json:"maxLength"`
				} `json:"properties"`
				Required []string `json:"required"`
			} `json:"parameters"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(schemaBytes, &toolDoc); err != nil {
		t.Fatalf("parse tools/schema.json: %v", err)
	}
	byName := map[string]int{}
	for i, tool := range toolDoc.Tools {
		byName[tool.Name] = i
	}
	place := toolDoc.Tools[byName["orders.placeOrder"]]
	if prop, ok := place.Parameters.Properties["idempotencyKey"]; !ok || prop.Type != "string" || prop.MinLength == nil || *prop.MinLength != 1 || prop.MaxLength == nil || *prop.MaxLength != 255 {
		t.Fatalf("orders.placeOrder idempotencyKey = %+v (present=%v)", prop, ok)
	}
	if slices.Contains(place.Parameters.Required, "idempotencyKey") {
		t.Fatalf("orders.placeOrder idempotencyKey should be optional, required = %v", place.Parameters.Required)
	}
	cancel := toolDoc.Tools[byName["orders.cancelOrder"]]
	if _, ok := cancel.Parameters.Properties["idempotencyKey"]; !ok {
		t.Fatalf("orders.cancelOrder missing idempotencyKey property")
	}
	if !slices.Contains(cancel.Parameters.Required, "idempotencyKey") {
		t.Fatalf("orders.cancelOrder idempotencyKey should be required, required = %v", cancel.Parameters.Required)
	}
	list := toolDoc.Tools[byName["orders.listOrders"]]
	if _, ok := list.Parameters.Properties["idempotencyKey"]; ok {
		t.Fatalf("orders.listOrders should not expose idempotencyKey")
	}

	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve current test file path")
	}
	run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), "test_idempotency.js"))
	run.Env = append(os.Environ(), "SDK_DIR="+sdkDir)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("idempotency SDK runtime test failed: %v\n%s", err, out)
	}
}
