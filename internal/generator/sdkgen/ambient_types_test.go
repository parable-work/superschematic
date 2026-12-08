package sdkgen

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
)

// bunTypesVersion is the @types/bun the SDK is type-checked under in
// TestSubscribableSDKTypeChecksUnderBunAndNodeTypes (#1056).
const bunTypesVersion = "1.4.5"

// TestSubscribableSDKTypeChecksUnderBunAndNodeTypes type-checks the SDK of
// fixture-sub-api, with the multiplexed client beside the event stream's,
// as a project that imports its sources compiles it: under the DOM lib
// with Bun's types, and under the DOM lib with Node's (#1056). Bun's types
// declare a stream reader's result apart from lib.dom's, so the client
// names no type of either. The SDK's own build, which CompileSDK runs, is
// the DOM lib alone.
func TestSubscribableSDKTypeChecksUnderBunAndNodeTypes(t *testing.T) {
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
	schema := subscribableSDKSchema()
	options := subscribableAPIOptions()
	options.Subscriptions = &apigen.SubscriptionsConfig{
		SSE:                  true,
		MultiplexWebSocket:   "/api/subscriptions",
		MaxSubsPerConnection: 25,
		DrainJitterMs:        2000,
	}
	apiOutput, err := apigen.Generate(schema, options)
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	typesDir := writeTypesPackage(t, bunPath, schema, schema.Name, tempRoot)
	sdkDir := filepath.Join(tempRoot, "sdk", "typescript", schema.Name)
	writePagedSDK(t, apiOutput, tsgen.ParseableTypeNames(tsOutput), sdkDir)
	if err := CompileSDK(sdkDir, typesDir); err != nil {
		t.Fatalf("generated subscribable SDK does not type-check: %v", err)
	}

	// Bun's types, in a directory of their own: the SDK's node_modules
	// hold what its own manifest pins.
	bunTypes := filepath.Join(tempRoot, "bun-types")
	if err := os.MkdirAll(bunTypes, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"name": "bun-types-host", "private": true, "devDependencies": {"@types/bun": %q}}`, bunTypesVersion)
	if err := os.WriteFile(filepath.Join(bunTypes, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	install := exec.Command(bunPath, "install")
	install.Dir = bunTypes
	if out, err := install.CombinedOutput(); err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun install of @types/bun failed (likely offline): %v\n%s", err, out))
	}

	for _, tc := range []struct {
		name string
		// types are the packages of ambient types beside the DOM lib, and
		// typeRoots where they are read from when not the SDK's own.
		types     []string
		typeRoots []string
	}{
		{name: "bun", types: []string{"bun"}, typeRoots: []string{filepath.Join(bunTypes, "node_modules", "@types")}},
		{name: "node", types: []string{"node"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compilerOptions := map[string]any{"noEmit": true, "types": tc.types}
			if tc.typeRoots != nil {
				compilerOptions["typeRoots"] = tc.typeRoots
			}
			config, err := json.Marshal(map[string]any{"extends": "./tsconfig.json", "compilerOptions": compilerOptions})
			if err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(sdkDir, "tsconfig."+tc.name+".json")
			if err := os.WriteFile(configPath, config, 0o644); err != nil {
				t.Fatal(err)
			}
			check := exec.Command(bunPath, "x", "tsc", "--pretty", "false", "-p", configPath)
			check.Dir = sdkDir
			if out, err := check.CombinedOutput(); err != nil {
				t.Errorf("the SDK does not type-check under %s's types: %v\n%s", tc.name, err, out)
			}
		})
	}
}
