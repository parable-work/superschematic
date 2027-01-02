package credentials

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestCacheRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache Cache[string]
		ctx := t.Context()
		unavailable := errors.New("unavailable")
		calls := 0
		block := make(chan struct{})
		fetch := func() (string, time.Time, error) {
			calls++
			if calls == 1 {
				return "held", time.Now().Add(time.Hour), nil
			}
			<-block
			return "", time.Time{}, unavailable
		}
		get := func() (string, error) { return cache.Get(ctx, false, time.Now, fetch) }
		if v, err := get(); err != nil || v != "held" {
			t.Fatal(v, err)
		}
		time.Sleep(time.Hour - refreshBefore)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if v, err := get(); err != nil || v != "held" {
				t.Errorf("failed early refresh: %q %v", v, err)
			}
		}()
		synctest.Wait()
		if v, err := get(); err != nil || v != "held" || calls != 2 {
			t.Fatalf("concurrent refresh %q, %v, calls %d", v, err, calls)
		}
		close(block)
		<-done
		time.Sleep(refreshBefore)
		if v, err := get(); v != "" || !errors.Is(err, unavailable) {
			t.Fatalf("expired fallback %q, %v", v, err)
		}
	})
}

func TestWaiterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache Cache[string]
		calls := 0
		block := make(chan struct{})
		fetch := func() (string, time.Time, error) {
			calls++
			<-block
			return "short", time.Now().Add(time.Minute), nil
		}
		get := func(ctx context.Context) (string, error) { return cache.Get(ctx, false, time.Now, fetch) }
		done := make(chan struct{})
		go func() {
			defer close(done)
			if v, err := get(t.Context()); v != "short" || err != nil {
				t.Errorf("fetch %q %v", v, err)
			}
		}()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wait := make(chan error, 1)
		go func() { _, err := get(ctx); wait <- err }()
		go func() {
			if v, err := get(t.Context()); v != "short" || err != nil {
				t.Errorf("waiter %q %v", v, err)
			}
		}()
		synctest.Wait()
		cancel()
		if err := <-wait; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(block)
		<-done
		synctest.Wait()
		if calls != 1 {
			t.Fatalf("concurrent fetches %d", calls)
		}
	})
}
