package ir

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// RichTextScalarName is the type of a RichText field (#1348): the document
// is a JSON value, so its column, its codecs and its place in a request are
// a Generic.JSON field's. What is not is on [FieldDef.RichText]: its null is
// no document, not a JSON null, and every write is held to the document's
// rules.
const RichTextScalarName = "Generic.JSON"

// RichTextDef is what RichText<{ blocks }> declares on a field (#1348): the
// project's own blocks a document may hold beside the standard ones.
type RichTextDef struct {
	// Blocks names the @block classes of the database, in the order the
	// field lists them. Empty means the standard blocks alone. A field of
	// a @source view that names none has its column's.
	Blocks []string `json:"blocks,omitempty" yaml:"blocks,omitempty"`

	// Specs are the blocks as a checker is given them, in the order of
	// Blocks. The loader fills them, so an API service's generators, which
	// do not read the database's types, have them too. The data forms have
	// no key for them.
	Specs []*RichTextBlock `json:"specs,omitempty" yaml:"specs,omitempty" jsonschema:"-"`
}

// BlockDef is the @block declaration of a DB service's class (#1348): a
// block a RichText field may hold, whose attributes are the class's fields.
// The class is a JSON shape, never a table.
type BlockDef struct {
	// Content is what the block holds: RichTextContentNone or
	// RichTextContentBlocks.
	Content string `json:"content" yaml:"content"`

	// Refs are the attributes that were declared Relation<T>. The loader
	// moves them here and leaves the field a string, T's key: a block has
	// no column to put a foreign key on. The data forms have no key for
	// them.
	Refs []RichTextRef `json:"refs,omitempty" yaml:"refs,omitempty" jsonschema:"-"`
}

// The values of BlockDef.Content.
const (
	RichTextContentNone   = "none"
	RichTextContentBlocks = "blocks"
)

// RichTextBlock is one of a field's own blocks, as the x-rich-text keyword
// of its JSON Schema describes it.
type RichTextBlock struct {
	// Name is the block's type in a document, its class's name.
	Name string `json:"name" yaml:"name"`

	// Content is RichTextContentNone or RichTextContentBlocks.
	Content string `json:"content" yaml:"content"`

	// Attrs is the JSON Schema of the block's attributes: an object with a
	// property for each, whose value is a string, a number, a boolean, one
	// of an enum's, or a list of those.
	Attrs map[string]any `json:"attrs" yaml:"attrs"`

	// Refs are the attributes that hold a row's key, in the class's order.
	Refs []RichTextRef `json:"refs" yaml:"refs"`
}

// RichTextRef is an attribute of a block that holds the key of a row.
type RichTextRef struct {
	Attr  string `json:"attr" yaml:"attr"`
	Table string `json:"table" yaml:"table"`
}

// RichTextNodeTypes are the types of node every document may hold: the
// document itself, the standard blocks and the inline nodes. A @block class
// takes none of these names.
var RichTextNodeTypes = []string{
	"doc", "text",
	"paragraph", "heading", "codeBlock", "blockquote", "callout", "toggle",
	"bulletList", "orderedList", "taskList", "listItem", "taskItem",
	"horizontalRule", "image", "file",
	"hardBreak", "mention",
}

// IsRichText reports whether the field holds a document (#1348).
func (f *FieldDef) IsRichText() bool { return f != nil && f.RichText != nil }

// RichTextKeyword is the value of the x-rich-text keyword of the field's
// JSON Schema: its own blocks, never the standard ones. Nil for a field
// that holds no document.
func (f *FieldDef) RichTextKeyword() map[string]any {
	if !f.IsRichText() {
		return nil
	}
	blocks := make([]any, 0, len(f.RichText.Specs))
	for _, b := range f.RichText.Specs {
		refs := make([]any, 0, len(b.Refs))
		for _, ref := range b.Refs {
			refs = append(refs, map[string]any{"attr": ref.Attr, "table": ref.Table})
		}
		attrs := b.Attrs
		if attrs == nil {
			attrs = map[string]any{"type": "object"}
		}
		blocks = append(blocks, map[string]any{"name": b.Name, "content": b.Content, "attrs": attrs, "refs": refs})
	}
	return map[string]any{"blocks": blocks}
}

// RichTextSchema is the field's JSON Schema: an object, or null when the
// field is optional, with the x-rich-text keyword, which every language's
// checker reads. Nil for a field that holds no document.
func (f *FieldDef) RichTextSchema() map[string]any {
	keyword := f.RichTextKeyword()
	if keyword == nil {
		return nil
	}
	out := map[string]any{"type": "object", "x-rich-text": keyword}
	if !f.Required {
		out["type"] = []string{"object", "null"}
	}
	return out
}

// RichTextSpecJSON is [FieldDef.RichTextSchema] as JSON, its keys in order:
// what a generated validator gives its runtime's checker. Empty for a field
// that holds no document.
func (f *FieldDef) RichTextSpecJSON() string {
	schema := f.RichTextSchema()
	if schema == nil {
		return ""
	}
	text, err := json.Marshal(schema)
	if err != nil {
		return ""
	}
	return string(text)
}

// RichTextColumn is a RichText field of a DB table, for what a database
// derives from the documents: their plain text and the rows they point at.
type RichTextColumn struct {
	Table *TypeDef
	Field *FieldDef

	// Refs are the attributes of the field's own blocks that hold a row's
	// key. A rowLink mark and a mention name their table themselves, so
	// they are in no field's Refs.
	Refs []RichTextBlockRef
}

// RichTextBlockRef is a reference a block of a field's makes.
type RichTextBlockRef struct {
	Block string
	Attr  string
	Table string
}

// RichTextColumns lists the table's RichText fields, in declaration order,
// each with the references its own blocks make, in the order of the
// field's blocks. Empty for a type that is no table.
func (t *TypeDef) RichTextColumns() []RichTextColumn {
	if t == nil || t.Role != RoleDBTable || t.JsonField {
		return nil
	}
	var out []RichTextColumn
	for _, f := range t.Fields {
		if !f.IsRichText() {
			continue
		}
		column := RichTextColumn{Table: t, Field: f}
		for _, b := range f.RichText.Specs {
			for _, ref := range b.Refs {
				column.Refs = append(column.Refs, RichTextBlockRef{Block: b.Name, Attr: ref.Attr, Table: ref.Table})
			}
		}
		out = append(out, column)
	}
	return out
}

// RichTextColumns lists the RichText fields of the schema's tables, by
// table name, then in declaration order.
func (s *Schema) RichTextColumns() []RichTextColumn {
	if s == nil {
		return nil
	}
	var out []RichTextColumn
	for _, name := range slices.Sorted(maps.Keys(s.Types)) {
		out = append(out, s.Types[name].RichTextColumns()...)
	}
	return out
}

// IsRichTextNodeType reports whether name is one of [RichTextNodeTypes],
// without regard to case: a <Callout> tag beside <callout>, and a type
// named Image beside image, would be told apart by a letter.
func IsRichTextNodeType(name string) bool {
	return slices.ContainsFunc(RichTextNodeTypes, func(t string) bool { return strings.EqualFold(t, name) })
}

// SearchBody lists the body fields of the table's @searchable whose column
// holds text. A RichText field's holds JSON, and until the database keeps
// the document's text in a column of its own, the index leaves it out.
func (t *TypeDef) SearchBody() []string {
	if t == nil || t.Searchable == nil {
		return nil
	}
	var out []string
	for _, name := range t.Searchable.Body {
		if !slices.ContainsFunc(t.Fields, func(f *FieldDef) bool { return f != nil && f.Name == name && f.IsRichText() }) {
			out = append(out, name)
		}
	}
	return out
}
