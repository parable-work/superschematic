package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

type queueClaim struct {
	id, tenant string
	attempt    int
}

func (c queueClaim) Meta() (string, string, int, string, string) {
	return c.id, "token-" + c.id, c.attempt, "trace-" + c.id, c.tenant
}

func TestFromClaimsHandlesEachMessageInItsOwnContext(t *testing.T) {
	type contextKey struct{}
	claims := []queueClaim{{"a", "first", 3}, {"b", "", 2}, {"c", "third", 1}}
	claim := func(ctx context.Context, n int, lease time.Duration) ([]queueClaim, error) {
		if ctx.Value(contextKey{}) != "claim" || n != 3 || lease != time.Minute {
			t.Fatal("wrong claim context, batch size or lease")
		}
		return claims, nil
	}
	var calls []string
	handle := func(ctx context.Context, c queueClaim) error {
		tc, ok := tenancy.FromContext(ctx)
		if !ok || tc.TenantID() != c.tenant || ctx.Value(contextKey{}) != "handle" {
			t.Errorf("wrong context for claim %s, tenant %q", c.id, tc.TenantID())
		}
		calls = append(calls, c.id)
		return nil
	}
	fetch := FromClaims(claim, RequireTenant, handle)
	messages, err := fetch(context.WithValue(t.Context(), contextKey{}, "claim"), 3, time.Minute)
	if err != nil || len(messages) != 3 || len(calls) != 0 {
		t.Fatalf("claim returned %d messages, err %v, calls %v", len(messages), err, calls)
	}
	for i, msg := range messages {
		id, token, attempt, parent, _ := claims[i].Meta()
		if msg.ID != id || msg.Token != token || msg.Attempt != attempt || msg.Traceparent != parent {
			t.Errorf("message %d lost claim metadata", i)
		}
	}
	ctx := context.WithValue(t.Context(), contextKey{}, "handle")
	if err := messages[1].Handle(ctx); !errors.Is(err, tenancy.ErrInvalidTenantID) {
		t.Fatalf("missing tenant returned %v", err)
	}
	for _, i := range []int{2, 0} {
		if err := messages[i].Handle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(calls) != 2 || calls[0] != "c" || calls[1] != "a" {
		t.Fatalf("handled %v", calls)
	}
}

func TestFromClaimsTenantPoliciesAndErrors(t *testing.T) {
	failed := errors.New("handler failed")
	for _, tc := range []struct {
		policy       TenantPolicy
		tenant, want string
		invalid      bool
	}{
		{NoTenant, "", "", false},
		{RequireTenant, "bad/tenant", "", true},
		{RestoreTenantIfPresent, "", "", false},
		{RestoreTenantIfPresent, "shop", "shop", false},
		{RestoreTenantIfPresent, "bad/tenant", "", true},
	} {
		claim := func(context.Context, int, time.Duration) ([]queueClaim, error) {
			return []queueClaim{{"row", tc.tenant, 1}}, nil
		}
		messages, err := FromClaims(claim, tc.policy, func(ctx context.Context, _ queueClaim) error {
			got, ok := tenancy.FromContext(ctx)
			if tc.invalid || ok != (tc.want != "") || got.TenantID() != tc.want {
				t.Errorf("policy %d, tenant %q got %q", tc.policy, tc.tenant, got.TenantID())
			}
			return failed
		})(t.Context(), 1, time.Minute)
		if err != nil || len(messages) != 1 {
			t.Fatalf("claim returned %d messages, err %v", len(messages), err)
		}
		want := failed
		if tc.invalid {
			want = tenancy.ErrInvalidTenantID
		}
		if err := messages[0].Handle(t.Context()); !errors.Is(err, want) {
			t.Errorf("handler error %v, want %v", err, want)
		}
	}
	claimErr := errors.New("claim failed")
	calls := 0
	claim := func(context.Context, int, time.Duration) ([]queueClaim, error) {
		calls++
		return nil, claimErr
	}
	if _, err := FromClaims(claim, NoTenant, nil)(t.Context(), 1, time.Minute); !errors.Is(err, claimErr) {
		t.Errorf("claim error %v, want %v", err, claimErr)
	}
	if _, err := FromClaims(claim, 0, nil)(t.Context(), 1, time.Minute); err == nil || calls != 1 {
		t.Errorf("invalid policy reached queue or returned no error")
	}
}
