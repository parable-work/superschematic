// Package tenancy provides an opaque, non-deserializable tenant context and
// HTTP middleware for row-level multi-tenancy (#923).
//
// A Context cannot be constructed from arbitrary client input or deserialized
// from JSON or text: it is created only by trusted runtime entrypoints
// (Middleware, RestoreForWorker, and NewForTest).
package tenancy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxTenantIDBytes is the maximum allowed UTF-8 byte length of a tenant ID.
const MaxTenantIDBytes = 128

// ErrCannotDeserialize is returned whenever JSON or text unmarshaling attempts
// to populate a tenancy.Context from untrusted input.
var ErrCannotDeserialize = errors.New("tenancy.Context cannot be deserialized from client input")

// ErrInvalidTenantID is wrapped by CheckTenantID when a tenant ID violates the
// syntactic or safety rules.
var ErrInvalidTenantID = errors.New("tenancy: invalid tenant id")

// ResolvedFrom records how a Context was established.
type ResolvedFrom string

const (
	ResolvedHost        ResolvedFrom = "host"
	ResolvedPathPrefix  ResolvedFrom = "path-prefix"
	ResolvedIssuerClaim ResolvedFrom = "issuer-claim"
	ResolvedWorker      ResolvedFrom = "worker"
	ResolvedTest        ResolvedFrom = "test"
)

// Context holds the active tenant for a request or background job.
//
// Its fields are unexported and its UnmarshalJSON / UnmarshalText methods
// unconditionally fail with ErrCannotDeserialize so that client payloads can
// never forge a tenant scope.
type Context struct {
	tenantID     string
	resolvedFrom ResolvedFrom
	host         string
}

// TenantID returns the resolved tenant identifier, or "" for the zero Context.
func (c Context) TenantID() string { return c.tenantID }

// ResolvedFrom returns how this tenant context was established.
func (c Context) ResolvedFrom() ResolvedFrom { return c.resolvedFrom }

// Host returns the normalized request host associated with this context, if any.
func (c Context) Host() string { return c.host }

// IsZero reports whether c carries no tenant identifier.
func (c Context) IsZero() bool { return c.tenantID == "" }

// UnmarshalJSON always fails with ErrCannotDeserialize.
func (c *Context) UnmarshalJSON([]byte) error { return ErrCannotDeserialize }

// UnmarshalText always fails with ErrCannotDeserialize.
func (c *Context) UnmarshalText([]byte) error { return ErrCannotDeserialize }

// memoryStoreDelimiters are characters reserved by memorystore key/channel
// naming and globbing, forbidden inside tenant IDs.
const memoryStoreDelimiters = ":*?[]@"

// CheckTenantID validates that id is a safe tenant identifier: 1 to 128 valid
// UTF-8 bytes, with no control bytes (<0x20 or 0x7f), no whitespace, no path
// separators or traversal ('/', '\\', "..", "."), and no memorystore delimiter
// characters (':', '*', '?', '[', ']', '@').
func CheckTenantID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: must not be empty", ErrInvalidTenantID)
	}
	if len(id) > MaxTenantIDBytes {
		return fmt.Errorf("%w: length %d exceeds maximum %d bytes", ErrInvalidTenantID, len(id), MaxTenantIDBytes)
	}
	if !utf8.ValidString(id) {
		return fmt.Errorf("%w: must be valid UTF-8", ErrInvalidTenantID)
	}
	if id == "." || strings.Contains(id, "..") {
		return fmt.Errorf("%w: must not contain path traversal segments", ErrInvalidTenantID)
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("%w: contains control byte 0x%02x at offset %d", ErrInvalidTenantID, b, i)
		}
		if b == '/' || b == '\\' {
			return fmt.Errorf("%w: contains path separator %q at offset %d", ErrInvalidTenantID, b, i)
		}
		if strings.IndexByte(memoryStoreDelimiters, b) >= 0 {
			return fmt.Errorf("%w: contains reserved delimiter %q at offset %d", ErrInvalidTenantID, b, i)
		}
	}
	for _, r := range id {
		if unicode.IsSpace(r) {
			return fmt.Errorf("%w: must not contain whitespace", ErrInvalidTenantID)
		}
	}
	return nil
}

type tenantContextKey struct{}
type systemBypassKey struct{}

// WithContext returns a derived context carrying tc.
// If tc is zero, WithContext leaves any existing tenant unset (stores the zero
// value so FromContext reports false).
func WithContext(ctx context.Context, tc Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, tenantContextKey{}, tc)
}

// FromContext extracts the active Context from ctx, returning false if none is
// attached or if the attached Context is zero.
func FromContext(ctx context.Context) (Context, bool) {
	if ctx == nil {
		return Context{}, false
	}
	tc, ok := ctx.Value(tenantContextKey{}).(Context)
	if !ok || tc.IsZero() {
		return Context{}, false
	}
	return tc, true
}

// WithSystemBypass marks ctx as an explicit system-level bypass for trusted
// internal lookups (such as host-to-tenant resolution or cross-tenant workers).
func WithSystemBypass(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, systemBypassKey{}, true)
}

// IsSystemBypass reports whether ctx carries an explicit system bypass marker.
func IsSystemBypass(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	bypass, ok := ctx.Value(systemBypassKey{}).(bool)
	return ok && bypass
}

// RestoreForWorker constructs a Context for a background worker processing a
// tenant-scoped queue message. It validates tenantID via CheckTenantID.
func RestoreForWorker(tenantID string) (Context, error) {
	if err := CheckTenantID(tenantID); err != nil {
		return Context{}, err
	}
	return Context{
		tenantID:     tenantID,
		resolvedFrom: ResolvedWorker,
	}, nil
}

// NewForTest constructs a Context for tests. It panics if tenantID is invalid.
func NewForTest(tenantID, host string) Context {
	if err := CheckTenantID(tenantID); err != nil {
		panic(fmt.Sprintf("tenancy.NewForTest: %v", err))
	}
	return Context{
		tenantID:     tenantID,
		resolvedFrom: ResolvedTest,
		host:         host,
	}
}
