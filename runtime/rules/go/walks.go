package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Reads of the rows above and below a row by an own field that holds the
// key of a row of the same type (#1360), which a behavior that takes rows
// along with their parent reads. Each walk is one recursive statement, the
// TypeScript adapter's word for word, on both dialects.

// callerFilter returns the conditions that keep a read of a type to rows
// the context's caller may read, or may write, as Host.ReadFilter does.
type callerFilter = func(ctx context.Context, typeName string, args *[]any, offset int) ([]string, error)

// callerConditions are the conditions that keep a read of the core's to the
// rows the host's caller may read, or with Write may write (#1360), their
// values appended to values; none for a read the core makes for itself, and
// for a host with no filter. A read to write that names no caller is a
// defect, and one of a host that filters its reads and not its writes is
// refused, since answering it by the read filter would let a delete take
// rows its caller may only read.
func callerConditions(ctx context.Context, host Host, request ReadRequest, values *[]any) ([]string, error) {
	filter := host.ReadFilter
	switch {
	case !request.AsCaller && request.Write:
		return nil, Internal("a read of %s to write names no caller to write as (#1360)", request.Type)
	case !request.AsCaller:
		return nil, nil
	case request.Write && host.WriteFilter == nil && host.ReadFilter != nil:
		return nil, Internal("the host filters what its caller reads of %s and gives no WriteFilter for what it writes (#1360)", request.Type)
	case request.Write:
		filter = host.WriteFilter
	}
	if filter == nil {
		return nil, nil
	}
	return filter(ctx, request.Type, values, len(*values))
}

// readWalk reads the rows above or below a row (ReadKindAbove and
// ReadKindBelow, #1360), nearest first, each with its depth, as
// walkStatement's one recursive statement finds them. A type the layout
// lacks has none, and so do a key its key column cannot hold and a walk of
// the deleted rows of a table that keeps none; a field that is no own
// column of the type refuses the command as internal.
func readWalk(ctx context.Context, host Host, request ReadRequest) (*LinkedRows, error) {
	out := &LinkedRows{Rows: []KeyedRow{}}
	table := host.Layout.Types[request.Type]
	if table == nil {
		return out, nil
	}
	text, values, err := walkStatement(ctx, host, table, request, rowSelect(table))
	if err != nil || text == "" {
		return out, err
	}
	rows, err := host.Store.Query(ctx, text, values...)
	if err != nil {
		return nil, err
	}
	if request.Kind == ReadKindBelow && len(rows) > request.Limit {
		out.More = true
		rows = rows[:request.Limit]
	}
	for _, values := range rows {
		if len(values) < 2 || values[0] == nil {
			return nil, Internal("a row of %s has no key", table.Table)
		}
		key, err := keyOfColumn(table, values[0])
		if err != nil {
			return nil, err
		}
		depth, err := int64Of(values[1])
		if err != nil {
			return nil, Internal("the depth of %s %s in a walk: %v", table.Type, key, err)
		}
		row, err := rowOf(table, values[2:], key)
		if err != nil {
			return nil, err
		}
		out.Rows = append(out.Rows, KeyedRow{Key: key, Row: *row, Depth: int(depth)})
	}
	return out, nil
}

// walkStatement is the one statement of a walk (#1360), its rows selected as
// k (the key), d (the depth) and selected: a recursive walk of keys, which
// ends at request.Depth levels, joined to the rows it reached. The caller's
// filters and the cursor keep the join and never the walk, so a row a filter
// leaves out hides none above or below it. The table is joined under its own
// name, which the filters qualify their columns with, and every reference to
// it sits in a FROM or a JOIN a tenant's store scopes.
//
// A walk below never meets a cycle twice: each row names one row above it,
// so a walk down reaches a row again only through the row it began at, which
// it leaves out. A walk above a cycle runs to its depth, and the core tells
// it by the key it meets again.
//
// The text is "" for a walk no row can answer.
func walkStatement(ctx context.Context, host Host, table *Table, request ReadRequest, selected []string) (string, []any, error) {
	dialect := host.Store.Dialect()
	var column *Column
	for i := range table.Own {
		if table.Own[i].Field == request.Field {
			column = &table.Own[i]
		}
	}
	if column == nil {
		return "", nil, Internal("%s has no own field %s in the behaviors' layout", table.Type, request.Field)
	}
	below := request.Kind == ReadKindBelow
	if request.Depth < 0 || request.Limit < 0 || (request.Cursor != nil && request.Cursor.Depth < 0) {
		return "", nil, Internal("a walk %s a row of %s asks for a count below zero: %s", request.Kind, table.Type, jsonText(request))
	}
	if request.Depth == 0 {
		return "", nil, nil
	}
	if uuidTypes[table.Key.Type] {
		if _, ok := uuidValue(request.Key); !ok {
			return "", nil, nil
		}
	}
	deleted := below && request.Deleted
	if deleted && table.Live == nil {
		return "", nil, nil
	}
	var values []any
	bind := func(value any) string {
		values = append(values, value)
		return placeholder(dialect, len(values))
	}
	start, err := keyValue(table, request.Key)
	if err != nil {
		return "", nil, err
	}
	name, key, field := quote(table.Table), quote(table.Key.Column), quote(column.Column)
	state := func(of string) string {
		switch {
		case table.Live == nil:
			return ""
		case deleted:
			return fmt.Sprintf(" AND %s.%s IS NOT NULL", of, quote(table.Live.Column))
		}
		return fmt.Sprintf(" AND %s.%s IS NULL", of, quote(table.Live.Column))
	}
	var walk string
	if below {
		encoded, err := json.Marshal(request.Key)
		if err != nil {
			return "", nil, fmt.Errorf("rules: encode the key %q: %w", request.Key, err)
		}
		parent, err := toColumn(encoded, *column, table, dialect)
		if err != nil {
			return "", nil, err
		}
		p, s := bind(parent), bind(start)
		walk = fmt.Sprintf(`SELECT s.%s, 1 FROM %s AS s WHERE s.%s = %s AND s.%s <> %s%s`, key, name, field, p, key, s, state("s")) +
			fmt.Sprintf(` UNION ALL SELECT c.%s, w."_walk_depth" + 1 FROM "_walk" AS w JOIN %s AS c ON c.%s = w."_walk_key" AND c.%s <> %s%s WHERE w."_walk_depth" < %d`,
				key, name, field, key, s, state("c"), request.Depth)
	} else {
		walk = fmt.Sprintf(`SELECT s.%s, 1 FROM %s AS s WHERE s.%s = %s AND s.%s IS NOT NULL`, field, name, key, bind(start), field) +
			fmt.Sprintf(` UNION ALL SELECT c.%s, w."_walk_depth" + 1 FROM "_walk" AS w JOIN %s AS c ON c.%s = w."_walk_key"%s WHERE w."_walk_depth" < %d AND c.%s IS NOT NULL`,
				field, name, key, state("c"), request.Depth, field)
	}
	var conditions []string
	if below && request.Cursor != nil {
		after, err := keyValue(table, request.Cursor.Key)
		if err != nil {
			return "", nil, err
		}
		conditions = append(conditions, fmt.Sprintf(`(w."_walk_depth" > %d OR (w."_walk_depth" = %d AND %s.%s > %s))`,
			request.Cursor.Depth, request.Cursor.Depth, name, key, bind(after)))
	}
	extra, err := callerConditions(ctx, host, request, &values)
	if err != nil {
		return "", nil, err
	}
	for _, condition := range extra {
		conditions = append(conditions, "("+condition+")")
	}
	where, limit := "", ""
	if len(conditions) > 0 {
		where = " WHERE " + strings.Join(conditions, " AND ")
	}
	if below {
		limit = fmt.Sprintf(" LIMIT %d", request.Limit+1)
	}
	return fmt.Sprintf(`WITH RECURSIVE "_walk"("_walk_key", "_walk_depth") AS (%s)`, walk) +
		fmt.Sprintf(` SELECT %s.%s AS k, w."_walk_depth" AS d, %s FROM "_walk" AS w JOIN %s ON %s.%s = w."_walk_key"%s%s ORDER BY w."_walk_depth", %s.%s%s`,
			name, key, strings.Join(selected, ", "), name, name, key, state(name), where, name, key, limit), values, nil
}

// walkFence is the check of a walk made under a lock on a store that holds
// none (#1360): the walk made again answers as many rows, the row that said
// more follow among them, and each row it read at the version it read it at.
// One statement for the whole page, the keys and versions one bound JSON
// value, so a thousand rows are three values more. A store that fences its
// locks is SQLite, whose JSON functions it reads them with.
func walkFence(ctx context.Context, host Host, table *Table, request ReadRequest, page *LinkedRows) ([]Statement, error) {
	if table.Version == "" && len(page.Rows) > 0 {
		return nil, Internal("a read under a lock of rows of %s, which has no version column, cannot be checked when the command writes: nothing in a row says it moved since (D103)", table.Table)
	}
	version := "0 AS v"
	if table.Version != "" {
		version = quote(table.Table) + "." + quote(table.Version) + " AS v"
	}
	text, values, err := walkStatement(ctx, host, table, request, []string{version})
	if err != nil || text == "" {
		return nil, err
	}
	bind := func(value any) string {
		values = append(values, value)
		return placeholder(host.Store.Dialect(), len(values))
	}
	read := make([][2]any, len(page.Rows))
	for i, keyed := range page.Rows {
		key, err := keyValue(table, keyed.Key)
		if err != nil {
			return nil, err
		}
		read[i] = [2]any{textOf(key), keyed.Row.Version}
	}
	held := bind(jsonText(read))
	count := int64(len(page.Rows))
	if page.More {
		count++
	}
	known := fmt.Sprintf("(CAST(p.k AS TEXT), p.v) IN (SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(%s))", held)
	answered, matched := bind(count), bind(int64(len(page.Rows)))
	return []Statement{{
		Text:   fmt.Sprintf("(SELECT COUNT(*) = %s AND COALESCE(SUM(%s), 0) = %s FROM (%s) AS p)", answered, known, matched, text),
		Values: values,
		Check:  true,
	}}, nil
}
