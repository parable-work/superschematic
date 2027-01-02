package sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Update sets sets, whose values args holds, on the live row whose key
// binds as key, at _version version when it is not nil, and answers the row:
// ErrNotFound when no row is set, or ErrVersionConflict when a live row at
// another version holds the key.

func (t *Table) Update(ctx context.Context, q Querier, key any, sets []string, args []any, version *int64, extraWhere string) (*Row, error) {
	return t.updateAmong(ctx, q, key, sets, args, version, t.Statements.Live, extraWhere)
}

// Restore is update of the deleted row whose key binds as key, which sets,
// clearing its delete, bring back (#1360).
func (t *Table) Restore(ctx context.Context, q Querier, key any, sets []string, args []any, version *int64) (*Row, error) {
	return t.updateAmong(ctx, q, key, sets, args, version, t.Statements.Deleted, "")
}

// updateAmong is update of a row that meets among, the condition of the
// live rows or of the deleted ones.
func (t *Table) updateAmong(ctx context.Context, q Querier, key any, sets []string, args []any, version *int64, among, extraWhere string) (*Row, error) {
	tenantID, hasTenant, err := t.RequireTenant(ctx, false)
	if err != nil {
		return nil, err
	}
	args = append(args, key)
	query := fmt.Sprintf(t.Statements.Update, strings.Join(sets, ", "), len(args))
	if version != nil {
		args = append(args, *version)
		query += fmt.Sprintf(t.Statements.VersionFence, len(args))
	}
	if hasTenant {
		args = append(args, tenantID)
		query += fmt.Sprintf(t.Statements.TenantAnd, len(args))
	}
	query += among + extraWhere + t.Statements.Returning
	record, err := t.One(ctx, q, query, args...)
	if err == t.Engine.ErrNotFound && extraWhere == "" && version != nil {
		return nil, t.versionMiss(ctx, q, key, among)
	}
	if err != nil {
		columns, values := assignedValues(sets, args)
		return nil, t.reference(ctx, q, err, columns, values, key)
	}
	return record, nil
}

// versionMiss tells apart why a write fenced on _version matched no row:
// ErrVersionConflict when a live row holds the key, ErrNotFound when none
// does.

// among is the condition the write asked of the row: that it is live, or
// for a restore that it is deleted.

func (t *Table) versionMiss(ctx context.Context, q Querier, key any, among string) error {
	query := strings.TrimSuffix(t.Statements.Version, t.Statements.Live) + among
	args := []any{key}
	if tenantID, hasTenant, err := t.RequireTenant(ctx, false); err != nil {
		return err
	} else if hasTenant {
		args = append(args, tenantID)
		query += fmt.Sprintf(t.Statements.TenantAnd, len(args))
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return Failure(err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return t.Engine.VersionConflict(t.TypeName)
	}
	return t.Engine.ErrNotFound
}

// UpdateFenced sets sets, whose values args holds, on the live row whose key
// binds as key and whose @fenced counter matches expected (D119), answering
// ErrVersionConflict when a live row holds the key at another counter value
// and ErrNotFound when no live row holds the key.
func (t *Table) UpdateFenced(ctx context.Context, q Querier, key any, sets []string, args []any, where string, expected any, extraWhere string) (*Row, error) {
	tenantID, hasTenant, err := t.RequireTenant(ctx, false)
	if err != nil {
		return nil, err
	}
	args = append(args, key)
	query := fmt.Sprintf(t.Statements.Update, strings.Join(sets, ", "), len(args))
	args = append(args, expected)
	query += fmt.Sprintf(where, len(args))
	if hasTenant {
		args = append(args, tenantID)
		query += fmt.Sprintf(t.Statements.TenantAnd, len(args))
	}
	query += t.Statements.Live + extraWhere + t.Statements.Returning
	record, err := t.One(ctx, q, query, args...)
	if err == t.Engine.ErrNotFound && extraWhere == "" {
		return nil, t.fenceMiss(ctx, q, key)
	}
	if err != nil {
		columns, values := assignedValues(sets, args)
		return nil, t.reference(ctx, q, err, columns, values, key)
	}
	return record, nil
}

// fenceMiss tells apart why a write fenced on a @fenced counter matched no
// row: ErrVersionConflict when a live row holds key, ErrNotFound when none
// does.
func (t *Table) fenceMiss(ctx context.Context, q Querier, key any) error {
	query := "SELECT 1 FROM " + t.Quoted + " WHERE " + t.Columns[t.Key].Quoted + " = ?1" + t.Statements.Live
	args := []any{key}
	if tenantID, hasTenant, err := t.RequireTenant(ctx, false); err != nil {
		return err
	} else if hasTenant {
		args = append(args, tenantID)
		query += fmt.Sprintf(t.Statements.TenantAnd, len(args))
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return Failure(err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return t.Engine.VersionConflict(t.TypeName)
	}
	return t.Engine.ErrNotFound
}

// stamps are the assignments an update adds: updated_at at the database's
// clock, which the row's insert's default read too, so the host's never
// stamps a row earlier than its insert; and updated_by the update's own or
// the acting user's.
func (t *Table) Stamp(sets []string, args []any, updatedBy any) ([]string, []any) {
	if t.Statements.UpdatedAt != "" {
		sets = append(sets, t.Statements.UpdatedAt)
	}
	if t.Statements.UpdatedBy != "" && updatedBy != nil {
		args = append(args, updatedBy)
		sets = append(sets, fmt.Sprintf(t.Statements.UpdatedBy, len(args)))
	}
	return sets, args
}

// DeleteOne deletes the live row whose key binds as key, at _version
// version when it is not nil, stamping it on a soft-deletable table with
// now and by, the acting user.
func (t *Table) DeleteOne(ctx context.Context, q Querier, key any, by any, version *int64) error {
	tenantID, hasTenant, err := t.RequireTenant(ctx, false)
	if err != nil {
		return err
	}
	var query string
	var args []any
	switch {
	case t.SoftDelete && t.DeletedBy:
		args = []any{TimeText(time.Now()), by, key}
		query = t.Statements.SoftDelete
		if version != nil {
			query = t.Statements.SoftDeleteIfVersion
		}
	case t.SoftDelete:
		args = []any{TimeText(time.Now()), key}
		query = t.Statements.SoftDelete
		if version != nil {
			query = t.Statements.SoftDeleteIfVersion
		}
	default:
		args = []any{key}
		query = t.Statements.Delete
		if version != nil {
			query = t.Statements.DeleteIfVersion
		}
	}
	if version != nil {
		args = append(args, *version)
	}
	if hasTenant {
		args = append(args, tenantID)
		query += fmt.Sprintf(t.Statements.TenantAnd, len(args))
	}
	n, err := t.Exec(ctx, q, query, args...)
	if err != nil {
		return fmt.Errorf("failed to delete record: %w", err)
	}
	if n == 0 {
		if version != nil {
			return t.versionMiss(ctx, q, key, t.Statements.Live)
		}
		return t.Engine.ErrNotFound
	}
	return nil
}

// DeleteMany deletes the live rows of conditions, stamping them on a
// soft-deletable table, and answers how many. args are the conditions'
// values, numbered after the stamps' own.
func (t *Table) DeleteMany(ctx context.Context, q Querier, conditions func(args *[]any) []string, by any) (int, error) {
	tenantID, hasTenant, err := t.RequireTenant(ctx, false)
	if err != nil {
		return 0, err
	}
	var args []any
	query := t.Statements.DeleteMany
	switch {
	case t.SoftDelete && t.DeletedBy:
		args = []any{TimeText(time.Now()), by}
		query = t.Statements.SoftDeleteMany
	case t.SoftDelete:
		args = []any{TimeText(time.Now())}
		query = t.Statements.SoftDeleteMany
	}
	conds := conditions(&args)
	if hasTenant {
		args = append(args, tenantID)
		conds = append([]string{fmt.Sprintf(t.Statements.TenantCondition, len(args))}, conds...)
	}
	where := t.Where(conds, false)
	n, err := t.Exec(ctx, q, fmt.Sprintf(query, where), args...)
	if err != nil {
		return 0, fmt.Errorf("failed to delete records: %w", err)
	}
	return n, nil
}

// hardDelete removes the row whose key binds as key, deleted or not.
func (t *Table) HardDelete(ctx context.Context, q Querier, key any) error {
	query := t.Statements.Delete
	args := []any{key}
	if tenantID, hasTenant, err := t.RequireTenant(ctx, false); err != nil {
		return err
	} else if hasTenant {
		args = append(args, tenantID)
		query += fmt.Sprintf(t.Statements.TenantAnd, len(args))
	}
	n, err := t.Exec(ctx, q, query, args...)
	if err != nil {
		return fmt.Errorf("failed to delete record: %w", err)
	}
	if n == 0 {
		return t.Engine.ErrNotFound
	}
	return nil
}
