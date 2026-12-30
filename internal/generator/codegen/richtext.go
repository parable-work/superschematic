package codegen

import (
	"encoding/json"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// RichTextInfo is what a generated type and validator need of a RichText
// field (#1348).
type RichTextInfo struct {
	// Spec is the field's JSON Schema, which the runtime's checker reads.
	// Its patterns are RE2's.
	Spec string

	// Blocks are the field's own blocks.
	Blocks []*ir.RichTextBlock
}

// NewRichTextInfo describes a field, nil for one that holds no document.
func NewRichTextInfo(field *ir.FieldDef) *RichTextInfo {
	if !field.IsRichText() {
		return nil
	}
	return &RichTextInfo{Spec: field.RichTextSpecJSON(), Blocks: field.RichText.Specs}
}

// SpecWith is the spec with each pattern in the dialect translate writes.
func (r *RichTextInfo) SpecWith(translate func(pattern string) string) string {
	var spec any
	if err := json.Unmarshal([]byte(r.Spec), &spec); err != nil {
		return r.Spec
	}
	translatePatterns(spec, translate)
	text, err := json.Marshal(spec)
	if err != nil {
		return r.Spec
	}
	return string(text)
}

// translatePatterns rewrites the patterns of a schema in place. An
// attribute may be named pattern itself; its schema is an object, not text.
func translatePatterns(schema any, translate func(string) string) {
	switch node := schema.(type) {
	case []any:
		for _, element := range node {
			translatePatterns(element, translate)
		}
	case map[string]any:
		for name, member := range node {
			if pattern, ok := member.(string); ok && name == "pattern" {
				node[name] = translate(pattern)
				continue
			}
			translatePatterns(member, translate)
		}
	}
}

// jsonValueTypes are the Go, TypeScript, Python and Rust names of a
// Generic.JSON value, which a RichText field's document takes the place of.
var jsonValueTypes = []string{"GenericJSON", "Generic_JSON"}

// RichTextTargetType is a Generic.JSON field's type with the document's in
// place of the JSON value's: GenericJSON, *GenericJSON and
// Option<GenericJSON> alike.
func RichTextTargetType(jsonType, document string) string {
	for _, name := range jsonValueTypes {
		if strings.Contains(jsonType, name) {
			return strings.Replace(jsonType, name, document, 1)
		}
	}
	return jsonType
}

// GoRichTextVar is the variable of a Go types package that checks the
// documents of a RichText field, a richtext.Field.
func GoRichTextVar(typeName, field string) string {
	return ToPascalCase(typeName) + ToPascalCase(field) + "RichText"
}

// richTextInner are the standard node types a document does not hold
// directly: they stand inside a block of its own.
var richTextInner = []string{
	"doc", "text", "listItem", "taskItem", "column", "tableColumn", "tableRow", "tableCell", "hardBreak", "mention",
}

// TopBlocks names the blocks the document itself may hold: the standard
// ones, then the field's own.
func (r *RichTextInfo) TopBlocks() []string {
	var out []string
	for _, name := range ir.RichTextNodeTypes {
		if !slices.Contains(richTextInner, name) {
			out = append(out, name)
		}
	}
	for _, b := range r.Blocks {
		out = append(out, b.Name)
	}
	return out
}

// Describe is the field's description for a document or a tool a caller
// reads: doc, its own, then what a document is written as, since no JSON
// Schema of a finite size states the nesting. The field's own blocks are
// listed with the JSON Schema of their attributes.
func (r *RichTextInfo) Describe(doc string) string {
	var out strings.Builder
	if doc = strings.TrimSpace(doc); doc != "" {
		out.WriteString(doc)
		if !strings.HasSuffix(doc, ".") {
			out.WriteString(".")
		}
		out.WriteString(" ")
	}
	out.WriteString(`A rich text document as ProseMirror JSON: {"type":"doc","content":[block, ...]}. ` +
		`A node is {type, attrs, content}. paragraph, heading (attrs level 1-6) and codeBlock (attrs language) hold inline nodes: ` +
		`{"type":"text","text":"...","marks":[{"type":"bold"}]}, hardBreak and mention. ` +
		`Marks are bold, italic, underline, strike, code and link (attrs href). ` +
		`blockquote, callout and toggle hold blocks; bulletList and orderedList hold listItem, taskList holds taskItem (attrs checked), and an item holds blocks. ` +
		`columns holds column (attrs width, 1 to 100, its share), and a column holds blocks, side by side. ` +
		`table (attrs headerRow, headerColumn) holds one tableColumn for each column (attrs align left, center or right, width), then tableRow; ` +
		`a tableRow holds one tableCell for each tableColumn, in their order, and a tableCell holds inline nodes. ` +
		`horizontalRule, image (attrs src or attachment, alt) and file (attrs attachment, name) hold nothing.`)
	for _, b := range r.Blocks {
		holds := "nothing"
		if b.Content == ir.RichTextContentBlocks {
			holds = "blocks"
		}
		attrs, err := json.Marshal(b.Attrs)
		if err != nil {
			attrs = []byte("{}")
		}
		out.WriteString(" " + b.Name + " holds " + holds + "; its attrs: " + string(attrs) + ".")
	}
	return out.String()
}

// OpenAPISchema is the field's schema in an OpenAPI document: the document
// and its first level of blocks, no deeper, so it has no end to look for,
// and the x-rich-text keyword for a reader that knows it.
func (r *RichTextInfo) OpenAPISchema(doc string) map[string]any {
	out := map[string]any{
		"type":        "object",
		"description": r.Describe(doc),
		"required":    []string{"type"},
		"properties": map[string]any{
			"type":  map[string]any{"type": "string", "enum": []string{"doc"}},
			"attrs": map[string]any{"type": "object"},
			"content": map[string]any{"type": "array", "items": map[string]any{
				"type":     "object",
				"required": []string{"type"},
				"properties": map[string]any{
					"type":    map[string]any{"type": "string", "enum": r.TopBlocks()},
					"attrs":   map[string]any{"type": "object"},
					"content": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
				},
			}},
		},
	}
	var spec map[string]any
	if json.Unmarshal([]byte(r.Spec), &spec) == nil {
		out["x-rich-text"] = spec["x-rich-text"]
	}
	return out
}
