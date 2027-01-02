package ormutil

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TxHooks binds the transaction machinery to one ORM's optional tenant
// and signal handlers. The zero value runs a plain transaction.
type TxHooks struct {
	Setup  func(context.Context, pgx.Tx) error
	Hold   func(pgx.Tx) func()
	Commit *Commit
	Report func()
	// OnError translates a callback error after a successful rollback.
	OnError func(error) error
}

// Transaction begins one transaction (or a pgx savepoint), runs setup
// before exposing it to fn and delivers hooks only after commit succeeds.
func Transaction(ctx context.Context, begin func(context.Context) (pgx.Tx, error), hooks TxHooks, fn func(pgx.Tx) error) error {
	tx, err := begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(ctx)
			panic(p)
		}
	}()
	if hooks.Setup != nil {
		if err := hooks.Setup(ctx, tx); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
	}
	if hooks.Hold != nil {
		defer hooks.Hold(tx)()
	}
	if err := fn(tx); err != nil {
		if rbErr := tx.Rollback(ctx); rbErr != nil {
			return RollbackErrorWithContextCause(rbErr, err)
		}
		if hooks.OnError != nil {
			return hooks.OnError(err)
		}
		return err
	}
	started := time.Now()
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	if hooks.Commit != nil {
		hooks.Commit.Succeeded(ctx, time.Since(started), hooks.Report)
	}
	return nil
}

// Savepoint runs fn in a named savepoint and releases it on success or
// after rollback. Only pending behavior signals are discarded by undo.
// User hooks belong to the outer transaction, even on a nested rollback.
func Savepoint(ctx context.Context, tx pgx.Tx, savepoint, rollbackTo, release string, undo func(), fn func() error) error {
	if _, err := tx.Exec(ctx, savepoint); err != nil {
		return fmt.Errorf("failed to begin savepoint: %w", err)
	}
	if err := fn(); err != nil {
		if _, rbErr := tx.Exec(ctx, rollbackTo); rbErr != nil {
			return fmt.Errorf("failed to roll back to savepoint: %w (original error: %v)", rbErr, err)
		}
		if undo != nil {
			undo()
		}
		if _, rlErr := tx.Exec(ctx, release); rlErr != nil {
			return fmt.Errorf("failed to release savepoint: %w (original error: %v)", rlErr, err)
		}
		return err
	}
	if _, err := tx.Exec(ctx, release); err != nil {
		return fmt.Errorf("failed to release savepoint: %w", err)
	}
	return nil
}

// uniqueViolationCode is the Postgres SQLSTATE unique_violation: an insert or
// an update broke a unique constraint or a unique index.
const uniqueViolationCode = "23505"

// UniqueViolation returns the Postgres error that err wraps when it is a
// unique_violation (SQLSTATE 23505), through %w and errors.Join. Read its
// TableName or ConstraintName to tell which rule refused the write. Use
// IsUniqueViolation when the constraint name is enough.
func UniqueViolation(err error) (*pgconn.PgError, bool) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolationCode {
		return pgErr, true
	}
	return nil, false
}

// IsUniqueViolation reports whether err wraps a Postgres unique_violation
// (SQLSTATE 23505). With constraint names, it also requires that the
// violated constraint or index is one of them.
func IsUniqueViolation(err error, constraints ...string) bool {
	pgErr, ok := UniqueViolation(err)
	if !ok {
		return false
	}
	return len(constraints) == 0 || slices.Contains(constraints, pgErr.ConstraintName)
}
