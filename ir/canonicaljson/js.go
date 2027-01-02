// Package canonicaljson writes a JSON value as one text, whatever order its
// object members came in, in the profiles the runtimes hash and bind:
//
//   - [JS], the ECMAScript profile: what JavaScript's JSON.stringify writes
//     for the value with its members sorted by UTF-16 code units. MCP
//     confirmations, approval parameter hashes, deploy pins and
//     subscription result hashes use it, in TypeScript (canonicaljson.ts)
//     and Rust (mcp::canonical_json) alike.
//   - [Field], the typed encrypted field profile: UTF-8 byte order for
//     object members, raw line and paragraph separators in strings, and
//     ECMAScript double formatting. See runtime/schema/testdata/fieldcrypt_parity.json.
//   - [Audit], the audit chain's profile: members sorted by UTF-8 bytes and
//     numbers never in exponent form. An audit entry's stored hash is over
//     it, so it does not change.
//
// The IR's own form, which sealed plan hashes are over, is
// ir.CanonicalJSON: encoding/json's text with numbers as written. It does
// not change either.
//
// Every runtime holds itself to the same cases: testdata/audit_vectors.json
// for the audit profile, and for the ECMAScript profile
// runtime/http/rust/tests/testdata/mcp/confirm_vectors.json, which the
// TypeScript runtime writes, and the paramsHash cases of
// runtime/http/testdata/agents_parity.json.
package canonicaljson

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// JS is value in the ECMAScript profile: every object's members sorted by
// their UTF-16 code units, as JavaScript's sort orders them, no space, and
// strings and numbers as JSON.stringify writes them. An integer is written
// digit for digit, which is JavaScript's text up to 2^53 and past it keeps
// two integers JavaScript would round together apart, as the Rust runtime
// does; any other number is written as JavaScript writes the double it
// reads as, and a number past the double range as null. value is what a
// JSON decoder gives (maps, slices, strings, bools, nil, float64 or
// json.Number), or anything encoding/json encodes, which is read back
// first; a value encoding/json cannot encode is null.
func JS(value any) string {
	text, _ := JSChecked(value)
	return text
}

// JSChecked is [JS], and the error encoding/json gives for a part of value
// it cannot encode, which [JS] writes as null.
func JSChecked(value any) (string, error) {
	w := jsWriter{}
	w.write(w.plain(value))
	return w.buf.String(), w.err
}

// Field returns the text sealed in typed encrypted fields and used for
// their blind indexes. Like [JS] it writes exact integers and ECMAScript
// doubles, but sorts keys by UTF-8 bytes. Always marshal first to respect
// custom encoders and reject unsupported values (including non-finite floats).
func Field(value any) (string, error) {
	w := jsWriter{field: true}
	w.write(w.marshal(value))
	if w.err != nil {
		return "", w.err
	}
	return w.buf.String(), nil
}

// jsWriter writes the profile's text into buf, keeping the first error
// encoding/json gave.
type jsWriter struct {
	buf   bytes.Buffer
	err   error
	field bool
}

// plain is value as a decoder gives it: itself when it is one, else its
// JSON read back with its numbers as written.
func (w *jsWriter) plain(value any) any {
	switch value.(type) {
	case nil, bool, string, float64, json.Number, map[string]any, []any:
		return value
	}
	return w.marshal(value)
}

func (w *jsWriter) marshal(value any) any {
	data, err := json.Marshal(value)
	if err == nil {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		var out any
		if err = decoder.Decode(&out); err == nil {
			return out
		}
	}
	if w.err == nil {
		w.err = err
	}
	return nil
}

func (w *jsWriter) write(value any) {
	buf := &w.buf
	switch v := value.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		buf.WriteString(strconv.FormatBool(v))
	case string:
		writeJSString(buf, v)
	case float64:
		buf.WriteString(JSNumber(v))
	case json.Number:
		text := v.String()
		if w.field && !strings.ContainsAny(text, ".eE") && text != "-0" {
			// Preserve even integer literals beyond the 64-bit range.
			buf.WriteString(text)
		} else {
			number := numberText(text)
			if w.field && number == "null" {
				// Keep out-of-range decimal literals distinct from JSON null.
				number = text
			}
			buf.WriteString(number)
		}
	case []any:
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			w.write(w.plain(item))
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		if w.field {
			slices.Sort(keys)
		} else {
			slices.SortFunc(keys, compareUTF16)
		}
		buf.WriteByte('{')
		for i, key := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSString(buf, key)
			buf.WriteByte(':')
			w.write(w.plain(v[key]))
		}
		buf.WriteByte('}')
	}
}

// compareUTF16 orders a and b by their UTF-16 code units, as JavaScript
// compares strings: a character past the basic plane sorts before U+E000.
func compareUTF16(a, b string) int {
	return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
}

// numberText is a JSON number's text in the profile: an integer that fits
// 64 bits digit for digit, any other the double it reads as, and null past
// the double range, which JSON.parse reads as Infinity.
func numberText(text string) string {
	if !strings.ContainsAny(text, ".eE") {
		if i, err := strconv.ParseInt(text, 10, 64); err == nil {
			return strconv.FormatInt(i, 10)
		}
		if u, err := strconv.ParseUint(text, 10, 64); err == nil {
			return strconv.FormatUint(u, 10)
		}
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil && !math.IsInf(f, 0) {
		return text
	}
	return JSNumber(f)
}

// JSNumber is f as JavaScript's Number.prototype.toString writes it
// (ECMAScript's Number::toString): the shortest digits that read back as
// f, in fixed notation from 1e-7 up to 1e21 and in exponent notation
// outside it, 0 for negative zero, and null, as JSON.stringify writes it,
// for NaN and the infinities.
func JSNumber(f float64) string {
	switch {
	case math.IsNaN(f) || math.IsInf(f, 0):
		return "null"
	case f == 0:
		return "0"
	case f < 0:
		return "-" + JSNumber(-f)
	}
	mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(f, 'e', -1, 64), "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	e, _ := strconv.Atoi(exponent)
	k, n := len(digits), e+1
	switch {
	case k <= n && n <= 21:
		return digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		return "0." + strings.Repeat("0", -n) + digits
	}
	sign := "+"
	if n-1 < 0 {
		sign = "-"
	}
	power := strconv.Itoa(max(n-1, 1-n))
	if k == 1 {
		return digits + "e" + sign + power
	}
	return digits[:1] + "." + digits[1:] + "e" + sign + power
}

// writeJSString writes s as JSON.stringify writes a string: a quote, a
// backslash and the control characters escaped, the seven with short forms
// by them, and every other character as it is.
func writeJSString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '"':
			buf.WriteString(`\"`)
		case r == '\\':
			buf.WriteString(`\\`)
		case r == '\b':
			buf.WriteString(`\b`)
		case r == '\f':
			buf.WriteString(`\f`)
		case r == '\n':
			buf.WriteString(`\n`)
		case r == '\r':
			buf.WriteString(`\r`)
		case r == '\t':
			buf.WriteString(`\t`)
		case r < 0x20:
			fmt.Fprintf(buf, `\u%04x`, r)
		default:
			buf.WriteString(s[i : i+size])
		}
		i += size
	}
	buf.WriteByte('"')
}
