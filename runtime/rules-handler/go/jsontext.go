package ruleshandler

// JSON text a host passes through as it is. A store keeps a row's fields
// as JSON text, and the handler reads them with the engine's JSON features
// (a number keeps its text, an object its members' order), so a store's
// answer carries the column's text into the handler unparsed, and a value
// wider than a double, or a member named like an integer, reaches it as
// the store holds it. encoding/json's own encoder escapes <, > and & in
// strings, which the handler's serde_json does not, so encode leaves them
// as they are: a column this host writes holds the text the others would.

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// encode is a value's JSON text, with no HTML escaping.
func encode(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, fmt.Errorf("rules-handler: encode: %w", err)
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// quote is a string's JSON text.
func quote(text string) string {
	out, err := encode(text)
	if err != nil {
		// A string always encodes.
		panic(err)
	}
	return string(out)
}

// orNull is a value's text, or null for none.
func orNull(value json.RawMessage) string {
	if len(value) == 0 {
		return "null"
	}
	return string(value)
}

// member is one member of a JSON object, its value's text as it was.
type member struct {
	name  string
	value json.RawMessage
}

// members reads a JSON object's members in their order, each value's text
// as it is.
func members(text []byte) ([]member, error) {
	decoder := json.NewDecoder(bytes.NewReader(text))
	open, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if open != json.Delim('{') {
		return nil, fmt.Errorf("not a JSON object: %s", text)
	}
	var out []member
	for decoder.More() {
		name, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		out = append(out, member{name: name.(string), value: value})
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	return out, nil
}

// object is the text of a JSON object of members, in their order.
func object(members []member) string {
	var buffer bytes.Buffer
	buffer.WriteByte('{')
	for n, entry := range members {
		if n > 0 {
			buffer.WriteByte(',')
		}
		buffer.WriteString(quote(entry.name))
		buffer.WriteByte(':')
		_ = json.Compact(&buffer, entry.value)
	}
	buffer.WriteByte('}')
	return buffer.String()
}

// isNull says whether a value's text is null.
func isNull(value json.RawMessage) bool {
	return string(bytes.TrimSpace(value)) == "null"
}

// withoutNulls is an object's members with each null one left out.
func withoutNulls(in []member) []member {
	out := in[:0:0]
	for _, entry := range in {
		if !isNull(entry.value) {
			out = append(out, entry)
		}
	}
	return out
}

// merged is held with values set on it, a null clearing one: a new member
// goes last, a set one keeps its place.
func merged(held, values []member) []member {
	out := append([]member(nil), held...)
	for _, entry := range values {
		at := -1
		for n, known := range out {
			if known.name == entry.name {
				at = n
				break
			}
		}
		switch {
		case isNull(entry.value) && at >= 0:
			out = append(out[:at], out[at+1:]...)
		case isNull(entry.value):
		case at >= 0:
			out[at].value = entry.value
		default:
			out = append(out, entry)
		}
	}
	return out
}
