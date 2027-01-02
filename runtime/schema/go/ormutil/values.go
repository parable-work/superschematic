package ormutil

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// MarshalJSONFieldValue converts a JSON-backed field value into the form pgx
// sends to a JSONB column.
func MarshalJSONFieldValue(value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	if valuer, ok := value.(driver.Valuer); ok {
		val, err := valuer.Value()
		if err != nil {
			return nil, err
		}
		if str, ok := val.(string); ok {
			return []byte(str), nil
		}
		return val, nil
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return payload, nil
}

// MarshalJSONContainerFieldValue is MarshalJSONFieldValue of a list or a map,
// whose column holds no JSON null: one that is nil is stored as empty, the
// JSON of an empty one, as the API sends it.
func MarshalJSONContainerFieldValue(value any, empty string) (any, error) {
	payload, err := MarshalJSONFieldValue(value)
	if raw, ok := payload.([]byte); ok && string(raw) == "null" {
		return []byte(empty), nil
	}
	return payload, err
}

// MarshalArrayOfArraysFieldValue converts an array of arrays (T[][]) into
// the form pgx sends to its JSONB column, which holds no JSON null: a nil
// outer list is written as []. So is a nil inner list, because inner lists
// are never null.
func MarshalArrayOfArraysFieldValue[T any](value [][]T) (any, error) {
	if value == nil {
		return []byte("[]"), nil
	}
	lists := make([][]T, len(value))
	for i, list := range value {
		if list == nil {
			list = []T{}
		}
		lists[i] = list
	}
	return MarshalJSONFieldValue(lists)
}

// UnmarshalJSONFieldValue decodes a JSONB column payload into target.
func UnmarshalJSONFieldValue(raw []byte, target any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, target)
}

// UnmarshalJSONListFieldValue decodes a JSONB column that holds a list
// (depth 1) or a list of lists (depth 2) into target, and refuses a null
// element, as the generated types' UnmarshalJSON does for a list field:
// encoding/json would decode it to the element type's zero value, which no
// reader can tell from a real one. A null inner list of a list of lists is
// not an element; it decodes to a nil list. A payload without a null token
// is decoded once.
func UnmarshalJSONListFieldValue(raw []byte, target any, field string, depth int) error {
	if len(raw) == 0 {
		return nil
	}
	if bytes.Contains(raw, []byte("null")) {
		if err := rejectNullJSONListElement(raw, field, depth); err != nil {
			return err
		}
	}
	return json.Unmarshal(raw, target)
}

// rejectNullJSONListElement returns an error that names the first null element
// of the JSON list raw, of depth 1 or 2, at field[i] or field[i][j]. A value
// that is not a list has no elements; decoding it reports it.
func rejectNullJSONListElement(raw []byte, field string, depth int) error {
	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil {
		return nil
	}
	for i, element := range elements {
		if depth < 2 {
			if isJSONNullToken(element) {
				return fmt.Errorf("%s[%d]: null element", field, i)
			}
			continue
		}
		var inner []json.RawMessage
		if err := json.Unmarshal(element, &inner); err != nil {
			continue
		}
		for j, item := range inner {
			if isJSONNullToken(item) {
				return fmt.Errorf("%s[%d][%d]: null element", field, i, j)
			}
		}
	}
	return nil
}

// isJSONNullToken reports whether a JSON value is the null token.
func isJSONNullToken(value json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(value), []byte("null"))
}

// CopyListElements sets *dst to a native array that was scanned through
// pointer elements into values, and returns an error that names the first
// nil element, a SQL NULL, at field[i]: a list element is never null. A nil
// values, a NULL column, sets *dst to nil.
func CopyListElements[T any](field string, values []*T, dst *[]T) error {
	if values == nil {
		*dst = nil
		return nil
	}
	list := make([]T, len(values))
	for i, value := range values {
		if value == nil {
			return fmt.Errorf("%s[%d]: null element", field, i)
		}
		list[i] = *value
	}
	*dst = list
	return nil
}

// IntervalList converts a list of durations to the time.Durations of an
// INTERVAL[] column, which pgx writes as intervals of whole microseconds,
// sign and all. A nil list stays nil, which pgx writes as NULL.
func IntervalList[T ~int64](durations []T) []time.Duration {
	if durations == nil {
		return nil
	}
	list := make([]time.Duration, len(durations))
	for i, duration := range durations {
		list[i] = time.Duration(duration)
	}
	return list
}

// CopyIntervalElements sets *dst to the durations of an INTERVAL[] column,
// scanned through *time.Duration elements into values, which pgx reads as
// microseconds, a day 24 hours and a month 30 days. It returns an error that
// names the first nil element, a SQL NULL, at field[i]: a list element is
// never null. A nil values, a NULL column, sets *dst to nil.
func CopyIntervalElements[T ~int64](field string, values []*time.Duration, dst *[]T) error {
	if values == nil {
		*dst = nil
		return nil
	}
	list := make([]T, len(values))
	for i, value := range values {
		if value == nil {
			return fmt.Errorf("%s[%d]: null element", field, i)
		}
		list[i] = T(*value)
	}
	*dst = list
	return nil
}

// HistoryDecimal reads a NUMERIC column of a history row, which to_jsonb
// writes as a JSON number in the column's scale, or of a version graph's
// canonical row, which holds the decimal's text, as a Generic.Decimal's
// canonical text (D84): no leading zero before the point, none trailing
// after it, and no sign on zero.
func HistoryDecimal(raw []byte) (string, error) {
	text := strings.TrimSpace(string(raw))
	if strings.HasPrefix(text, `"`) {
		if err := json.Unmarshal(raw, &text); err != nil {
			return "", err
		}
	}
	negative := strings.HasPrefix(text, "-")
	unsigned := strings.TrimPrefix(strings.TrimPrefix(text, "-"), "+")
	whole, fraction, _ := strings.Cut(unsigned, ".")
	if whole == "" || strings.Trim(whole, "0123456789") != "" || strings.Trim(fraction, "0123456789") != "" {
		return "", fmt.Errorf("%s is no decimal", text)
	}
	whole = strings.TrimLeft(whole, "0")
	fraction = strings.TrimRight(fraction, "0")
	if whole == "" {
		whole = "0"
	}
	out := whole
	if fraction != "" {
		out += "." + fraction
	}
	if negative && out != "0" {
		out = "-" + out
	}
	return out, nil
}

// UnmarshalHistoryDecimals reads a NUMERIC[] column of a history row into
// *dst, each element as HistoryDecimal reads one; a null element is
// refused at field[i].
func UnmarshalHistoryDecimals[T ~string](raw []byte, dst *[]T, field string) error {
	var elements []json.RawMessage
	if err := json.Unmarshal(raw, &elements); err != nil {
		return err
	}
	list := make([]T, len(elements))
	for i, element := range elements {
		if string(element) == "null" {
			return fmt.Errorf("%s[%d]: null element", field, i)
		}
		decimal, err := HistoryDecimal(element)
		if err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
		list[i] = T(decimal)
	}
	*dst = list
	return nil
}

// ParseHistoryInterval reads a duration of a row the history decoder reads.
// A version graph's canonical row holds the duration's own text ("1h30m0s",
// "250us"). A history row holds the INTERVAL's text, as to_jsonb writes it
// ("1 mon 2 days 03:04:05", "-00:01:30.25"), which has a space or a colon
// where a duration's text has neither, and which reads as pgx reads an
// interval into a time.Duration: its microseconds, a day 24 hours and a
// month 30 days.
func ParseHistoryInterval(text string) (time.Duration, error) {
	if duration, err := time.ParseDuration(text); err == nil {
		return duration, nil
	}
	var interval pgtype.Interval
	if err := interval.Scan(text); err != nil {
		return 0, err
	}
	const day = 24 * time.Hour
	return time.Duration(interval.Months)*30*day + time.Duration(interval.Days)*day + time.Duration(interval.Microseconds)*time.Microsecond, nil
}

// UnmarshalHistoryInterval decodes an INTERVAL column of a history row,
// which to_jsonb writes as its text, or of a version graph's canonical row
// (ParseHistoryInterval).
func UnmarshalHistoryInterval(raw []byte) (time.Duration, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, err
	}
	return ParseHistoryInterval(text)
}

// UnmarshalHistoryIntervals decodes an INTERVAL[] column of a history row
// into *dst. to_jsonb writes the column as a JSON list of interval texts,
// and a NULL element as null, which the decoder refuses at field[i]; a
// version graph's canonical row holds a list of durations' texts.
func UnmarshalHistoryIntervals[T ~int64](raw []byte, dst *[]T, field string) error {
	var texts []*string
	if err := json.Unmarshal(raw, &texts); err != nil {
		return err
	}
	list := make([]T, len(texts))
	for i, text := range texts {
		if text == nil {
			return fmt.Errorf("%s[%d]: null element", field, i)
		}
		duration, err := ParseHistoryInterval(*text)
		if err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
		list[i] = T(duration)
	}
	*dst = list
	return nil
}

// RefuseNullGenericJSONElements returns an error that names the first null
// element of a Generic.JSON list at field[i]: a nil value, which pgx writes
// and reads as SQL NULL, or the JSON null token. A list element is never
// null, a Generic.JSON element included.
func RefuseNullGenericJSONElements[T ~[]byte](field string, values []T) error {
	for i, value := range values {
		if isNullGenericJSONValue(value) {
			return fmt.Errorf("%s[%d]: null element", field, i)
		}
	}
	return nil
}

// RefuseNullGenericJSONGridElements is RefuseNullGenericJSONElements for a
// list of lists, at field[i][j]. A nil inner list is not an element.
func RefuseNullGenericJSONGridElements[T ~[]byte](field string, rows [][]T) error {
	for i, row := range rows {
		for j, value := range row {
			if isNullGenericJSONValue(value) {
				return fmt.Errorf("%s[%d][%d]: null element", field, i, j)
			}
		}
	}
	return nil
}

// isNullGenericJSONValue reports whether a Generic.JSON value is null: nil,
// or the JSON null token.
func isNullGenericJSONValue[T ~[]byte](value T) bool {
	trimmed := bytes.TrimSpace([]byte(value))
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// UnmarshalGenericJSONFieldValue stores a Generic.JSON column value and keeps
// the JSON null token as a value: raw "null" is a present JSON null, while
// SQL NULL never reaches this helper. target is *T for a required field and
// **T for a nullable one, where T is the scalar's byte-slice type; a
// nullable target gets a fresh T, so JSON null is not collapsed into a nil
// pointer. A T that implements sql.Scanner decodes itself; otherwise the
// compacted JSON text is stored.
func UnmarshalGenericJSONFieldValue(raw []byte, target any) error {
	if len(raw) == 0 {
		return nil
	}
	if scanner, ok := target.(sql.Scanner); ok {
		return scanner.Scan(raw)
	}
	targetValue := reflect.ValueOf(target)
	if targetValue.Kind() != reflect.Pointer || targetValue.IsNil() {
		return fmt.Errorf("unsupported Generic.JSON decode target %T", target)
	}
	elem := targetValue.Elem()
	if elem.Kind() == reflect.Pointer {
		value := reflect.New(elem.Type().Elem())
		if err := UnmarshalGenericJSONFieldValue(raw, value.Interface()); err != nil {
			return err
		}
		elem.Set(value)
		return nil
	}
	if elem.Kind() != reflect.Slice || elem.Type().Elem().Kind() != reflect.Uint8 {
		return fmt.Errorf("unsupported Generic.JSON decode target %T", target)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return fmt.Errorf("decode Generic.JSON: %w", err)
	}
	elem.SetBytes(append([]byte(nil), compact.Bytes()...))
	return nil
}

// DedupeListOp deduplicates add in order and drops any item present in add from
// remove (and deduplicates remove), so add wins and the two slices are disjoint (#814).
func DedupeListOp[T comparable](add, remove []T) ([]T, []T) {
	var dedupAdd []T
	addSet := make(map[T]struct{}, len(add))
	for _, v := range add {
		if _, ok := addSet[v]; ok {
			continue
		}
		addSet[v] = struct{}{}
		dedupAdd = append(dedupAdd, v)
	}
	var effRemove []T
	removeSet := make(map[T]struct{}, len(remove))
	for _, v := range remove {
		if _, inAdd := addSet[v]; inAdd {
			continue
		}
		if _, seen := removeSet[v]; seen {
			continue
		}
		removeSet[v] = struct{}{}
		effRemove = append(effRemove, v)
	}
	return dedupAdd, effRemove
}

// ListOpDelta evaluates a disjoint (dedupAdd, effRemove) delta against current,
// returning the resulting length, number of newly added entries, and whether
// the list changed (#814).
func ListOpDelta[T comparable](current, dedupAdd, effRemove []T) (afterLen, added int, changed bool) {
	removeSet := make(map[T]struct{}, len(effRemove))
	for _, v := range effRemove {
		removeSet[v] = struct{}{}
	}
	keptSet := make(map[T]struct{}, len(current))
	keptLen := 0
	for _, v := range current {
		if _, rm := removeSet[v]; rm {
			changed = true
			continue
		}
		keptSet[v] = struct{}{}
		keptLen++
	}
	for _, v := range dedupAdd {
		if _, exists := keptSet[v]; exists {
			continue
		}
		keptSet[v] = struct{}{}
		added++
		changed = true
	}
	return keptLen + added, added, changed
}
