package tenancy

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestHostCache(t *testing.T) {
	start := time.Now()
	at := start
	calls := 0
	lookup := cacheHosts(func(_ context.Context, host string) (string, bool, error) {
		calls++
		switch host {
		case "missing":
			return "", false, nil
		case "error":
			return "", false, errors.New("failed")
		case "invalid":
			return "bad:id", true, nil
		}
		return fmt.Sprintf("tenant-%d", calls), true, nil
	}, func() time.Time { return at })
	check := func(want string) {
		t.Helper()
		got, found, err := lookup(t.Context(), "example.org")
		if err != nil || !found || got != want {
			t.Fatalf("got %q, %t, %v, want %q", got, found, err, want)
		}
	}
	check("tenant-1")
	at = start.Add(hostTTL - time.Nanosecond)
	check("tenant-1")
	at = start.Add(hostTTL)
	check("tenant-2")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := lookup(ctx, "example.org"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled lookup returned %v", err)
	}
	for _, host := range []string{"missing", "error", "invalid"} {
		before := calls
		for range 2 {
			_, _, _ = lookup(t.Context(), host)
		}
		if calls != before+2 {
			t.Errorf("cached result for %s", host)
		}
	}
}

func TestHostCacheConcurrentExpiry(t *testing.T) {
	at := time.Now()
	started, release := make(chan struct{}), make(chan struct{})
	lookup := cacheHosts(func(_ context.Context, _ string) (string, bool, error) {
		select {
		case <-started:
			return "new", true, nil
		default:
			close(started)
			<-release
			return "old", true, nil
		}
	}, func() time.Time { return at })
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = lookup(t.Context(), "example.org")
	}()
	<-started
	at = at.Add(hostTTL)
	_, _, _ = lookup(t.Context(), "example.org")
	close(release)
	<-done
	if id, _, _ := lookup(t.Context(), "example.org"); id != "new" {
		t.Errorf("slow lookup overwrote the newer entry with %q", id)
	}
}
