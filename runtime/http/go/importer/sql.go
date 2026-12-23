package importer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

// postgresTx is a generated ORM's transaction on Postgres, and sqliteTx one
// on SQLite.
type postgresTx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

type sqliteTx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// values are a statement's, the tenant's key after them on a tenant's tables.
func (i *imports[T]) values(ctx context.Context, args []any) ([]any, error) {
	if !i.plan.Tenant {
		return args, nil
	}
	tenant, ok := tenancy.FromContext(ctx)
	if !ok {
		return nil, errors.New("importer: the import tables are tenant-scoped and need a tenant in the context")
	}
	key := tenant.TenantID()
	if id, err := uuid.Parse(key); err == nil {
		key = id.String()
	}
	return append(args, key), nil
}

// exec runs a statement, and answers how many rows it changed.
func (i *imports[T]) exec(ctx context.Context, tx T, query string, args ...any) (int64, error) {
	args, err := i.values(ctx, args)
	if err != nil {
		return 0, err
	}
	return i.execute(ctx, tx, query, args)
}

func (i *imports[T]) execute(ctx context.Context, tx T, query string, args []any) (int64, error) {
	if i.SQLite {
		on, ok := any(tx).(sqliteTx)
		if !ok {
			return 0, fmt.Errorf("importer: %T is no SQLite transaction", tx)
		}
		done, err := on.ExecContext(ctx, query, args...)
		if err != nil {
			return 0, err
		}
		return done.RowsAffected()
	}
	on, ok := any(tx).(postgresTx)
	if !ok {
		return 0, fmt.Errorf("importer: %T is no Postgres transaction", tx)
	}
	tag, err := on.Exec(ctx, query, args...)
	return tag.RowsAffected(), err
}

// texts are the rows of a statement that answers one column of text.
func (i *imports[T]) texts(ctx context.Context, tx T, query string, args []any) (texts []string, err error) {
	if i.SQLite {
		on, ok := any(tx).(sqliteTx)
		if !ok {
			return nil, fmt.Errorf("importer: %T is no SQLite transaction", tx)
		}
		rows, err := on.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var text string
			if err := rows.Scan(&text); err != nil {
				return nil, err
			}
			texts = append(texts, text)
		}
		return texts, rows.Err()
	}
	on, ok := any(tx).(postgresTx)
	if !ok {
		return nil, fmt.Errorf("importer: %T is no Postgres transaction", tx)
	}
	rows, err := on.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// read reads an import, nil for none.
func (i *imports[T]) read(ctx context.Context, tx T, query string, args ...any) (*run, error) {
	args, err := i.values(ctx, args)
	if err != nil {
		return nil, err
	}
	texts, err := i.texts(ctx, tx, query, args)
	if err != nil || len(texts) == 0 {
		return nil, err
	}
	held := &run{}
	if err := json.Unmarshal([]byte(texts[0]), held); err != nil {
		return nil, fmt.Errorf("importer: read an import: %w", err)
	}
	return held, nil
}
