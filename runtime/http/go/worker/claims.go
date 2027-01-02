package worker

import (
	"context"
	"fmt"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

// Claim is the metadata common to every generated queue claim. The handler
// also receives the concrete claim, including the typed message.
type Claim interface {
	Meta() (id, token string, attempt int, traceparent, tenantID string)
}

// TenantPolicy specifies how the handler obtains its tenant. A malformed
// tenant on a scoped queue fails that message without calling the handler.
type TenantPolicy uint8

const (
	// NoTenant leaves the worker's context unchanged.
	NoTenant TenantPolicy = iota + 1
	// RequireTenant restores the owning tenant for every message.
	RequireTenant
	// RestoreTenantIfPresent allows global messages on a behavior queue.
	RestoreTenantIfPresent
)

// FromClaims adapts a generated queue's Claim method to Queue.Claim.
// Restore the tenant when handling a message, after Run creates its context
// for cancellation and tracing. A bad tenant must not discard a whole batch.
func FromClaims[C Claim](
	claim func(context.Context, int, time.Duration) ([]C, error),
	policy TenantPolicy,
	handle func(context.Context, C) error,
) func(context.Context, int, time.Duration) ([]Message, error) {
	return func(ctx context.Context, n int, lease time.Duration) ([]Message, error) {
		if policy != NoTenant && policy != RequireTenant && policy != RestoreTenantIfPresent {
			return nil, fmt.Errorf("worker: invalid claim tenant policy %d", policy)
		}
		claims, err := claim(ctx, n, lease)
		if err != nil {
			return nil, err
		}
		messages := make([]Message, len(claims))
		for i, c := range claims {
			id, token, attempt, parent, tenantID := c.Meta()
			messages[i] = Message{
				ID:          id,
				Token:       token,
				Attempt:     attempt,
				Traceparent: parent,
				Handle: func(ctx context.Context) error {
					if policy == RequireTenant || (policy == RestoreTenantIfPresent && tenantID != "") {
						tc, err := tenancy.RestoreForWorker(tenantID)
						if err != nil {
							return err
						}
						ctx = tenancy.WithContext(ctx, tc)
					}
					return handle(ctx, c)
				},
			}
		}
		return messages, nil
	}
}
