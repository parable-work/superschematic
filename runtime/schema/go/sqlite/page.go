package sqlite

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/ormutil"
)

// Where is the WHERE of conditions, and the live rows alone unless
// includeDeleted.
func (t *Table) Where(conditions []string, includeDeleted bool) string {
	if t.SoftDelete && !includeDeleted {
		conditions = append(conditions, t.Statements.LiveCondition)
	}
	if len(conditions) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(conditions, " AND ")
}

// DeletedWhere is where, a WHERE of any of the table's rows or "", kept to
// its deleted ones (#1360).
func (t *Table) DeletedWhere(where string) string {
	if where == "" {
		return " WHERE " + t.Statements.DeletedCondition
	}
	return where + " AND " + t.Statements.DeletedCondition
}

// RequireDeletedKey is ErrPageKey unless a deleted row holds the key that
// binds as key.
func (t *Table) RequireDeletedKey(ctx context.Context, q Querier, key any) error {
	rows, err := q.QueryContext(ctx, strings.TrimSuffix(t.Statements.PageKeyExists, ")")+t.Statements.Deleted+")", key)
	if err != nil {
		return Failure(err)
	}
	defer func() { _ = rows.Close() }()
	deleted := false
	if rows.Next() {
		if err := rows.Scan(&deleted); err != nil {
			return Failure(err)
		}
	}
	if err := rows.Err(); err != nil {
		return Failure(err)
	}
	if !deleted {
		return fmt.Errorf("%w: no deleted %s row has the key's id", t.Engine.ErrPageKey, t.TypeName)
	}
	return nil
}

// FindMany reads the rows of where, in order (with optional relation sort
// joins), a limit of them after offset, and how many it finds in all unless
// skipCount, when it answers -1 (#664). A limited @hasMany read partitions
// by the child table's foreign key before applying the limit (#1489).
func (t *Table) FindMany(ctx context.Context, q Querier, joins, where, order, partitionBy string, args []any, limit, offset int, skipCount bool) ([]*Row, int, error) {
	total := -1
	if !skipCount {
		countQuery, countArgs := RewriteSearch(ctx, q, fmt.Sprintf(t.Statements.Count, where), args)
		rows, err := q.QueryContext(ctx, countQuery, countArgs...)
		if err != nil {
			return nil, 0, Failure(err)
		}
		if rows.Next() {
			if err := rows.Scan(&total); err != nil {
				_ = rows.Close()
				return nil, 0, Failure(err)
			}
		}
		if err := rows.Close(); err != nil {
			return nil, 0, Failure(err)
		}
	}
	var query string
	if partitionBy != "" {
		columns := t.Statements.QualifiedColumns + ", ROW_NUMBER() OVER (PARTITION BY " + partitionBy + order + ") AS _parent_rank"
		ranked := fmt.Sprintf(t.Statements.FindMany, columns, joins+where, "", "")
		query = fmt.Sprintf("SELECT %s FROM (%s) WHERE _parent_rank <= %d ORDER BY _parent_rank", t.Statements.Columns, ranked, limit)
	} else {
		query = fmt.Sprintf(t.Statements.FindMany, t.Statements.QualifiedColumns, joins+where, order, ormutil.BuildLimitOffsetClauseTyped(limit, offset))
	}
	records, err := t.Query(ctx, q, query, args...)
	if err != nil {
		return nil, 0, err
	}
	return records, total, nil
}

// FindOne reads the first row of where, in order (with optional relation sort
// joins): ErrNotFound when there is none (#664).
func (t *Table) FindOne(ctx context.Context, q Querier, joins, where, order string, args []any) (*Row, error) {
	return t.One(ctx, q, fmt.Sprintf(t.Statements.FindOne, t.Statements.QualifiedColumns, joins+where, order), args...)
}

// Sort is the column a page is ordered by, as a FindPage's sort
// names it: sql qualified by the table, key by page_key, and nulls a
// column that may be null.
type Sort struct {
	SQL, Key string
	Nulls    bool
}

// Page reads a page of the rows of conditions in the order of sort, after
// the row whose key after binds as, when it is not nil: limit+1 rows, the
// one past the page telling that more follow.
func (t *Table) Page(ctx context.Context, q Querier, conditions []string, args []any, sort Sort, byKey, desc bool, after any, limit int, includeDeleted bool, pageKeyTenant string) ([]*Row, error) {
	if t.SoftDelete && !includeDeleted {
		conditions = append(conditions, t.Statements.LiveCondition)
	}
	comparison, direction := ">", "ASC"
	if desc {
		comparison, direction = "<", "DESC"
	}
	useNullsUnion := false
	afterPlaceholder := ""
	afterKeyClause := ""
	if after != nil {
		args = append(args, after)
		placeholder := "?" + strconv.Itoa(len(args))
		afterKey := fmt.Sprintf(t.Statements.PageAfterKey, comparison, placeholder)
		if byKey {
			conditions = append(conditions, afterKey)
		} else if sort.Nulls {
			useNullsUnion = true
			afterPlaceholder = placeholder
			afterKeyClause = afterKey
		} else {
			// The key's row gives the sort field's Value: no deleted_at
			// condition and no filter, so a row soft-deleted or changed
			// since the page before still places this one.
			conditions = append(conditions, fmt.Sprintf(t.Statements.PageAfter, sort.SQL, comparison, sort.Key, placeholder, placeholder))
		}
	}
	order := fmt.Sprintf(t.Statements.PageOrder, sort.SQL, direction)
	if sort.Nulls {
		order = fmt.Sprintf(t.Statements.PageOrderNulls, sort.SQL, direction)
	}
	if !byKey {
		order += fmt.Sprintf(t.Statements.PageTiebreak, direction)
	}
	var query string
	if useNullsUnion {
		baseAnd := ""
		if len(conditions) > 0 {
			baseAnd = " AND " + strings.Join(conditions, " AND ")
		}
		query = ormutil.FillPageAfterNulls(t.Statements.PageAfterNulls, sort.Key, afterPlaceholder, pageKeyTenant, t.Statements.QualifiedColumns, sort.SQL, comparison, afterKeyClause, baseAnd, order, direction, limit+1)
	} else {
		where := ""
		if len(conditions) > 0 {
			where = " WHERE " + strings.Join(conditions, " AND ")
		}
		query = fmt.Sprintf(t.Statements.Page, t.Statements.QualifiedColumns, where, order, limit+1)
	}
	records, err := t.Query(ctx, q, query, args...)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 && after != nil && !byKey {
		// A key whose row no longer exists places no row: its value is
		// null, which no row comes after. Only then is the page empty
		// without being the last.
		existsQuery := t.Statements.PageKeyExists
		existsArgs := []any{after}
		if tenantID, hasTenant, tErr := t.RequireTenant(ctx, false); tErr != nil {
			return nil, tErr
		} else if hasTenant {
			existsArgs = append(existsArgs, tenantID)
			existsQuery = strings.TrimSuffix(existsQuery, ")") + fmt.Sprintf(t.Statements.TenantAnd, len(existsArgs)) + ")"
		}
		rows, err := q.QueryContext(ctx, existsQuery, existsArgs...)
		if err != nil {
			return nil, Failure(err)
		}
		exists := false
		if rows.Next() {
			if err := rows.Scan(&exists); err != nil {
				_ = rows.Close()
				return nil, Failure(err)
			}
		}
		if err := rows.Close(); err != nil {
			return nil, Failure(err)
		}
		if !exists {
			return nil, fmt.Errorf("%w: no %s row has the key's id", t.Engine.ErrPageKey, t.TypeName)
		}
	}
	return records, nil
}
