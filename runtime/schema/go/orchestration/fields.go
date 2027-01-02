package orchestration

import (
	"context"
	"fmt"
)

// FindFields reads just the named fields, leaving all the columns available
// to the filter and ordering. As with Find, a zero limit means all rows.
func FindFields(ctx context.Context, h Statements, w *Where, order string, limit int, fields ...string) ([]Row, error) {
	return find(ctx, h, w, order, limit, 0, fields, false)
}

// ByIDFields is ByID projected to fields. No fields means the whole row.
func ByIDFields(ctx context.Context, h Statements, t Table, id string, fields ...string) (Row, error) {
	return byIDFields(ctx, h, t, id, fields, false)
}

// ByIDForUpdate locks the row for a read-modify-write through the repository.
// Call this inside a transaction. On SQLite the writer's transaction is IMMEDIATE.
func ByIDForUpdate(ctx context.Context, h Statements, t Table, id string, fields ...string) (Row, error) {
	return byIDFields(ctx, h, t, id, fields, true)
}

func byIDFields(ctx context.Context, h Statements, t Table, id string, fields []string, lock bool) (Row, error) {
	if id == "" || !t.Holds("id", id) {
		return nil, nil
	}
	rows, err := find(ctx, h, t.Where().Eq("id", id), "", 1, 0, fields, lock)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// JSONTextEqual matches a JSON object's top-level member as text. Bind the
// member name too, resolving the PostgreSQL ->> overload to a text key.
func (w *Where) JSONTextEqual(field, member, value string) *Where {
	w.cond(fmt.Sprintf("CAST(%s ->> CAST(%s AS TEXT) AS TEXT) = %s", w.t.C(field), w.arg(member), w.arg(value)))
	return w
}
