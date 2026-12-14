package canonicaljson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
)

// ErrNonFinite is the error [Audit] returns for NaN or an infinity, which
// the audit profile has no text for.
var ErrNonFinite = errors.New("canonical JSON does not allow NaN or Infinity")

// Audit is value in the audit chain's profile, which an entry's stored hash
// is over and the TypeScript, Rust and engine audit writers write too:
// every object's members sorted by their UTF-8 bytes, no space, no HTML
// escaped, U+2028 and U+2029 as they are, and a number as an integer, digit
// for digit, when it is one that fits 64 bits or a whole double of at most
// 2^53, else the shortest digits that read back as its double, never in
// exponent form. value is what a JSON decoder gives, a json.RawMessage, a
// Go integer or float, or anything encoding/json encodes, which is read
// back first.
func Audit(value any) (string, error) {
	norm, err := auditValue(value)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := writeAudit(&buf, norm); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// AuditBytes is [Audit] of the JSON value raw holds.
func AuditBytes(raw []byte) (string, error) {
	return Audit(json.RawMessage(raw))
}

func auditValue(v any) (any, error) {
	switch val := v.(type) {
	case nil, bool, string, json.Number, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return val, nil
	case json.RawMessage:
		if len(val) == 0 {
			return nil, nil
		}
		return decodeNumbers(val)
	case map[string]any, []any:
		return val, nil
	default:
		raw, err := json.Marshal(val)
		if err != nil {
			return nil, err
		}
		return decodeNumbers(raw)
	}
}

func decodeNumbers(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func writeAudit(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		buf.WriteString(strconv.FormatBool(val))
	case string:
		writeAuditString(buf, val)
	case int:
		buf.WriteString(strconv.FormatInt(int64(val), 10))
	case int8:
		buf.WriteString(strconv.FormatInt(int64(val), 10))
	case int16:
		buf.WriteString(strconv.FormatInt(int64(val), 10))
	case int32:
		buf.WriteString(strconv.FormatInt(int64(val), 10))
	case int64:
		buf.WriteString(strconv.FormatInt(val, 10))
	case uint:
		buf.WriteString(strconv.FormatUint(uint64(val), 10))
	case uint8:
		buf.WriteString(strconv.FormatUint(uint64(val), 10))
	case uint16:
		buf.WriteString(strconv.FormatUint(uint64(val), 10))
	case uint32:
		buf.WriteString(strconv.FormatUint(uint64(val), 10))
	case uint64:
		buf.WriteString(strconv.FormatUint(val, 10))
	case float32:
		return writeAuditFloat(buf, float64(val))
	case float64:
		return writeAuditFloat(buf, val)
	case json.Number:
		s := val.String()
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			buf.WriteString(strconv.FormatInt(i, 10))
			return nil
		}
		if u, err := strconv.ParseUint(s, 10, 64); err == nil {
			buf.WriteString(strconv.FormatUint(u, 10))
			return nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			if math.IsInf(f, 0) {
				return ErrNonFinite
			}
			return err
		}
		return writeAuditFloat(buf, f)
	case []any:
		buf.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			norm, err := auditValue(item)
			if err != nil {
				return err
			}
			if err := writeAudit(buf, norm); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		buf.WriteByte('{')
		for i, k := range slices.Sorted(maps.Keys(val)) {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeAuditString(buf, k)
			buf.WriteByte(':')
			norm, err := auditValue(val[k])
			if err != nil {
				return err
			}
			if err := writeAudit(buf, norm); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		norm, err := auditValue(val)
		if err != nil {
			return err
		}
		return writeAudit(buf, norm)
	}
	return nil
}

// AuditNumber is f as the audit profile writes it: an integer when f is a
// whole number of at most 2^53, else its shortest digits in fixed notation.
func AuditNumber(f float64) (string, error) {
	var buf bytes.Buffer
	if err := writeAuditFloat(&buf, f); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func writeAuditFloat(buf *bytes.Buffer, f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return ErrNonFinite
	}
	if f == 0 {
		buf.WriteByte('0')
		return nil
	}
	if math.Trunc(f) == f && math.Abs(f) <= 9_007_199_254_740_991 {
		buf.WriteString(strconv.FormatInt(int64(f), 10))
		return nil
	}
	buf.WriteString(strconv.FormatFloat(f, 'f', -1, 64))
	return nil
}

func writeAuditString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, r)
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}
