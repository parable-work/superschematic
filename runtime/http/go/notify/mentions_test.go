package notify

import (
	"context"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// TestMentionEventID holds the id of a mention's event to what the TypeScript
// notifier makes of the same message and person, whichever form their ids
// come in, so a message another runtime's worker handles again tells nobody
// twice (#1348).
func TestMentionEventID(t *testing.T) {
	if got, want := mentionEventID("2J1RzRIyZTT8Nn1Wm7pU4m", "owner"), "fd813078-24cd-86e2-9d6e-d39384c564c5"; got != want {
		t.Errorf("the event's id is %s, want %s", got, want)
	}
	message, person := "10000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000001"
	if mentionEventID(message, person) != mentionEventID(SameID(message), SameID(person)) {
		t.Error("the id depends on the form of the message's and the person's")
	}
	if mentionEventID(message, person) == mentionEventID(person, message) {
		t.Error("the id does not tell the message from the person")
	}
}

type statements struct {
	notifications.Host
	sql  []string
	args [][]any
}

func (s *statements) Query(_ context.Context, sql string, args ...any) ([]notifications.Row, error) {
	s.sql, s.args = append(s.sql, sql), append(s.args, args)
	return []notifications.Row{{"id": "1"}}, nil
}

func (s *statements) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	_, err := s.Query(ctx, sql, args...)
	return 1, err
}

// TestRowsOfATenant holds each statement on a tenant's table to the tenant of
// its context, and refuses one in none (#1348): SQLite has no row policy to do
// either.
func TestRowsOfATenant(t *testing.T) {
	n, host := &Notifier{}, &statements{}
	of := func(tenant string) table {
		return table{Part: notifications.Part{Type: "Notice", Table: "notice", Tenant: tenant, Columns: map[string]notifications.Column{"id": {Name: "id"}, "state": {Name: "state"}}}}
	}
	run := func(ctx context.Context, tab table) error {
		if _, err := n.find(ctx, host, tab.where().eq("state", "unread"), "", 0); err != nil {
			return err
		}
		if _, err := n.insert(ctx, host, tab, map[string]any{"state": "unread"}); err != nil {
			return err
		}
		return n.update(ctx, host, tab, "1", map[string]any{"state": "read"})
	}
	const home = "10000000-0000-4000-8000-000000000001"
	tc, err := tenancy.RestoreForWorker(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(tenancy.WithContext(context.Background(), tc), of(`"tenant_id"`)); err != nil {
		t.Fatal(err)
	}
	if len(host.sql) != 3 {
		t.Fatalf("ran %v", host.sql)
	}
	for i, sql := range host.sql {
		args := host.args[i]
		if !strings.Contains(sql, `"tenant_id"`) || args[len(args)-1] != home {
			t.Errorf("%s with %v names no tenant", sql, args)
		}
	}
	host.sql = nil
	if err := run(context.Background(), of(`"tenant_id"`)); err == nil || len(host.sql) != 0 {
		t.Errorf("a statement in no tenant ran: %v, %v", host.sql, err)
	}
	if err := run(tenancy.WithSystemBypass(context.Background()), of(`"tenant_id"`)); err != nil {
		t.Errorf("a statement past the tenants: %v", err)
	}
	host.sql = nil
	if err := run(context.Background(), of("")); err != nil || strings.Contains(strings.Join(host.sql, " "), "tenant_id") {
		t.Errorf("a table every tenant shares: %v, %v", host.sql, err)
	}
}
