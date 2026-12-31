package ir

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// IndexKey is one key of an index: the value of a field, or what an
// expression makes of the table's columns.
//
// Every form writes a field's key as the field's name, after a minus sign
// when it is in descending order, as sortBy does: "finishedAt",
// "-finishedAt". An expression's key is an object: { fields: ["name"],
// expression: "lower(name)" }, with ops and desc when they are set. A field's
// name begins with no minus sign, so the three never meet.
type IndexKey struct {
	// Field is the field whose value the key is, "" for an expression's.
	Field string

	// Expression is the SQL expression whose value the key is, over the
	// table's column names ("lower(email)"); "" for a field's.
	Expression string

	// Fields are the fields whose columns the expression reads, each once:
	// none for an expression that reads no column, such as TRUE.
	Fields []string

	// Ops is the operator class of an expression's key alone. The index's
	// own Ops is every key's.
	Ops string

	// Desc orders the key from its highest value to its lowest, with the
	// rows that have none at the end, as a generated list does.
	Desc bool
}

// IndexKeys returns the keys of an index over fields, each written as a form
// writes it: a field's name, after a minus sign in descending order.
func IndexKeys(fields ...string) []IndexKey {
	keys := make([]IndexKey, len(fields))
	for i, field := range fields {
		keys[i] = fieldIndexKey(field)
	}
	return keys
}

func fieldIndexKey(written string) IndexKey {
	field, desc := strings.CutPrefix(written, "-")
	return IndexKey{Field: field, Desc: desc}
}

// Reads returns the fields whose columns the key reads: its field, or its
// expression's.
func (k IndexKey) Reads() []string {
	if k.Expression == "" {
		return []string{k.Field}
	}
	return k.Fields
}

// String is the key as the TypeScript form writes it.
func (k IndexKey) String() string {
	data, err := k.MarshalJSON()
	if err != nil || k.Expression == "" {
		return string(data)
	}
	parts := []string{"fields: " + quotedList(k.Fields), "expression: " + quotedJSON(k.Expression)}
	if k.Ops != "" {
		parts = append(parts, "ops: "+quotedJSON(k.Ops))
	}
	if k.Desc {
		parts = append(parts, "desc: true")
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func quotedJSON(text string) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(text); err != nil {
		return `""`
	}
	return strings.TrimSuffix(out.String(), "\n")
}

func quotedList(texts []string) string {
	quoted := make([]string, len(texts))
	for i, text := range texts {
		quoted[i] = quotedJSON(text)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// KeyLabel is the index's keys as the TypeScript form writes them:
// ["tenant", "-createdAt"].
func (idx IndexDef) KeyLabel() string {
	keys := make([]string, len(idx.Keys))
	for i, key := range idx.Keys {
		keys[i] = key.String()
	}
	return "[" + strings.Join(keys, ", ") + "]"
}

// Reads returns the fields whose columns the index's keys read, each once,
// in the keys' order.
func (idx IndexDef) Reads() []string {
	fields := []string{}
	for _, key := range idx.Keys {
		for _, field := range key.Reads() {
			if !slices.Contains(fields, field) {
				fields = append(fields, field)
			}
		}
	}
	return fields
}

// FieldKeys returns the fields that are the index's keys, in order, and
// whether every key is one. An index with an expression among its keys holds
// its rows apart by another value than those fields'.
func (idx IndexDef) FieldKeys() (fields []string, all bool) {
	fields = make([]string, 0, len(idx.Keys))
	for _, key := range idx.Keys {
		if key.Expression != "" {
			return nil, false
		}
		fields = append(fields, key.Field)
	}
	return fields, true
}

// OverFields reports whether the index's keys are fields, these and no other,
// in this order.
func (idx IndexDef) OverFields(fields ...string) bool {
	keys, all := idx.FieldKeys()
	return all && slices.Equal(keys, fields)
}

// indexExpression is an expression's key as its object.
type indexExpression struct {
	Fields     []string `json:"fields" yaml:"fields"`
	Expression string   `json:"expression" yaml:"expression"`
	Ops        string   `json:"ops,omitempty" yaml:"ops,omitempty"`
	Desc       bool     `json:"desc,omitempty" yaml:"desc,omitempty"`
}

// written is the key as an encoder writes it: a string or an object.
func (k IndexKey) written() any {
	if k.Expression != "" {
		object := indexExpression{Fields: k.Fields, Expression: k.Expression, Ops: k.Ops, Desc: k.Desc}
		if object.Fields == nil {
			object.Fields = []string{}
		}
		return object
	}
	if k.Desc {
		return "-" + k.Field
	}
	return k.Field
}

// MarshalJSON writes a field's key as its name, after a minus sign in
// descending order, and an expression's as its object.
func (k IndexKey) MarshalJSON() ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(k.written()); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

// UnmarshalJSON reads a key as MarshalJSON writes it.
func (k *IndexKey) UnmarshalJSON(data []byte) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	return k.read(value)
}

// MarshalYAML writes the key as MarshalJSON does.
func (k IndexKey) MarshalYAML() (any, error) {
	return k.written(), nil
}

// UnmarshalYAML reads the key as UnmarshalJSON does.
func (k *IndexKey) UnmarshalYAML(unmarshal func(any) error) error {
	var value any
	if err := unmarshal(&value); err != nil {
		return err
	}
	return k.read(value)
}

func (k *IndexKey) read(value any) error {
	key, err := IndexKeyOf(value)
	if err != nil {
		return err
	}
	*k = key
	return nil
}

// IndexKeyOf reads a key from the string or the object a decorator or a data
// form writes.
func IndexKeyOf(value any) (IndexKey, error) {
	if name, ok := value.(string); ok {
		return fieldIndexKey(name), nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return IndexKey{}, errors.New(`is the name of a field, with "-" before it for descending order, or { fields, expression, ops?, desc? }`)
	}
	var key IndexKey
	for _, name := range slices.Sorted(maps.Keys(object)) {
		var ok bool
		switch name {
		case "fields":
			var list []any
			list, ok = object[name].([]any)
			key.Fields = make([]string, len(list))
			for i, entry := range list {
				var isText bool
				key.Fields[i], isText = entry.(string)
				ok = ok && isText
			}
			if !ok {
				return IndexKey{}, errors.New("fields is a list of the names of the fields that the expression reads")
			}
		case "expression":
			var text string
			text, ok = object[name].(string)
			key.Expression = strings.TrimSpace(text)
			if !ok || key.Expression == "" {
				return IndexKey{}, errors.New("expression is one SQL expression over the table's columns, and not empty")
			}
		case "ops":
			key.Ops, ok = object[name].(string)
			if !ok || key.Ops == "" {
				return IndexKey{}, errors.New("ops is the name of an operator class")
			}
		case "desc":
			key.Desc, ok = object[name].(bool)
			if !ok {
				return IndexKey{}, errors.New("desc is true or false")
			}
		default:
			return IndexKey{}, fmt.Errorf("an expression's key has no member %q; it takes fields, expression, ops and desc", name)
		}
	}
	switch {
	case key.Expression == "":
		return IndexKey{}, errors.New("an expression's key names its expression")
	case key.Fields == nil:
		return IndexKey{}, errors.New("an expression's key names the fields that it reads, fields: [] for none")
	}
	return key, nil
}
