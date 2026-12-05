// Package singleflight provides a coalescing cache with connection-checkout
// timestamping, bounded leader wait with fallback reads, and cross-replica
// revocation invalidation (#927).
package singleflight

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
)

const (
	// DefaultLeaderTimeout is the maximum time a follower waits on an in-flight
	// leader before running a fallback direct load.
	DefaultLeaderTimeout = 2 * time.Second

	// DefaultMaxEntries caps cached entries retained in memory.
	DefaultMaxEntries = 4096
)

// Options configures a SingleflightCache.
type Options struct {
	// TTL is the cache lifetime measured from DB connection checkout time.
	// Defaults to 0 (caching disabled; concurrent misses still coalesce).
	TTL time.Duration

	// LeaderTimeout bounds how long a follower waits on a leader before running
	// an independent fallback read. Defaults to DefaultLeaderTimeout.
	LeaderTimeout time.Duration

	// MaxEntries caps the number of stored entries. Defaults to DefaultMaxEntries.
	MaxEntries int

	// Now overrides the clock for tests; defaults to time.Now.
	Now func() time.Time

	// InvalidationStore optionally broadcasts revocations across replicas.
	InvalidationStore memorystore.Store

	// InvalidationRef is the MemoryStore channel ref for invalidation broadcasts.
	InvalidationRef memorystore.Ref

	// ReplicaID identifies this replica for local-echo deduplication.
	ReplicaID string
}

// LoadContext lets a loader stamp the exact instant a database connection was
// checked out from the pool so entry expiry is dated from checkout time (#927).
type LoadContext struct {
	mu           sync.Mutex
	checkedOutAt time.Time
	stamped      bool
	now          func() time.Time
}

// MarkCheckout records the DB connection checkout timestamp. Subsequent calls
// are no-ops. If at is zero, the cache clock is used.
func (c *LoadContext) MarkCheckout(at ...time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stamped {
		return
	}
	c.stamped = true
	if len(at) > 0 && !at[0].IsZero() {
		c.checkedOutAt = at[0]
		return
	}
	c.checkedOutAt = c.now()
}

func (c *LoadContext) checkoutTime(fallback time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stamped {
		return c.checkedOutAt
	}
	return fallback
}

type cacheEntry[V any] struct {
	value        V
	expiresAt    time.Time
	checkedOutAt time.Time
}

type inFlight[V any] struct {
	done       chan struct{}
	val        V
	err        error
	generation uint64
}

type invalidationMsg struct {
	Origin string `json:"origin"`
	Key    string `json:"key,omitempty"`
	All    bool   `json:"all,omitempty"`
}

// Cache is a thread-safe singleflight cache keyed by string with bounded leader
// wait, automatic fallback read on leader error/timeout, connection-checkout
// timestamping, and generation-fenced invalidation (#927).
type Cache[V any] struct {
	ttl               time.Duration
	leaderTimeout     time.Duration
	maxEntries        int
	now               func() time.Time
	invalidationStore memorystore.Store
	invalidationRef   memorystore.Ref
	replicaID         string

	mu              sync.Mutex
	entries         map[string]cacheEntry[V]
	entryOrder      []string
	inFlight        map[string]*inFlight[V]
	generations     map[string]uint64
	globalEpoch     uint64
	invalidationSub memorystore.Subscription
}

// New creates a new singleflight Cache with opts.
func New[V any](opts Options) *Cache[V] {
	ttl := opts.TTL
	if ttl < 0 {
		ttl = 0
	}
	leaderTimeout := opts.LeaderTimeout
	if leaderTimeout <= 0 {
		leaderTimeout = DefaultLeaderTimeout
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	replicaID := opts.ReplicaID
	if replicaID == "" {
		replicaID = uuid.NewString()
	}
	return &Cache[V]{
		ttl:               ttl,
		leaderTimeout:     leaderTimeout,
		maxEntries:        maxEntries,
		now:               now,
		invalidationStore: opts.InvalidationStore,
		invalidationRef:   opts.InvalidationRef,
		replicaID:         replicaID,
		entries:           make(map[string]cacheEntry[V]),
		inFlight:          make(map[string]*inFlight[V]),
		generations:       make(map[string]uint64),
	}
}

// TTL returns the configured cache TTL (0 means caching is disabled).
func (c *Cache[V]) TTL() time.Duration {
	return c.ttl
}

// GetOrLoad returns a fresh cached value, joins an in-flight leader for key
// (falling back to a direct read if the leader errors or times out), or leads
// the load for key.
func (c *Cache[V]) GetOrLoad(ctx context.Context, key string, load func(context.Context, *LoadContext) (V, error)) (V, error) {
	c.mu.Lock()
	if c.ttl > 0 {
		if entry, ok := c.entries[key]; ok {
			if c.now().Before(entry.expiresAt) {
				c.mu.Unlock()
				return entry.value, nil
			}
			delete(c.entries, key)
		}
	}
	if existing, ok := c.inFlight[key]; ok {
		c.mu.Unlock()
		return c.followLeader(ctx, key, existing, load)
	}
	gen := c.generationLocked(key)
	flight := &inFlight[V]{
		done:       make(chan struct{}),
		generation: gen,
	}
	c.inFlight[key] = flight
	c.mu.Unlock()

	return c.runLeader(ctx, key, flight, load)
}

func (c *Cache[V]) runLeader(
	ctx context.Context,
	key string,
	flight *inFlight[V],
	load func(context.Context, *LoadContext) (V, error),
) (V, error) {
	startTime := c.now()
	loadCtx := &LoadContext{now: c.now}
	val, err := load(ctx, loadCtx)

	c.mu.Lock()
	if err == nil && c.ttl > 0 && c.generationLocked(key) == flight.generation {
		checkout := loadCtx.checkoutTime(startTime)
		expiresAt := checkout.Add(c.ttl)
		if expiresAt.After(c.now()) {
			c.storeLocked(key, cacheEntry[V]{
				value:        val,
				expiresAt:    expiresAt,
				checkedOutAt: checkout,
			})
		}
	}
	if c.inFlight[key] == flight {
		delete(c.inFlight, key)
	}
	flight.val = val
	flight.err = err
	close(flight.done)
	c.mu.Unlock()

	return val, err
}

func (c *Cache[V]) followLeader(
	ctx context.Context,
	key string,
	flight *inFlight[V],
	load func(context.Context, *LoadContext) (V, error),
) (V, error) {
	timer := time.NewTimer(c.leaderTimeout)
	defer timer.Stop()

	select {
	case <-flight.done:
		if flight.err == nil {
			c.mu.Lock()
			sameGen := c.generationLocked(key) == flight.generation
			c.mu.Unlock()
			if sameGen {
				return flight.val, nil
			}
		}
	case <-timer.C:
		// Leader timed out: fall back to direct read.
	case <-ctx.Done():
		var zero V
		return zero, ctx.Err()
	}

	return c.runDirectFallback(ctx, key, load)
}

func (c *Cache[V]) runDirectFallback(
	ctx context.Context,
	key string,
	load func(context.Context, *LoadContext) (V, error),
) (V, error) {
	c.mu.Lock()
	startGen := c.generationLocked(key)
	c.mu.Unlock()

	startTime := c.now()
	loadCtx := &LoadContext{now: c.now}
	val, err := load(ctx, loadCtx)
	if err == nil && c.ttl > 0 {
		c.mu.Lock()
		if c.generationLocked(key) == startGen {
			checkout := loadCtx.checkoutTime(startTime)
			expiresAt := checkout.Add(c.ttl)
			if expiresAt.After(c.now()) {
				c.storeLocked(key, cacheEntry[V]{
					value:        val,
					expiresAt:    expiresAt,
					checkedOutAt: checkout,
				})
			}
		}
		c.mu.Unlock()
	}
	return val, err
}

// Invalidate removes key locally, fences in-flight leaders, and publishes a
// cross-replica invalidation message on MemoryStore when configured.
func (c *Cache[V]) Invalidate(ctx context.Context, key string) {
	c.invalidateLocal(key)
	c.publishInvalidation(ctx, invalidationMsg{Origin: c.replicaID, Key: key})
}

// InvalidateAll clears all cached entries locally, fences all in-flight
// leaders, and publishes a wildcard invalidation signal on MemoryStore.
func (c *Cache[V]) InvalidateAll(ctx context.Context) {
	c.invalidateAllLocal()
	c.publishInvalidation(ctx, invalidationMsg{Origin: c.replicaID, All: true})
}

// StartInvalidationListener subscribes to remote invalidations on the
// configured MemoryStore.
func (c *Cache[V]) StartInvalidationListener(ctx context.Context) error {
	if c.invalidationStore == nil || !c.invalidationStore.Available() {
		return nil
	}
	c.mu.Lock()
	if c.invalidationSub != nil {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	sub, err := c.invalidationStore.Subscribe(ctx, c.invalidationRef, func(_ context.Context, data []byte) {
		var msg invalidationMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			return
		}
		if msg.Origin == c.replicaID {
			return
		}
		if msg.All {
			c.invalidateAllLocal()
		} else if msg.Key != "" {
			c.invalidateLocal(msg.Key)
		}
	})
	if err != nil {
		return fmt.Errorf("subscribe invalidations: %w", err)
	}
	c.mu.Lock()
	c.invalidationSub = sub
	c.mu.Unlock()
	return nil
}

// Close stops listening for remote invalidations and clears local entries.
func (c *Cache[V]) Close() error {
	c.mu.Lock()
	sub := c.invalidationSub
	c.invalidationSub = nil
	c.mu.Unlock()
	c.invalidateAllLocal()
	if sub != nil {
		return sub.Close()
	}
	return nil
}

func (c *Cache[V]) generationLocked(key string) uint64 {
	return c.generations[key] + c.globalEpoch
}

func (c *Cache[V]) invalidateLocal(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	delete(c.inFlight, key)
	c.generations[key]++
	c.mu.Unlock()
}

func (c *Cache[V]) invalidateAllLocal() {
	c.mu.Lock()
	clear(c.entries)
	c.entryOrder = c.entryOrder[:0]
	clear(c.inFlight)
	c.globalEpoch++
	c.mu.Unlock()
}

func (c *Cache[V]) publishInvalidation(ctx context.Context, msg invalidationMsg) {
	if c.invalidationStore == nil || !c.invalidationStore.Available() {
		return
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_ = c.invalidationStore.Publish(ctx, c.invalidationRef, raw)
}

func (c *Cache[V]) storeLocked(key string, entry cacheEntry[V]) {
	if _, exists := c.entries[key]; !exists {
		if len(c.entries) >= c.maxEntries && len(c.entryOrder) > 0 {
			oldest := c.entryOrder[0]
			c.entryOrder = c.entryOrder[1:]
			delete(c.entries, oldest)
		}
		c.entryOrder = append(c.entryOrder, key)
	}
	c.entries[key] = entry
}
