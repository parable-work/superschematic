package memorystore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

// ErrInvalidTenant is returned when tenant scoping receives a zero tenancy
// context or a tenant ID that is not a valid memorystore segment.
var ErrInvalidTenant = errors.New("memorystore: invalid tenant context")

// Prefixable is an optional interface implemented by stores (such as InProcess
// and Redis-backed stores) that can return a lightweight view sharing the same
// connection and backing storage under a distinct key/channel prefix.
type Prefixable interface {
	WithPrefix(prefix string) Store
}

// CheckSegment validates a single memorystore name segment (1..128 bytes,
// refusing ':', '*', '?', '[', ']', '@', '\', and control characters).
func CheckSegment(segment string) error {
	if err := ir.CheckMemoryStoreSegment(segment); err != nil {
		return fmt.Errorf("memorystore: %w", err)
	}
	return nil
}

// TenantPrefix returns the namespaced prefix "<storeName>@<tenantID>" after
// validating tc and its tenant ID segment.
func TenantPrefix(storeName string, tc tenancy.Context) (string, error) {
	if tc.IsZero() {
		return "", fmt.Errorf("%w: tenant context is required", ErrInvalidTenant)
	}
	tenantID := tc.TenantID()
	if err := CheckSegment(tenantID); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidTenant, err)
	}
	return storeName + "@" + tenantID, nil
}

// tenantMarker opens the name of a ref scoped to a tenant. No segment holds
// `@` (CheckSegment), so no declaration's name opens with it: a tenant's
// name is never a name outside every tenant, whatever the tenant is called.
const tenantMarker = "@"

// tenantRefName is name scoped to tenantID: `@<tenant>:<name>`.
func tenantRefName(tenantID, name string) string {
	return tenantMarker + tenantID + ":" + name
}

// ForTenant returns a tenant-isolated Store view over store for tc.
//
// When store implements Prefixable (such as *InProcess), every key and pub/sub
// channel is stored under "<store>@<tenant>:<ref.Name>". For any other Store
// implementation, ForTenant wraps every Ref as "@<tenant>:<ref.Name>", which
// FullName writes as the same "<store>@<tenant>:<ref.Name>", so tenant
// isolation is guaranteed across all backends.
//
// Closing the returned tenant view does not close the shared backing store.
func ForTenant(store Store, tc tenancy.Context) (Store, error) {
	if store == nil {
		return nil, ErrUnavailable
	}
	prefix, err := TenantPrefix(store.Name(), tc)
	if err != nil {
		return nil, err
	}
	if IsDisabled(store) {
		return Disabled(prefix), nil
	}
	if p, ok := store.(Prefixable); ok {
		return p.WithPrefix(prefix), nil
	}
	return &tenantStore{
		base:     store,
		tenantID: tc.TenantID(),
		prefix:   prefix,
	}, nil
}

// ForContext extracts the active tenancy.Context from ctx and returns a
// tenant-isolated Store view via ForTenant. It fails closed with
// ErrInvalidTenant when ctx carries no tenant context.
func ForContext(ctx context.Context, store Store) (Store, error) {
	tc, ok := tenancy.FromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("%w: no tenant context attached", ErrInvalidTenant)
	}
	return ForTenant(store, tc)
}

// KeyForTenant returns a copy of k whose Ref.Name is scoped to the tenant,
// "@<tenant>:<name>", for callers that target a shared Store directly. On
// that store it is the key the tenant's view (ForTenant) gives k.
func KeyForTenant(k Key, tc tenancy.Context) (Key, error) {
	if tc.IsZero() {
		return Key{}, fmt.Errorf("%w: tenant context is required", ErrInvalidTenant)
	}
	if err := CheckSegment(tc.TenantID()); err != nil {
		return Key{}, fmt.Errorf("%w: %w", ErrInvalidTenant, err)
	}
	if err := CheckRef(k.ref); err != nil {
		return Key{}, err
	}
	return Key{
		ref: Ref{
			Declaration: k.ref.Declaration,
			Name:        tenantRefName(tc.TenantID(), k.ref.Name),
		},
		ttl: k.ttl,
	}, nil
}

// MemberSetForTenant returns a copy of m whose Ref.Name is scoped to the
// tenant, "@<tenant>:<name>", for callers that target a shared Store
// directly. On that store it is the set the tenant's view gives m.
func MemberSetForTenant(m MemberSet, tc tenancy.Context) (MemberSet, error) {
	if tc.IsZero() {
		return MemberSet{}, fmt.Errorf("%w: tenant context is required", ErrInvalidTenant)
	}
	if err := CheckSegment(tc.TenantID()); err != nil {
		return MemberSet{}, fmt.Errorf("%w: %w", ErrInvalidTenant, err)
	}
	if err := CheckRef(m.ref); err != nil {
		return MemberSet{}, err
	}
	return MemberSet{
		ref: Ref{
			Declaration: m.ref.Declaration,
			Name:        tenantRefName(tc.TenantID(), m.ref.Name),
		},
		ttl:        m.ttl,
		maxMembers: m.maxMembers,
	}, nil
}

// ChannelForTenant returns a copy of c whose Ref.Name is scoped to the
// tenant, "@<tenant>:<name>", for callers that target a shared Store
// directly. On that store it is the channel the tenant's view gives c.
func ChannelForTenant[T any](c Channel[T], tc tenancy.Context) (Channel[T], error) {
	if tc.IsZero() {
		return Channel[T]{}, fmt.Errorf("%w: tenant context is required", ErrInvalidTenant)
	}
	if err := CheckSegment(tc.TenantID()); err != nil {
		return Channel[T]{}, fmt.Errorf("%w: %w", ErrInvalidTenant, err)
	}
	if err := CheckRef(c.ref); err != nil {
		return Channel[T]{}, err
	}
	return Channel[T]{
		ref: Ref{
			Declaration: c.ref.Declaration,
			Name:        tenantRefName(tc.TenantID(), c.ref.Name),
		},
	}, nil
}

type tenantStore struct {
	base     Store
	tenantID string
	prefix   string
}

var (
	_ Store                 = (*tenantStore)(nil)
	_ MultiCounter          = (*tenantStore)(nil)
	_ decodeFailureRecorder = (*tenantStore)(nil)
)

func (s *tenantStore) Name() string    { return s.prefix }
func (s *tenantStore) Available() bool { return s.base.Available() }
func (s *tenantStore) Close() error    { return nil }

func (s *tenantStore) DecodeFailed(ctx context.Context, declaration string) {
	if r, ok := s.base.(decodeFailureRecorder); ok {
		r.DecodeFailed(ctx, declaration)
	}
}

func (s *tenantStore) scopeRef(ref Ref) (Ref, error) {
	if err := CheckRef(ref); err != nil {
		return Ref{}, err
	}
	return Ref{
		Declaration: ref.Declaration,
		Name:        tenantRefName(s.tenantID, ref.Name),
	}, nil
}

func (s *tenantStore) Publish(ctx context.Context, ref Ref, data []byte) error {
	scoped, err := s.scopeRef(ref)
	if err != nil {
		return err
	}
	return s.base.Publish(ctx, scoped, data)
}

func (s *tenantStore) Subscribe(ctx context.Context, ref Ref, h func(context.Context, []byte)) (Subscription, error) {
	scoped, err := s.scopeRef(ref)
	if err != nil {
		return nil, err
	}
	return s.base.Subscribe(ctx, scoped, h)
}

func (s *tenantStore) Increment(ctx context.Context, ref Ref, ttl time.Duration) (int64, error) {
	scoped, err := s.scopeRef(ref)
	if err != nil {
		return 0, err
	}
	return s.base.Increment(ctx, scoped, ttl)
}

func (s *tenantStore) Count(ctx context.Context, ref Ref) (int64, error) {
	scoped, err := s.scopeRef(ref)
	if err != nil {
		return 0, err
	}
	return s.base.Count(ctx, scoped)
}

func (s *tenantStore) Counts(ctx context.Context, refs ...Ref) ([]int64, error) {
	scoped := make([]Ref, len(refs))
	for i, ref := range refs {
		var err error
		if scoped[i], err = s.scopeRef(ref); err != nil {
			return nil, err
		}
	}
	return Counts(ctx, s.base, scoped...)
}

func (s *tenantStore) Claim(ctx context.Context, ref Ref, ttl time.Duration) (bool, error) {
	scoped, err := s.scopeRef(ref)
	if err != nil {
		return false, err
	}
	return s.base.Claim(ctx, scoped, ttl)
}

func (s *tenantStore) Delete(ctx context.Context, ref Ref) error {
	scoped, err := s.scopeRef(ref)
	if err != nil {
		return err
	}
	return s.base.Delete(ctx, scoped)
}

func (s *tenantStore) Add(ctx context.Context, ref Ref, member string, ttl time.Duration, maxMembers int) error {
	scoped, err := s.scopeRef(ref)
	if err != nil {
		return err
	}
	return s.base.Add(ctx, scoped, member, ttl, maxMembers)
}

func (s *tenantStore) Remove(ctx context.Context, ref Ref, member string) error {
	scoped, err := s.scopeRef(ref)
	if err != nil {
		return err
	}
	return s.base.Remove(ctx, scoped, member)
}

func (s *tenantStore) Members(ctx context.Context, ref Ref, maxMembers int) ([]string, error) {
	scoped, err := s.scopeRef(ref)
	if err != nil {
		return nil, err
	}
	return s.base.Members(ctx, scoped, maxMembers)
}
