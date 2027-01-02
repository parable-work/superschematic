package redisstore

import (
	"context"
	"errors"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

func TestRedisStoreWithPrefixIsolation(t *testing.T) {
	base := &redisStore{prefix: "cache"}
	tcAlpha := tenancy.NewForTest("tenant-alpha", "alpha.example.test")
	scoped, err := memorystore.ForTenant(base, tcAlpha)
	if err != nil {
		t.Fatalf("ForTenant: %v", err)
	}
	if _, ok := scoped.(*prefixedRedisStore); !ok {
		t.Fatalf("expected *prefixedRedisStore from Prefixable fast path, got %T", scoped)
	}
	if got := scoped.Name(); got != "cache@tenant-alpha" {
		t.Fatalf("scoped.Name() = %q, want %q", got, "cache@tenant-alpha")
	}
	ref := memorystore.Ref{Declaration: "rate", Name: "rate:k"}
	if got := memorystore.FullName(scoped.Name(), ref); got != "cache@tenant-alpha:rate:k" {
		t.Fatalf("FullName = %q, want %q", got, "cache@tenant-alpha:rate:k")
	}
	// Closing a tenant view must not close the shared base store.
	if err := scoped.Close(); err != nil {
		t.Fatalf("scoped.Close: %v", err)
	}
	if base.closed.Load() {
		t.Fatalf("closing tenant view closed the shared redisStore")
	}
	// ForContext must fail closed without a tenant in context.
	if _, err := memorystore.ForContext(context.Background(), base); !errors.Is(err, memorystore.ErrInvalidTenant) {
		t.Fatalf("ForContext without tenant = %v, want ErrInvalidTenant", err)
	}
}
