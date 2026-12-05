package bucket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

// ErrInvalidObjectName is returned by a tenant-scoped Bucket when an object
// name or list prefix violates path safety rules (empty name, leading/trailing
// slash, path traversal segments, backslashes, or control/NUL bytes).
var ErrInvalidObjectName = errors.New("bucket: invalid object name")

// ErrInvalidTenant is returned when tenant scoping receives a zero tenancy
// context or an invalid tenant ID.
var ErrInvalidTenant = errors.New("bucket: invalid tenant context")

// TenantPrefix returns the bucket object prefix "tenants/<tenantID>/" for tc.
func TenantPrefix(tc tenancy.Context) (string, error) {
	if tc.IsZero() {
		return "", fmt.Errorf("%w: tenant context is required", ErrInvalidTenant)
	}
	if err := tenancy.CheckTenantID(tc.TenantID()); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidTenant, err)
	}
	return "tenants/" + tc.TenantID() + "/", nil
}

// ForTenant wraps b so every operation is strictly confined to
// "tenants/<tenantID>/". Returned object names have the tenant prefix stripped,
// and any object name attempting traversal or escaping the prefix is refused
// with ErrInvalidObjectName.
func ForTenant(b Bucket, tc tenancy.Context) (Bucket, error) {
	if b == nil {
		return nil, errors.New("bucket: nil bucket")
	}
	prefix, err := TenantPrefix(tc)
	if err != nil {
		return nil, err
	}
	return &tenantBucket{base: b, prefix: prefix}, nil
}

// ForContext extracts the active tenancy.Context from ctx and wraps b with
// ForTenant, failing closed if no tenant context is attached.
func ForContext(ctx context.Context, b Bucket) (Bucket, error) {
	tc, ok := tenancy.FromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("%w: no tenant context attached", ErrInvalidTenant)
	}
	return ForTenant(b, tc)
}

// ForTenantContent wraps b's underlying raw Bucket with ForTenant so
// content-addressed objects live at "tenants/<tenantID>/sha256/<hex>".
func ForTenantContent(b *ContentBucket, tc tenancy.Context) (*ContentBucket, error) {
	if b == nil {
		return nil, errors.New("bucket: nil content bucket")
	}
	scopedRaw, err := ForTenant(b.Raw(), tc)
	if err != nil {
		return nil, err
	}
	return NewContent(scopedRaw, b.MaxBytes()), nil
}

// ForContextContent extracts the active tenancy.Context from ctx and wraps b
// with ForTenantContent, failing closed if no tenant context is attached.
func ForContextContent(ctx context.Context, b *ContentBucket) (*ContentBucket, error) {
	tc, ok := tenancy.FromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("%w: no tenant context attached", ErrInvalidTenant)
	}
	return ForTenantContent(b, tc)
}

func checkTenantObjectName(prefix, name string, isListPrefix bool) error {
	if name == "" {
		if isListPrefix {
			return nil
		}
		return fmt.Errorf("%w: empty object name", ErrInvalidObjectName)
	}
	if len(prefix)+len(name) > 1024 {
		return fmt.Errorf("%w: object name exceeds maximum length", ErrInvalidObjectName)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("%w: contains control byte 0x%02x", ErrInvalidObjectName, c)
		}
		if c == '\\' {
			return fmt.Errorf("%w: contains backslash", ErrInvalidObjectName)
		}
	}
	if strings.HasPrefix(name, "/") {
		return fmt.Errorf("%w: leading slash is not allowed", ErrInvalidObjectName)
	}
	check := name
	if strings.HasSuffix(name, "/") {
		if !isListPrefix {
			return fmt.Errorf("%w: trailing slash is not allowed", ErrInvalidObjectName)
		}
		check = strings.TrimSuffix(name, "/")
		if check == "" {
			return fmt.Errorf("%w: bare slash is not allowed", ErrInvalidObjectName)
		}
	}
	for _, seg := range strings.Split(check, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: invalid path segment %q", ErrInvalidObjectName, seg)
		}
	}
	return nil
}

type tenantBucket struct {
	base   Bucket
	prefix string
}

var _ Bucket = (*tenantBucket)(nil)

func (t *tenantBucket) Name() string { return t.base.Name() }

func (t *tenantBucket) qualify(name string) (string, error) {
	if err := checkTenantObjectName(t.prefix, name, false); err != nil {
		return "", err
	}
	return t.prefix + name, nil
}

func (t *tenantBucket) strip(obj Object) (Object, bool) {
	if !strings.HasPrefix(obj.Name, t.prefix) {
		return Object{}, false
	}
	obj.Name = strings.TrimPrefix(obj.Name, t.prefix)
	return obj, true
}

func (t *tenantBucket) Put(ctx context.Context, name string, body io.Reader, opts PutOptions) (PutResult, error) {
	full, err := t.qualify(name)
	if err != nil {
		return PutResult{}, err
	}
	res, err := t.base.Put(ctx, full, body, opts)
	if err != nil {
		return PutResult{}, err
	}
	stripped, ok := t.strip(res.Object)
	if !ok {
		return PutResult{}, fmt.Errorf("bucket: put returned object outside tenant prefix")
	}
	res.Object = stripped
	return res, nil
}

func (t *tenantBucket) Head(ctx context.Context, name string) (Object, bool, error) {
	full, err := t.qualify(name)
	if err != nil {
		return Object{}, false, err
	}
	obj, found, err := t.base.Head(ctx, full)
	if err != nil || !found {
		return Object{}, false, err
	}
	stripped, ok := t.strip(obj)
	if !ok {
		return Object{}, false, nil
	}
	return stripped, true, nil
}

func (t *tenantBucket) Get(ctx context.Context, name string) (*Reader, error) {
	full, err := t.qualify(name)
	if err != nil {
		return nil, err
	}
	r, err := t.base.Get(ctx, full)
	if err != nil {
		return nil, err
	}
	stripped, ok := t.strip(r.Object)
	if !ok {
		_ = r.Close()
		return nil, ErrNotFound
	}
	r.Object = stripped
	return r, nil
}

func (t *tenantBucket) Delete(ctx context.Context, name string) error {
	full, err := t.qualify(name)
	if err != nil {
		return err
	}
	return t.base.Delete(ctx, full)
}

func (t *tenantBucket) List(ctx context.Context, opts ListOptions) (Page, error) {
	if err := checkTenantObjectName(t.prefix, opts.Prefix, true); err != nil {
		return Page{}, err
	}
	scopedOpts := opts
	scopedOpts.Prefix = t.prefix + opts.Prefix
	page, err := t.base.List(ctx, scopedOpts)
	if err != nil {
		return Page{}, err
	}
	filtered := make([]Object, 0, len(page.Objects))
	for _, obj := range page.Objects {
		if stripped, ok := t.strip(obj); ok {
			filtered = append(filtered, stripped)
		}
	}
	return Page{Objects: filtered, NextPageToken: page.NextPageToken}, nil
}

func (t *tenantBucket) SignedURL(ctx context.Context, name string, opts SignedURLOptions) (string, error) {
	full, err := t.qualify(name)
	if err != nil {
		return "", err
	}
	return t.base.SignedURL(ctx, full, opts)
}
