// Package credentials shares the refresh policy for the runtime's
// remote credentials. Each source has its own cache.
package credentials

import (
	"context"
	"errors"
	"sync"
	"time"
)

const refreshBefore = 5 * time.Minute

// Cache holds a single credential. Its zero value is ready for use.
type Cache[T any] struct {
	mu       sync.Mutex
	held     *request[T]
	fetching *request[T]
}

type request[T any] struct {
	done    chan struct{}
	value   T
	expires time.Time
	err     error
}

func (r *request[T]) valid(at time.Time) bool {
	return r != nil && (r.expires.IsZero() || at.Before(r.expires))
}

// Get refreshes five minutes early. During that window other callers
// can still use the unexpired credential, even if refresh fails. A zero
// expiry denotes non-expiring credentials. A caller forcing a fresh
// credential has had the old one refused and invalidates it immediately.
func (c *Cache[T]) Get(ctx context.Context, fresh bool, now func() time.Time, fetch func() (T, time.Time, error)) (T, error) {
	var zero T
	for {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		c.mu.Lock()
		if fresh {
			c.held = nil
			fresh = false
		}
		held, pending := c.held, c.fetching
		at := now()
		if held.valid(at) && (pending != nil || held.valid(at.Add(refreshBefore))) {
			c.mu.Unlock()
			return held.value, nil
		}
		if pending != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return zero, ctx.Err()
			case <-pending.done:
				// Don't retry merely because a freshly issued token is short lived.
				if pending.err == nil && pending.valid(now()) {
					return pending.value, nil
				}
				if pending.err != nil && !errors.Is(pending.err, context.Canceled) && !errors.Is(pending.err, context.DeadlineExceeded) {
					return zero, pending.err
				}
				continue
			}
		}
		r := &request[T]{done: make(chan struct{})}
		c.fetching = r
		c.mu.Unlock()

		r.value, r.expires, r.err = fetch()
		c.mu.Lock()
		at = now()
		if r.err == nil && !r.valid(at) {
			r.err = errors.New("credential provider returned an expired credential")
		}
		if r.err == nil {
			c.held = r
		}
		held = c.held
		c.fetching = nil
		close(r.done)
		c.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if held.valid(at) {
			return held.value, nil
		}
		return zero, r.err
	}
}
