package sdkgen

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen/sdktest"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

var nestedArraysClock = codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

// loadNestedArraysAPI loads fixture-nested-arrays-api: an input type, a
// PUT body argument and a bare response that are arrays of arrays. Each
// edit then changes the schema (sdktest.AddPaintOperation, for one).
func loadNestedArraysAPI(t *testing.T, edits ...func(*ir.Schema) error) (*ir.Schema, *apigen.APIOutput, map[string]bool) {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-nested-arrays-api"))
	if err != nil {
		t.Fatalf("load fixture-nested-arrays-api: %v", err)
	}
	for _, edit := range edits {
		if err := edit(schema); err != nil {
			t.Fatal(err)
		}
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: "fixture-nested-arrays-api",
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: "fixture-nested-arrays-api", Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	return schema, apiOutput, tsgen.ParseableTypeNames(tsOutput)
}

// writeNestedArraysSDK writes the TypeScript SDK of
// fixture-nested-arrays-api into dir.
func writeNestedArraysSDK(t *testing.T, dir string) {
	t.Helper()
	_, apiOutput, parseable := loadNestedArraysAPI(t)
	sdkOutput, err := Generate(apiOutput, parseable, nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := WriteSDKWithTools(sdkOutput, apiOutput, dir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
}

// TestWriteSDKGoldenNestedArrays pins every file of the TypeScript SDK for
// fixture-nested-arrays-api: string[][] responses and body arguments, the
// inner-list and element checks of a list-of-lists argument, and tool
// schemas whose items nest. Regenerate with:
// go test ./internal/generator/sdkgen -run TestWriteSDKGoldenNestedArrays -update
func TestWriteSDKGoldenNestedArrays(t *testing.T) {
	outDir := t.TempDir()
	writeNestedArraysSDK(t, outDir)
	goldentest.Tree(t, outDir, filepath.Join("testdata", "golden", "fixture-nested-arrays-api"))
}

// TestNestedArraysToolSchemasMatchToolsutil: the tool documents carry the
// argument schemas, digests and return schemas the shared tool-schema
// builder pins for fixture-nested-arrays-api.
func TestNestedArraysToolSchemasMatchToolsutil(t *testing.T) {
	outDir := t.TempDir()
	writeNestedArraysSDK(t, outDir)
	requireToolSchemasMatchToolsutil(t, outDir, "fixture-nested-arrays-api")
}

// requireToolSchemasMatchToolsutil checks that tools/schema.json under
// outDir carries the tools, digests and return schemas toolsutil's
// tools.json golden of the fixture pins.
func requireToolSchemasMatchToolsutil(t *testing.T, outDir, fixture string) {
	t.Helper()
	type toolSchema struct {
		Name              string          `json:"name"`
		InputSchemaDigest string          `json:"inputSchemaDigest"`
		Parameters        json.RawMessage `json:"parameters"`
		Returns           json.RawMessage `json:"returns"`
	}
	var want []toolSchema
	readJSON(t, filepath.Join("..", "toolsutil", "testdata", "golden", fixture, "tools.json"), &want)
	var got struct {
		Tools []toolSchema `json:"tools"`
	}
	readJSON(t, filepath.Join(outDir, "tools", "schema.json"), &got)

	byName := map[string]toolSchema{}
	for _, tool := range got.Tools {
		byName[tool.Name] = tool
	}
	if len(byName) != len(want) {
		t.Fatalf("tools/schema.json has %d tools, toolsutil pins %d", len(byName), len(want))
	}
	for _, expected := range want {
		tool, ok := byName[expected.Name]
		if !ok {
			t.Errorf("tools/schema.json misses %s", expected.Name)
			continue
		}
		if tool.InputSchemaDigest != expected.InputSchemaDigest {
			t.Errorf("%s: inputSchemaDigest %s, toolsutil pins %s", expected.Name, tool.InputSchemaDigest, expected.InputSchemaDigest)
		}
		if !jsonEqual(t, tool.Returns, expected.Returns) {
			t.Errorf("%s: returns %s, toolsutil pins %s", expected.Name, tool.Returns, expected.Returns)
		}
	}
}

// TestNestedArraysSDKCompilesAndRuns type-checks the TypeScript SDK of
// fixture-nested-arrays-api, with grid.paint added, against its generated
// types package, then runs test_nested_arrays.js: list-of-lists arguments
// and responses cross an injected fetch as nested arrays, and a null inner
// list or a bad element fails validation at its index path before any
// request.
func TestNestedArraysSDKCompilesAndRuns(t *testing.T) {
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

	schema, apiOutput, parseable := loadNestedArraysAPI(t, sdktest.AddPaintOperation)
	typesDir := writeTypesPackage(t, bunPath, schema, "fixture-nested-arrays-api", tempRoot)

	sdkOutput, err := Generate(apiOutput, parseable, nestedArraysClock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	sdkDir := filepath.Join(tempRoot, "sdk", "typescript", "fixture-nested-arrays-api")
	if err := WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, nestedArraysClock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}
	if err := CompileSDK(sdkDir, typesDir); err != nil {
		t.Fatalf("generated SDK does not type-check: %v", err)
	}
	requireToolsBuilt(t, sdkDir)

	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve current test file path")
	}
	run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), "test_nested_arrays.js"))
	run.Env = append(os.Environ(), "SDK_DIR="+sdkDir)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("nested arrays SDK runtime test failed: %v\n%s", err, out)
	}
}

func readJSON(t *testing.T, path string, target any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

// jsonEqual compares two JSON documents by value.
func jsonEqual(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	var left, right any
	if err := json.Unmarshal(a, &left); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &right); err != nil {
		t.Fatal(err)
	}
	encodedLeft, _ := json.Marshal(left)
	encodedRight, _ := json.Marshal(right)
	return string(encodedLeft) == string(encodedRight)
}
