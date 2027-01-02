package sqlite

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	scalars "github.com/parable-work/superscalar/go"
)

// IsNull reports whether raw is absent or JSON null.
func IsNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null"
}

// TimeText is a time as its column holds it: RFC 3339 in UTC, to the
// millisecond, which a column's default writes too.
func TimeText(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// BoolValue is a boolean as its column holds it.
func BoolValue(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// DurationText is a duration in the scalar core's canonical text, as
// the TypeScript and Rust repositories write it.
func DurationText(d time.Duration) string {
	if d == 0 {
		return "0s"
	}
	sign := ""
	rest := uint64(d)
	if d < 0 {
		sign, rest = "-", uint64(-d)
	}
	const second = uint64(time.Second)
	if rest < second {
		switch {
		case rest%uint64(time.Millisecond) == 0:
			return sign + strconv.FormatUint(rest/uint64(time.Millisecond), 10) + "ms"
		case rest%uint64(time.Microsecond) == 0:
			return sign + strconv.FormatUint(rest/uint64(time.Microsecond), 10) + "us"
		}
		return sign + strconv.FormatUint(rest, 10) + "ns"
	}
	return d.String()
}

// ListJSON encodes a non-nil slice as the JSON array text SQLite list
// filters compare with json_each / json_tree.
func ListJSON[T any](values []T) string {
	data, err := json.Marshal(values)
	if err != nil {
		return "[]"
	}
	return string(data)
}

// TimeListJSON encodes a non-nil timestamp slice as a JSON array of
// RFC 3339 UTC strings, matching valueOf on list columns.
func TimeListJSON(times []time.Time) string {
	out := make([]string, len(times))
	for i, t := range times {
		out[i] = t.UTC().Format(time.RFC3339Nano)
	}
	return ListJSON(out)
}

// DurationListJSON encodes a non-nil duration slice as a JSON array of
// canonical duration strings, matching valueOf on list columns.
func DurationListJSON(durations []time.Duration) string {
	out := make([]string, len(durations))
	for i, d := range durations {
		out[i] = DurationText(d)
	}
	return ListJSON(out)
}

// bindScalar binds an ordinary scalar directly when its Go and JSON
// conversions agree. Non-finite numbers, invalid UTF-8, unusual time
// zones and custom encodings still go through encoding/json.
func bindScalar(value any, c *Column) (any, bool) {
	if c.List || c.JSON || c.Numeric || c.Interval || c.Binary || c.RelationKey != "" || c.EnumDefault != "" {
		return nil, false
	}
	switch v := value.(type) {
	case scalars.IdentityUUID:
		if c.UUID {
			return v.ToUUID().String(), true
		}
	case scalars.TemporalDateTime:
		if c.Timestamp && time.Time(v).IsZero() {
			return nil, true
		}
		return bindScalar(time.Time(v), c)
	case time.Time:
		_, offset := v.Zone()
		if c.Timestamp && v.Year() >= 0 && v.Year() <= 9999 && offset%60 == 0 && offset > -86400 && offset < 86400 {
			return TimeText(v), true
		}
	case string:
		if !c.UUID && !c.Timestamp && utf8.ValidString(v) {
			return v, true
		}
	case bool:
		return BoolValue(v), true
	case scalars.GenericInt64:
		return int64(v), true
	case scalars.GenericFloat64:
		return bindScalar(float64(v), c)
	case scalars.GenericBoolean:
		return BoolValue(bool(v)), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			// As in valueOf, a number whose JSON fits int64
			// binds as INTEGER, including negative zero.
			if v == math.Trunc(v) && v >= -0x1p63 && v < 0x1p63 {
				n, err := strconv.ParseInt(strconv.FormatFloat(v, 'f', -1, 64), 10, 64)
				if err == nil {
					return n, true
				}
			}
			return v, true
		}
	}
	return nil, false
}

// CellOf is the value a member's JSON, raw, writes to its column c.
func CellOf(raw json.RawMessage, c *Column) (any, error) {
	if IsNull(raw) {
		if c.JSONNull {
			return "null", nil
		}
		return nil, nil
	}
	switch {
	case c.JSON:
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, err
		}
		if c.Document != nil {
			if err := c.Document(compact.Bytes()); err != nil {
				return nil, err
			}
		}
		return compact.String(), nil
	case c.List:
		var elements []json.RawMessage
		if err := json.Unmarshal(raw, &elements); err != nil {
			return nil, fmt.Errorf("%s is no list", raw)
		}
		out := make([]any, len(elements))
		for i, element := range elements {
			value, err := valueOf(element, c, true)
			if err != nil {
				return nil, fmt.Errorf("element %d: %w", i, err)
			}
			out[i] = value
		}
		data, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		return string(data), nil
	}
	return valueOf(raw, c, false)
}

// valueOf keeps integer precision without a streaming decoder per cell.
// The containing record or list already checked the JSON.
func valueOf(raw json.RawMessage, c *Column, element bool) (any, error) {
	raw = bytes.TrimSpace(raw)
	if IsNull(raw) {
		return nil, nil
	}
	mode := binding{element: element}
	switch raw[0] {
	case '"':
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		return mode.bind(v, c)
	case 't', 'f':
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		return mode.bind(v, c)
	case '{', '[':
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, err
		}
		return compact.String(), nil
	default:
		var v json.Number
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
		return mode.bind(v, c)
	}
}

// Queue timestamps and JSON list elements keep nanoseconds. A table's
// scalar timestamp matches the millisecond precision of its SQL default.
// Queues report the scalar parser's error directly and validate booleans
// and decimals even when given a value of a different type.
type binding struct {
	element bool
	queue   *Queue
}

func (b binding) invalid(value, kind string, err error) (any, error) {
	if b.queue != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%q is no %s: %w", value, kind, err)
}

func (b binding) bind(value any, c *Column) (any, error) {
	if b.queue != nil && c.Boolean {
		if _, ok := value.(bool); !ok {
			return nil, fmt.Errorf("%v is no boolean", value)
		}
	}
	if c.Numeric {
		if b.queue != nil {
			return canonicalDecimal(value, b.queue)
		}
		switch value.(type) {
		case string, json.Number:
			canonical, err := canonicalDecimal(value, nil)
			if err != nil {
				return b.invalid(fmt.Sprint(value), "decimal", err)
			}
			return canonical, nil
		}
	}
	switch v := value.(type) {
	case string:
		switch {
		case c.UUID:
			if b.queue != nil && b.queue.UUIDText != nil {
				return b.queue.UUIDText(v)
			}
			id, err := scalars.ParseUUID(v)
			if err != nil {
				return b.invalid(v, "UUID", err)
			}
			return id.ToUUID().String(), nil
		case c.Timestamp:
			at, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				return b.invalid(v, "timestamp", err)
			}
			if b.element || b.queue != nil {
				return at.UTC().Format(time.RFC3339Nano), nil
			}
			return TimeText(at), nil
		case c.Interval:
			d, err := time.ParseDuration(v)
			if err != nil {
				return b.invalid(v, "duration", err)
			}
			return DurationText(d), nil
		case c.Binary:
			decoded, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return b.invalid(v, "base64 bytes", err)
			}
			if b.element {
				return base64.StdEncoding.EncodeToString(decoded), nil
			}
			return decoded, nil
		}
	case bool:
		if !b.element {
			return BoolValue(v), nil
		}
	case json.Number:
		if !b.element {
			if i, err := v.Int64(); err == nil {
				return i, nil
			}
			return v.Float64()
		}
	}
	return value, nil
}

// canonicalDecimal validates and canonicalizes a decimal value for a
// NUMERIC column on SQLite.
func canonicalDecimal(value any, queue *Queue) (string, error) {
	var raw string
	switch v := value.(type) {
	case string:
		raw = v
	case json.Number:
		raw = v.String()
	case int64:
		raw = strconv.FormatInt(v, 10)
	case float64:
		raw = strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return "", fmt.Errorf("%v is no decimal", value)
	}
	if queue != nil && queue.DecimalText != nil {
		return queue.DecimalText(raw)
	}
	return scalars.ParseGenericDecimal(raw)
}

// MemberOf decodes a native SQLite cell to a row member. A nil result
// denotes SQL NULL, distinct from a column holding JSON "null".
func MemberOf(cell any, c *Column) (json.RawMessage, error) {
	value, err := member(cell, c, nil)
	if err != nil || value == nil {
		return nil, err
	}
	if raw, ok := value.(json.RawMessage); ok {
		return raw, nil
	}
	return json.Marshal(value)
}

func member(cell any, c *Column, queue *Queue) (any, error) {
	if cell == nil {
		return nil, nil
	}
	if c.Binary && !c.List {
		switch v := cell.(type) {
		case []byte:
			return base64.StdEncoding.EncodeToString(v), nil
		case string:
			return v, nil
		}
		return nil, fmt.Errorf("the column holds no bytes: %v", cell)
	}
	if raw, ok := cell.([]byte); ok {
		cell = string(raw)
	}
	switch {
	case c.JSON || c.List:
		text, ok := cell.(string)
		if !ok || !json.Valid([]byte(text)) {
			return nil, fmt.Errorf("the column holds no JSON: %v", cell)
		}
		if queue != nil && c.List && !c.JSON && c.Numeric {
			// A worker can receive JSON numbers as well as decimal text
			// from another queue producer.
			decoder := json.NewDecoder(strings.NewReader(text))
			decoder.UseNumber()
			var elements []any
			if err := decoder.Decode(&elements); err != nil {
				return nil, fmt.Errorf("the column holds no JSON list: %w", err)
			}
			for i, element := range elements {
				if element == nil {
					continue
				}
				canonical, err := canonicalDecimal(element, queue)
				if err != nil {
					return nil, fmt.Errorf("element %d: %w", i, err)
				}
				elements[i] = canonical
			}
			return elements, nil
		}
		return json.RawMessage(text), nil
	case c.Boolean:
		switch v := cell.(type) {
		case int64:
			return v != 0, nil
		case bool:
			return v, nil
		}
		return nil, fmt.Errorf("the column holds no boolean: %v", cell)
	case c.Numeric:
		if queue != nil {
			return canonicalDecimal(cell, queue)
		}
		// Rows let the generated scalar decoder judge malformed values.
		switch v := cell.(type) {
		case int64:
			return strconv.FormatInt(v, 10), nil
		case float64, string:
			if canonical, err := canonicalDecimal(v, nil); err == nil {
				return canonical, nil
			}
			if n, ok := v.(float64); ok {
				return strconv.FormatFloat(n, 'f', -1, 64), nil
			}
			return v, nil
		}
		return nil, fmt.Errorf("the column holds no decimal: %v", cell)
	}
	if at, ok := cell.(time.Time); ok && queue == nil {
		return at.UTC().Format(time.RFC3339Nano), nil
	}
	return cell, nil
}
