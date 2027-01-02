package main

import (
	"fmt"
	"strconv"
	"strings"
)

func quoted(names []string) string {
	words := make([]string, len(names))
	for i, name := range names {
		words[i] = strconv.Quote(name)
	}
	return strings.Join(words, ", ")
}

func (n node) tablePart() bool {
	return n.PartOf == "table" || n.PartOf == "tableCell"
}

func (v vocabulary) parts() []string {
	var parts []string
	for _, block := range v.Blocks {
		if block.PartOf != "" {
			parts = append(parts, block.Name)
		}
	}
	return parts
}

// Each checker provides the actual predicates. The editor accepts a bool
// and needs defaults, while the schema runtimes report a problem code.
type predicates struct {
	text, integer, whole, flag, oneOf, src, href string
}

var (
	goRules = predicates{"text", "integer", "integer(-maxSafeInteger, maxSafeInteger)", "boolean", "oneOf", "url(false)", "url(true)"}
	pyRules = predicates{"_text", "_integer", "_integer(-_MAX_SAFE_INTEGER, _MAX_SAFE_INTEGER)", "_boolean", "_one_of", "_url(False)", "_url(True)"}
	tsRules = predicates{"string", "integer", "integer(Number.MIN_SAFE_INTEGER, Number.MAX_SAFE_INTEGER)", "boolean", "oneOf", "url(false)", "url(true)"}
)

func (p predicates) rule(a attribute, idLimit int) string {
	switch a.Rule {
	case "text":
		return fmt.Sprintf("%s(0, %d)", p.text, a.Max)
	case "name":
		return fmt.Sprintf("%s(1, %d)", p.text, a.Max)
	case "id":
		return fmt.Sprintf("%s(1, %d)", p.text, idLimit)
	case "between":
		return fmt.Sprintf("%s(%d, %d)", p.integer, a.Min, a.Max)
	case "whole":
		return p.whole
	case "flag":
		return p.flag
	case "src":
		return p.src
	case "href":
		return p.href
	case "oneOf":
		return p.oneOf + "(" + quoted(a.Values) + ")"
	}
	panic("unvalidated attribute rule: " + a.Rule)
}

func (n node) attrs(p predicates, idLimit int, editor bool) string {
	var entries []string
	for _, a := range n.Attrs {
		rule := p.rule(a, idLimit)
		required := ""
		if a.Required {
			required = "required: true, "
		}
		switch p {
		case goRules:
			entries = append(entries, fmt.Sprintf("%q: {%scheck: %s}", a.Name, required, rule))
		case pyRules:
			required = ""
			if a.Required {
				required = ", True"
			}
			entries = append(entries, fmt.Sprintf("%q: _Attr(%s%s)", a.Name, rule, required))
		case tsRules:
			field := "rule"
			if editor {
				field = "accepts"
				if a.Default != nil {
					rule += ", default: " + string(a.Default)
				}
			}
			entries = append(entries, fmt.Sprintf("%s: { %s%s: %s }", a.Name, required, field, rule))
		}
	}
	if len(entries) == 0 {
		return "{}"
	}
	if p == tsRules {
		return "{ " + strings.Join(entries, ", ") + " }"
	}
	return "{" + strings.Join(entries, ", ") + "}"
}

func holds(content string) string {
	return "holds" + strings.ToUpper(content[:1]) + content[1:]
}

func (v vocabulary) goSource() string {
	var b strings.Builder
	fmt.Fprintf(&b, `// %s

package richtext

// Bounds on a document's nesting, total nodes and table columns.
const (
	documentVersion = %d
	MaxDepth = %d
	MaxNodes = %d
	MaxColumns = %d
)

var (
	urlSchemes = []string{%s}
	linkOnlySchemes = []string{%s}
	idRule = attrRule{check: text(1, %d)}
`, header, v.Version, v.Limits.Depth, v.Limits.Nodes, v.Limits.Columns, quoted(v.Schemes), quoted(v.LinkOnlySchemes), v.Limits.ID)
	writeNodes := func(name string, nodes []node) {
		fmt.Fprintf(&b, "%s = map[string]nodeRule{\n", name)
		for _, n := range nodes {
			fmt.Fprintf(&b, "%q: {", n.Name)
			if n.Content != "" {
				fmt.Fprintf(&b, "content: %s,", holds(n.Content))
			}
			if len(n.Attrs) > 0 {
				fmt.Fprintf(&b, "attrs: map[string]attrRule%s", n.attrs(goRules, v.Limits.ID, false))
			}
			b.WriteString("},\n")
		}
		b.WriteString("}\n")
	}
	writeNodes("blockRules", v.Blocks)
	writeNodes("inlineRules", v.Inlines)
	b.WriteString("partOf = map[string]holds{\n")
	for _, block := range v.Blocks {
		if block.PartOf != "" {
			fmt.Fprintf(&b, "%q: %s,\n", block.Name, holds(block.PartOf))
		}
	}
	b.WriteString("}\nmarkRules = map[string]map[string]attrRule{\n")
	for _, mark := range v.Marks {
		fmt.Fprintf(&b, "%q: %s,\n", mark.Name, mark.attrs(goRules, v.Limits.ID, false))
	}
	b.WriteString("}\n)\n")
	return b.String()
}

func (v vocabulary) python() string {
	var b strings.Builder
	fmt.Fprintf(&b, `_VERSION = %d
MAX_DEPTH = %d
MAX_NODES = %d
MAX_COLUMNS = %d
_URL_SCHEMES = (%s,)
_LINK_ONLY_SCHEMES = (%s,)
_ID = _Attr(_text(1, %d))
_PARTS = (%s,)
`, v.Version, v.Limits.Depth, v.Limits.Nodes, v.Limits.Columns, quoted(v.Schemes), quoted(v.LinkOnlySchemes), v.Limits.ID, quoted(v.parts()))
	writeNodes := func(name string, nodes []node) {
		fmt.Fprintf(&b, "%s: dict[str, _Node] = {\n", name)
		for _, n := range nodes {
			content := n.Content
			if content == "" {
				content = "none"
			}
			fmt.Fprintf(&b, "    %q: _Node(%q, %s),\n", n.Name, content, n.attrs(pyRules, v.Limits.ID, false))
		}
		b.WriteString("}\n")
	}
	writeNodes("_BLOCKS", v.Blocks)
	writeNodes("_INLINES", v.Inlines)
	b.WriteString("_MARKS: dict[str, Mapping[str, _Attr]] = {\n")
	for _, mark := range v.Marks {
		fmt.Fprintf(&b, "    %q: %s,\n", mark.Name, mark.attrs(pyRules, v.Limits.ID, false))
	}
	b.WriteString("}\n")
	return b.String()
}

func (n node) editorContent() string {
	content := n.Content
	switch content {
	case "inline", "code":
		content = "text"
	case "listItem", "taskItem", "column":
		return fmt.Sprintf("content: 'items', item: %q", content)
	case "tableCell":
		content = "row"
	}
	label := fmt.Sprintf("content: %q", content)
	if n.tablePart() {
		label += ", isPart: true"
	} else if n.PartOf != "" {
		label += ", isItem: true"
	}
	return label
}

func (v vocabulary) typescript(editor bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "const urlSchemes: readonly string[] = [%s];\nconst linkOnlySchemes: readonly string[] = [%s];\n", quoted(v.Schemes), quoted(v.LinkOnlySchemes))
	attrsType := "Record<string, Attrs>"
	if editor {
		attrsType = "Readonly<Record<string, Readonly<Record<string, AttrRule>>>>"
		fmt.Fprintf(&b, `export const VERSION = %d;
export const MAX_DEPTH = %d;
export const MAX_NODES = %d;
export const MOST_COLUMNS = %d;
export const MAX_ID = %d;
export const BLOCKS: Readonly<Record<string, BlockRule>> = {
`, v.Version, v.Limits.Depth, v.Limits.Nodes, v.Limits.Columns, v.Limits.ID)
	} else {
		fmt.Fprintf(&b, `const VERSION = %d;
export const RICH_TEXT_MAX_DEPTH = %d;
export const RICH_TEXT_MAX_NODES = %d;
export const RICH_TEXT_MAX_COLUMNS = %d;
const id = { rule: string(1, %d) };
const PARTS: readonly string[] = [%s];
const BLOCKS: Record<string, NodeRule> = {
`, v.Version, v.Limits.Depth, v.Limits.Nodes, v.Limits.Columns, v.Limits.ID, quoted(v.parts()))
	}
	for _, block := range v.Blocks {
		content := fmt.Sprintf("content: %q", block.Content)
		if editor {
			content = block.editorContent()
		}
		fmt.Fprintf(&b, "  %s: { %s, attrs: %s },\n", block.Name, content, block.attrs(tsRules, v.Limits.ID, editor))
	}
	b.WriteString("};\n")
	if editor {
		fmt.Fprintf(&b, "export const ATOMS: %s = {\n", attrsType)
	} else {
		b.WriteString("const INLINES: Record<string, NodeRule> = {\n")
	}
	for _, inline := range v.Inlines {
		attrs := inline.attrs(tsRules, v.Limits.ID, editor)
		if !editor {
			fmt.Fprintf(&b, "  %s: { content: 'none', attrs: %s },\n", inline.Name, attrs)
		} else if inline.Name != "text" {
			fmt.Fprintf(&b, "  %s: %s,\n", inline.Name, attrs)
		}
	}
	b.WriteString("};\n")
	if editor {
		b.WriteString("export ")
	}
	fmt.Fprintf(&b, "const MARKS: %s = {\n", attrsType)
	for _, mark := range v.Marks {
		fmt.Fprintf(&b, "  %s: %s,\n", mark.Name, mark.attrs(tsRules, v.Limits.ID, editor))
	}
	b.WriteString("};\n")
	return strings.ReplaceAll(b.String(), `"`, "'")
}
