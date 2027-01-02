package sqlite

import (
	"context"
	"reflect"
)

// rowScan holds the destination shared by the column scanners of a
// query. An unexpected driver value or NULL in a defaulted column falls
// back to the generated decoder using the original cells before Next.
type rowScan struct {
	row      reflect.Value
	complete bool
}

type scanSlot struct {
	scan              *rowScan
	cell              *any
	index             int
	boolean, nullZero bool
}

func (s *scanSlot) Scan(cell any) error {
	*s.cell = cell
	if !s.scan.complete {
		return nil
	}
	if cell == nil {
		s.scan.complete = s.nullZero
		return nil
	}
	if s.boolean {
		if n, ok := cell.(int64); ok {
			cell = n != 0
		}
	}
	s.scan.complete = assign(s.scan.row.Field(s.index), cell)
	return nil
}

// queryMembers is a read whose caller needs the actual wire members for
// upsert key matching or soft-delete checks.
func (t Table) queryMembers(ctx context.Context, q Querier, query string, args ...any) ([]*Row, error) {
	t.Plan = nil
	return t.Query(ctx, q, query, args...)
}

// query scans ordinary scalar columns directly into their typed fields.
func (t *Table) Query(ctx context.Context, q Querier, query string, args ...any) ([]*Row, error) {
	query, args = RewriteSearch(ctx, q, query, args)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, Failure(err)
	}
	defer func() { _ = rows.Close() }()
	var out []*Row
	cells := make([]any, len(t.Columns))
	targets := make([]any, len(cells))
	var scan rowScan
	var slots []scanSlot
	if t.Plan != nil && len(t.Plan.fields) == len(t.Columns) {
		slots = make([]scanSlot, len(t.Columns))
		for i, c := range t.Columns {
			field, ok := t.Plan.fields[c.Member]
			if !ok || c.List || c.JSON || c.Numeric || c.Binary || c.RelationKey != "" {
				slots = nil
				break
			}
			slots[i] = scanSlot{
				scan: &scan, cell: &cells[i], index: field.index,
				boolean: c.Boolean, nullZero: c.NullZero,
			}
			targets[i] = &slots[i]
		}
	}
	if slots == nil {
		for i := range cells {
			targets[i] = &cells[i]
		}
	}
	for rows.Next() {
		if slots != nil {
			scan.row = reflect.New(t.Plan.typ).Elem()
			scan.complete = true
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, Failure(err)
		}
		if scan.complete {
			out = append(out, &Row{Value: scan.row.Addr().Interface()})
			continue
		}
		record, err := t.recordOf(cells)
		if err != nil {
			return nil, err
		}
		out = append(out, record)
	}
	if err := rows.Err(); err != nil {
		return nil, Failure(err)
	}
	return out, nil
}
