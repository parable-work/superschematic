// Package ormutil implements the schema-independent operations of generated Go repositories.
package ormutil

import (
	"fmt"
	"strings"
)

// BatchInsertCell records one candidate column in schema order. Single inserts
// omit unset cells and batches may need DEFAULT for the same cell.
type BatchInsertCell struct {
	Column string
	Value  any
	Set    bool
}

// BindInsert numbers only the columns this row sets. ON CONFLICT extends
// values, so its first parameter follows the last bound insert value.
func BindInsert(row []BatchInsertCell) (fields, placeholders []string, values []any) {
	for _, cell := range row {
		if cell.Set {
			fields = append(fields, cell.Column)
			values = append(values, cell.Value)
			placeholders = append(placeholders, fmt.Sprintf("$%d", len(values)))
		}
	}
	return fields, placeholders, values
}

// UpdateMode controls which update expressions and guards are needed.
type UpdateMode uint8

const (
	SingleUpdate UpdateMode = iota
	BulkUpdate
	ConflictUpdate
	RestoreUpdate
)

// UpdateAssignments keeps user assignments, comparison expressions and
// list guards together with the values their placeholders refer to.
type UpdateAssignments struct {
	Mode                             UpdateMode
	Clauses                          []string
	Values                           []any
	Assigned                         int
	CompareCurrent, CompareNext      []string
	HasListOps, HasOrdinary          bool
	ListChangedGuards, ListMaxGuards []string
}

// Set appends an assignment. Both expressions name the same parameter, after the insert values and
// any preceding assignments. Audit stamps and blind indexes are separate.
func (u *UpdateAssignments) Set(assignment, current, next string, value any) {
	u.HasOrdinary = true
	u.Values = append(u.Values, value)
	u.Clauses = append(u.Clauses, fmt.Sprintf(assignment, len(u.Values)))
	if u.Mode == ConflictUpdate {
		u.CompareCurrent = append(u.CompareCurrent, current)
		u.CompareNext = append(u.CompareNext, fmt.Sprintf(next, len(u.Values)))
	}
}

// SetNull appends one explicit null assignment and any required comparison.
func (u *UpdateAssignments) SetNull(assignment, current, null string) {
	u.HasOrdinary = true
	u.Clauses = append(u.Clauses, assignment)
	if u.Mode == ConflictUpdate {
		u.CompareCurrent = append(u.CompareCurrent, current)
		u.CompareNext = append(u.CompareNext, null)
	}
}

// BuildBatchInsert turns CreateMany rows into the column list, one VALUES tuple
// per row, and the bound values. Every row holds the same columns in the same
// order. A column is inserted when any row sets it, and a row that leaves it
// unset writes DEFAULT, so that row gets the database default CreateOne's
// omitted column gets; a bound NULL would not. Each placeholder is numbered as
// its value is bound, so a value cannot land in another column.
func BuildBatchInsert(rows [][]BatchInsertCell) (columns []string, tuples []string, values []any) {
	if len(rows) == 0 {
		return nil, nil, nil
	}
	inserted := make([]bool, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			if cell.Set {
				inserted[i] = true
			}
		}
	}
	for i, cell := range rows[0] {
		if inserted[i] {
			columns = append(columns, cell.Column)
		}
	}
	for _, row := range rows {
		placeholders := make([]string, 0, len(columns))
		for i, cell := range row {
			switch {
			case !inserted[i]:
			case cell.Set:
				values = append(values, cell.Value)
				placeholders = append(placeholders, fmt.Sprintf("$%d", len(values)))
			default:
				placeholders = append(placeholders, "DEFAULT")
			}
		}
		tuples = append(tuples, "("+strings.Join(placeholders, ", ")+")")
	}
	return columns, tuples, values
}

// ValidateFields checks if all requested fields are in the allowed list.
func ValidateFields(fields []string, allowedFields map[string]bool) error {
	for _, field := range fields {
		if !allowedFields[field] {
			return fmt.Errorf("invalid field: %s", field)
		}
	}
	return nil
}

// BuildSelectFieldsTyped builds a SELECT clause from a slice of column names.
func BuildSelectFieldsTyped(fields []string, tableName string) string {
	if len(fields) == 0 {
		return ""
	}

	selectFields := make([]string, 0, len(fields))
	for _, field := range fields {
		selectFields = append(selectFields, fmt.Sprintf(`"%s"."%s"`, tableName, field))
	}

	return strings.Join(selectFields, ", ")
}

// BuildLimitOffsetClauseTyped builds a LIMIT/OFFSET clause.
func BuildLimitOffsetClauseTyped(limit int, offset int) string {
	if limit <= 0 {
		limit = 100
	}

	clause := fmt.Sprintf(" LIMIT %d", limit)
	if offset > 0 {
		clause += fmt.Sprintf(" OFFSET %d", offset)
	}

	return clause
}

// ContainsString checks if a string slice contains a specific string.
func ContainsString(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}

// OrderByJoinState deduplicates LEFT JOIN aliases for ORDER BY paths through
// to-one relations (#664).
type OrderByJoinState struct {
	aliases map[string]string
	Joins   []string
}

// Ensure returns the alias for path, adding the join on first use.
func (s *OrderByJoinState) Ensure(path, parentAlias, fkCol, targetTable, targetKey, targetDeletedAt string) string {
	if alias, ok := s.aliases[path]; ok {
		return alias
	}
	if s.aliases == nil {
		s.aliases = map[string]string{}
	}
	alias := fmt.Sprintf("_ord_%d", len(s.Joins))
	s.aliases[path] = alias
	on := fmt.Sprintf("%s.%s = %s.%s", parentAlias, fkCol, alias, targetKey)
	if targetDeletedAt != "" {
		on += fmt.Sprintf(" AND %s.%s IS NULL", alias, targetDeletedAt)
	}
	s.Joins = append(s.Joins, fmt.Sprintf(" LEFT JOIN %s AS %s ON %s", targetTable, alias, on))
	return alias
}

// AppendLiveWhere appends the table's soft-delete condition to where, using
// the table-qualified liveCond when relation sort LEFT JOINs are present (#664).
func AppendLiveWhere(where, liveWhere, live, liveCond string, joined bool) string {
	if joined {
		if where == "" {
			return " WHERE " + liveCond
		}
		return where + " AND " + liveCond
	}
	if where == "" {
		return liveWhere
	}
	return where + live
}

// FillPageAfterNulls fills TableStatements.PageAfterNulls, the index-served
// UNION ALL keyset statement for paging over a single nullable column (D112).
func FillPageAfterNulls(stmt, pageKey, placeholder, pageKeyTenant, columns, col, comparison, afterKey, baseAnd, order, direction string, limit int) string {
	return fmt.Sprintf(stmt,
		pageKey, placeholder, pageKeyTenant,
		columns,
		columns, col, col, col, comparison, placeholder, baseAnd, order, limit,
		columns, col, col, baseAnd, order, limit,
		columns, col, col, afterKey, baseAnd, order, limit,
		direction, direction, limit,
	)
}
