package tsgen

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/patterndialect"
)

// richTextModule is the schema runtime's richtext.ts, which a package with
// a RichText field carries (#1348): its types and its checker, so the
// package needs no other to hold a document to its rules. A test keeps it
// the runtime's file, byte for byte.
//
//go:embed runtime/richtext.ts
var richTextModule string

// RichTextFile is the module richTextModule is written to, in types/, and
// the one that holds the fields' specs, in validators/.
const RichTextFile = "richtext.ts"

var richTextTypeExport = regexp.MustCompile(`(?m)^export (?:type|interface) (\w+)`)

// RichTextTypes are the names richTextModule declares, in its order, which
// types/index.ts exports as types: that entry has no code.
func (o *ModuleOutput) RichTextTypes() []string {
	var names []string
	for _, match := range richTextTypeExport.FindAllStringSubmatch(richTextModule, -1) {
		names = append(names, match[1])
	}
	return names
}

// RichTextFieldInfo is a RichText field's checker in validators/richtext.ts.
type RichTextFieldInfo struct {
	Type  string
	Field string
	Const string
	Spec  string
}

// RichTextFields are the package's RichText fields, in its types' order.
func (o *ModuleOutput) RichTextFields() []RichTextFieldInfo {
	var out []RichTextFieldInfo
	for i := range o.Types {
		t := &o.Types[i]
		for _, f := range t.Fields {
			if f.RichText != nil {
				out = append(out, RichTextFieldInfo{Type: t.Name, Field: f.Name, Const: richTextConst(t.Name, f.Name), Spec: f.RichText.SpecWith(jsPatternSource)})
			}
		}
	}
	return out
}

// richTextConst names the spec of a type's RichText field.
func richTextConst(typeName, field string) string {
	return typeName + codegen.ToPascalCase(field) + "RichText"
}

// RichTextConsts are the specs the type's validator imports.
func (t *TypeInfo) RichTextConsts() []string {
	var out []string
	for _, f := range t.Fields {
		if f.RichText != nil {
			out = append(out, richTextConst(t.Name, f.Name))
		}
	}
	return out
}

func jsPatternSource(pattern string) string {
	source, _ := patterndialect.JavaScript(pattern)
	return source
}

// RichTextConsts are the specs the tables' columns name, sorted.
func (o *ORMInfo) RichTextConsts() []string {
	if o == nil {
		return nil
	}
	var out []string
	for _, t := range append(slices.Clone(o.Tables), o.Views...) {
		for _, c := range t.Columns {
			if c.RichText != "" {
				out = append(out, c.RichText)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func writeRichText(output *ModuleOutput, typesDir string) error {
	if len(output.RichTextFields()) == 0 {
		return nil
	}
	path := filepath.Join(typesDir, RichTextFile)
	if err := os.WriteFile(path, []byte(richTextModule), 0o644); err != nil {
		return fmt.Errorf("failed to write %s: %w", path, err)
	}
	return nil
}

// richTextType is the type of a field's document: RichTextDocument with the
// attributes of each of its own blocks.
func richTextType(info *codegen.RichTextInfo) string {
	if len(info.Blocks) == 0 {
		return "RichTextDocument"
	}
	blocks := make([]string, len(info.Blocks))
	for i, block := range info.Blocks {
		blocks[i] = fmt.Sprintf("%s: { attrs: %s; content: %s }", block.Name, attrsType(block.Attrs), singleQuoted(block.Content))
	}
	return "RichTextDocument<{ " + strings.Join(blocks, "; ") + " }>"
}

// attrsType is the object type of a block's attributes, from their schema.
func attrsType(schema map[string]any) string {
	properties, _ := schema["properties"].(map[string]any)
	required, _ := schema["required"].([]any)
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	slices.Sort(names)
	members := make([]string, 0, len(names))
	for _, name := range names {
		property, _ := properties[name].(map[string]any)
		optional := "?"
		if slices.Contains(required, any(name)) {
			optional = ""
		}
		members = append(members, fmt.Sprintf("%s%s: %s", name, optional, attrType(property)))
	}
	if len(members) == 0 {
		return "{}"
	}
	return "{ " + strings.Join(members, "; ") + " }"
}

// attrType is the type of an attribute's values. An attribute's schema is
// a string, a number, a boolean, an enum's values or a list of those, and
// null for an optional one.
func attrType(schema map[string]any) string {
	if values, ok := schema["enum"].([]any); ok {
		literals := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok {
				literals = append(literals, singleQuoted(text))
			} else {
				literals = append(literals, fmt.Sprint(valueOrNull(value)))
			}
		}
		return strings.Join(literals, " | ")
	}
	var types []any
	switch t := schema["type"].(type) {
	case string:
		types = []any{t}
	case []any:
		types = t
	}
	var out []string
	for _, t := range types {
		switch t {
		case "string", "boolean", "null":
			out = append(out, fmt.Sprint(t))
		case "integer", "number":
			out = append(out, "number")
		case "array":
			items, _ := schema["items"].(map[string]any)
			element := attrType(items)
			if strings.Contains(element, "|") {
				element = "(" + element + ")"
			}
			out = append(out, element+"[]")
		}
	}
	if len(out) == 0 {
		return "unknown"
	}
	return strings.Join(out, " | ")
}

func valueOrNull(value any) any {
	if value == nil {
		return "null"
	}
	return value
}

func singleQuoted(text string) string {
	return "'" + strings.ReplaceAll(strings.Trim(jsonQuote(text), `"`), "'", `\'`) + "'"
}
