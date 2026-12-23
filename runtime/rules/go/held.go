package rules

import (
	"fmt"
	"reflect"
	"strings"
)

// The writes of a change set held to their rows' versions, a delete's, a
// restore's and a purge's (#1360): rows written alike share a statement, so
// a delete that takes a thousand rows along is a few statements and not a
// thousand.

// heldValues is the most values such a statement binds: D1's hundred less
// two for what a tenant's store adds to it. No Go store is D1's, and the
// statements are the TypeScript adapter's, one text for each.
const heldValues = 98

// heldSet is one column a held write sets: to value, or to the SQL
// expression sql when it is not "".
type heldSet struct {
	column string
	value  any
	sql    string
}

// heldRow is a row a held write names: its key as its column binds it, and
// the version the change set expects it at.
type heldRow struct {
	key     any
	version int64
}

// heldWrite is a write of rows of one table held to their versions and to
// being live, or with deleted soft-deleted: a delete for good when sets is
// nil.
type heldWrite struct {
	table   *Table
	sets    []heldSet
	deleted bool
	rows    []heldRow
}

// alike reports whether two held writes write their rows alike, so one
// statement may write both's.
func (w *heldWrite) alike(other *heldWrite) bool {
	return w.table == other.table && w.deleted == other.deleted && (w.sets == nil) == (other.sets == nil) && reflect.DeepEqual(w.sets, other.sets)
}

// statements are the statements of a held write, each expected to change
// every row it names. A delete for good on SQLite is one statement a row:
// SQLite applies a foreign key's action as it deletes each row, in an order
// of its own, so a statement that deletes a row and the row above it is
// refused by RESTRICT and miscounted under CASCADE, where the change set's
// order, deepest first, meets neither.
func (w *heldWrite) statements(dialect Dialect) ([]Statement, error) {
	state := live(w.table)
	if w.deleted {
		var err error
		if state, err = softDeleted(w.table); err != nil {
			return nil, err
		}
	}
	bound := 0
	for _, set := range w.sets {
		if set.sql == "" {
			bound++
		}
	}
	each := 2
	if w.table.Version == "" {
		each = 1
	}
	chunk := max(1, (heldValues-bound)/each)
	if w.sets == nil && dialect == DialectSQLite {
		chunk = 1
	}
	var out []Statement
	for at := 0; at < len(w.rows); at += chunk {
		rows := w.rows[at:min(at+chunk, len(w.rows))]
		var values []any
		bind := func(value any) string {
			values = append(values, value)
			return placeholder(dialect, len(values))
		}
		sets := make([]string, len(w.sets))
		for i, set := range w.sets {
			if set.sql != "" {
				sets[i] = quote(set.column) + " = " + set.sql
			} else {
				sets[i] = quote(set.column) + " = " + bind(set.value)
			}
		}
		held := make([]string, len(rows))
		for i, row := range rows {
			held[i] = quote(w.table.Key.Column) + " = " + bind(row.key)
			if w.table.Version != "" {
				held[i] += " AND " + quote(w.table.Version) + " = " + bind(row.version)
			}
		}
		where := held[0]
		if len(held) > 1 {
			where = "((" + strings.Join(held, ") OR (") + "))"
		}
		text := fmt.Sprintf("DELETE FROM %s WHERE %s%s", quote(w.table.Table), where, state)
		if w.sets != nil {
			text = fmt.Sprintf("UPDATE %s SET %s WHERE %s%s", quote(w.table.Table), strings.Join(sets, ", "), where, state)
		}
		out = append(out, Statement{Text: text, Values: values, Expect: int64(len(rows))})
	}
	return out, nil
}

// heldSets are the sets of a held write with the version and the fences
// they move, as an update's.
func heldSets(table *Table, sets []heldSet) []heldSet {
	assigned := make(map[string]bool, len(sets))
	for _, set := range sets {
		assigned[set.column] = true
	}
	out := append(make([]heldSet, 0, len(sets)+1+len(table.Fences)), sets...)
	if table.Version != "" {
		out = append(out, heldSet{column: table.Version, sql: quote(table.Version) + " + 1"})
	}
	for _, column := range fencesMoved(table.Fences, assigned, len(out) > 0) {
		out = append(out, heldSet{column: column, sql: quote(column) + " + 1"})
	}
	return out
}

// assignedSets are assignments as a held write's sets.
func assignedSets(assigned []assignment) []heldSet {
	out := make([]heldSet, len(assigned))
	for i, a := range assigned {
		out[i] = heldSet{column: a.column, value: a.value}
	}
	return out
}

// deletesAmong are deletes of every row of a table whose column holds one of
// keys, and each column of also its value, in statements of at most
// heldValues values, held to no count.
func deletesAmong(dialect Dialect, table, column string, keys []any, also ...assignment) []Statement {
	chunk := heldValues - len(also)
	var out []Statement
	for at := 0; at < len(keys); at += chunk {
		values := append([]any(nil), keys[at:min(at+chunk, len(keys))]...)
		among := "= " + placeholder(dialect, 1)
		if len(values) > 1 {
			each := make([]string, len(values))
			for i := range values {
				each[i] = placeholder(dialect, i+1)
			}
			among = "IN (" + strings.Join(each, ", ") + ")"
		}
		more := ""
		for _, a := range also {
			values = append(values, a.value)
			more += " AND " + quote(a.column) + " = " + placeholder(dialect, len(values))
		}
		out = append(out, Statement{
			Text:   fmt.Sprintf("DELETE FROM %s WHERE %s %s%s", quote(table), quote(column), among, more),
			Values: values,
			Expect: AnyRows,
		})
	}
	return out
}

// softDeleted is the condition a statement or a read adds for a soft-deleted
// row (#1360): the row's deletedAt is set. A table with no soft delete holds
// none.
func softDeleted(table *Table) (string, error) {
	if table.Live == nil {
		return "", Internal("%s has no soft delete in the behaviors' layout, and a change set writes a deleted row of it", table.Type)
	}
	return fmt.Sprintf(" AND %s IS NOT NULL", quote(table.Live.Column)), nil
}
