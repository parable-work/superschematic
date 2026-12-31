package imports

import (
	"bytes"
	"encoding/json"
	"slices"
)

// Bundle format version 1 holds an index over one expression as
//
//	{"keys": ["name"], "expression": "lower(name)"}
//
// where the IR writes the expression as the index's key. A bundle keeps that
// form, whichever version of the compiler writes it: its digest stays what a
// consumer's superschematic.lock names, and an older compiler reads it. A key
// the form has no place for, such as an expression beside other keys, is
// written as the IR writes it.

// expressionKey is the IR's key of an expression (ir.IndexKey).
type expressionKey struct {
	Fields     json.RawMessage `json:"fields"`
	Expression json.RawMessage `json:"expression"`
	Ops        string          `json:"ops,omitempty"`
	Desc       bool            `json:"desc,omitempty"`
}

// beforeExpression are the members that precede expression in an index of
// version 1.
var beforeExpression = []string{"keys", "unique", "nullsNotDistinct", "name", "method", "ops", "where"}

// indexesInVersionOne returns a bundle's JSON with each index over one
// expression as version 1 holds it.
func indexesInVersionOne(bundle json.RawMessage) (json.RawMessage, error) {
	return editIndexes(bundle, func(index []member) ([]member, error) {
		at := slices.IndexFunc(index, func(m member) bool { return m.name == "keys" })
		if at < 0 {
			return index, nil
		}
		var keys []json.RawMessage
		if err := json.Unmarshal(index[at].value, &keys); err != nil {
			return nil, err
		}
		if len(keys) != 1 || keys[0][0] != '{' {
			return index, nil
		}
		var key expressionKey
		if err := json.Unmarshal(keys[0], &key); err != nil {
			return nil, err
		}
		if key.Ops != "" || key.Desc {
			return index, nil
		}
		index[at].value = key.Fields
		for at+1 < len(index) && slices.Contains(beforeExpression, index[at+1].name) {
			at++
		}
		return slices.Insert(index, at+1, member{"expression", key.Expression}), nil
	})
}

// indexesOfVersionOne returns a bundle's JSON with each index that version 1
// holds an expression of as the IR reads it.
func indexesOfVersionOne(bundle json.RawMessage) (json.RawMessage, error) {
	return editIndexes(bundle, func(index []member) ([]member, error) {
		at := slices.IndexFunc(index, func(m member) bool { return m.name == "expression" })
		if at < 0 {
			return index, nil
		}
		expression := index[at].value
		index = slices.Delete(index, at, at+1)
		for i, m := range index {
			if m.name != "keys" {
				continue
			}
			key, err := json.Marshal(expressionKey{Fields: m.value, Expression: expression})
			if err != nil {
				return nil, err
			}
			index[i].value = slices.Concat([]byte("["), key, []byte("]"))
		}
		return index, nil
	})
}

// editIndexes applies change to each index of each table of a bundle's JSON.
func editIndexes(bundle json.RawMessage, change func(index []member) ([]member, error)) (json.RawMessage, error) {
	if !bytes.Contains(bundle, []byte(`"expression"`)) {
		return bundle, nil
	}
	return editAt(bundle, []string{"services", "*", "schema", "types", "*", "indexes"}, func(value json.RawMessage) (json.RawMessage, error) {
		var indexes []json.RawMessage
		if err := json.Unmarshal(value, &indexes); err != nil {
			return nil, err
		}
		for i, index := range indexes {
			members, err := membersOf(index)
			if err != nil {
				return nil, err
			}
			if members, err = change(members); err != nil {
				return nil, err
			}
			if indexes[i], err = objectOf(members); err != nil {
				return nil, err
			}
		}
		return json.Marshal(indexes)
	})
}

// editAt applies change to the value at path in a JSON object, "*" standing
// for each of its members. A value that is no object has none.
func editAt(value json.RawMessage, path []string, change func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error) {
	if len(path) == 0 {
		return change(value)
	}
	if !bytes.HasPrefix(bytes.TrimLeft(value, " \t\r\n"), []byte("{")) {
		return value, nil
	}
	members, err := membersOf(value)
	if err != nil {
		return nil, err
	}
	for i, m := range members {
		if path[0] != "*" && path[0] != m.name {
			continue
		}
		if members[i].value, err = editAt(m.value, path[1:], change); err != nil {
			return nil, err
		}
	}
	return objectOf(members)
}

// member is a member of a JSON object.
type member struct {
	name  string
	value json.RawMessage
}

// membersOf returns the members of a JSON object, in the order it has them.
func membersOf(object json.RawMessage) ([]member, error) {
	decoder := json.NewDecoder(bytes.NewReader(object))
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	var members []member
	for decoder.More() {
		name, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		members = append(members, member{name.(string), value})
	}
	return members, nil
}

// objectOf returns the JSON object of members, in their order.
func objectOf(members []member) (json.RawMessage, error) {
	object := []byte("{")
	for i, m := range members {
		if i > 0 {
			object = append(object, ',')
		}
		name, err := json.Marshal(m.name)
		if err != nil {
			return nil, err
		}
		object = append(append(append(object, name...), ':'), m.value...)
	}
	return append(object, '}'), nil
}
