package mcp

import (
	"context"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// Occur appends an occurrence of the MCP event name, whose id the caller
// gives, and fans it out as Bridge does: the webhook endpoints' parity file
// names an occurrence's id, which Bridge makes from the database event's.
func (b *EventBridge) Occur(ctx context.Context, h notifications.Host, name string, event BridgedEvent, eventID string, data any) error {
	tenant, err := b.tenantOf(ctx)
	if err != nil {
		return err
	}
	r := hostRunner{h: h}
	restore, err := b.scope(ctx, r, tenant)
	if err != nil {
		return err
	}
	if err := b.log.lock(ctx, r, tenant); err != nil {
		return err
	}
	now := b.now().UTC().Truncate(time.Millisecond)
	if err := b.occur(ctx, h, r, tenant, name, event, EventRowID(eventID), data, now, now); err != nil {
		return err
	}
	return restore()
}
