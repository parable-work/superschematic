package erasure

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultLeaseTTL is the default short TTL of a ServingWriteGuard lease.
	DefaultLeaseTTL = 30 * time.Second
	// DefaultHeartbeatInterval is how often the background heartbeat renews
	// expires_at while an external side effect is in flight.
	DefaultHeartbeatInterval = 10 * time.Second
)

// GuardOption customizes AcquireServingWrite.
type GuardOption func(*guardConfig)

type guardConfig struct {
	ttl       time.Duration
	heartbeat time.Duration
	holder    string
}

// WithLeaseTTL sets the lease TTL (defaults to 30s).
func WithLeaseTTL(d time.Duration) GuardOption {
	return func(c *guardConfig) {
		if d > 0 {
			c.ttl = d
		}
	}
}

// WithHeartbeatInterval sets the background heartbeat interval (defaults to 10s).
func WithHeartbeatInterval(d time.Duration) GuardOption {
	return func(c *guardConfig) {
		if d > 0 {
			c.heartbeat = d
		}
	}
}

// WithHolder sets the replica/holder identifier recorded on the lease row.
func WithHolder(holder string) GuardOption {
	return func(c *guardConfig) {
		if holder != "" {
			c.holder = holder
		}
	}
}

// ServingWriteGuard holds a heartbeated serving-write lease for a root around
// an external side effect (bucket upload/write, search indexing, channel send)
// without holding an open DB connection during external I/O (#926).
type ServingWriteGuard struct {
	store     LeaseStore
	lease     ServingLease
	root      RootRef
	ttl       time.Duration
	heartbeat time.Duration

	ctx       context.Context
	cancel    context.CancelFunc
	stopHB    chan struct{}
	hbDone    chan struct{}
	lost      atomic.Bool
	lostMu    sync.Mutex
	lostErr   error
	closeOnce sync.Once
}

// AcquireServingWrite checks that root is not fenced, inserts a short-TTL
// serving_leases row in one quick DB call (immediately releasing the DB pool
// connection), and spawns a background heartbeat goroutine that extends
// expires_at until Release is called or the lease is lost.
func AcquireServingWrite(ctx context.Context, store LeaseStore, root RootRef, operation string, opts ...GuardOption) (*ServingWriteGuard, error) {
	if store == nil {
		return nil, errors.New("erasure: nil LeaseStore")
	}
	if root.RootType == "" || root.RootID == "" {
		return nil, errors.New("erasure: rootType and rootId are required")
	}
	cfg := guardConfig{
		ttl:       DefaultLeaseTTL,
		heartbeat: DefaultHeartbeatInterval,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.holder == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "replica"
		}
		cfg.holder = fmt.Sprintf("%s:%d", host, os.Getpid())
	}
	if cfg.heartbeat >= cfg.ttl {
		cfg.heartbeat = cfg.ttl / 3
		if cfg.heartbeat <= 0 {
			cfg.heartbeat = time.Millisecond
		}
	}

	lease, err := store.AcquireServingLease(ctx, root, operation, cfg.holder, cfg.ttl)
	if err != nil {
		return nil, err
	}

	gctx, cancel := context.WithCancel(context.Background())
	g := &ServingWriteGuard{
		store:     store,
		lease:     lease,
		root:      root,
		ttl:       cfg.ttl,
		heartbeat: cfg.heartbeat,
		ctx:       gctx,
		cancel:    cancel,
		stopHB:    make(chan struct{}),
		hbDone:    make(chan struct{}),
	}
	go g.runHeartbeat()
	return g, nil
}

// Lease returns the acquired ServingLease metadata.
func (g *ServingWriteGuard) Lease() ServingLease {
	return g.lease
}

// Context returns a context that is cancelled immediately when the lease is
// released or when heartbeat renewal fails / the root enters fenced.
func (g *ServingWriteGuard) Context() context.Context {
	return g.ctx
}

// Lost reports whether the heartbeat lost the lease.
func (g *ServingWriteGuard) Lost() bool {
	return g.lost.Load()
}

// LostErr returns the error that caused heartbeat loss, if any.
func (g *ServingWriteGuard) LostErr() error {
	g.lostMu.Lock()
	defer g.lostMu.Unlock()
	return g.lostErr
}

// Verify checks that this guard's lease is still unreleased, unexpired, and
// that the root has not entered fenced.
func (g *ServingWriteGuard) Verify(ctx context.Context) error {
	if g.lost.Load() {
		if err := g.LostErr(); err != nil {
			return err
		}
		return ErrLeaseLost
	}
	alive, err := g.store.IsServingLeaseAlive(ctx, g.lease.ID, g.root)
	if err != nil {
		return err
	}
	if !alive {
		g.markLost(ErrLeaseLost)
		return ErrLeaseLost
	}
	return nil
}

// Protect runs fn protected by this ServingWriteGuard:
//  1. Verifies lease validity before executing the external I/O.
//  2. Runs fn with a context cancelled immediately if caller ctx cancels OR
//     if the background heartbeat loses the lease (racing I/O against lease loss).
//  3. Verifies post-condition (lease still alive) after fn returns.
//  4. Releases the lease on finish.
func (g *ServingWriteGuard) Protect(ctx context.Context, fn func(ctx context.Context) error) error {
	defer func() { _ = g.Release(context.Background()) }()

	if err := g.Verify(ctx); err != nil {
		return err
	}

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	// Propagate guard lease loss immediately into runCtx.
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-g.ctx.Done():
			runCancel()
		case <-runCtx.Done():
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		errCh <- fn(runCtx)
	}()

	var fnErr error
	var leaseLost bool
	select {
	case fnErr = <-errCh:
	case <-g.ctx.Done():
		runCancel()
		fnErr = <-errCh
		leaseLost = true
	}
	runCancel()
	<-watchDone

	if leaseLost {
		if err := g.LostErr(); err != nil {
			return err
		}
		if fnErr != nil {
			return fmt.Errorf("%w: %w", ErrLeaseLost, fnErr)
		}
		return ErrLeaseLost
	}

	if fnErr != nil {
		return fnErr
	}
	// Verify post-condition before declaring the side effect landed safely.
	if err := g.Verify(ctx); err != nil {
		return err
	}
	return nil
}

// Release stops the background heartbeat and releases the lease row in the DB.
// Safe to call multiple times.
func (g *ServingWriteGuard) Release(ctx context.Context) error {
	var releaseErr error
	g.closeOnce.Do(func() {
		close(g.stopHB)
		g.cancel()
		<-g.hbDone
		if ctx == nil {
			ctx = context.Background()
		}
		releaseErr = g.store.ReleaseServingLease(ctx, g.lease.ID)
	})
	return releaseErr
}

func (g *ServingWriteGuard) markLost(err error) {
	g.lostMu.Lock()
	if g.lostErr == nil {
		g.lostErr = err
	}
	g.lostMu.Unlock()
	g.lost.Store(true)
	g.cancel()
}

func (g *ServingWriteGuard) runHeartbeat() {
	defer close(g.hbDone)
	ticker := time.NewTicker(g.heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-g.stopHB:
			return
		case <-ticker.C:
			hbCtx, cancel := context.WithTimeout(context.Background(), g.heartbeat)
			_, err := g.store.RenewServingLease(hbCtx, g.lease.ID, g.root, g.ttl)
			cancel()
			if err != nil {
				if IsRootFencedError(err) {
					g.markLost(ErrRootFenced)
				} else {
					g.markLost(fmt.Errorf("%w: %v", ErrLeaseLost, err))
				}
				return
			}
		}
	}
}
