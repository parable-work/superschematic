package notify

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

type table = orchestration.Table
type row = orchestration.Row

// TableOf binds a notifier part to the HTTP tenant context and the
// Postgres driver's time-of-day representation. Inbound and agents
// use it too when they read shared channel tables.
func TableOf(part notifications.Part) orchestration.Table {
	return orchestration.Table{
		Part: part,
		ResolveTenant: func(ctx context.Context) (string, bool) {
			if tenant, ok := tenancy.FromContext(ctx); ok {
				return tenant.TenantID(), false
			}
			return "", tenancy.IsSystemBypass(ctx)
		},
		DecodeValue: decodeValue,
	}
}

func decodeValue(v any) any {
	value, ok := v.(pgtype.Time)
	if !ok {
		return v
	}
	// The driver reads a Temporal.Time column as microseconds of the day.
	if !value.Valid {
		return nil
	}
	seconds := value.Microseconds / 1_000_000
	text := fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	if micros := value.Microseconds % 1_000_000; micros != 0 {
		text += strings.TrimRight(fmt.Sprintf(".%06d", micros), "0")
	}
	return text
}

func textOf(v any) string { return orchestration.TextOf(v) }

func (n *Notifier) find(ctx context.Context, h notifications.Host, w *orchestration.Where, order string, limit int) ([]row, error) {
	return orchestration.Find(ctx, h, w, order, limit)
}

func (n *Notifier) findOne(ctx context.Context, h notifications.Host, w *orchestration.Where, order string) (row, error) {
	return orchestration.FindOne(ctx, h, w, order)
}

func (n *Notifier) byID(ctx context.Context, h notifications.Host, t table, id string) (row, error) {
	// Every notifier table is keyed by a UUID, even on older hosts that
	// did not mark the id column as such.
	if rowrefs.UUIDToDB(id) == "" {
		return nil, nil
	}
	return orchestration.ByID(ctx, h, t, id)
}

func (n *Notifier) insert(ctx context.Context, h notifications.Host, t table, values map[string]any) (row, error) {
	return orchestration.Insert(ctx, h, t, values)
}

func (n *Notifier) update(ctx context.Context, h notifications.Host, t table, id string, values map[string]any) error {
	_, err := orchestration.Update(ctx, h, t.Where().Eq("id", id), values)
	return err
}
