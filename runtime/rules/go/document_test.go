package rules_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
)

// TestDocumentReadsAndWritesEveryRecordedTextForm holds the static archive's
// converter (#1348) to every case of
// runtime/engine/testdata/richtext/markdown.json, both ways, as the Rust core
// and the wasm32 module through @superschematic/rules are.
func TestDocumentReadsAndWritesEveryRecordedTextForm(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "engine", "testdata", "richtext", "markdown.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name     string          `json:"name"`
		Spec     json.RawMessage `json:"spec"`
		Markdown string          `json:"markdown"`
		IDs      bool            `json:"ids"`
		Doc      json.RawMessage `json:"doc"`
		Written  *string         `json:"written"`
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 40 {
		t.Fatalf("%d cases", len(cases))
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			read, err := rules.DocumentFromMarkdown(c.Markdown, c.Spec)
			if err != nil {
				t.Fatal(err)
			}
			var got, want any
			if err := json.Unmarshal(read, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(c.Doc, &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("read: %s\nfile: %s", read, c.Doc)
			}
			written, err := rules.DocumentToMarkdown(c.Doc, c.Spec, rules.DocumentMarkdownOptions{IDs: c.IDs})
			if err != nil {
				t.Fatal(err)
			}
			text := c.Markdown
			if c.Written != nil {
				text = *c.Written
			}
			if written != text {
				t.Errorf("written: %q\nfile: %q", written, text)
			}
		})
	}
}

// TestDocumentFromMarkdownReadsEveryText is a text no document could hold as
// it is, and a field with no schema: neither is an error.
func TestDocumentFromMarkdownReadsEveryText(t *testing.T) {
	for _, text := range []string{"", "a\x00b", "a \xff b <InvoiceCard invoice=\"1\" />", "\\", "</callout>", strings.Repeat("> ", 200) + "a"} {
		read, err := rules.DocumentFromMarkdown(text, nil)
		if err != nil {
			t.Errorf("%q: %v", text, err)
			continue
		}
		if !strings.HasPrefix(string(read), `{"type":"doc","attrs":{"version":1}`) || strings.Contains(string(read), `\u0000`) {
			t.Errorf("%q: %s", text, read)
		}
	}
}

// TestDocumentToMarkdownRefusesWhatIsNoDocument names each problem as the
// generated validators do.
func TestDocumentToMarkdownRefusesWhatIsNoDocument(t *testing.T) {
	const prefix = "document: the value is no document of the field: "
	for _, c := range []struct{ document, code, message string }{
		{`{"type":"doc","content":[{"type":"heading","attrs":{"level":9}},{"type":"Card"}]}`, "invalid_input", prefix + "/content/0/attrs/level: bad_attr; /content/1: unknown_type"},
		{`null`, "invalid_input", prefix + "not_a_document"},
		{``, "invalid_input", prefix + "not_a_document"},
		{`"# a"`, "invalid_input", prefix + "not_a_document"},
		{`# a`, "invalid_json", "document: invalid character '#' looking for beginning of value"},
	} {
		_, err := rules.DocumentToMarkdown([]byte(c.document), nil, rules.DocumentMarkdownOptions{})
		var refused *rules.Error
		if !errors.As(err, &refused) || refused.Code != c.code || refused.Message != c.message {
			t.Errorf("%q: %v", c.document, err)
		}
	}
}
