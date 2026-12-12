package memorystoregen

import (
	"strings"
	"testing"
)

// TestDocKeepsSchemaTextInTheComment: a declaration's doc with line breaks
// of every kind, a block comment's close and a right-to-left override
// stays inside its /// lines: each line starts with ///, none holds a
// carriage return, and the override, which rustc refuses in a comment, is
// written as its escape.
func TestDocKeepsSchemaTextInTheComment(t *testing.T) {
	var b strings.Builder
	doc(&b, "    ", "first\rcompile_error!(\"cr\");\r\nsecond third */ \"quoted\" \\ rlo‮\n\nnext paragraph")
	text := b.String()
	if strings.ContainsAny(text, "\r‮") {
		t.Errorf("doc holds a raw carriage return or override:\n%q", text)
	}
	if !strings.Contains(text, `\u{202e}`) {
		t.Errorf("doc does not write the override as its escape:\n%s", text)
	}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if !strings.HasPrefix(line, "    ///") {
			t.Errorf("a line of the doc is no doc comment: %q", line)
		}
	}
}
