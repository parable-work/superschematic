package orchestration

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

func TestProjectedRunStatements(t *testing.T) {
	ctx := t.Context()
	table := Table{
		Part: notifications.Part{
			Type: "Run", Table: "runs", Tenant: "tenant_id",
			Columns: map[string]notifications.Column{
				"id": {Name: "run_id"}, "tenant": {Name: "tenant_id"}, "input": {Name: "payload"}, "transcript": {Name: "events"}, "reads": {Name: "read_count"},
			},
		},
		ResolveTenant: func(context.Context) (string, bool) { return "team", false },
	}
	for _, driver := range []string{notifications.DialectPostgres, notifications.DialectSQLite} {
		t.Run(driver, func(t *testing.T) {
			h := &spyStatements{dialect: driver}
			if _, err := ByIDForUpdate(ctx, h, table, "run", "input"); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(h.sql, "events") || !strings.Contains(h.sql, "payload") || strings.Contains(h.sql, "FOR UPDATE") != (driver == notifications.DialectPostgres) {
				t.Fatalf("locked projection: %s", h.sql)
			}
			if _, err := ByIDFields(ctx, h, table, "run", "other"); err == nil {
				t.Fatal("unknown field accepted")
			}
			where := table.Where().JSONTextEqual("input", "member", "thread")
			if _, err := FindFields(ctx, h, where, "", 1, "id"); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(h.sql, "member") || strings.Contains(h.sql, "thread") || !slices.Equal(h.args, []any{"member", "thread", "team"}) {
				t.Fatalf("member lookup: %s %v", h.sql, h.args)
			}
			if _, err := LastArrayItemForUpdate(ctx, h, table, "run", "transcript"); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(h.sql, "events") || !strings.Contains(h.sql, "tenant_id = ") || !slices.Equal(h.args, []any{"run", "team"}) {
				t.Fatalf("tail: %s %v", h.sql, h.args)
			}
			delta := Delta{Increment: map[string]int64{"reads": 1}, Append: map[string][]any{"transcript": {"hello"}}}
			if _, err := ApplyDelta(ctx, h, table, "run", delta); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(h.sql, "tenant_id = ") || !strings.Contains(h.sql, "read_count") || !strings.Contains(h.sql, "events") || !slices.Equal(h.args[:2], []any{"run", "team"}) {
				t.Fatalf("delta: %s %v", h.sql, h.args)
			}
			for _, field := range []string{"tenant", "unknown", "transcript"} {
				if _, err := ApplyDelta(ctx, h, table, "run", Delta{Increment: map[string]int64{field: 1}, Append: delta.Append}); err == nil {
					t.Errorf("accepted invalid or repeated delta field %q", field)
				}
			}
			unbound := table
			unbound.ResolveTenant = nil
			if _, err := ApplyDelta(ctx, h, unbound, "run", delta); err == nil {
				t.Fatal("accepted delta with no tenant")
			}
		})
	}
}
