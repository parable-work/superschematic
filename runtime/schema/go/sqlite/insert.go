package sqlite

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Insert writes the row record holds, and answers it as written.
func (t *Table) Insert(ctx context.Context, q Querier, record *Row) (*Row, error) {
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
	if len(columns) == 0 {
		return t.One(ctx, q, "INSERT INTO "+t.Quoted+" DEFAULT VALUES RETURNING "+t.Statements.Columns)
	}
	placeholders := make([]string, len(values))
	for i := range values {
		placeholders[i] = "?" + strconv.Itoa(i+1)
	}
	written, err := t.One(ctx, q, fmt.Sprintf(t.Statements.Insert, strings.Join(columns, ", "), strings.Join(placeholders, ", "), t.Statements.Columns), values...)
	if err != nil {
		return nil, t.reference(ctx, q, err, columns, values, nil)
	}
	return written, nil
}

// InsertMany writes the rows records hold and answers them as written, in
// order: a statement per run of consecutive records that write the same
// columns, of at most batch records, since a VALUES list on SQLite takes
// no DEFAULT. The rows go in in the records' order, so the keys and stamps
// the database gives them follow it, and each statement's returned rows
// are its records' in the order of its VALUES.
func (t *Table) InsertMany(ctx context.Context, q Querier, records []*Row, batch int) ([]*Row, error) {
	tenantID, hasTenant, err := t.RequireTenant(ctx, true)
	if err != nil {
		return nil, err
	}
	out := make([]*Row, 0, len(records))
	rows := make([]manyRow, len(records))
	for i, record := range records {
		columns, values, err := t.CellsOf(record)
		if err != nil {
			return nil, err
		}
		if hasTenant {
			columns = append([]string{t.Statements.TenantColumn}, columns...)
			values = append([]any{tenantID}, values...)
		}
		rows[i] = manyRow{columns: columns, values: values}
	}
	for start := 0; start < len(rows); {
		name := strings.Join(rows[start].columns, ",")
		end := start + 1
		for end < len(rows) && end-start < batch && strings.Join(rows[end].columns, ",") == name {
			end++
		}
		if len(rows[start].columns) == 0 {
			// A row that sets no column is DEFAULT VALUES, a row at a time.
			for i := start; i < end; i++ {
				written, err := t.Insert(ctx, q, records[i])
				if err != nil {
					return nil, err
				}
				out = append(out, written)
			}
			start = end
			continue
		}
		var args []any
		tuples := make([]string, 0, end-start)
		for i := start; i < end; i++ {
			placeholders := make([]string, len(rows[i].values))
			for j, value := range rows[i].values {
				args = append(args, value)
				placeholders[j] = "?" + strconv.Itoa(len(args))
			}
			tuples = append(tuples, "("+strings.Join(placeholders, ", ")+")")
		}
		query := fmt.Sprintf(t.Statements.InsertMany, strings.Join(rows[start].columns, ", "), strings.Join(tuples, ", "), t.Statements.Columns)
		written, err := t.Query(ctx, q, query, args...)
		if err != nil {
			for i := start; i < end; i++ {
				err = t.reference(ctx, q, err, rows[i].columns, rows[i].values, nil)
				var refused *pgconn.PgError
				if !errors.As(err, &refused) || refused.Detail != "" {
					break
				}
			}
			return nil, err
		}
		if len(written) != end-start {
			return nil, fmt.Errorf("orm: CreateMany of %s wrote %d rows of %d", t.TypeName, len(written), end-start)
		}
		out = append(out, written...)
		start = end
	}
	return out, nil
}
