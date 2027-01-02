package ormutil

import (
	"database/sql/driver"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
)

/*
An upsert's result, an upsert of many rows and an upsert only if changed
(D89), which the TypeScript repositories run alike, statement for
statement. UpsertOneResult and UpsertMany report what each upsert did with
its row: inserted it, updated the row that held its key, or left that row
as it was. UpsertMany writes a batch of rows in one statement, each row
that holds an input's key taking the input's value of each field the
update names, and matches the rows the statement returns to its inputs by
the key's values. With OnlyIfChanged an upsert updates a row only when a
field it sets differs from what the row holds, so a row it leaves as it was
keeps its stamps and fires no trigger; the statement does not return such a
row, and the repository reads it back by its key. A write that may take
more than one statement runs in a transaction of its own when none is open.
*/

// UpsertStatus is what an upsert did with a row.
type UpsertStatus string

const (
	// UpsertInserted is a row the upsert inserted.
	UpsertInserted UpsertStatus = "inserted"
	// UpsertUpdated is the row that held the key, which the upsert updated.
	UpsertUpdated UpsertStatus = "updated"
	// UpsertUnchanged is the row that held the key, which the upsert left
	// as it was: its update set no field, or, with OnlyIfChanged, each field
	// it set already held its value.
	UpsertUnchanged UpsertStatus = "unchanged"
)

// UpsertResult is a row an upsert wrote or found, and what it did with it.
type UpsertResult[T any] struct {
	Row    T
	Status UpsertStatus
}

// UpsertOptions are the options of UpsertOneResult and UpsertMany.
type UpsertOptions struct {
	// OnlyIfChanged updates the row that holds the key only when a field the
	// update sets differs from what the row holds, IS DISTINCT FROM; a row
	// it leaves as it was keeps its updated_at and updated_by, fires no
	// trigger, and is UpsertUnchanged. An encrypted field compares its
	// plaintext. A key over an expression cannot read such a row back, and
	// is refused.
	OnlyIfChanged bool
	// Batch is the most rows one statement of UpsertMany writes: as many as
	// Postgres binds the parameters of when 0, and never more.
	Batch int
}

// UpsertBatch is the rows a statement of UpsertMany writes: batch, or most,
// the rows whose parameters Postgres binds, when batch is 0 or more.
func UpsertBatch(table string, batch, most int) (int, error) {
	if batch < 0 {
		return 0, fmt.Errorf("orm: UpsertMany writes 1 or more %s rows a statement, not %d", table, batch)
	}
	if batch == 0 || batch > most {
		return most, nil
	}
	return batch, nil
}

// UpsertExpressionKey is the error of an upsert on a key over an
// expression that would read rows back or match them to its inputs.
func UpsertExpressionKey(method, table string, on string) error {
	return fmt.Errorf("orm: %s of %s on %s, a unique index over an expression, cannot read back the rows it leaves as they were or match the rows it returns to its inputs by their columns; upsert on another key, or with UpsertOne alone", method, table, on)
}

// UpsertWhere is the WHERE of an upsert's update: the live rows, the
// condition live of a soft-deletable table, and, only if changed, the rows
// whose columns current differ from the values next.
func UpsertWhere(live string, current, next []string, onlyIfChanged bool) string {
	var conditions []string
	if live != "" {
		conditions = append(conditions, live)
	}
	if onlyIfChanged {
		if len(current) == 0 {
			conditions = append(conditions, "FALSE")
		} else {
			conditions = append(conditions, fmt.Sprintf("(%s) IS DISTINCT FROM (%s)", strings.Join(current, ", "), strings.Join(next, ", ")))
		}
	}
	if len(conditions) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(conditions, " AND ")
}

// UpsertKeyPart is a value of a unique key, as UpsertMany matches the rows
// a statement returns to its inputs: unset when the insert leaves its
// column to the database, so it matches no row's.
type UpsertKeyPart struct {
	value any
	set   bool
}

// UpsertKeyValue is value as a key part: nil, a nil pointer and a zero UUID
// are unset, as the insert leaves them, and so is an optional field's zero
// value; any other value is its driver value, a time in UTC to the
// microsecond, as the column holds it.
func UpsertKeyValue(value any, optional bool) UpsertKeyPart {
	v := reflect.ValueOf(value)
	for v.IsValid() && v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return UpsertKeyPart{}
		}
		v = v.Elem()
	}
	if !v.IsValid() || (optional && v.IsZero()) {
		return UpsertKeyPart{}
	}
	if v.IsZero() && v.MethodByName("ToUUID").IsValid() {
		return UpsertKeyPart{}
	}
	out := v.Interface()
	if valuer, ok := out.(driver.Valuer); ok {
		dv, err := valuer.Value()
		if err != nil {
			return UpsertKeyPart{}
		}
		out = dv
	}
	return UpsertKeyPart{value: out, set: true}
}

// UpsertKeyText is the text of a key's parts, or false when one is unset.
func UpsertKeyText(parts ...UpsertKeyPart) (string, bool) {
	texts := make([]string, len(parts))
	for i, part := range parts {
		if !part.set {
			return "", false
		}
		switch v := part.value.(type) {
		case nil:
			texts[i] = "null"
		case time.Time:
			texts[i] = strconv.Quote(v.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano))
		case []byte:
			texts[i] = strconv.Quote(string(v))
		default:
			texts[i] = strconv.Quote(fmt.Sprint(v))
		}
	}
	return strings.Join(texts, ","), true
}

// UpsertMatcher matches the rows an upsert returns to its inputs, by the
// text of each one's key: a row takes the first input left that holds its
// key, and one whose key no input holds, which the database generated,
// the first input left that sets none.
type UpsertMatcher struct {
	waiting map[string][]int
	unkeyed []int
}

// NewUpsertMatcher groups input positions by their key, in input order.
func NewUpsertMatcher(keys []string, set []bool) *UpsertMatcher {
	m := &UpsertMatcher{waiting: map[string][]int{}}
	for i, key := range keys {
		if set[i] {
			m.waiting[key] = append(m.waiting[key], i)
		} else {
			m.unkeyed = append(m.unkeyed, i)
		}
	}
	return m
}

// Take is the input a row whose key is key, set or not, belongs to, or -1.
func (m *UpsertMatcher) Take(key string, set bool) int {
	if set {
		if inputs := m.waiting[key]; len(inputs) > 0 {
			m.waiting[key] = inputs[1:]
			return inputs[0]
		}
	}
	if len(m.unkeyed) > 0 {
		i := m.unkeyed[0]
		m.unkeyed = m.unkeyed[1:]
		return i
	}
	return -1
}

// UpsertHolds reports whether value, a soft-deleted row's deleted_at, is
// set.
func UpsertHolds(value any) bool {
	v := reflect.ValueOf(value)
	return v.IsValid() && !v.IsZero()
}

// UpsertKeyTuples are the tuples of a read of the rows that hold keys, each
// a key's values, its placeholders numbered as the values are bound.
func UpsertKeyTuples(keys [][]any) (tuples []string, values []any) {
	for _, key := range keys {
		placeholders := make([]string, len(key))
		for i, value := range key {
			values = append(values, value)
			placeholders[i] = fmt.Sprintf("$%d", len(values))
		}
		tuples = append(tuples, "("+strings.Join(placeholders, ", ")+")")
	}
	return tuples, values
}

// UpsertCellValues are the values a row of a batch insert binds in the
// columns of a key, its placeholders' values, or false when it leaves one
// to the database.
func UpsertCellValues(row []BatchInsertCell, columns []string) ([]any, bool) {
	values := make([]any, len(columns))
	for i, column := range columns {
		found := false
		for _, cell := range row {
			if cell.Column == column {
				if !cell.Set {
					return nil, false
				}
				values[i], found = cell.Value, true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return values, true
}
