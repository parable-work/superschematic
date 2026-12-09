package codegen

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// CanonicalJSON encodes value as the JSON a digest is taken of: every
// object's keys sorted, two spaces of indentation, no HTML escapes, numbers
// as they were written and one trailing newline. value is a Go value, or
// JSON as a json.RawMessage or a []byte. The same value gives the same
// bytes on every machine and in every run.
func CanonicalJSON(value any) ([]byte, error) {
	var encoded []byte
	switch typed := value.(type) {
	case json.RawMessage:
		encoded = typed
	case []byte:
		encoded = typed
	default:
		var err error
		if encoded, err = json.Marshal(value); err != nil {
			return nil, err
		}
	}
	// A struct's keys come in field order and a raw document's as written;
	// decoded to maps, the encoder sorts them.
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("canonical JSON: %w", err)
	}
	if decoder.More() {
		return nil, fmt.Errorf("canonical JSON: more than one value")
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(decoded); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
