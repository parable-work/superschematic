package main

import (
	"fmt"
	"strconv"
	"strings"
)

func (n node) rustAttrs() string {
	var entries []string
	for _, a := range n.Attrs {
		rule := strings.ToUpper(a.Rule[:1]) + a.Rule[1:]
		switch a.Rule {
		case "name", "text":
			rule += fmt.Sprintf("(%d)", a.Max)
		case "id":
			rule = "Name(MAX_ID)"
		case "between":
			rule += fmt.Sprintf("(%d, %d)", a.Min, a.Max)
		case "oneOf":
			rule += "(&[" + quoted(a.Values) + "])"
		}
		ctor := "attr"
		if a.Required {
			ctor = "needed"
		}
		entries = append(entries, fmt.Sprintf("%s(%q, Rule::%s)", ctor, a.Name, rule))
	}
	return "&[" + strings.Join(entries, ", ") + "]"
}

func rustHolds(content string) string {
	switch content {
	case "none":
		return "Nothing"
	case "tableCell":
		return "Cells"
	case "listItem", "taskItem", "column":
		return fmt.Sprintf("Items(%q)", content)
	default:
		return strings.ToUpper(content[:1]) + content[1:]
	}
}

func (v vocabulary) rustSource() string {
	var b strings.Builder
	fmt.Fprintf(&b, `// %s

/// The version carried by a document of this vocabulary.
pub const VERSION: i64 = %d;
/// Maximum block nesting.
pub const MAX_DEPTH: usize = %d;
/// Maximum nodes including text and the parts of a table.
pub const MAX_NODES: usize = %d;
/// Maximum length of a block id or comment thread, in code points.
pub const MAX_ID: usize = %d;
/// A reader shows a cell for each row and column, even if absent in a draft.
pub const MAX_COLUMNS: usize = %d;
const URL_SCHEMES: &[&str] = &[%s];
const LINK_ONLY_SCHEMES: &[&str] = &[%s];

/// The standard blocks.
#[rustfmt::skip]
pub const BLOCKS: [Standard; %d] = [
`, header, v.Version, v.Limits.Depth, v.Limits.Nodes, v.Limits.ID, v.Limits.Columns, quoted(v.Schemes), quoted(v.LinkOnlySchemes), len(v.Blocks))
	var items, parts []string
	for _, block := range v.Blocks {
		fmt.Fprintf(&b, "    Standard { name: %q, holds: Holds::%s, attrs: %s },\n", block.Name, rustHolds(block.Content), block.rustAttrs())
		if block.tablePart() {
			parts = append(parts, strconv.Quote(block.Name))
		} else if block.PartOf != "" {
			items = append(items, strconv.Quote(block.Name))
		}
	}
	b.WriteString("];\n")
	writeLookup := func(kind string, nodes []node) {
		fmt.Fprintf(&b, "\n/// The attributes of a standard %s.\n#[rustfmt::skip]\npub fn %s_attrs(name: &str) -> Option<&'static [Attr]> {\n    match name {\n", kind, kind)
		for _, n := range nodes {
			if n.Name == "text" {
				continue
			}
			if len(n.Attrs) == 0 {
				fmt.Fprintf(&b, "        %q => Some(&[]),\n", n.Name)
			} else {
				fmt.Fprintf(&b, "        %q => {\n            const ATTRS: &[Attr] = %s;\n            Some(ATTRS)\n        }\n", n.Name, n.rustAttrs())
			}
		}
		b.WriteString("        _ => None,\n    }\n}\n")
	}
	writeLookup("atom", v.Inlines)
	writeLookup("mark", v.Marks)
	fmt.Fprintf(&b, `
/// Whether the block stands only inside a list or group of columns.
pub fn is_item(name: &str) -> bool {
    matches!(name, %s)
}

/// Whether the block stands only inside a table.
pub fn is_part(name: &str) -> bool {
    matches!(name, %s)
}

/// The value an absent standard attribute counts as.
pub fn default_of(block: &str, name: &str) -> Option<Value> {
    match (block, name) {
`, strings.Join(items, " | "), strings.Join(parts, " | "))
	for _, block := range v.Blocks {
		for _, a := range block.Attrs {
			if a.Default != nil {
				fmt.Fprintf(&b, "        (%q, %q) => Some(Value::from(%s)),\n", block.Name, a.Name, a.Default)
			}
		}
	}
	b.WriteString("        _ => None,\n    }\n}\n")
	return b.String()
}
