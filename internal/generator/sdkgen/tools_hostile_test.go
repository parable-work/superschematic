package sdkgen

import (
	"encoding/json"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

// hostileToolText ends or reinterprets a JSON string some way if a template
// writes it unescaped: a double quote, a backslash, line breaks, a tab, a
// control character, the line and paragraph separators and HTML (#1223).
const hostileToolText = "q\" sq' b\\ n\n r\r t\t nul\x01 ls\u2028 ps\u2029 cc*/ bt` tl${x} <b>&amp;"

// TestToolDocumentsHoldHostileDescriptions: with every operation's
// description, its @docs title and description, which its tool's are, and
// every hidden @mcp record's reason set to hostileToolText, each JSON tool document is valid JSON and holds the
// text whole as a string.
func TestToolDocumentsHoldHostileDescriptions(t *testing.T) {
	rewrite := func(t *testing.T, schema *ir.Schema) {
		for _, set := range schema.OperationSets {
			for _, op := range set.Operations {
				op.Description = hostileToolText
				if op.Docs != nil {
					op.Docs.Title, op.Docs.Description = hostileToolText+" "+op.Name, hostileToolText
				}
				if op.MCP != nil && op.MCP.Hidden {
					op.MCP.HiddenReason = hostileToolText
				}
			}
		}
	}
	outDir := writeMCPToolsWith(t, apigen.ToolInvocationPolicy{}, rewrite)
	for _, name := range []string{"tools/schema.json", "tools/mcp-audit.json", "tools/mcp-binding.json", "tools/openai.json", "tools/anthropic.json"} {
		var doc any
		if err := json.Unmarshal(readRendered(t, outDir, name), &doc); err != nil {
			t.Errorf("%s is no JSON: %v", name, err)
			continue
		}
		if name != "tools/mcp-binding.json" && !holdsString(doc, hostileToolText) {
			t.Errorf("%s does not hold the description whole", name)
		}
	}
}

// holdsString reports whether s is a string of v, a decoded JSON value.
func holdsString(v any, s string) bool {
	switch v := v.(type) {
	case string:
		return v == s
	case []any:
		for _, item := range v {
			if holdsString(item, s) {
				return true
			}
		}
	case map[string]any:
		for _, item := range v {
			if holdsString(item, s) {
				return true
			}
		}
	}
	return false
}
