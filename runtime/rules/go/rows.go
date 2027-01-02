package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// A read across a table (D104, ReadKindRows): one page of the live rows of a
// type, which a rule over a table's rows reads to the end (Pool's pick).
// Each own field the request's Equal names is held to its value by an
// equality the adapter binds as it binds a command's own value of the field,
// or IS NULL for a null: equality over own columns is all the adapter learns
// of the rule, and what a behavior keeps, prefers or orders by stays the
// core's. Each row of the page comes with its rows of each sub-table the
// request's Tables names, read by one query per sub-table for the whole
// page, so a contract between behaviors (Capacity) is answered over the rows
// read with no read per row.
//
// A read across a table as the command's caller (ReadKindRowsAsCaller,
// #1260) is the same page of the rows that caller may read: the conditions
// of Host.RowsFilter, or of Host.ReadFilter when it has none, are in the
// statement, before its limit, and in the page's check under a lock.

// rowsConditions are the conditions a read across a table keeps its rows
// by, each bound with bind, which appends to values: request.Equal's, a
// soft-deletable table's live rows, the key after request.After when it is
// set, and for a read as the caller the host's filter's (callerConditions).
// none is true when no row can hold a value Equal names.
func rowsConditions(ctx context.Context, host Host, table *Table, request ReadRequest, values *[]any) (conditions []string, none bool, err error) {
	dialect := host.Store.Dialect()
	bind := func(value any) string {
		*values = append(*values, value)
		return placeholder(dialect, len(*values))
	}
	conditions, none, err = equalConditions(table, request.Equal, dialect, bind)
	if err != nil || none {
		return nil, none, err
	}
	if table.Live != nil {
		conditions = append(conditions, quote(table.Live.Column)+" IS NULL")
	}
	if request.After != "" {
		after, err := keyValue(table, request.After)
		if err != nil {
			return nil, false, err
		}
		conditions = append(conditions, quote(table.Key.Column)+" > "+bind(after))
	}
	request.AsCaller = request.Kind == ReadKindRowsAsCaller
	kept, err := callerConditions(ctx, host, request, values)
	if err != nil {
		return nil, false, err
	}
	for _, condition := range kept {
		conditions = append(conditions, "("+condition+")")
	}
	return conditions, false, nil
}

// readRows is one page of the live rows of table each own field
// request.Equal names holds the value of, in the key column's order, at
// most request.Limit, after the key request.After when it is set: each row
// as a row read gives it, with its key as the key column reads, with the
// rows of each sub-table request.Tables names, and whether more follow. A
// value of a UUID field that is no UUID, which no column of it can hold,
// matches no row. A field that is no own column of the table, or a use or
// sub-table the layout does not give it, refuses the command as internal.
func readRows(ctx context.Context, host Host, table *Table, request ReadRequest) (*LinkedRows, map[rawSubRowKey][]rawSubRow, error) {
	store := host.Store
	if request.Limit < 0 {
		return nil, nil, Internal("a read of %s's rows asks for %d rows", table.Type, request.Limit)
	}
	subs := make([]*SubTable, len(request.Tables))
	for i, ref := range request.Tables {
		_, sub, err := subTableOf(table, ref.UseID, ref.Table)
		if err != nil {
			return nil, nil, err
		}
		subs[i] = sub
	}
	var values []any
	conditions, none, err := rowsConditions(ctx, host, table, request, &values)
	if err != nil {
		return nil, nil, err
	}
	if none {
		return &LinkedRows{Rows: []KeyedRow{}}, nil, nil
	}
	where := ""
	if len(conditions) > 0 {
		where = " WHERE " + strings.Join(conditions, " AND ")
	}
	limit := request.Limit
	selected := append([]string{quote(table.Key.Column) + " AS k"}, rowSelect(table)...)
	rows, err := store.Query(ctx, fmt.Sprintf("SELECT %s FROM %s%s ORDER BY %s LIMIT %d",
		strings.Join(selected, ", "), quote(table.Table), where, quote(table.Key.Column), limit+1), values...)
	if err != nil {
		return nil, nil, err
	}
	out := &LinkedRows{Rows: []KeyedRow{}, More: len(rows) > limit}
	if out.More {
		rows = rows[:limit]
	}
	for _, values := range rows {
		if len(values) == 0 || values[0] == nil {
			return nil, nil, Internal("a row of %s has no key", table.Table)
		}
		key, err := keyOfColumn(table, values[0])
		if err != nil {
			return nil, nil, err
		}
		row, err := rowOf(table, values[1:], key)
		if err != nil {
			return nil, nil, err
		}
		out.Rows = append(out.Rows, KeyedRow{Key: key, Row: *row})
	}
	if len(subs) == 0 {
		return out, nil, nil
	}
	rawSubRows := map[rawSubRowKey][]rawSubRow{}
	for i := range out.Rows {
		out.Rows[i].Tables = map[string]map[string][]SubRow{}
		for _, ref := range request.Tables {
			if out.Rows[i].Tables[ref.UseID] == nil {
				out.Rows[i].Tables[ref.UseID] = map[string][]SubRow{}
			}
			out.Rows[i].Tables[ref.UseID][ref.Table] = []SubRow{}
			rawSubRows[rawSubRowKey{rowKey: out.Rows[i].Key, useID: ref.UseID, table: ref.Table}] = nil
		}
	}
	if len(out.Rows) == 0 {
		return out, rawSubRows, nil
	}
	for i, ref := range request.Tables {
		if err := readPageSubRows(ctx, store, table, subs[i], ref, out.Rows, rawSubRows); err != nil {
			return nil, nil, err
		}
	}
	return out, rawSubRows, nil
}

// readPageSubRows reads the rows of one sub-table of each of a page's rows
// with one query, each row's in key order by code point, as readSubRows
// orders one row's, and adds them to each row's Tables under ref.
func readPageSubRows(ctx context.Context, store Store, table *Table, sub *SubTable, ref TableRef, page []KeyedRow, rawSubRows map[rawSubRowKey][]rawSubRow) error {
	dialect := store.Dialect()
	at := make(map[string]int, len(page))
	keys := make([]any, len(page))
	among := make([]string, len(page))
	for i, row := range page {
		bound, err := keyValue(table, row.Key)
		if err != nil {
			return err
		}
		at[row.Key] = i
		keys[i] = bound
		among[i] = placeholder(dialect, i+1)
	}
	selected := []string{quote(sub.Row) + " AS r", quote(sub.Key.Column.Column) + " AS k"}
	for i, field := range sub.Fields {
		selected = append(selected, fmt.Sprintf("%s AS c%d", quote(field.Column.Column), i))
	}
	order := quote(sub.Key.Column.Column)
	if dialect == DialectPostgres {
		// Code point order, as the core's BTreeMap keeps its keys; SQLite's
		// default collation is already binary.
		order += ` COLLATE "C"`
	}
	rows, err := store.Query(ctx, fmt.Sprintf("SELECT %s FROM %s WHERE %s IN (%s) ORDER BY %s, %s",
		strings.Join(selected, ", "), quote(sub.Table), quote(sub.Row), strings.Join(among, ", "), quote(sub.Row), order), keys...)
	if err != nil {
		return err
	}
	for _, values := range rows {
		if len(values) != len(selected) {
			return Internal("a read of %s selected %d columns and the store gave %d", sub.Table, len(selected), len(values))
		}
		if values[0] == nil || values[1] == nil {
			return Internal("a row of %s has no key", sub.Table)
		}
		rowKey, err := keyOfColumn(table, values[0])
		if err != nil {
			return err
		}
		i, ok := at[rowKey]
		if !ok {
			continue
		}
		read := SubRow{Key: textOf(values[1]), Values: map[string]json.RawMessage{}}
		fields := make([]any, len(sub.Fields))
		for j, field := range sub.Fields {
			fields[j] = values[j+2]
			value, present, err := fromColumn(values[j+2], field.Column, table)
			if err != nil {
				return err
			}
			if present {
				read.Values[field.Name] = value
			}
		}
		page[i].Tables[ref.UseID][ref.Table] = append(page[i].Tables[ref.UseID][ref.Table], read)
		rk := rawSubRowKey{rowKey: rowKey, useID: ref.UseID, table: ref.Table}
		rawSubRows[rk] = append(rawSubRows[rk], rawSubRow{key: values[1], fields: fields})
	}
	return nil
}

// subTableOf is a sub-table of a use of table the layout names, or the
// internal refusal naming what the layout lacks, in subTable's words.
func subTableOf(table *Table, useID, name string) (*Use, *SubTable, error) {
	use := useOf(table, useID)
	if use == nil {
		return nil, nil, Internal("%s has no use %s in the behaviors' layout", table.Type, useID)
	}
	for i := range use.Tables {
		if use.Tables[i].Name == name {
			return use, &use.Tables[i], nil
		}
	}
	return nil, nil, Internal("%s's use %s (%s) has no sub-table %s in the behaviors' layout", table.Type, useID, use.Behavior, name)
}

// equalConditions is the conditions that a row's own fields hold every
// value equal names, a null as no value, each bound as a command's own
// value of the field binds, in the fields' name order: what a read across a
// table (readRows) and a neighbor read (readNeighbor) keep. none is true
// when a UUID field's value is no UUID, which no row holds. A field that is
// no own column of the table refuses the command as internal.
func equalConditions(table *Table, equal map[string]json.RawMessage, dialect Dialect, bind func(any) string) (conditions []string, none bool, err error) {
	for _, name := range slices.Sorted(maps.Keys(equal)) {
		var column *Column
		for i := range table.Own {
			if table.Own[i].Field == name {
				column = &table.Own[i]
			}
		}
		if column == nil {
			return nil, false, Internal("%s has no own field %s in the behaviors' layout", table.Type, name)
		}
		raw := equal[name]
		if isNull(raw) {
			conditions = append(conditions, quote(column.Column)+" IS NULL")
			continue
		}
		if uuidTypes[column.Type] && !column.List {
			var text string
			if json.Unmarshal(raw, &text) != nil {
				return nil, true, nil
			}
			if _, ok := uuidValue(text); !ok {
				return nil, true, nil
			}
		}
		value, err := toColumn(raw, *column, table, dialect)
		if err != nil {
			return nil, false, err
		}
		conditions = append(conditions, quote(column.Column)+" = "+bind(value))
	}
	return conditions, false, nil
}

// readNeighbor is the row a neighbor read asks for (#1316): the one live
// row of table whose own fields hold request.Equal's values, whose key is
// none of request.Except and whose use's field's column holds the nearest
// value strictly on request.Side of request.Value, the first by key among
// rows that hold one value; as a row read gives it, with its key. The
// column is compared and ordered by its bytes, as the keys an Ordered
// position holds are made to sort, under the collation the layout gives
// that column, so the index on it answers the read from the value on and
// the table is not read for it. The adapter reads a neighbor in the order
// of a string column alone, which is what asks for one, and refuses any
// other as internal rather than order it some other way. A value that is no
// string is beside no row.
func readNeighbor(ctx context.Context, store Store, table *Table, request ReadRequest) (*LinkedRows, error) {
	none := &LinkedRows{Rows: []KeyedRow{}}
	text, values, err := neighborStatement(store.Dialect(), table, request, rowSelect(table))
	if err != nil {
		return nil, err
	}
	if text == "" {
		return none, nil
	}
	rows, err := store.Query(ctx, text, values...)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return none, nil
	}
	cells := rows[0]
	if len(cells) == 0 || cells[0] == nil {
		return nil, Internal("a row of %s has no key", table.Table)
	}
	key, err := keyOfColumn(table, cells[0])
	if err != nil {
		return nil, err
	}
	row, err := rowOf(table, cells[1:], key)
	if err != nil {
		return nil, err
	}
	return &LinkedRows{Rows: []KeyedRow{{Key: key, Row: *row}}}, nil
}

// neighborStatement is the statement of a neighbor read, its row's key as k
// and selected after it; empty for a value that is beside no row.
func neighborStatement(dialect Dialect, table *Table, request ReadRequest, selected []string) (string, []any, error) {
	use := useOf(table, request.UseID)
	if use == nil {
		return "", nil, Internal("%s has no use %s in the behaviors' layout", table.Type, request.UseID)
	}
	field := fieldOf(use, request.Field)
	if field == nil {
		return "", nil, Internal("%s's use %s (%s) has no field %s in the behaviors' layout", table.Type, request.UseID, use.Behavior, request.Field)
	}
	column := field.Column
	if column.Type != "string" || column.Convert != ConvertNone || column.List {
		return "", nil, Internal("the adapter reads a neighbor in the order of a string field alone, and %s.%s is %s", table.Type, column.Field, column.Type)
	}
	test, direction := "", ""
	switch request.Side {
	case SideBefore:
		test, direction = "<", "DESC"
	case SideAfter:
		test, direction = ">", "ASC"
	default:
		return "", nil, Internal("a neighbor read of %s names the side %q, which is neither %s nor %s", table.Type, request.Side, SideBefore, SideAfter)
	}
	var at string
	if isNull(json.RawMessage(request.Value)) || json.Unmarshal(json.RawMessage(request.Value), &at) != nil {
		return "", nil, nil
	}
	var values []any
	bind := func(value any) string {
		values = append(values, value)
		return placeholder(dialect, len(values))
	}
	conditions, impossible, err := equalConditions(table, request.Equal, dialect, bind)
	if err != nil {
		return "", nil, err
	}
	if impossible {
		return "", nil, nil
	}
	if table.Live != nil {
		conditions = append(conditions, quote(table.Live.Column)+" IS NULL")
	}
	held := quote(column.Column) + ` COLLATE "C"`
	if dialect == DialectSQLite {
		held = quote(column.Column) + " COLLATE BINARY"
	}
	conditions = append(conditions, held+" "+test+" "+bind(at))
	for _, key := range request.Except {
		left, err := keyValue(table, key)
		if err != nil {
			return "", nil, err
		}
		conditions = append(conditions, quote(table.Key.Column)+" <> "+bind(left))
	}
	return fmt.Sprintf("SELECT %s AS k, %s FROM %s WHERE %s ORDER BY %s %s, %s LIMIT 1",
		quote(table.Key.Column), strings.Join(selected, ", "), quote(table.Table), strings.Join(conditions, " AND "), held, direction, quote(table.Key.Column)), values, nil
}

// neighborFence is the check of a neighbor read made under a lock on a
// store that holds none (#1360): the read made again finds the same row at
// the version it was read at, or none again. Ordered asks one under Tree's
// locks, for a move beside a row of another parent and for a restore.
func neighborFence(dialect Dialect, table *Table, request ReadRequest, page *LinkedRows) ([]Statement, error) {
	text, values, err := neighborStatement(dialect, table, request, []string{versionRead(table) + " AS v"})
	if err != nil || text == "" {
		return nil, err
	}
	if len(page.Rows) == 0 {
		return []Statement{{Text: "NOT EXISTS (" + text + ")", Values: values, Check: true}}, nil
	}
	found := page.Rows[0]
	key, err := keyValue(table, found.Key)
	if err != nil {
		return nil, err
	}
	n := len(values)
	return []Statement{{
		Text:   fmt.Sprintf("EXISTS (SELECT 1 FROM (%s) AS n WHERE n.k = %s AND n.v = %s)", text, placeholder(dialect, n+1), placeholder(dialect, n+2)),
		Values: append(values, key, found.Row.Version),
		Check:  true,
	}}, nil
}
