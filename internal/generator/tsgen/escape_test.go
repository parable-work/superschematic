package tsgen

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
)

func TestValidatorEscapesDoubleQuotedStrings(t *testing.T) {
	if _, exists := codegen.BaseTemplateFuncs()["escapeString"]; exists {
		t.Fatal("escapeString must be registered by the target language")
	}
	const raw = "quote\" slash\\ \x00\t\r\n\u2028\u2029"
	escape := customTemplateFuncs()["escapeString"].(func(string) string)
	literal := `"` + escape(raw) + `"`
	if strings.ContainsAny(literal, "\x00\t\r\n\u2028\u2029") {
		t.Fatalf("unescaped control or line separator in %q", literal)
	}
	var decoded string
	if err := json.Unmarshal([]byte(literal), &decoded); err != nil || decoded != raw {
		t.Fatalf("decoding %q = (%q, %v), want %q", literal, decoded, err, raw)
	}
}
