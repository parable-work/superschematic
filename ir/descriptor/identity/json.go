package identity

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// JSON is the descriptor as written to identity/<schema>.json and into the
// types' constants: two-space indented, with a trailing newline. A
// backtick, which a login pattern can hold, is written as its escape, so
// the document sits in the Go types' raw string as it is.
func (d Descriptor) JSON() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d); err != nil {
		return nil, fmt.Errorf("identitydesc: encode the descriptor: %w", err)
	}
	return bytes.ReplaceAll(buf.Bytes(), []byte("`"), []byte(backtickEscape)), nil
}

// backtickEscape is a backtick as a JSON string holds it escaped.
const backtickEscape = `\u` + "0060"
