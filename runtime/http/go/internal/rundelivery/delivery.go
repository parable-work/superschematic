// Package rundelivery carries the identity of an agent start through the
// two queue adapters. The queue row, unlike its claim token, survives retries.
package rundelivery

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

type key struct{}
type delivery struct{ queue, id string }

// With records a worker's trusted queue identity outside its message payload.
func With(ctx context.Context, queue, id string) context.Context {
	return context.WithValue(ctx, key{}, delivery{queue, id})
}

// ID names the run of this delivery, or "" for an ordinary direct call.
// Scope it by the bound tenant and agent selector (empty for inbound).
func ID(ctx context.Context, agent string) string {
	d, _ := ctx.Value(key{}).(delivery)
	if d.id == "" {
		return ""
	}
	tenant, _ := tenancy.FromContext(ctx)
	name, _ := json.Marshal([]string{"superschematic/agent-start", tenant.TenantID(), d.queue, d.id, agent})
	return rowrefs.UUIDFromDB(uuid.NewSHA1(uuid.NameSpaceURL, name).String())
}
