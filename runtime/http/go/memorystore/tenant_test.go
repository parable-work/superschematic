package memorystore_test

import (
	"context"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForTenant_InProcessIsolation(t *testing.T) {
	backing := memorystore.NewInProcess("shopcache")
	defer func() { _ = backing.Close() }()

	tenantA := tenancy.NewForTest("tenant-alpha", "alpha.example.com")
	tenantB := tenancy.NewForTest("tenant-beta", "beta.example.com")

	storeA, err := memorystore.ForTenant(backing, tenantA)
	require.NoError(t, err)
	storeB, err := memorystore.ForTenant(backing, tenantB)
	require.NoError(t, err)

	assert.Equal(t, "shopcache@tenant-alpha", storeA.Name())
	assert.Equal(t, "shopcache@tenant-beta", storeB.Name())

	ctx := context.Background()
	name, err := memorystore.Name("item-views", "sku-1")
	require.NoError(t, err)
	key := memorystore.NewKey("item-views", name, time.Minute)

	// Counter isolation: Increment / Count / Counts / Delete
	n, err := key.Increment(ctx, storeA)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	n, err = key.Increment(ctx, storeA)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n)

	gotB, err := key.Count(ctx, storeB)
	require.NoError(t, err)
	assert.Equal(t, int64(0), gotB, "tenant B must not see tenant A's counter")

	gotBase, err := key.Count(ctx, backing)
	require.NoError(t, err)
	assert.Equal(t, int64(0), gotBase, "unscoped backing store must not collide with tenant keys")

	nB, err := key.Increment(ctx, storeB)
	require.NoError(t, err)
	assert.Equal(t, int64(1), nB)

	countsA, err := memorystore.Counts(ctx, storeA, key.Ref())
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, countsA)
	countsB, err := memorystore.Counts(ctx, storeB, key.Ref())
	require.NoError(t, err)
	assert.Equal(t, []int64{1}, countsB)

	// Deleting key in tenant B does not delete key in tenant A.
	require.NoError(t, key.Delete(ctx, storeB))
	gotA, err := key.Count(ctx, storeA)
	require.NoError(t, err)
	assert.Equal(t, int64(2), gotA)
	gotB, err = key.Count(ctx, storeB)
	require.NoError(t, err)
	assert.Equal(t, int64(0), gotB)

	// Claim isolation
	claimName, err := memorystore.Name("job-lock", "daily")
	require.NoError(t, err)
	claimKey := memorystore.NewKey("job-lock", claimName, time.Minute)

	claimedA, err := claimKey.Claim(ctx, storeA)
	require.NoError(t, err)
	assert.True(t, claimedA)

	claimedA2, err := claimKey.Claim(ctx, storeA)
	require.NoError(t, err)
	assert.False(t, claimedA2)

	claimedB, err := claimKey.Claim(ctx, storeB)
	require.NoError(t, err)
	assert.True(t, claimedB, "tenant B must be able to claim the same key independently")

	// Pub/Sub isolation
	chanName, err := memorystore.Name("stock-changed", "sku-1")
	require.NoError(t, err)
	ch := memorystore.NewChannel[string]("stock-changed", chanName)

	gotMsgA := make(chan string, 4)
	gotMsgB := make(chan string, 4)
	subA, err := ch.Subscribe(ctx, storeA, func(_ context.Context, msg string) { gotMsgA <- msg })
	require.NoError(t, err)
	defer func() { _ = subA.Close() }()

	subB, err := ch.Subscribe(ctx, storeB, func(_ context.Context, msg string) { gotMsgB <- msg })
	require.NoError(t, err)
	defer func() { _ = subB.Close() }()

	require.NoError(t, ch.Publish(ctx, storeA, "only-for-alpha"))
	require.NoError(t, ch.Publish(ctx, storeB, "only-for-beta"))

	select {
	case m := <-gotMsgA:
		assert.Equal(t, "only-for-alpha", m)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for tenant A message")
	}
	select {
	case m := <-gotMsgB:
		assert.Equal(t, "only-for-beta", m)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for tenant B message")
	}
	// Ensure neither subscriber received the other tenant's message.
	select {
	case extra := <-gotMsgA:
		t.Fatalf("tenant A unexpectedly received %q", extra)
	case extra := <-gotMsgB:
		t.Fatalf("tenant B unexpectedly received %q", extra)
	case <-time.After(30 * time.Millisecond):
	}

	// Closing a tenant view must not close the shared backing store.
	require.NoError(t, storeA.Close())
	assert.True(t, backing.Available())
	assert.True(t, storeB.Available())
}

// nonPrefixableStore wraps a Store without exposing Prefixable so tests verify
// the generic Ref-rewriting fallback wrapper as well.
type nonPrefixableStore struct {
	inner memorystore.Store
}

func (n nonPrefixableStore) Name() string    { return n.inner.Name() }
func (n nonPrefixableStore) Available() bool { return n.inner.Available() }
func (n nonPrefixableStore) Publish(ctx context.Context, ref memorystore.Ref, data []byte) error {
	return n.inner.Publish(ctx, ref, data)
}
func (n nonPrefixableStore) Subscribe(ctx context.Context, ref memorystore.Ref, h func(context.Context, []byte)) (memorystore.Subscription, error) {
	return n.inner.Subscribe(ctx, ref, h)
}
func (n nonPrefixableStore) Increment(ctx context.Context, ref memorystore.Ref, ttl time.Duration) (int64, error) {
	return n.inner.Increment(ctx, ref, ttl)
}
func (n nonPrefixableStore) Count(ctx context.Context, ref memorystore.Ref) (int64, error) {
	return n.inner.Count(ctx, ref)
}
func (n nonPrefixableStore) Claim(ctx context.Context, ref memorystore.Ref, ttl time.Duration) (bool, error) {
	return n.inner.Claim(ctx, ref, ttl)
}
func (n nonPrefixableStore) Delete(ctx context.Context, ref memorystore.Ref) error {
	return n.inner.Delete(ctx, ref)
}
func (n nonPrefixableStore) Add(ctx context.Context, ref memorystore.Ref, member string, ttl time.Duration, maxMembers int) error {
	return n.inner.Add(ctx, ref, member, ttl, maxMembers)
}
func (n nonPrefixableStore) Remove(ctx context.Context, ref memorystore.Ref, member string) error {
	return n.inner.Remove(ctx, ref, member)
}
func (n nonPrefixableStore) Members(ctx context.Context, ref memorystore.Ref, maxMembers int) ([]string, error) {
	return n.inner.Members(ctx, ref, maxMembers)
}
func (n nonPrefixableStore) Close() error { return n.inner.Close() }

func TestForTenant_GenericStoreWrapperIsolation(t *testing.T) {
	backing := memorystore.NewInProcess("extcache")
	defer func() { _ = backing.Close() }()
	wrapped := nonPrefixableStore{inner: backing}

	storeA, err := memorystore.ForTenant(wrapped, tenancy.NewForTest("tenant-a", ""))
	require.NoError(t, err)
	storeB, err := memorystore.ForTenant(wrapped, tenancy.NewForTest("tenant-b", ""))
	require.NoError(t, err)

	ctx := context.Background()
	name, err := memorystore.Name("rate-bucket", "login")
	require.NoError(t, err)
	key := memorystore.NewKey("rate-bucket", name, time.Minute)

	_, err = key.Increment(ctx, storeA)
	require.NoError(t, err)

	countA, err := key.Count(ctx, storeA)
	require.NoError(t, err)
	countB, err := key.Count(ctx, storeB)
	require.NoError(t, err)
	assert.Equal(t, int64(1), countA)
	assert.Equal(t, int64(0), countB)
}

func TestForTenant_ValidationAndErrors(t *testing.T) {
	backing := memorystore.NewInProcess("shopcache")
	defer func() { _ = backing.Close() }()

	// Zero tenant context is rejected.
	_, err := memorystore.ForTenant(backing, tenancy.Context{})
	require.ErrorIs(t, err, memorystore.ErrInvalidTenant)

	// Missing context fails closed.
	_, err = memorystore.ForContext(context.Background(), backing)
	require.ErrorIs(t, err, memorystore.ErrInvalidTenant)

	// Nil store returns ErrUnavailable.
	_, err = memorystore.ForTenant(nil, tenancy.NewForTest("tenant-a", ""))
	require.ErrorIs(t, err, memorystore.ErrUnavailable)

	// Disabled store stays disabled with namespaced name.
	disabledScoped, err := memorystore.ForTenant(memorystore.Disabled("cache"), tenancy.NewForTest("tenant-a", ""))
	require.NoError(t, err)
	assert.True(t, memorystore.IsDisabled(disabledScoped))
	assert.Equal(t, "cache@tenant-a", disabledScoped.Name())

	// CheckSegment rejects every memorystore delimiter and control character.
	for _, bad := range []string{"", "a:b", "a*b", "a?b", "a[0]", "a]b", "a@b", `a\b`, "a\x00b", "a\x1fb", "a\x7fb"} {
		assert.Error(t, memorystore.CheckSegment(bad), "expected segment %q to be rejected", bad)
	}
}

// TestForTenant_SetIsolation: a set's members are kept apart by tenant,
// through a store's own prefixed view, through the wrapper of a store
// that has none, and through MemberSetForTenant on the shared store.
func TestForTenant_SetIsolation(t *testing.T) {
	ctx := context.Background()
	name, err := memorystore.Name("page-viewers", "p1")
	require.NoError(t, err)
	viewers := memorystore.NewMemberSet("page-viewers", name, time.Minute, 8)
	for _, kind := range []string{"prefixable", "wrapped"} {
		t.Run(kind, func(t *testing.T) {
			backing := memorystore.NewInProcess("shop-cache")
			defer func() { _ = backing.Close() }()
			var shared memorystore.Store = backing
			if kind == "wrapped" {
				shared = nonPrefixableStore{inner: backing}
			}
			storeA, err := memorystore.ForTenant(shared, tenancy.NewForTest("tenant-a", ""))
			require.NoError(t, err)
			storeB, err := memorystore.ForTenant(shared, tenancy.NewForTest("tenant-b", ""))
			require.NoError(t, err)

			require.NoError(t, viewers.Add(ctx, storeA, "ada"))
			require.NoError(t, viewers.Add(ctx, storeB, "bob"))
			require.NoError(t, viewers.Add(ctx, storeB, "cy"))
			require.NoError(t, viewers.Remove(ctx, storeB, "cy"))
			gotA, err := viewers.Members(ctx, storeA)
			require.NoError(t, err)
			gotB, err := viewers.Members(ctx, storeB)
			require.NoError(t, err)
			gotShared, err := viewers.Members(ctx, shared)
			require.NoError(t, err)
			assert.Equal(t, []string{"ada"}, gotA)
			assert.Equal(t, []string{"bob"}, gotB)
			assert.Empty(t, gotShared)

			require.NoError(t, viewers.Delete(ctx, storeA))
			gotA, err = viewers.Members(ctx, storeA)
			require.NoError(t, err)
			gotB, err = viewers.Members(ctx, storeB)
			require.NoError(t, err)
			assert.Empty(t, gotA)
			assert.Equal(t, []string{"bob"}, gotB)
		})
	}

	backing := memorystore.NewInProcess("shop-cache")
	defer func() { _ = backing.Close() }()
	scoped, err := memorystore.MemberSetForTenant(viewers, tenancy.NewForTest("tenant-a", ""))
	require.NoError(t, err)
	assert.Equal(t, "@tenant-a:page-viewers:p1", scoped.Name())
	assert.Equal(t, time.Minute, scoped.TTL())
	assert.Equal(t, 8, scoped.MaxMembers())
	require.NoError(t, scoped.Add(ctx, backing, "ada"))
	got, err := viewers.Members(ctx, backing)
	require.NoError(t, err)
	assert.Empty(t, got)
	_, err = memorystore.MemberSetForTenant(viewers, tenancy.Context{})
	require.ErrorIs(t, err, memorystore.ErrInvalidTenant)
	_, err = memorystore.MemberSetForTenant(memorystore.MemberSet{}, tenancy.NewForTest("tenant-a", ""))
	require.Error(t, err)
}

// A tenant's name opens with `@<tenant>:`, which no declaration's name can,
// so a tenant's key, set or channel is its own whatever the tenant is
// called: here the tenant has a declaration's name, and that declaration's
// first part has another declaration's name.
func TestTenantNamesAreApartFromNamesOutsideEveryTenant(t *testing.T) {
	ctx := context.Background()
	tenant := tenancy.NewForTest("hits", "")

	plainName, err := memorystore.Name("hits", "views")
	require.NoError(t, err)
	plain := memorystore.NewKey("hits", plainName, time.Minute)
	viewsName, err := memorystore.Name("views")
	require.NoError(t, err)
	views := memorystore.NewKey("views", viewsName, time.Minute)

	stores := map[string]func(*memorystore.InProcess) memorystore.Store{
		"built-in":        func(s *memorystore.InProcess) memorystore.Store { return s },
		"takes no prefix": func(s *memorystore.InProcess) memorystore.Store { return nonPrefixableStore{inner: s} },
	}
	for name, wrap := range stores {
		t.Run(name, func(t *testing.T) {
			backing := memorystore.NewInProcess("cache")
			defer func() { _ = backing.Close() }()
			store := wrap(backing)

			_, err := plain.Increment(ctx, store)
			require.NoError(t, err)

			// The key the definition scopes to the tenant, on the shared store.
			scoped, err := memorystore.KeyForTenant(views, tenant)
			require.NoError(t, err)
			assert.Equal(t, "@hits:views", scoped.Name())
			assert.Equal(t, "cache@hits:views", memorystore.FullName(store.Name(), scoped.Ref()))
			got, err := scoped.Increment(ctx, store)
			require.NoError(t, err)
			assert.Equal(t, int64(1), got, "the tenant's key counts from its own first increment")

			// The tenant's view of the store holds the same key.
			view, err := memorystore.ForTenant(store, tenant)
			require.NoError(t, err)
			got, err = views.Count(ctx, view)
			require.NoError(t, err)
			assert.Equal(t, int64(1), got, "the view and the scoped key are one key")
			got, err = views.Increment(ctx, view)
			require.NoError(t, err)
			assert.Equal(t, int64(2), got)

			got, err = plain.Count(ctx, store)
			require.NoError(t, err)
			assert.Equal(t, int64(1), got, "the key outside every tenant keeps its own count")
		})
	}
}

func TestTenantSetsAndChannelsAreApartFromNamesOutsideEveryTenant(t *testing.T) {
	ctx := context.Background()
	tenant := tenancy.NewForTest("page-viewers", "")
	backing := memorystore.NewInProcess("cache")
	defer func() { _ = backing.Close() }()

	plainName, err := memorystore.Name("page-viewers", "online")
	require.NoError(t, err)
	plain := memorystore.NewMemberSet("page-viewers", plainName, time.Minute, 8)
	onlineName, err := memorystore.Name("online")
	require.NoError(t, err)
	online := memorystore.NewMemberSet("online", onlineName, time.Minute, 8)

	scoped, err := memorystore.MemberSetForTenant(online, tenant)
	require.NoError(t, err)
	require.NoError(t, scoped.Add(ctx, backing, "ada"))
	got, err := plain.Members(ctx, backing)
	require.NoError(t, err)
	assert.Empty(t, got)
	view, err := memorystore.ForTenant(backing, tenant)
	require.NoError(t, err)
	got, err = online.Members(ctx, view)
	require.NoError(t, err)
	assert.Equal(t, []string{"ada"}, got)

	ch, err := memorystore.ChannelForTenant(memorystore.NewChannel[string]("online", onlineName), tenant)
	require.NoError(t, err)
	assert.Equal(t, "@page-viewers:online", ch.Name())
	assert.Equal(t, "cache@page-viewers:online", memorystore.FullName(backing.Name(), ch.Ref()))
}
