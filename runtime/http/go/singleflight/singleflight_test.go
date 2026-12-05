package singleflight_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/singleflight"
)

func TestSingleflightCoalescingCheckoutTimestampFallbackAndInvalidation(t *testing.T) {
	var nowMu sync.Mutex
	curNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	cache := singleflight.New[[]string](singleflight.Options{
		TTL:           100 * time.Millisecond,
		LeaderTimeout: 40 * time.Millisecond,
		Now:           nowFn,
	})

	// 1. 50 concurrent misses coalesce to 1 DB read.
	var dbReads atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, 50)
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := cache.GetOrLoad(context.Background(), "alice", func(_ context.Context, lc *singleflight.LoadContext) ([]string, error) {
				dbReads.Add(1)
				// Wait 20ms for connection pool before checkout.
				advance(20 * time.Millisecond)
				lc.MarkCheckout(nowFn()) // expires at +120ms
				time.Sleep(10 * time.Millisecond)
				// Query takes 60ms.
				advance(60 * time.Millisecond) // curNow at +80ms
				return []string{"team-a", "team-b"}, nil
			})
			if err != nil {
				errs <- err
				return
			}
			if len(got) != 2 || got[0] != "team-a" {
				errs <- errors.New("unexpected teams")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if dbReads.Load() != 1 {
		t.Fatalf("expected 1 coalesced DB read, got %d", dbReads.Load())
	}

	// 2. Connection-checkout timestamping: +30ms (total +110ms < +120ms) is still cached.
	advance(30 * time.Millisecond)
	_, err := cache.GetOrLoad(context.Background(), "alice", func(_ context.Context, _ *singleflight.LoadContext) ([]string, error) {
		dbReads.Add(1)
		return nil, nil
	})
	if err != nil || dbReads.Load() != 1 {
		t.Fatalf("expected cache hit before checkout+TTL, reads=%d err=%v", dbReads.Load(), err)
	}

	// Advance +15ms (total +125ms >= +120ms): expired even though only 45ms elapsed after query completion!
	advance(15 * time.Millisecond)
	_, err = cache.GetOrLoad(context.Background(), "alice", func(_ context.Context, lc *singleflight.LoadContext) ([]string, error) {
		dbReads.Add(1)
		lc.MarkCheckout(nowFn())
		return []string{"team-a"}, nil
	})
	if err != nil || dbReads.Load() != 2 {
		t.Fatalf("expected reload after checkout+TTL, reads=%d err=%v", dbReads.Load(), err)
	}

	// 3. Leader timeout triggers automatic fallback read.
	var slowCalls atomic.Int64
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		_, _ = cache.GetOrLoad(context.Background(), "slow-key", func(_ context.Context, _ *singleflight.LoadContext) ([]string, error) {
			slowCalls.Add(1)
			time.Sleep(120 * time.Millisecond)
			return []string{"slow"}, nil
		})
	}()
	time.Sleep(5 * time.Millisecond)
	got, err := cache.GetOrLoad(context.Background(), "slow-key", func(_ context.Context, _ *singleflight.LoadContext) ([]string, error) {
		slowCalls.Add(1)
		return []string{"fallback"}, nil
	})
	if err != nil || len(got) != 1 || got[0] != "fallback" {
		t.Fatalf("expected fallback on leader timeout, got=%v err=%v", got, err)
	}
	<-leaderDone
	if slowCalls.Load() != 2 {
		t.Fatalf("expected leader + fallback = 2 calls, got %d", slowCalls.Load())
	}

	// 4. Default TTL 0 disables caching.
	noCache := singleflight.New[int](singleflight.Options{})
	if noCache.TTL() != 0 {
		t.Fatalf("expected default TTL 0, got %v", noCache.TTL())
	}
	var count atomic.Int64
	v1, _ := noCache.GetOrLoad(context.Background(), "k", func(_ context.Context, _ *singleflight.LoadContext) (int, error) {
		return int(count.Add(1)), nil
	})
	v2, _ := noCache.GetOrLoad(context.Background(), "k", func(_ context.Context, _ *singleflight.LoadContext) (int, error) {
		return int(count.Add(1)), nil
	})
	if v1 != 1 || v2 != 2 {
		t.Fatalf("expected no caching with TTL=0, got %d then %d", v1, v2)
	}

	// 5. Cross-replica MemoryStore invalidation.
	store := memorystore.NewInProcess("auth-inv")
	ref := memorystore.Ref{Declaration: "auth-inv", Name: "auth-inv:teams"}
	rep1 := singleflight.New[string](singleflight.Options{
		TTL:               time.Minute,
		InvalidationStore: store,
		InvalidationRef:   ref,
		ReplicaID:         "r1",
	})
	rep2 := singleflight.New[string](singleflight.Options{
		TTL:               time.Minute,
		InvalidationStore: store,
		InvalidationRef:   ref,
		ReplicaID:         "r2",
	})
	if err := rep1.StartInvalidationListener(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := rep2.StartInvalidationListener(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = rep1.Close()
		_ = rep2.Close()
	}()

	var r2Loads atomic.Int64
	loadR2 := func(_ context.Context, _ *singleflight.LoadContext) (string, error) {
		if r2Loads.Add(1) == 1 {
			return "v1", nil
		}
		return "v2", nil
	}
	got1, _ := rep2.GetOrLoad(context.Background(), "bob", loadR2)
	got2, _ := rep2.GetOrLoad(context.Background(), "bob", loadR2)
	if got1 != "v1" || got2 != "v1" {
		t.Fatalf("expected cached v1, got %q %q", got1, got2)
	}
	rep1.Invalidate(context.Background(), "bob")
	time.Sleep(25 * time.Millisecond)
	got3, _ := rep2.GetOrLoad(context.Background(), "bob", loadR2)
	if got3 != "v2" {
		t.Fatalf("expected reloaded v2 after remote invalidation, got %q", got3)
	}
}
