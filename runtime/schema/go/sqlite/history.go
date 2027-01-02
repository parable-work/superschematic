package sqlite

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// historyRecord decodes the JSON object a @versioned table's history row
// holds in data (sqlmigrate's sqliteHistoryImage) into its row's members,
// mapping each column through Table.Columns and MemberOf.
func (t *Table) historyRecord(raw []byte) (*Row, error) {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("failed to decode %s history data: %w", t.TypeName, err)
	}
	record := make(Record, len(t.Columns))
	for i := range t.Columns {
		c := &t.Columns[i]
		rawVal, ok := values[c.Name]
		if !ok || len(rawVal) == 0 {
			continue
		}
		if IsNull(rawVal) {
			if c.JSONNull {
				record[c.Member] = json.RawMessage("null")
			}
			continue
		}
		var cell any
		if c.JSON || c.List {
			cell = string(rawVal)
		} else {
			dec := json.NewDecoder(bytes.NewReader(rawVal))
			dec.UseNumber()
			var v any
			if err := dec.Decode(&v); err != nil {
				return nil, fmt.Errorf("%s.%s: %w", t.TypeName, c.Member, err)
			}
			if n, ok := v.(json.Number); ok {
				if c.Numeric {
					cell = n.String()
				} else if iv, err := n.Int64(); err == nil {
					cell = iv
				} else {
					fv, err := n.Float64()
					if err != nil {
						return nil, fmt.Errorf("%s.%s: %w", t.TypeName, c.Member, err)
					}
					cell = fv
				}
			} else {
				cell = v
			}
		}
		member, err := MemberOf(cell, c)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", t.TypeName, c.Member, err)
		}
		if member == nil {
			continue
		}
		if c.RelationKey != "" {
			nested, err := json.Marshal(map[string]json.RawMessage{c.RelationKey: member})
			if err != nil {
				return nil, err
			}
			member = nested
		}
		record[c.Member] = member
	}
	return &Row{Members: record}, nil
}

// keepOnlyMember zeroes every field except those in keep on the
// nested struct or pointer-to-struct member of row whose JSON tag matches
// member. This keeps unhydrated relation stubs in history images to their
// stored key alone even if the target type has schema defaults.
func keepOnlyMember(row any, member string, keep map[string]bool) {
	v := reflect.ValueOf(row).Elem()
	if v.Kind() != reflect.Struct {
		return
	}
	if field, ok := planFor(v.Type()).fields[member]; ok {
		f := v.Field(field.index)
		switch f.Kind() {
		case reflect.Pointer:
			if !f.IsNil() && f.Elem().Kind() == reflect.Struct {
				keepOnly(f.Interface(), keep)
			}
		case reflect.Struct:
			keepOnly(f.Addr().Interface(), keep)
		}
	}
}

// decodeHistory decodes a history row's JSON image data on table t
// into a *T, keeping only the members in keep when keep is non-nil. Fields
// absent or null in the image stay at their zero value rather than taking
// schema defaults from UnmarshalJSON.
func decodeHistory[T any](t *Table, raw []byte, keep map[string]bool) (*T, error) {
	result, err := t.historyRecord(raw)
	if err != nil {
		return nil, err
	}
	record := result.Members
	if keep != nil {
		for member := range record {
			if !keep[member] {
				delete(record, member)
			}
		}
	}
	present := make(map[string]bool, len(record))
	for member := range record {
		present[member] = true
	}
	rows, err := DecodeAll[T]([]*Row{result}, present)
	if err != nil {
		return nil, fmt.Errorf("read %s history: %w", t.TypeName, err)
	}
	for i := range t.Columns {
		c := &t.Columns[i]
		if c.RelationKey == "" || !present[c.Member] {
			continue
		}
		keepOnlyMember(rows[0], c.Member, map[string]bool{c.RelationKey: true})
	}
	return rows[0], nil
}

// HistoryOne runs a query that returns one history image column and
// decodes it into *T, returning ErrNotFound when no row matches.
func HistoryOne[T any](ctx context.Context, q Querier, t *Table, query string, args ...any) (*T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, Failure(err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, Failure(err)
		}
		return nil, t.Engine.ErrNotFound
	}
	var data string
	if err := rows.Scan(&data); err != nil {
		return nil, fmt.Errorf("failed to scan %s history version: %w", t.TypeName, Failure(err))
	}
	if err := rows.Err(); err != nil {
		return nil, Failure(err)
	}
	return decodeHistory[T](t, []byte(data), nil)
}

// VersionKey is a bound primary key and version for a batch history
// read on SQLite.
type VersionKey struct {
	Key     any
	Version int64
}

// Reach is the condition, " AND " and all, that keeps the history
// rows whose key column holds to the rows an operation's caller sees now
// (D156), each value appended to args: "" for every row.
type Reach func(column string, args *[]any) string

// ReadVersions reads the historical rows of keys from historyTable
// (quoted) matching primaryKey (quoted) and _version, skipping DELETE
// tombstones, and fills entry i for each key i. Queries are chunked to
// stay under SQLite's parameter limit (3 parameters per key in the VALUES
// CTE, beside reach's). When keep is non-nil, only the selected members are
// decoded. A non-nil reach keeps the rows read to those it holds.
func ReadVersions[T any](ctx context.Context, q Querier, t *Table, historyTable, primaryKey, opCol, dataCol string, keys []VersionKey, keep map[string]bool, reach Reach) ([]*T, error) {
	tenantID, hasTenant, err := t.RequireTenant(ctx, false)
	if err != nil {
		return nil, err
	}
	values := make([]*T, len(keys))
	if len(keys) == 0 {
		return values, nil
	}
	available := t.Engine.MaxParameters
	if hasTenant {
		available--
	}
	batch := max(1, available/3)
	if reach != nil {
		var held []any
		reach("", &held)
		batch = max(1, (available-len(held))/3)
	}
	for start := 0; start < len(keys); start += batch {
		chunk := keys[start:min(start+batch, len(keys))]
		tuples := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)*3+1)
		for i, k := range chunk {
			base := len(args)
			args = append(args, k.Key, k.Version, start+i+1)
			tuples[i] = fmt.Sprintf("(?%d, ?%d, ?%d)", base+1, base+2, base+3)
		}
		query := "WITH k(key_value, key_version, position) AS (VALUES " + strings.Join(tuples, ", ") +
			") SELECT k.position, h." + dataCol + " FROM k JOIN " + historyTable + " h ON h." + primaryKey +
			" = k.key_value AND h._version = k.key_version WHERE h." + opCol + " <> 'DELETE'"
		if hasTenant {
			args = append(args, tenantID)
			query += fmt.Sprintf(" AND h."+t.Statements.TenantColumn+" = ?%d", len(args))
		}
		if reach != nil {
			query += reach("h."+primaryKey, &args)
		}
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("failed to query %s history versions: %w", t.TypeName, Failure(err))
		}
		for rows.Next() {
			var position int64
			var data string
			if err := rows.Scan(&position, &data); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("failed to scan %s history version: %w", t.TypeName, Failure(err))
			}
			value, err := decodeHistory[T](t, []byte(data), keep)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			values[position-1] = value
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("error iterating %s history versions: %w", t.TypeName, Failure(err))
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("error closing %s history versions: %w", t.TypeName, Failure(err))
		}
	}
	return values, nil
}

// parseTime reads a SQLite timestamp cell (RFC 3339 text, []byte, or
// time.Time) as a UTC time.Time.
func parseTime(cell any) (time.Time, error) {
	switch v := cell.(type) {
	case time.Time:
		return v.UTC(), nil
	case []byte:
		cell = string(v)
	}
	text, ok := cell.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("expected timestamp text, got %T", cell)
	}
	if at, err := time.Parse(time.RFC3339Nano, text); err == nil {
		return at.UTC(), nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
		if at, err := time.Parse(layout, text); err == nil {
			return at.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is no timestamp", text)
}

// HistoryRecords runs a query returning (_version, operation,
// recorded_at, data) rows and decodes them into HistoryRecord[*T] values.
func HistoryRecords[T, H any](ctx context.Context, q Querier, t *Table, wrap func(int64, string, time.Time, *T) H, query string, args ...any) ([]H, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query %s history versions: %w", t.TypeName, Failure(err))
	}
	defer func() { _ = rows.Close() }()
	records := []H{}
	for rows.Next() {
		var version int64
		var operation string
		var recordedAt any
		var data string
		if err := rows.Scan(&version, &operation, &recordedAt, &data); err != nil {
			return nil, fmt.Errorf("failed to scan %s history version: %w", t.TypeName, Failure(err))
		}
		at, err := parseTime(recordedAt)
		if err != nil {
			return nil, fmt.Errorf("failed to parse %s history recorded_at: %w", t.TypeName, err)
		}
		value, err := decodeHistory[T](t, []byte(data), nil)
		if err != nil {
			return nil, err
		}
		records = append(records, wrap(version, operation, at, value))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating %s history versions: %w", t.TypeName, Failure(err))
	}
	return records, nil
}
