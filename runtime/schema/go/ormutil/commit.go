package ormutil

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// CommitHook is work that runs once after a transaction commits (D166).
// Several writes of the transaction can add to one hook
// (Tx.AfterCommitHook).
type CommitHook interface {
	AfterCommit(ctx context.Context)
}

// Commit holds ordered callbacks shared by an outer transaction and
// all of its savepoints. Its zero value is ready for use.
type Commit struct {
	after    []func(context.Context)
	hooks    map[any]CommitHook
	duration time.Duration
}

// Add schedules fn once, after a successful commit.
func (c *Commit) Add(fn func(context.Context)) {
	c.after = append(c.after, fn)
}

// Hook returns a shared hook by key, registering its callback once.
func (c *Commit) Hook(key any, newHook func() CommitHook) CommitHook {
	if hook, held := c.hooks[key]; held {
		return hook
	}
	hook := newHook()
	if c.hooks == nil {
		c.hooks = map[any]CommitHook{}
	}
	c.hooks[key] = hook
	c.Add(hook.AfterCommit)
	return hook
}

// Duration is the time spent committing, zero until commit succeeds.
func (c *Commit) Duration() time.Duration { return c.duration }

// Succeeded records the commit time and reports any behavior signals
// before the callbacks, so each callback sees the completed transaction.
func (c *Commit) Succeeded(ctx context.Context, duration time.Duration, report func()) {
	c.duration = duration
	if report != nil {
		report()
	}
	for _, fn := range c.after {
		fn(ctx)
	}
}

// RollbackErrorWithContextCause is the error of a transaction whose rollback
// failed after its function failed with callbackErr. A rollback on a
// cancelled or expired context fails too, and its error need not wrap the
// context's, so the error joins context.Canceled or
// context.DeadlineExceeded when callbackErr is one: errors.Is then finds
// why the transaction stopped.
func RollbackErrorWithContextCause(rollbackErr, callbackErr error) error {
	err := fmt.Errorf("failed to rollback transaction: %w (original error: %v)", rollbackErr, callbackErr)
	if errors.Is(callbackErr, context.Canceled) {
		err = errors.Join(err, context.Canceled)
	}
	if errors.Is(callbackErr, context.DeadlineExceeded) {
		err = errors.Join(err, context.DeadlineExceeded)
	}
	return err
}
