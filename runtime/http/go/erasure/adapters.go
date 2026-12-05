package erasure

import (
	"context"
	"errors"
	"io"

	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

// BucketObjectPurger adapts a runtime bucket.Bucket to ObjectPurger, using
// paginated LIST calls so unlinked pending uploads under the root prefix are
// always enumerated and purged (#926).
type BucketObjectPurger struct {
	Bucket   bucket.Bucket
	PageSize int
}

// ListObjects paginates over every object under prefix in Bucket.
func (p *BucketObjectPurger) ListObjects(ctx context.Context, _ RootRef, prefix string) ([]string, error) {
	if p == nil || p.Bucket == nil {
		return nil, nil
	}
	pageSize := p.PageSize
	if pageSize <= 0 {
		pageSize = bucket.DefaultPageSize
	}
	var keys []string
	token := ""
	for {
		page, err := p.Bucket.List(ctx, bucket.ListOptions{
			Prefix:    prefix,
			PageToken: token,
			PageSize:  pageSize,
		})
		if err != nil {
			return nil, err
		}
		for _, obj := range page.Objects {
			keys = append(keys, obj.Name)
		}
		if page.NextPageToken == "" {
			break
		}
		token = page.NextPageToken
	}
	return keys, nil
}

// DeleteObjects removes each key idempotently (ignoring ErrNotFound).
func (p *BucketObjectPurger) DeleteObjects(ctx context.Context, _ RootRef, keys []string) error {
	if p == nil || p.Bucket == nil {
		return nil
	}
	for _, key := range keys {
		err := p.Bucket.Delete(ctx, key)
		if err != nil && !errors.Is(err, bucket.ErrNotFound) {
			return err
		}
	}
	return nil
}

// InProcessMemoryStorePurger adapts *memorystore.InProcess to MemoryStorePurger.
type InProcessMemoryStorePurger struct {
	Store *memorystore.InProcess
}

// ListKeys returns every unexpired key matching prefix (either "<store>@<rootID>:"
// for tenant-prefixed stores or the provided prefix directly).
func (p *InProcessMemoryStorePurger) ListKeys(ctx context.Context, root RootRef, prefix string) ([]string, error) {
	if p == nil || p.Store == nil {
		return nil, nil
	}
	// If prefix already includes the store name (e.g. "cache@<tenant>:"), use it
	// directly; otherwise match "<storeName>@<rootID>:" as used by memorystore.ForTenant.
	effective := prefix
	if effective == "" || effective == root.RootID+":" {
		effective = p.Store.Name() + "@" + root.RootID + ":"
	}
	return p.Store.ListKeysWithPrefix(ctx, effective)
}

// DeleteKeys deletes the exact raw keys from the in-process store.
func (p *InProcessMemoryStorePurger) DeleteKeys(ctx context.Context, _ RootRef, keys []string) error {
	if p == nil || p.Store == nil {
		return nil
	}
	return p.Store.DeleteRawKeys(ctx, keys)
}

// GuardedBucket wraps a bucket.Bucket so every mutating operation (Put, Delete,
// and SignedURL for PUT uploads) acquires a heartbeated ServingWriteGuard for
// root before performing external storage I/O (#926).
type GuardedBucket struct {
	base  bucket.Bucket
	store LeaseStore
	root  RootRef
	opts  []GuardOption
}

// WrapBucket returns a bucket.Bucket protected by ServingWriteGuard for root.
func WrapBucket(b bucket.Bucket, store LeaseStore, root RootRef, opts ...GuardOption) bucket.Bucket {
	return &GuardedBucket{base: b, store: store, root: root, opts: opts}
}

func (g *GuardedBucket) Name() string { return g.base.Name() }

func (g *GuardedBucket) Put(ctx context.Context, name string, body io.Reader, opts bucket.PutOptions) (bucket.PutResult, error) {
	guard, err := AcquireServingWrite(ctx, g.store, g.root, "bucket.put:"+name, g.opts...)
	if err != nil {
		return bucket.PutResult{}, err
	}
	var res bucket.PutResult
	err = guard.Protect(ctx, func(pctx context.Context) error {
		var putErr error
		res, putErr = g.base.Put(pctx, name, body, opts)
		return putErr
	})
	return res, err
}

func (g *GuardedBucket) Head(ctx context.Context, name string) (bucket.Object, bool, error) {
	return g.base.Head(ctx, name)
}

func (g *GuardedBucket) Get(ctx context.Context, name string) (*bucket.Reader, error) {
	return g.base.Get(ctx, name)
}

func (g *GuardedBucket) Delete(ctx context.Context, name string) error {
	guard, err := AcquireServingWrite(ctx, g.store, g.root, "bucket.delete:"+name, g.opts...)
	if err != nil {
		return err
	}
	return guard.Protect(ctx, func(pctx context.Context) error {
		return g.base.Delete(pctx, name)
	})
}

func (g *GuardedBucket) List(ctx context.Context, opts bucket.ListOptions) (bucket.Page, error) {
	return g.base.List(ctx, opts)
}

func (g *GuardedBucket) SignedURL(ctx context.Context, name string, opts bucket.SignedURLOptions) (string, error) {
	if opts.Method == "PUT" || opts.Method == "POST" {
		guard, err := AcquireServingWrite(ctx, g.store, g.root, "bucket.signed_put:"+name, g.opts...)
		if err != nil {
			return "", err
		}
		var url string
		err = guard.Protect(ctx, func(pctx context.Context) error {
			var signErr error
			url, signErr = g.base.SignedURL(pctx, name, opts)
			return signErr
		})
		return url, err
	}
	return g.base.SignedURL(ctx, name, opts)
}

// NewWriteGuardHook builds a ServingWriteGuard callback compatible with
// rowrefs.Attachments.WithWriteGuard and @searchable indexers (#926).
// When resolveRootID is nil, it extracts the root ID from tenancy.FromContext(ctx),
// falling back to key.
func NewWriteGuardHook(store LeaseStore, rootType string, resolveRootID func(ctx context.Context, table, key string) string, opts ...GuardOption) func(ctx context.Context, table, key, operation string, fn func(context.Context) error) error {
	return func(ctx context.Context, table, key, operation string, fn func(context.Context) error) error {
		rootID := ""
		if resolveRootID != nil {
			rootID = resolveRootID(ctx, table, key)
		} else if tc, ok := tenancy.FromContext(ctx); ok && !tc.IsZero() {
			rootID = tc.TenantID()
		} else {
			rootID = key
		}
		if rootID == "" {
			return fn(ctx)
		}
		guard, err := AcquireServingWrite(ctx, store, RootRef{RootType: rootType, RootID: rootID}, operation, opts...)
		if err != nil {
			return err
		}
		return guard.Protect(ctx, fn)
	}
}
