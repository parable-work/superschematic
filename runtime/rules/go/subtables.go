package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// A use's sub-tables (D103): the rows a behavior keeps per row of the
// table its use runs on, each in a child table of the row the layout names
// (Use.Tables), keyed within its row by the declared key. The core reads a
// row's rows of one of them (ReadKindSubRows) and its change set writes
// them; nothing else of the adapter's does, and the generated repositories
// have no write path for them. Every command that writes a sub-table row
// writes its row, fenced on its version, so a sub-table row write needs no
// fence of its own: it is held to change exactly one row, which only a raw
// SQL write of the sub-table, moving no version, can keep it from.

// subTable is the sub-table of a use the layout names, or the internal
// refusal naming what the layout lacks.
func subTable(layout *Layout, typeName, useID, name string) (*Table, *SubTable, error) {
	table, err := layout.table(typeName)
	if err != nil {
		return nil, nil, err
	}
	_, sub, err := subTableOf(table, useID, name)
	if err != nil {
		return nil, nil, err
	}
	return table, sub, nil
}

// ReadSubRows reads the rows of one sub-table of one use on a row, as the
// core reads them: each by its key, in key order, its values by the
// declared field's name, a NULL column absent. A row with none, or a type
// the layout lacks, reads none.
func ReadSubRows(ctx context.Context, host Host, typeName, key, useID, table string) ([]SubRow, error) {
	if err := host.check(); err != nil {
		return nil, err
	}
	row, err := host.Layout.table(typeName)
	if err != nil {
		return nil, err
	}
	return readSubRows(ctx, host.Store, row, key, useID, table)
}

// readSubRows is the rows of a sub-table of a use on the row of table by
// key, ordered by the key's code points.
func readSubRows(ctx context.Context, store Store, table *Table, key, useID, name string) ([]SubRow, error) {
	rows, _, err := readSubRowsRaw(ctx, store, table, ReadRequest{Kind: ReadKindSubRows, Type: table.Type, Key: key, UseID: useID, Table: name})
	return rows, err
}

// countStatement is the statement of a count read (#587): how many of a
// use's sub-table rows of one row meet a condition, and its values, the
// row's key first. A test of the condition the adapter cannot map refuses
// the read as internal (countClauses).
func countStatement(dialect Dialect, table *Table, key, useID, name string, where Condition) (string, []any, error) {
	_, sub, err := subTableOf(table, useID, name)
	if err != nil {
		return "", nil, err
	}
	bound, err := keyValue(table, key)
	if err != nil {
		return "", nil, err
	}
	clauses, binds, err := countClauses(dialect, table, sub, where, 2)
	if err != nil {
		return "", nil, err
	}
	text := fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE %s = %s%s", quote(sub.Table), quote(sub.Row), placeholder(dialect, 1), andClauses(clauses))
	return text, append([]any{bound}, binds...), nil
}

// countSubRows is how many of a use's sub-table rows of one row meet a
// condition (#587).
func countSubRows(ctx context.Context, store Store, table *Table, key, useID, name string, where Condition) (uint64, error) {
	text, values, err := countStatement(store.Dialect(), table, key, useID, name, where)
	if err != nil {
		return 0, err
	}
	rows, err := store.Query(ctx, text, values...)
	if err != nil {
		return 0, err
	}
	if len(rows) != 1 || len(rows[0]) != 1 {
		return 0, Internal("a count of %s's sub-table %s read no count", table.Type, name)
	}
	count, err := int64Of(rows[0][0])
	if err != nil || count < 0 {
		return 0, Internal("a count of %s's sub-table %s read %v, which is no count", table.Type, name, rows[0][0])
	}
	return uint64(count), nil
}

// subKeyOrder is a sub-table's key as an SQL expression ordered by code
// point, as the core's BTreeMap keeps its keys; SQLite's default collation
// is already binary.
func subKeyOrder(dialect Dialect, sub *SubTable) string {
	name := quote(sub.Key.Column.Column)
	if dialect == DialectPostgres {
		return name + ` COLLATE "C"`
	}
	return name
}

// pageClauses is the clauses that keep a sub-table read's rows to its
// condition's (#588) and to those past its After (#1360), their
// placeholders numbered from first, their binds in order, and its limit, 0
// for none. A test of the condition the adapter cannot map answers more
// rows for the core to apply it to, and a limit over those could leave out
// a row that meets it, so such a page has no limit: the core cuts it.
func pageClauses(dialect Dialect, table *Table, sub *SubTable, read ReadRequest, first int) ([]string, []any, int, error) {
	if read.Limit < 0 {
		return nil, nil, 0, Internal("a read of %s's sub-table %s asks for %d rows", table.Type, sub.Name, read.Limit)
	}
	clauses, binds, whole, err := conditionClauses(dialect, table, sub, read.Where, first)
	if err != nil {
		return nil, nil, 0, err
	}
	if read.After != "" {
		past := ">"
		if read.Descending {
			past = "<"
		}
		binds = append(binds, read.After)
		clauses = append(clauses, fmt.Sprintf("%s %s %s", subKeyOrder(dialect, sub), past, placeholder(dialect, first+len(binds)-1)))
	}
	if !whole {
		return clauses, binds, 0, nil
	}
	return clauses, binds, read.Limit, nil
}

// readSubRowsRaw is the rows a sub-table read asks for: those that meet its
// condition, when it has one (#588), one page of them when it asks for one
// (#1360), with each row's cells as the store gave them. A field the read
// is without is not selected, and its cell is nil; one the layout's
// sub-table does not hold is the adapter's own failure. The key is always
// read.
func readSubRowsRaw(ctx context.Context, store Store, table *Table, read ReadRequest) ([]SubRow, []rawSubRow, error) {
	_, sub, err := subTableOf(table, read.UseID, read.Table)
	if err != nil {
		return nil, nil, err
	}
	dialect := store.Dialect()
	for _, name := range read.Without {
		if name != sub.Key.Name && !slices.ContainsFunc(sub.Fields, func(field OwnedField) bool { return field.Name == name }) {
			return nil, nil, Internal("%s's sub-table %s has no field %s in the behaviors' layout", table.Type, sub.Name, name)
		}
	}
	selected := []string{quote(sub.Key.Column.Column)}
	// at is the index in sub.Fields of each selected column past the key.
	var at []int
	for i, field := range sub.Fields {
		if slices.Contains(read.Without, field.Name) {
			continue
		}
		selected = append(selected, quote(field.Column.Column))
		at = append(at, i)
	}
	bound, err := keyValue(table, read.Key)
	if err != nil {
		return nil, nil, err
	}
	clauses, binds, limit, err := pageClauses(dialect, table, sub, read, 2)
	if err != nil {
		return nil, nil, err
	}
	order := subKeyOrder(dialect, sub)
	if read.Descending {
		order += " DESC"
	}
	if limit > 0 {
		order += fmt.Sprintf(" LIMIT %d", limit)
	}
	rows, err := store.Query(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE %s = %s%s ORDER BY %s", strings.Join(selected, ", "), quote(sub.Table), quote(sub.Row), placeholder(dialect, 1), andClauses(clauses), order), append([]any{bound}, binds...)...)
	if err != nil {
		return nil, nil, err
	}
	out := make([]SubRow, 0, len(rows))
	raw := make([]rawSubRow, 0, len(rows))
	for _, values := range rows {
		if len(values) != len(selected) {
			return nil, nil, Internal("a read of %s selected %d columns and the store gave %d", sub.Table, len(selected), len(values))
		}
		if values[0] == nil {
			return nil, nil, Internal("a row of %s has no key", sub.Table)
		}
		row := SubRow{Key: textOf(values[0]), Values: map[string]json.RawMessage{}}
		fields := make([]any, len(sub.Fields))
		for n, i := range at {
			field := sub.Fields[i]
			fields[i] = values[n+1]
			value, present, err := fromColumn(values[n+1], field.Column, table)
			if err != nil {
				return nil, nil, err
			}
			if present {
				row.Values[field.Name] = value
			}
		}
		out = append(out, row)
		raw = append(raw, rawSubRow{key: values[0], fields: fields})
	}
	return out, raw, nil
}

// subRowStatement is the statement of one sub-table row write: an insert
// of its row, key and values (a row its key already holds left as it is),
// an update of the values it sets, or a delete, each held to change one
// row; nil for an update that sets nothing. A value of a field the layout's
// sub-table does not hold (the key's among them), or a kind of change the
// adapter does not know, refuses the command as internal.
func subRowStatement(layout *Layout, dialect Dialect, write SubRowWrite) (*Statement, error) {
	if write.Row.Key == nil {
		return nil, Internal("a write of %s's %s.%s reached the adapter without its row's key", write.Row.Type, write.UseID, write.Table)
	}
	table, sub, err := subTable(layout, write.Row.Type, write.UseID, write.Table)
	if err != nil {
		return nil, err
	}
	rowKey, err := keyValue(table, *write.Row.Key)
	if err != nil {
		return nil, err
	}
	values := []any{rowKey, write.Key}
	bind := func(value any) string {
		values = append(values, value)
		return placeholder(dialect, len(values))
	}
	where := fmt.Sprintf("%s = %s AND %s = %s", quote(sub.Row), placeholder(dialect, 1), quote(sub.Key.Column.Column), placeholder(dialect, 2))

	// assigned is the change's values by the layout's field order.
	assigned := func() ([]assignment, error) {
		known := map[string]bool{}
		for _, field := range sub.Fields {
			known[field.Name] = true
		}
		for name := range write.Change.Values {
			if !known[name] {
				return nil, Internal("sub-table %s has no field %s", sub.Table, name)
			}
		}
		var out []assignment
		for _, field := range sub.Fields {
			raw, ok := write.Change.Values[field.Name]
			if !ok {
				continue
			}
			value, err := toColumn(raw, field.Column, table, dialect)
			if err != nil {
				return nil, err
			}
			out = append(out, assignment{field.Column.Column, value})
		}
		return out, nil
	}

	switch write.Change.Kind {
	case SubRowInsert:
		set, err := assigned()
		if err != nil {
			return nil, err
		}
		columns := []string{quote(sub.Row), quote(sub.Key.Column.Column)}
		placeholders := []string{placeholder(dialect, 1), placeholder(dialect, 2)}
		for _, a := range set {
			columns = append(columns, quote(a.column))
			placeholders = append(placeholders, bind(a.value))
		}
		return &Statement{
			Text: fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s) ON CONFLICT (%s, %s) DO NOTHING",
				quote(sub.Table), strings.Join(columns, ", "), strings.Join(placeholders, ", "), quote(sub.Row), quote(sub.Key.Column.Column)),
			Values: values,
			Expect: 1,
		}, nil
	case SubRowUpdate:
		set, err := assigned()
		if err != nil {
			return nil, err
		}
		if len(set) == 0 {
			return nil, nil
		}
		sets := make([]string, len(set))
		for i, a := range set {
			sets[i] = quote(a.column) + " = " + bind(a.value)
		}
		return &Statement{
			Text:   fmt.Sprintf("UPDATE %s SET %s WHERE %s", quote(sub.Table), strings.Join(sets, ", "), where),
			Values: values,
			Expect: 1,
		}, nil
	case SubRowDelete:
		return &Statement{
			Text:   fmt.Sprintf("DELETE FROM %s WHERE %s", quote(sub.Table), where),
			Values: values,
			Expect: 1,
		}, nil
	}
	raw := write.Change.Raw
	if len(raw) == 0 {
		raw = json.RawMessage(jsonText(write.Change))
	}
	return nil, Internal("the adapter takes no sub-table row change of this kind: %s", compactText(raw))
}
