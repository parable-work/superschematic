package sqlite

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Failure is a driver's error as a repository returns it. A write
// SQLite refuses for a constraint is a *pgconn.PgError of the SQLSTATE
// Postgres answers it with, unique_violation (23505) with the key's columns
// in its detail, not_null_violation (23502) with its column,
// check_violation (23514) or foreign_key_violation (23503), so the code
// that answers a refusal, a generated route's among it, reads one
// vocabulary on both dialects. The driver's own message is its Message.
func Failure(err error) error {
	if err == nil {
		return nil
	}
	if refused := Constraint(err); refused != nil {
		return fmt.Errorf("sqlite: %w", refused)
	}
	return fmt.Errorf("sqlite: %w", err)
}

// constraints are the words SQLite refuses a constraint with, and
// Postgres's SQLSTATE of each.
var constraints = []struct{ words, code string }{
	{"UNIQUE constraint failed: ", "23505"},
	{"NOT NULL constraint failed: ", "23502"},
	{"CHECK constraint failed: ", "23514"},
	{"FOREIGN KEY constraint failed: ", "23503"},
	{"FOREIGN KEY constraint failed", "23503"},
}

// Constraint is err as Postgres's refusal of the constraint, or nil
// for an error that is no constraint's.
func Constraint(err error) *pgconn.PgError {
	if err == nil {
		return nil
	}
	var already *pgconn.PgError
	if errors.As(err, &already) {
		return already
	}
	text := err.Error()
	// A @fenced trigger aborts with "<table>.<column> is fenced: ..." (D119);
	// map it to Postgres check_violation (23514) with constraint
	// <table>_<column>_fence so server handlers answer HTTP 409 on both dialects.
	if before, _, ok := strings.Cut(text, " is fenced:"); ok {
		target := before
		if i := strings.LastIndexAny(target, " :\t\n"); i >= 0 {
			target = target[i+1:]
		}
		if table, column, ok := strings.Cut(target, "."); ok && table != "" && column != "" {
			return &pgconn.PgError{
				Severity:       "ERROR",
				Code:           "23514",
				Message:        text,
				TableName:      table,
				ColumnName:     column,
				ConstraintName: table + "_" + column + "_fence",
			}
		}
	}
	// A @stateMachine guard aborts with
	// "<table>.<column> cannot make this move: its state machine does not list it"
	// (D118, SQLITE_CONSTRAINT_TRIGGER = 1811); map it to Postgres
	// check_violation (23514) with constraint <table>_<column>_transition_guard
	// so server handlers answer HTTP 409 on both dialects.
	const stateGuardSuffix = " cannot make this move: its state machine does not list it"
	var coded interface{ Code() int }
	if before, _, ok := strings.Cut(text, stateGuardSuffix); ok && (!errors.As(err, &coded) || coded.Code() == 1811) {
		target := before
		if i := strings.LastIndexAny(target, " :\t\n"); i >= 0 {
			target = target[i+1:]
		}
		if table, column, ok := strings.Cut(target, "."); ok && table != "" && column != "" {
			return &pgconn.PgError{
				Severity:       "ERROR",
				Code:           "23514",
				Message:        target + stateGuardSuffix,
				TableName:      table,
				ColumnName:     column,
				ConstraintName: table + "_" + column + "_transition_guard",
			}
		}
	}
	for _, c := range constraints {
		at := strings.Index(text, c.words)
		if at < 0 {
			continue
		}
		named := text[at+len(c.words):]
		if end := strings.Index(named, " ("); end >= 0 {
			named = named[:end]
		}
		refused := &pgconn.PgError{Severity: "ERROR", Code: c.code, Message: text}
		var columns []string
		if c.code == "23505" || c.code == "23502" || (c.code == "23503" && strings.HasSuffix(c.words, ": ")) {
			// table.column, table.column; an index over an expression is
			// "index 'name'", which names no column.
			if !strings.HasPrefix(named, "index ") {
				for _, part := range strings.Split(named, ", ") {
					table, column, ok := strings.Cut(part, ".")
					if !ok {
						columns = nil
						break
					}
					refused.TableName = table
					columns = append(columns, column)
				}
			}
		}
		switch c.code {
		case "23505":
			if len(columns) > 0 {
				refused.Detail = "Key (" + strings.Join(columns, ", ") + ")=(...) already exists."
			}
		case "23502":
			if len(columns) == 1 {
				refused.ColumnName = columns[0]
			}
		case "23503":
			if len(columns) == 1 {
				refused.ColumnName = columns[0]
				refused.Detail = "Key (" + columns[0] + ")=(...) is not present."
			}
		case "23514":
			refused.ConstraintName = named
		}
		return refused
	}
	return nil
}

// reference names, on a write the database refused for a foreign key, the
// column whose value no row of its target holds, among the values of the
// columns the write set: SQLite's refusal names none, and Postgres's names
// it in its detail and in its constraint, fk_<table>_<column>.
func (t *Table) reference(ctx context.Context, q Querier, err error, columns []string, values []any, key any) error {
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "23503" || refused.Detail != "" {
		return err
	}
	for i := range t.Columns {
		c := &t.Columns[i]
		if c.Probe == "" {
			continue
		}
		if len(c.Pairs) > 0 {
			if value, broken := t.parted(ctx, q, c, columns, values, key); broken {
				refused.Detail = fmt.Sprintf("Key (%s)=(%v) is not present in table %q.", c.Name, value, c.References)
				refused.ConstraintName = "fk_" + strings.Trim(t.Quoted, `"`) + "_" + c.Name
				refused.ColumnName = c.Name
				return err
			}
			continue
		}
		for j, column := range columns {
			if column != c.Quoted && column != c.Name || values[j] == nil {
				continue
			}
			probeArgs := []any{values[j]}
			if c.RefTenantScoped {
				if id, ok, _ := t.Engine.tenant(ctx, true); ok {
					probeArgs = append(probeArgs, id)
				} else {
					continue
				}
			}
			rows, probeErr := q.QueryContext(ctx, c.Probe, probeArgs...)
			if probeErr != nil {
				return err
			}
			held := rows.Next()
			_ = rows.Close()
			if !held {
				refused.Detail = fmt.Sprintf("Key (%s)=(%v) is not present in table %q.", c.Name, values[j], c.References)
				refused.ConstraintName = "fk_" + strings.Trim(t.Quoted, `"`) + "_" + c.Name
				refused.ColumnName = c.Name
				return err
			}
		}
	}
	return err
}

// parted reads, for a write that set c or a field its link shares with the row
// it names (within), whether that row is there with the same fields, and what
// c holds. A field that the write left alone is read from the row under key;
// Key is nil for a new row, whose field then has a default that the database
// fills in, and the link is what the write is refused for.
func (t *Table) parted(ctx context.Context, q Querier, c *Column, columns []string, values []any, key any) (any, bool) {
	names := append([]string{c.Quoted}, c.Pairs...)
	args := make([]any, len(names))
	written, missing := false, false
	for i, name := range names {
		at := slices.IndexFunc(columns, func(column string) bool { return strings.Trim(column, `"`) == strings.Trim(name, `"`) })
		if at < 0 {
			missing = true
			continue
		}
		args[i], written = values[at], true
	}
	if !written {
		return nil, false
	}
	if missing && key == nil {
		return args[0], args[0] != nil
	}
	if missing {
		row, err := q.QueryContext(ctx, "SELECT "+strings.Join(names, ", ")+" FROM "+t.Quoted+" WHERE "+t.Columns[t.Key].Quoted+" = ?1", key)
		if err != nil {
			return nil, false
		}
		held, targets := make([]any, len(names)), make([]any, len(names))
		for i := range held {
			targets[i] = &held[i]
		}
		found := row.Next() && row.Scan(targets...) == nil
		_ = row.Close()
		if !found {
			return nil, false
		}
		for i, name := range names {
			if !slices.ContainsFunc(columns, func(column string) bool { return strings.Trim(column, `"`) == strings.Trim(name, `"`) }) {
				args[i] = held[i]
			}
		}
	}
	if args[0] == nil {
		return nil, false
	}
	if c.RefTenantScoped {
		id, ok, _ := t.Engine.tenant(ctx, true)
		if !ok {
			return nil, false
		}
		args = append(args, id)
	}
	rows, err := q.QueryContext(ctx, c.Probe, args...)
	if err != nil {
		return nil, false
	}
	defer func() { _ = rows.Close() }()
	return args[0], !rows.Next()
}

// assigned are the columns sets assign a parameter of args, and the
// values they assign.
func assignedValues(sets []string, args []any) ([]string, []any) {
	var columns []string
	var values []any
	for _, set := range sets {
		column, param, ok := strings.Cut(set, " = ?")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(param)
		if err != nil || n < 1 || n > len(args) {
			continue
		}
		columns, values = append(columns, column), append(values, args[n-1])
	}
	return columns, values
}
