package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	"github.com/parable-work/superschematic/ir/canonicaljson"
)

// CanonicalJSON is value as JSON with every object's members sorted and
// numbers and strings written as JavaScript's JSON.stringify writes them:
// one text for one value, whatever order a client wrote it in, and the
// text the TypeScript runtime's canonicalJson and the Rust runtime's
// canonical_json write for it, so a confirmation one runtime minted binds
// the same arguments in another (D93). It is canonicaljson.JS.
func CanonicalJSON(value any) string {
	return canonicaljson.JS(value)
}

// numberText is a decoded number as the profile writes it: an integer
// digit for digit, any other number as JavaScript writes its double.
func numberText(n json.Number) string {
	return canonicaljson.JS(n)
}

// JSNumber is f as JavaScript's Number.prototype.toString writes it; see
// canonicaljson.JSNumber.
func JSNumber(f float64) string {
	return canonicaljson.JSNumber(f)
}

// decodeJSON reads data as a decoder gives it, numbers as json.Number: one
// value and nothing after it.
func decodeJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var out any
	if err := decoder.Decode(&out); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("a JSON value is followed by more")
	}
	return out, nil
}

// marshal is value as JSON without HTML escapes, with no newline after it.
func marshal(value any) []byte {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return []byte("null")
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// compact is data, JSON, without insignificant space; data itself when it
// is not JSON.
func compact(data []byte) []byte {
	var buf bytes.Buffer
	if err := json.Compact(&buf, data); err != nil {
		return data
	}
	return buf.Bytes()
}

// PlainArgs are args with each number read as a float64, as
// encoding/json decodes one into an any: what a tool that reads its
// arguments as a plain decoder gives them takes.
func PlainArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for key, value := range args {
		out[key] = plainNumbers(value)
	}
	return out
}

func plainNumbers(value any) any {
	switch v := value.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return v.String()
		}
		return f
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = plainNumbers(item)
		}
		return out
	case map[string]any:
		return PlainArgs(v)
	}
	return value
}
