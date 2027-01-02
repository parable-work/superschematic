package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/parable-work/superschematic/runtime/schema/go/ormutil"
)

// Upserted is what an upsert did with its row.
type Upserted struct {
	Record *Row
	Status ormutil.UpsertStatus
}

// Upsert inserts record, or, when a row already holds its value of key,
// sets sets, whose values args holds after the insert's, on that row
// instead; compare and next are the columns the update sets and their new
// values, which an upsert only if changed compares. It reads whether a row
// holds the key before the statement, in the transaction q is, since a
// statement on SQLite cannot say which rows it inserted (D116).
func (t *Table) Upsert(ctx context.Context, q Querier, record *Row, key UniqueKey, sets []string, setArgs []any, compare, next []string, onlyIfChanged bool) (*Upserted, error) {
	tenantID, hasTenant, err := t.RequireTenant(ctx, true)
	if err != nil {
		return nil, err
	}
	columns, values, err := t.CellsOf(record)
	if err != nil {
		return nil, err
	}
	if hasTenant {
		columns = append([]string{t.Statements.TenantColumn}, columns...)
		values = append([]any{tenantID}, values...)
	}
	held, err := t.Held(ctx, q, key, columns, values)
	if err != nil {
		return nil, err
	}
	assigned := len(sets)
	if assigned == 0 {
		// An update that sets no field compares none, so its WHERE is
		// FALSE: it leaves the row as it is, and it is read back below.
		sets = []string{key.Keep}
	}
	placeholders := make([]string, len(values))
	for i := range values {
		placeholders[i] = "?" + strconv.Itoa(i+1)
	}
	// The update's values are numbered after the insert's.
	args := append(append([]any{}, values...), setArgs...)
	renumbered := make([]string, len(sets))
	for i, set := range sets {
		renumbered[i] = renumber(set, len(values))
	}
	renext := make([]string, len(next))
	for i, n := range next {
		renext[i] = renumber(n, len(values))
	}
	live := ""
	if t.SoftDelete {
		live = t.Statements.LiveCondition
	}
	query := fmt.Sprintf(t.Statements.Upsert, strings.Join(columns, ", "), "("+strings.Join(placeholders, ", ")+")", key.Conflict, strings.Join(renumbered, ", "), ormutil.UpsertWhere(live, compare, renext, onlyIfChanged || assigned == 0))
	records, err := t.Query(ctx, q, query, args...)
	if err != nil {
		return nil, t.reference(ctx, q, err, columns, values, nil)
	}
	switch {
	case len(records) > 0 && held == nil:
		return &Upserted{Record: records[0], Status: ormutil.UpsertInserted}, nil
	case len(records) > 0 && assigned > 0:
		return &Upserted{Record: records[0], Status: ormutil.UpsertUpdated}, nil
	case len(records) > 0:
		return &Upserted{Record: records[0], Status: ormutil.UpsertUnchanged}, nil
	case !onlyIfChanged && assigned > 0:
		// The row the key conflicts with is soft-deleted.
		return nil, t.Engine.ErrNotFound
	case held == nil || (t.SoftDelete && !IsNull(held.Members["deletedAt"])):
		return nil, fmt.Errorf("no %s row holds the key: %w", t.TypeName, t.Engine.ErrNotFound)
	}
	return &Upserted{Record: held, Status: ormutil.UpsertUnchanged}, nil
}

// manyRow is an input of an upsert of many rows: the columns its
// Insert writes and their values, and the text of its key's values, ""
// when it leaves a column of the key to its default.
type manyRow struct {
	columns []string
	values  []any
	key     string
}

// keyText is the text of record's values of key's columns, each as it
// binds, and false when record leaves one unset: what an upsert of many
// rows matches a row the statement returns to its input by.
func (t *Table) keyText(row *Row, key UniqueKey) (string, bool, error) {
	record := row.Members
	parts := make([]any, 0, len(key.Columns))
	for _, column := range key.Columns {
		if t.TenantScoped && strings.Trim(column, `"`) == "tenant_id" {
			continue
		}
		var c *Column
		for i := range t.Columns {
			if t.Columns[i].Quoted == column || t.Columns[i].Name == strings.Trim(column, `"`) {
				c = &t.Columns[i]
				break
			}
		}
		if c == nil {
			return "", false, fmt.Errorf("orm: %s's unique key names no column %s", t.TypeName, column)
		}
		raw, set := record[c.Member]
		if c.RelationKey != "" && set && !IsNull(raw) {
			var nested Record
			if err := json.Unmarshal(raw, &nested); err != nil {
				return "", false, fmt.Errorf("%s.%s: %w", t.TypeName, c.Member, err)
			}
			raw, set = nested[c.RelationKey]
		}
		if !set || IsNull(raw) || ((c.Key || c.RelationKey != "") && c.UUID && zeroUUID(raw)) {
			return "", false, nil
		}
		value, err := CellOf(raw, c)
		if err != nil {
			return "", false, fmt.Errorf("%s.%s: %w", t.TypeName, c.Member, err)
		}
		parts = append(parts, value)
	}
	text, err := json.Marshal(parts)
	return string(text), err == nil, err
}

// rowsOfKeys reads the rows that hold the keys of rows at the indexes
// keyed, by the text of their keys' values.
func (t *Table) rowsOfKeys(ctx context.Context, q Querier, key UniqueKey, rows []manyRow, keyed []int) (map[string]*Row, error) {
	held := map[string]*Row{}
	if len(keyed) == 0 {
		return held, nil
	}
	var args []any
	tuples := make([]string, 0, len(keyed))
	for _, i := range keyed {
		placeholders := make([]string, 0, len(key.Columns))
		for _, column := range key.Columns {
			for j, c := range rows[i].columns {
				if strings.Trim(c, `"`) == strings.Trim(column, `"`) {
					args = append(args, rows[i].values[j])
					placeholders = append(placeholders, "?"+strconv.Itoa(len(args)))
					break
				}
			}
		}
		tuples = append(tuples, "("+strings.Join(placeholders, ", ")+")")
	}
	records, err := t.queryMembers(ctx, q, fmt.Sprintf(key.Rows, strings.Join(tuples, ", ")), args...)
	if err != nil {
		return nil, err
	}
	for _, record := range records {
		text, ok, err := t.keyText(record, key)
		if err != nil {
			return nil, err
		}
		if ok {
			held[text] = record
		}
	}
	return held, nil
}

// UpsertMany inserts each of records, or, when a row already holds its
// value of key, sets each column of set, by index, to the value the record
// would have inserted (D89), as the Rust and TypeScript repositories on
// SQLite run sqlutil's SQLite upsert: a batch of at most batch records, a
// statement per set of columns its records write, since a VALUES list on
// SQLite takes no DEFAULT, with the rows that hold the batch's keys read
// before it, which say which rows it inserted, since SQLite's upsert does
// not, and after it, which hold the rows it left as they were. stamped adds
// an update's stamps and fences to the assignments. It answers each
// record's row and what the upsert did with it, in order. Two records of
// one batch that hold one key are refused before the batch runs, with
// Postgres's SQLSTATE, as Postgres refuses to change a row twice in one
// statement; on names the key in the refusal.
func (t *Table) UpsertMany(ctx context.Context, q Querier, records []*Row, key UniqueKey, on string, set []int, batch int, onlyIfChanged bool, stamped func(sets []string, args []any) ([]string, []any, error)) ([]*Upserted, error) {
	if key.Expression {
		return t.upsertManyExpr(ctx, q, records, key, on, set, batch, onlyIfChanged, stamped)
	}
	tenantID, hasTenant, err := t.RequireTenant(ctx, true)
	if err != nil {
		return nil, err
	}
	out := make([]*Upserted, len(records))
	live := ""
	if t.SoftDelete {
		live = t.Statements.LiveCondition
	}
	for start := 0; start < len(records); start += batch {
		chunk := records[start:min(start+batch, len(records))]
		rows := make([]manyRow, len(chunk))
		seen := map[string]int{}
		var keyed []int
		for i, record := range chunk {
			columns, values, err := t.CellsOf(record)
			if err != nil {
				return nil, err
			}
			if hasTenant {
				columns = append([]string{t.Statements.TenantColumn}, columns...)
				values = append([]any{tenantID}, values...)
			}
			rows[i] = manyRow{columns: columns, values: values}
			text, ok, err := t.keyText(record, key)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if first, held := seen[text]; held {
				return nil, &pgconn.PgError{Severity: "ERROR", Code: "21000", Message: fmt.Sprintf("orm: UpsertMany of %s: inputs %d and %d of one statement hold one %s, and an upsert changes a row once", t.TypeName, start+first, start+i, on)}
			}
			seen[text] = i
			rows[i].key = text
			keyed = append(keyed, i)
		}
		existed, err := t.rowsOfKeys(ctx, q, key, rows, keyed)
		if err != nil {
			return nil, err
		}
		// A statement per set of columns the records write, in the order
		// the sets first appear.
		var order []string
		groups := map[string][]int{}
		for i, row := range rows {
			name := strings.Join(row.columns, ",")
			if _, held := groups[name]; !held {
				order = append(order, name)
			}
			groups[name] = append(groups[name], i)
		}
		for _, name := range order {
			members := groups[name]
			var args []any
			tuples := make([]string, len(members))
			for n, i := range members {
				placeholders := make([]string, len(rows[i].values))
				for j, value := range rows[i].values {
					args = append(args, value)
					placeholders[j] = "?" + strconv.Itoa(len(args))
				}
				tuples[n] = "(" + strings.Join(placeholders, ", ") + ")"
			}
			var sets, current, next []string
			for _, column := range set {
				c := &t.Columns[column]
				sets = append(sets, fmt.Sprintf(t.Engine.SetExcluded, c.Quoted, c.Quoted))
				current = append(current, t.Quoted+"."+c.Quoted)
				next = append(next, fmt.Sprintf(t.Engine.Excluded, c.Quoted))
			}
			// An update that names no field compares none, so its WHERE is
			// FALSE: it leaves each row a key holds as it is, and reads it
			// back below.
			where := ormutil.UpsertWhere(live, nil, nil, true)
			if len(sets) == 0 {
				sets = []string{key.Keep}
			} else {
				if sets, args, err = stamped(sets, args); err != nil {
					return nil, err
				}
				where = ormutil.UpsertWhere(live, current, next, onlyIfChanged)
			}
			query := fmt.Sprintf(t.Statements.Upsert, strings.Join(rows[members[0]].columns, ", "), strings.Join(tuples, ", "), key.Conflict, strings.Join(sets, ", "), where)
			written, err := t.queryMembers(ctx, q, query, args...)
			if err != nil {
				for _, i := range members {
					err = t.reference(ctx, q, err, rows[i].columns, rows[i].values, nil)
					var refused *pgconn.PgError
					if !errors.As(err, &refused) || refused.Detail != "" {
						break
					}
				}
				return nil, err
			}
			waiting := map[string]int{}
			var unkeyed []int
			for _, i := range members {
				if rows[i].key == "" {
					unkeyed = append(unkeyed, i)
				} else {
					waiting[rows[i].key] = i
				}
			}
			for _, record := range written {
				text, ok, err := t.keyText(record, key)
				if err != nil {
					return nil, err
				}
				i, held := -1, false
				if ok {
					i, held = waiting[text]
				}
				if held {
					delete(waiting, text)
				} else if len(unkeyed) > 0 {
					i, unkeyed = unkeyed[0], unkeyed[1:]
				} else {
					return nil, fmt.Errorf("orm: UpsertMany of %s wrote a row whose %s no input holds", t.TypeName, on)
				}
				status := ormutil.UpsertUnchanged
				switch _, before := existed[rows[i].key]; {
				case rows[i].key == "" || !before:
					status = ormutil.UpsertInserted
				case len(set) > 0:
					status = ormutil.UpsertUpdated
				}
				out[start+i] = &Upserted{Record: record, Status: status}
			}
		}
		// A row no statement returned is one it left as it was, when the
		// Update sets no field or only if changed, or a deleted one.
		var left []int
		for i := range chunk {
			if out[start+i] == nil {
				left = append(left, i)
			}
		}
		if len(left) == 0 {
			continue
		}
		if !onlyIfChanged && len(set) > 0 {
			// The row the key conflicts with is soft-deleted.
			return nil, t.Engine.ErrNotFound
		}
		held, err := t.rowsOfKeys(ctx, q, key, rows, left)
		if err != nil {
			return nil, err
		}
		for _, i := range left {
			record, ok := held[rows[i].key]
			if rows[i].key == "" || !ok || (t.SoftDelete && !IsNull(record.Members["deletedAt"])) {
				return nil, fmt.Errorf("no %s row holds the key: %w", t.TypeName, t.Engine.ErrNotFound)
			}
			out[start+i] = &Upserted{Record: record, Status: ormutil.UpsertUnchanged}
		}
	}
	return out, nil
}

// Held reads the row that holds key's value in the cells an insert would
// write, or nil when none does, or when the insert leaves a column of the
// key to its default.
func (t *Table) Held(ctx context.Context, q Querier, key UniqueKey, columns []string, values []any) (*Row, error) {
	var keyValues []any
	for _, column := range key.Columns {
		found := false
		for i, c := range columns {
			if strings.Trim(c, `"`) == strings.Trim(column, `"`) {
				keyValues, found = append(keyValues, values[i]), true
				break
			}
		}
		if !found {
			return nil, nil
		}
	}
	query := key.Held
	if !key.Expression {
		placeholders := make([]string, len(keyValues))
		for i := range keyValues {
			placeholders[i] = "?" + strconv.Itoa(i+1)
		}
		query = fmt.Sprintf(key.Rows, "("+strings.Join(placeholders, ", ")+")")
	}
	if key.Expression && t.TenantScoped {
		tenantID, hasTenant, err := t.RequireTenant(ctx, false)
		if err != nil {
			return nil, err
		}
		if hasTenant {
			keyValues = append(keyValues, tenantID)
			query += fmt.Sprintf(t.Statements.TenantAnd, len(keyValues))
		}
	}
	records, err := t.queryMembers(ctx, q, query, keyValues...)
	if err != nil || len(records) == 0 {
		return nil, err
	}
	return records[0], nil
}
