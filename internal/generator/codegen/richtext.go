package codegen

import (
	"encoding/json"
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
