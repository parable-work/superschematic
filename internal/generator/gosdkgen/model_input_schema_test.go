package gosdkgen

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
)

// TestModelInputSchemaBudgetWritesTheModelSchemaOfEachVisibleTool: under
// naming's model_input_schema_budget, each visible tool's entry in
// tools/schema.json carries modelInputSchema, a closed object without the
// vendor keys, and no other tool's does; the other documents are the
// core's.
func TestModelInputSchemaBudgetWritesTheModelSchemaOfEachVisibleTool(t *testing.T) {
	core := writeMCPTools(t)

	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-mcp"))
	if err != nil {
		t.Fatalf("load fixture-mcp: %v", err)
	}
	n := naming.Default()
	n.ModelInputSchemaBudget = 7000
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-mcp",
		ModulePath:  "example.com/schemas/api/fixture-mcp",
		TypesModule: "example.com/schemas/types/go/fixture-mcp",
		Naming:      n,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	clock := codegen.FixedClock(time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC))
	sdkOutput, err := Generate(apiOutput, "example.com/schemas/sdk/go/fixture-mcp", "sdk", clock)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	outDir := t.TempDir()
	if err := WriteSDKWithTools(sdkOutput, apiOutput, outDir, t.TempDir(), clock); err != nil {
		t.Fatalf("WriteSDKWithTools: %v", err)
	}

	var doc struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal([]byte(readToolDocument(t, outDir, "tools/schema.json")), &doc); err != nil {
		t.Fatalf("tools/schema.json: %v", err)
	}
	visible := 0
	for _, tool := range doc.Tools {
		name := tool["name"].(string)
		record, _ := tool["mcp"].(map[string]any)
		model, has := tool["modelInputSchema"].(map[string]any)
		if record == nil || record["hidden"] == true {
			if has {
				t.Errorf("%s is not a visible tool but has a model schema", name)
			}
			continue
		}
		visible++
		if !has {
			t.Errorf("visible tool %s has no model schema", name)
			continue
		}
		if model["type"] != "object" || model["additionalProperties"] != false {
			t.Errorf("%s model schema = %v, want a closed object", name, model)
		}
		encoded, _ := json.Marshal(model)
		if strings.Contains(string(encoded), "x-superschematic") {
			t.Errorf("%s model schema keeps a vendor key: %s", name, encoded)
		}
		if _, full := tool["modelInputSchemaFull"]; full {
			t.Errorf("%s fits its budget but has a full form", name)
		}
	}
	if visible == 0 {
		t.Fatal("fixture-mcp has no visible tool")
	}
	for _, name := range []string{"tools/mcp-audit.json", "tools/mcp-binding.json", "tools/openai.json", "tools/anthropic.json"} {
		if readToolDocument(t, outDir, name) != readToolDocument(t, core, name) {
			t.Errorf("%s differs from the core's", name)
		}
	}
}
