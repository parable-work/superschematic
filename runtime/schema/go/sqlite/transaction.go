package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/ormutil"
)

// DSN is the data source name of the SQLite file at path, as
// modernc.org/sqlite reads it: write-ahead logging, so readers read beside
// the writer; a busy timeout, so a write waits for another connection's
// lock; foreign keys on; and transactions that begin IMMEDIATE, so one that
// reads before it writes takes the write lock as it begins.
func DSN(path string) string {
	return "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate"
}

// TxOptions binds the generated transaction state to a SQLite commit.
// A database with link pairs can defer foreign key errors until COMMIT.
type TxOptions struct {
	Commit              *ormutil.Commit
	HoldSignals         func(*sql.Tx) func()
	ReportSignals       func()
	DeferredConstraints bool
}

// Within runs fn in its own transaction. A callback failure or panic
// rolls back. Signals and after-commit hooks run only after a commit.
func Within(ctx context.Context, db *sql.DB, opts TxOptions, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	if opts.HoldSignals != nil {
		defer opts.HoldSignals(tx)()
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback()
			panic(p)
		}
	}()
	if err := fn(tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			return ormutil.RollbackErrorWithContextCause(rbErr, err)
		}
		return err
	}
	started := time.Now()
	if err := tx.Commit(); err != nil {
		if opts.DeferredConstraints {
			err = Failure(err)
		}
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	if opts.Commit != nil {
		opts.Commit.Succeeded(ctx, time.Since(started), opts.ReportSignals)
	}
	return nil
}

// Savepoint runs nested work at depth. A rollback drops the nested
// signals but keeps the enclosing transaction's after-commit hooks.
func Savepoint(ctx context.Context, tx *sql.Tx, depth int, fn func() error, rolledBack func()) error {
	savepoint := fmt.Sprintf("sp_%d", depth)
	if _, err := tx.ExecContext(ctx, "SAVEPOINT "+savepoint); err != nil {
		return fmt.Errorf("failed to begin savepoint: %w", err)
	}
	if err := fn(); err != nil {
		if _, rbErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+savepoint); rbErr != nil {
			return fmt.Errorf("failed to roll back to savepoint: %w (original error: %v)", rbErr, err)
		}
		if rolledBack != nil {
			rolledBack()
		}
		if _, rlErr := tx.ExecContext(ctx, "RELEASE SAVEPOINT "+savepoint); rlErr != nil {
			return fmt.Errorf("failed to release savepoint: %w (original error: %v)", rlErr, err)
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT "+savepoint); err != nil {
		return fmt.Errorf("failed to release savepoint: %w", err)
	}
	return nil
}
