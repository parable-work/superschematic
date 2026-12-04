package apigen

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

// TestToolKeysForNamingCarriesTheToolDocumentKeys: the naming file's
// model_input_schema_budget and tool_any_json_null reach the tool keys,
// and their defaults leave the core's documents.
func TestToolKeysForNamingCarriesTheToolDocumentKeys(t *testing.T) {
	core := ToolKeysForNaming(naming.Default())
	if core.ModelInputSchemaBudget != 0 || core.AnyJSONAlwaysNull {
		t.Errorf("default keys = %+v, want no model schema and null only when nullable", core)
	}
	n, err := naming.Parse([]byte("model_input_schema_budget = 7000\ntool_any_json_null = \"always\"\n"), "superschematic.toml")
	if err != nil {
		t.Fatal(err)
	}
	keys := ToolKeysForNaming(n)
	if keys.ModelInputSchemaBudget != 7000 || !keys.AnyJSONAlwaysNull {
		t.Errorf("keys = %+v, want the budget 7000 and null always", keys)
	}
}
