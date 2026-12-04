package rustsdkgen

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestModelInputSchemaIsWrittenWithTheToolDispatch: under a model schema
// budget the Rust SDK's tools/schema.json carries modelInputSchema for
// each visible tool only when the SDK writes its tool dispatch
// (outputs.sdk.rust.mcpDispatch), the input of an MCP server written in
// Rust; without it the document is the core's.
func TestModelInputSchemaIsWrittenWithTheToolDispatch(t *testing.T) {
	_, apiOutput := loadDispatchAPI(t, mcpFixture)
	coreDir := t.TempDir()
	writeDispatchSDK(t, mcpFixture, apiOutput, coreDir, t.TempDir(), false)
	apiOutput.ToolKeys.ModelInputSchemaBudget = 7000

	without := t.TempDir()
	writeDispatchSDK(t, mcpFixture, apiOutput, without, t.TempDir(), false)
	if readSDKFile(t, without, "tools/schema.json") != readSDKFile(t, coreDir, "tools/schema.json") {
		t.Error("without the tool dispatch, tools/schema.json differs from the core's")
	}

	with := t.TempDir()
	writeDispatchSDK(t, mcpFixture, apiOutput, with, t.TempDir(), true)
	var doc struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal([]byte(readSDKFile(t, with, "tools/schema.json")), &doc); err != nil {
		t.Fatalf("tools/schema.json: %v", err)
	}
	visible := 0
	for _, tool := range doc.Tools {
		record, _ := tool["mcp"].(map[string]any)
		_, has := tool["modelInputSchema"]
		if isVisible := record != nil && record["hidden"] != true; isVisible != has {
			t.Errorf("%s: visible %v, model schema %v", tool["name"], isVisible, has)
		} else if isVisible {
			visible++
		}
	}
	if visible == 0 {
		t.Fatal("fixture-mcp has no visible tool")
	}
}

func readSDKFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
