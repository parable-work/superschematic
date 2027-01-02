package orchestration

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// Delta changes counters and JSON arrays relative to the row at write time.
// Each field may occur only once across the three groups.
type Delta struct {
	Increment map[string]int64
	Append    map[string][]any
	AddUnique map[string]string
}

// ApplyDelta updates one plain row without reading or returning the arrays.
// Like Update it is a statement, not a repository write. Use ByIDForUpdate
// and the repository instead for tables with guards or write hooks.
func ApplyDelta(ctx context.Context, h Statements, t Table, id string, delta Delta) (int64, error) {
	if id == "" || !t.Holds("id", id) {
		return 0, nil
	}
	w, err := t.Where().Eq("id", id).scoped(ctx)
	if err != nil {
		return 0, err
	}
	sqlite := notifications.OnSQLite(h)
	var sets []string
	fields := make(map[string]bool)
	column := func(field string) (string, error) {
		if !t.Has(field) || fields[field] {
			return "", fmt.Errorf("orchestration: unknown or repeated delta field %s.%s", t.Type, field)
		}
		fields[field] = true
		cols, err := t.writeColumns([]string{field})
		if err != nil {
			return "", err
		}
		return cols[0], nil
	}
	for _, field := range slices.Sorted(maps.Keys(delta.Increment)) {
		col, err := column(field)
		if err != nil {
			return 0, err
		}
		sets = append(sets, fmt.Sprintf("%s = COALESCE(%s, 0) + %s", col, col, w.arg(delta.Increment[field])))
	}
	for _, field := range slices.Sorted(maps.Keys(delta.Append)) {
		col, err := column(field)
		if err != nil {
			return 0, err
		}
		values := delta.Append[field]
		if len(values) == 0 {
			continue
		}
		expr := arrayOrEmpty(col, sqlite)
		if sqlite {
			// Each item has its own path and JSON value. Keep below SQLite's
			// function argument limit, even for a large group of messages.
			for chunk := range slices.Chunk(values, 50) {
				var args []string
				for _, item := range chunk {
					raw, err := json.Marshal(item)
					if err != nil {
						return 0, err
					}
					args = append(args, "'$[#]', json("+w.arg(string(raw))+")")
				}
				expr = "json_insert(" + expr + ", " + strings.Join(args, ", ") + ")"
			}
		} else {
			raw, err := json.Marshal(values)
			if err != nil {
				return 0, err
			}
			expr += " || " + w.arg(string(raw)) + "::jsonb"
		}
		sets = append(sets, col+" = "+expr)
	}
	for _, field := range slices.Sorted(maps.Keys(delta.AddUnique)) {
		col, err := column(field)
		if err != nil {
			return 0, err
		}
		item := w.arg(delta.AddUnique[field])
		list := arrayOrEmpty(col, sqlite)
		var has, add string
		if sqlite {
			has = "EXISTS (SELECT 1 FROM json_each(" + list + ") WHERE value = " + item + ")"
			add = "json_insert(" + list + ", '$[#]', " + item + ")"
		} else {
			has = list + " ? " + item + "::text"
			add = list + " || jsonb_build_array(" + item + "::text)"
		}
		sets = append(sets, fmt.Sprintf("%s = CASE WHEN %s THEN %s ELSE %s END", col, has, col, add))
	}
	if len(sets) == 0 {
		return 0, nil
	}
	sql := fmt.Sprintf("UPDATE %s SET %s%s", t.Table, strings.Join(sets, ", "), w.sql(sqlite))
	sql, args := notifications.Statement(h, sql, w.args)
	n, err := h.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("orchestration: write %s: %w", t.Type, err)
	}
	return n, nil
}

func arrayOrEmpty(column string, sqlite bool) string {
	if sqlite {
		return "COALESCE(NULLIF(" + column + ", 'null'), '[]')"
	}
	return "COALESCE(NULLIF(" + column + ", 'null'::jsonb), '[]'::jsonb)"
}

// LastArrayItemForUpdate reads just the tail of a JSON array, locking the
// row until the surrounding transaction completes. A missing item is nil.
func LastArrayItemForUpdate(ctx context.Context, h Statements, t Table, id, field string) (json.RawMessage, error) {
	if !t.Has(field) {
		return nil, fmt.Errorf("orchestration: unknown field %s.%s", t.Type, field)
	}
	if id == "" || !t.Holds("id", id) {
		return nil, nil
	}
	w, err := t.Where().Eq("id", id).scoped(ctx)
	if err != nil {
		return nil, err
	}
	sqlite := notifications.OnSQLite(h)
	expr, lock := t.C(field)+" -> -1", " FOR UPDATE"
	if sqlite {
		expr, lock = t.C(field)+" -> '$[#-1]'", ""
	}
	sql := fmt.Sprintf("SELECT %s AS tail FROM %s%s LIMIT 1%s", expr, t.Table, w.sql(sqlite), lock)
	sql, args := notifications.Statement(h, sql, w.args)
	rows, err := h.Query(ctx, sql, args...)
	if err != nil || len(rows) == 0 || rows[0]["tail"] == nil {
		return nil, err
	}
	switch v := rows[0]["tail"].(type) {
	case []byte:
		return v, nil
	case string:
		if sqlite {
			return json.RawMessage(v), nil
		}
	}
	return json.Marshal(rows[0]["tail"])
}
