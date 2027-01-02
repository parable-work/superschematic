package moderation

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/sqldialect"
)

// tenantColumn holds a row's tenant in a @tenantScoped table (#923).
const tenantColumn = "tenant_id"

const setTenantSQL = "SELECT set_config('app.tenant_id', $1, true)"

// querier is a *sql.DB or a *sql.Tx.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func mark(postgres bool, n int) string {
	if postgres {
		return sqldialect.Postgres.Placeholder(n)
	}
	return "?"
}

// tenantOf is the id of ctx's tenant, "" for none. A mark for the ORM's
// reads across tenants (tenancy.WithSystemBypass) is no tenant.
func tenantOf(ctx context.Context) string {
	tc, _ := tenancy.FromContext(ctx)
	return tc.TenantID()
}

// within runs fn over db: on Postgres, with a tenant in ctx, in a
// transaction that names it to row-level security.
func within(ctx context.Context, db *sql.DB, postgres bool, fn func(q querier) error) error {
	if !postgres || tenantOf(ctx) == "" {
		return fn(db)
	}
	return transact(ctx, db, postgres, fn)
}

// transact runs fn in a transaction of db, which commits when fn returns
// nil and on Postgres names ctx's tenant to row-level security.
func transact(ctx context.Context, db *sql.DB, postgres bool, fn func(q querier) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if tenant := tenantOf(ctx); postgres && tenant != "" {
		if _, err := tx.ExecContext(ctx, setTenantSQL, tenant); err != nil {
			return fmt.Errorf("moderation: set the tenant: %w", err)
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// scopes holds, by a table's SQL name, whether its rows are a tenant's:
// whether it has a tenant_id column, once a statement has asked.
type scopes struct{ held sync.Map }

func (s *scopes) known(table string) (scoped, ok bool) {
	held, ok := s.held.Load(table)
	if !ok {
		return false, false
	}
	return held.(bool), true
}

// learn holds what the columns of table say. A table with none is not there
// yet, and is asked of again.
func (s *scopes) learn(table string, columns []string) bool {
	scoped := slices.Contains(columns, tenantColumn)
	if len(columns) > 0 {
		s.held.Store(table, scoped)
	}
	return scoped
}

// postgresColumnsSQL reads the columns of the table $1 names from the
// catalog, which a role that may only insert into the table reads too.
const postgresColumnsSQL = `SELECT attname::text FROM pg_attribute WHERE attrelid = to_regclass($1) AND attnum > 0 AND NOT attisdropped`

func (s *scopes) of(ctx context.Context, q querier, postgres bool, table string) (bool, error) {
	if scoped, ok := s.known(table); ok {
		return scoped, nil
	}
	query, name := `SELECT name FROM pragma_table_info(?)`, table
	if postgres {
		query, name = postgresColumnsSQL, sqldialect.QuoteIdent(table)
	}
	rows, err := q.QueryContext(ctx, query, name)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	var columns []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return false, err
		}
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return s.learn(table, columns), nil
}

// andTenant is the condition that keeps a statement to tenant, whose id it
// adds to args; none for "", of a table that is no tenant's. A statement
// names the tenant beside row-level security, since SQLite has none and a
// Postgres role may bypass it.
func andTenant(postgres bool, tenant string, args *[]any) string {
	if tenant == "" {
		return ""
	}
	*args = append(*args, tenant)
	return fmt.Sprintf(" AND %s = %s", sqldialect.QuoteIdent(tenantColumn), mark(postgres, len(*args)))
}

// tenantOver is the tenant a statement of the service over table names, ""
// for a table that is no tenant's. It refuses a tenant's table with no
// tenant.
func (s *Service) tenantOver(ctx context.Context, q querier, table string) (string, error) {
	scoped, err := s.scopes.of(ctx, q, s.opts.Postgres, table)
	if err != nil || !scoped {
		return "", err
	}
	tenant := tenantOf(ctx)
	if tenant == "" {
		return "", &ProblemError{Status: http.StatusForbidden, Code: "forbidden", Message: "Tenant context is required"}
	}
	return tenant, nil
}

// cell is a column of a row and its value.
type cell struct {
	column string
	value  any
}

// insert writes row into table, in ctx's tenant where the table is a
// tenant's.
func (s *Service) insert(ctx context.Context, q querier, table string, row []cell) error {
	tenant, err := s.tenantOver(ctx, q, table)
	if err != nil {
		return err
	}
	if tenant != "" {
		row = append(row, cell{tenantColumn, tenant})
	}
	columns, marks, args := make([]string, len(row)), make([]string, len(row)), make([]any, len(row))
	for i, c := range row {
		columns[i], marks[i], args[i] = sqldialect.QuoteIdent(c.column), s.ph(i+1), c.value
	}
	_, err = q.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", sqldialect.QuoteIdent(table), strings.Join(columns, ", "), strings.Join(marks, ", ")), args...)
	return err
}

// tenantORM is a generated ORM's Postgres database with tables of a
// tenant's: WithinTenant runs fn in a transaction that names the tenant of
// ctx, or the one the database is bound to, to row-level security, with ctx
// in that tenant.
type tenantORM interface {
	WithinTenant(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error
}

// sqliteTenantORM is tenantORM on SQLite, which has no row-level security
// and so takes no transaction.
type sqliteTenantORM interface {
	WithinTenant(ctx context.Context, fn func(ctx context.Context, db *sql.DB) error) error
}

// pgxBeginner is a pgx pool or connection.
type pgxBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// scoped reports whether the reader's restrictions are a tenant's.
func (r *pgxRestrictionReader) scoped(ctx context.Context) (bool, error) {
	if scoped, ok := r.scopes.known(r.table); ok {
		return scoped, nil
	}
	rows, err := r.db.Query(ctx, postgresColumnsSQL, sqldialect.QuoteIdent(r.table))
	if err != nil {
		return false, err
	}
	columns, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	return r.scopes.learn(r.table, columns), nil
}

// withinTenant runs fn over the reader's database in ctx's tenant, and
// names it to row-level security.
func (r *pgxRestrictionReader) withinTenant(ctx context.Context, fn func(ctx context.Context, q pgxQuerier) error) error {
	switch db := r.db.(type) {
	case tenantORM:
		return db.WithinTenant(ctx, func(ctx context.Context, tx pgx.Tx) error { return fn(ctx, tx) })
	case pgxBeginner:
		tenant := tenantOf(ctx)
		if tenant == "" {
			break
		}
		return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, setTenantSQL, tenant); err != nil {
				return fmt.Errorf("moderation: set the tenant: %w", err)
			}
			return fn(ctx, tx)
		})
	}
	return fn(ctx, r.db)
}
