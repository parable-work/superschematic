package ormutil

import (
	"fmt"
	"strings"
)

// RelationPageSize bounds each page of child rows. A read also fetches
// one lookahead row, so an exact-size final page needs no further query.
const RelationPageSize = 512

// Relation describes the filtered child query of a has-many include. Terms
// are the resolved order expressions, including their ASC or DESC suffix.
// Joins may supply columns used only for sorting.
type Relation struct {
	Table, Key, Joins, Where string
	Terms                    []string
	SQLite                   bool
}

// ReadRelated fetches an unlimited include one keyset page at a time. The
// caller runs the usual projections, access checks and nested hydration for
// every page. Refuse a missing cursor or a cycle if the table changes
// between statements rather than silently truncating or looping forever.
func ReadRelated[T any](r Relation, args []any, read func(where, order string, args []any, limit int) ([]*T, error), key func(*T) (any, error)) ([]*T, error) {
	terms := r.orderTerms()
	order := " ORDER BY " + strings.Join(terms, ", ")
	where, values := r.Where, args
	var all []*T
	seen := make(map[string]bool)
	for {
		rows, err := read(where, order, values, RelationPageSize+1)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 && len(all) > 0 {
			return nil, fmt.Errorf("orm: %s relation page lost its position", r.Table)
		}
		if len(rows) <= RelationPageSize {
			return append(all, rows...), nil
		}
		rows = rows[:RelationPageSize]
		after, err := key(rows[len(rows)-1])
		if err != nil {
			return nil, err
		}
		cursor := fmt.Sprint(after)
		if seen[cursor] {
			return nil, fmt.Errorf("orm: %s relation page did not advance", r.Table)
		}
		seen[cursor] = true
		all = append(all, rows...)
		values = append(args, after)
		where = r.after(terms, len(values))
	}
}

// Order by key when no order was requested, and break ties by key for
// partial orders. Terms after the key cannot affect the order.
func (r Relation) orderTerms() []string {
	for i, term := range r.Terms {
		if term == r.Key+" ASC" || term == r.Key+" DESC" {
			return r.Terms[:i+1]
		}
	}
	return append(r.Terms, r.Key+" ASC")
}

func (r Relation) after(terms []string, n int) string {
	bind := fmt.Sprintf("$%d", n)
	if r.SQLite {
		bind = fmt.Sprintf("?%d", n)
	}
	where := r.Where + " AND "
	if r.Where == "" {
		where = " WHERE "
	}
	comparison := " > "
	if strings.HasSuffix(terms[len(terms)-1], " DESC") {
		comparison = " < "
	}
	if len(terms) == 1 {
		return where + r.Key + comparison + bind
	}

	// Recover the last row's sort values under the same joins and scope,
	// including when those columns weren't selected. Numbered placeholders
	// let both copies of the filter share exactly the same arguments.
	last := "_relation_key"
	if r.Table == last || r.Table == `"_relation_key"` {
		last += "_"
	}
	projection := make([]string, len(terms)-1)
	next := r.Key + comparison + bind
	for i := len(terms) - 2; i >= 0; i-- {
		column, desc := strings.CutSuffix(terms[i], " DESC")
		if !desc {
			column = strings.TrimSuffix(column, " ASC")
		}
		name := fmt.Sprintf("sort%d", i)
		projection[i] = column + " AS " + name
		prev := last + "." + name
		op := " > "
		if desc {
			op = " < "
		}
		// PostgreSQL sorts NULL high by default, SQLite sorts NULL low.
		nulls := column + " IS NULL AND " + prev + " IS NOT NULL"
		if desc != r.SQLite {
			nulls = column + " IS NOT NULL AND " + prev + " IS NULL"
		}
		next = "(" + column + op + prev + " OR (" + nulls + ") OR (" +
			column + " IS NOT DISTINCT FROM " + prev + " AND " + next + "))"
	}
	row := "SELECT " + strings.Join(projection, ", ") + " FROM " + r.Table + r.Joins + where + r.Key + " = " + bind
	return where + "EXISTS (SELECT 1 FROM (" + row + ") AS " + last + " WHERE " + next + ")"
}
