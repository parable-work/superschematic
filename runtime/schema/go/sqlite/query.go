package sqlite

import (
	"context"
	"strings"
)

// One runs a write or a read of one row, and answers it: ErrNotFound when
// it answers none.
func (t *Table) One(ctx context.Context, q Querier, query string, args ...any) (*Row, error) {
	records, err := t.Query(ctx, q, query, args...)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, t.Engine.ErrNotFound
	}
	return records[0], nil
}

// Exec runs a write and answers the rows it changed.
func (t *Table) Exec(ctx context.Context, q Querier, query string, args ...any) (int, error) {
	query, args = RewriteSearch(ctx, q, query, args)
	result, err := q.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, Failure(err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// Not negates all its filter's conditions together. An empty filter
// matches every row. A NULL condition keeps no row.
func Not(conditions []string) string {
	if len(conditions) == 0 {
		return "FALSE"
	}
	return "NOT COALESCE((" + strings.Join(conditions, " AND ") + "), FALSE)"
}
