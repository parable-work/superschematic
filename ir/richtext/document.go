// Package richtext is the Go value of a RichText field (#1348): the
// document as the row holds it, its nodes, the check every write is held
// to, and the plain text and the references read out of it. The schema
// runtimes of TypeScript, Rust and Python have the same, and
// runtime/schema/testdata/richtext holds the cases all four run.
//
// It is in the IR's module because that is the one of superschematic's own
// a generated Go types module requires.
package richtext

import (
	"bytes"
	"cmp"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Document is a document as JSON, kept as it was written so a round trip
// changes nothing. No bytes are no document: SQL NULL in a column and null
// in JSON. Decode reads its nodes, and New writes one from them.
type Document []byte

// Node is a node of a document: the document itself, a block or a piece of
// text. Attrs of one of the project's own blocks are its class's fields,
// which [Node.DecodeAttrs] reads into the class's generated type.
type Node struct {
	Type    string         `json:"type"`
	Attrs   map[string]any `json:"attrs,omitempty"`
	Content []Node         `json:"content,omitempty"`
	Marks   []Mark         `json:"marks,omitempty"`
	Text    string         `json:"text,omitempty"`
}

// Mark is a mark on a text.
type Mark struct {
	Type  string         `json:"type"`
	Attrs map[string]any `json:"attrs,omitempty"`
}

// Ref is a row a document points at.
type Ref struct {
	Table string `json:"table"`
	Key   string `json:"key"`
}

// New is the document with these blocks.
func New(blocks ...Node) (Document, error) {
	text, err := json.Marshal(Node{Type: "doc", Attrs: map[string]any{"version": documentVersion}, Content: blocks})
	return Document(text), err
}

// Block is a block of the project's own: its type is the name of the class,
// and attrs is a value of the class's generated type.
func Block(name string, attrs any, content ...Node) (Node, error) {
	text, err := json.Marshal(attrs)
	if err != nil {
		return Node{}, err
	}
	node := Node{Type: name, Content: content}
	return node, json.Unmarshal(text, &node.Attrs)
}

// DecodeAttrs reads the node's attributes into into, a pointer to the
// generated type of the block's class.
func (n Node) DecodeAttrs(into any) error {
	text, err := json.Marshal(n.Attrs)
	if err != nil {
		return err
	}
	return json.Unmarshal(text, into)
}

// Decode reads the document's root node. No document is a zero Node.
func (d Document) Decode() (Node, error) {
	var root Node
	if len(d) == 0 {
		return root, nil
	}
	err := json.Unmarshal(d, &root)
	return root, err
}

// Check returns every problem of the document; see [Check].
func (d Document) Check(spec *Spec) []Problem { return Check(d, spec) }

// PlainText is the document's text: the text of each text block and of each
// cell of a table, an image's alt and a file's name, a line each, empty ones
// left out.
func (d Document) PlainText() string {
	var lines []string
	d.walk(func(node map[string]any) {
		attrs, _ := node["attrs"].(map[string]any)
		var line string
		switch node["type"] {
		case "paragraph", "heading", "codeBlock", "tableCell":
			content, _ := node["content"].([]any)
			for _, child := range content {
				child, _ := child.(map[string]any)
				switch child["type"] {
				case "text":
					text, _ := child["text"].(string)
					line += text
				case "hardBreak":
					line += "\n"
				}
			}
		case "image":
			line, _ = attrs["alt"].(string)
		case "file":
			line, _ = attrs["name"].(string)
		}
		if line != "" {
			lines = append(lines, line)
		}
	})
	return strings.Join(lines, "\n")
}

// Refs are the rows the document points at, each once, by table then key:
// its links to rows, its mentions, and the references of the field's own
// blocks.
func (d Document) Refs(spec *Spec) []Ref {
	refs := []Ref{}
	add := func(table, key any) {
		t, _ := table.(string)
		k, _ := key.(string)
		if t != "" && k != "" {
			refs = append(refs, Ref{Table: t, Key: k})
		}
	}
	d.walk(func(node map[string]any) {
		kind, _ := node["type"].(string)
		attrs, _ := node["attrs"].(map[string]any)
		if kind == "mention" {
			add(attrs["table"], attrs["key"])
		}
		if spec != nil {
			for _, ref := range spec.refs[kind] {
				add(ref.Table, attrs[ref.Attr])
			}
		}
		marks, _ := node["marks"].([]any)
		for _, mark := range marks {
			if mark, _ := mark.(map[string]any); mark["type"] == "rowLink" {
				attrs, _ := mark["attrs"].(map[string]any)
				add(attrs["table"], attrs["key"])
			}
		}
	})
	slices.SortFunc(refs, func(a, b Ref) int {
		return cmp.Or(cmp.Compare(a.Table, b.Table), cmp.Compare(a.Key, b.Key))
	})
	return slices.Compact(refs)
}

// walk visits every node in document order.
func (d Document) walk(visit func(map[string]any)) {
	var root any
	if len(d) == 0 || json.Unmarshal(d, &root) != nil {
		return
	}
	var walk func(any)
	walk = func(value any) {
		node, ok := value.(map[string]any)
		if !ok {
			return
		}
		visit(node)
		content, _ := node["content"].([]any)
		for _, child := range content {
			walk(child)
		}
	}
	walk(root)
}

func (d Document) String() string { return string(d) }

// MarshalJSON writes the document as it is held, and null for none.
func (d Document) MarshalJSON() ([]byte, error) {
	if len(d) == 0 {
		return []byte("null"), nil
	}
	return d, nil
}

// UnmarshalJSON keeps the JSON it is given, compact. Null is no document.
func (d *Document) UnmarshalJSON(data []byte) error { return d.set(data) }

// Scan reads a column. SQL NULL, and a JSON null some other program wrote,
// are no document.
func (d *Document) Scan(src any) error {
	switch value := src.(type) {
	case nil:
		*d = nil
		return nil
	case []byte:
		return d.set(value)
	case json.RawMessage:
		return d.set(value)
	case string:
		return d.set([]byte(value))
	}
	return fmt.Errorf("richtext: cannot scan a document from %T", src)
}

// Value writes a column: SQL NULL for no document.
func (d Document) Value() (driver.Value, error) {
	if len(d) == 0 || string(d) == "null" {
		return nil, nil
	}
	if !json.Valid(d) {
		return nil, fmt.Errorf("richtext: the document is not JSON")
	}
	return append([]byte(nil), d...), nil
}

func (d *Document) set(data []byte) error {
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		return fmt.Errorf("richtext: %w", err)
	}
	if compact.String() == "null" {
		*d = nil
		return nil
	}
	*d = compact.Bytes()
	return nil
}
