package notify

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// stubRouteHost is an in-memory notifications.Host for unit-testing
// recipient path resolution and zero-recipient warnings without a database.
type stubRouteHost struct {
	defs    *notifications.Definitions
	routes  []notifications.Row
	records map[string]map[string]map[string]any
	notices []notifications.Row
}

func (h *stubRouteHost) Query(_ context.Context, sql string, _ ...any) ([]notifications.Row, error) {
	switch {
	case strings.Contains(sql, "FROM notice_route"):
		return h.routes, nil
	case strings.Contains(sql, "INSERT INTO notice"):
		row := notifications.Row{
			"id":            "n-1",
			"recipient":     "",
			"recipientKind": "user",
			"reference":     int64(len(h.notices) + 1),
			"eventId":       "ev-1",
			"eventKind":     "ticket.assigned",
			"urgency":       Normal,
			"title":         "Fix valve",
			"state":         "unread",
		}
		h.notices = append(h.notices, row)
		return []notifications.Row{row}, nil
	case strings.Contains(sql, "FROM notice"):
		return nil, nil
	}
	return nil, nil
}

func (h *stubRouteHost) Exec(_ context.Context, _ string, _ ...any) (int64, error) { return 0, nil }
func (h *stubRouteHost) Transaction(_ context.Context, fn func(notifications.Host) error) error {
	return fn(h)
}
func (h *stubRouteHost) In(_ any) (notifications.Host, error)                       { return h, nil }
func (h *stubRouteHost) Tx() any                                                    { return nil }
func (h *stubRouteHost) System(ctx context.Context) context.Context                 { return ctx }
func (h *stubRouteHost) As(ctx context.Context, _ access.Principal) context.Context { return ctx }
func (h *stubRouteHost) Acting(ctx context.Context, _ access.Principal, _ []string) context.Context {
	return ctx
}
func (h *stubRouteHost) Definitions() *notifications.Definitions { return h.defs }
func (h *stubRouteHost) Record(_ context.Context, typeName, key string) (map[string]any, bool, error) {
	rec, ok := h.records[typeName][key]
	return rec, ok, nil
}
func (h *stubRouteHost) Find(_ context.Context, _ string, _ json.RawMessage, _ int) ([]map[string]any, error) {
	return nil, nil
}
func (h *stubRouteHost) Update(_ context.Context, _, _ string, _ json.RawMessage) error { return nil }
func (h *stubRouteHost) Permissions(_ context.Context, _ string) ([]string, error)      { return nil, nil }
func (h *stubRouteHost) RoleHolders(_ context.Context, _ string) ([]string, error)      { return nil, nil }
func (h *stubRouteHost) ActiveGrants(_ context.Context, _ string, _ time.Time) ([]access.GrantReach, error) {
	return nil, nil
}
func (h *stubRouteHost) Enqueue(_ context.Context, _ notifications.Work, _ time.Duration) error {
	return nil
}
func (h *stubRouteHost) Dispatch() notifications.Queue { return nil }

func routeTestDefs() *notifications.Definitions {
	return &notifications.Definitions{
		Parts: map[string]notifications.Part{
			"inbox": {
				Type:  "Notice",
				Table: "notice",
				Columns: map[string]notifications.Column{
					"id":            {Name: "id"},
					"recipient":     {Name: "recipient"},
					"recipientKind": {Name: "recipient_kind"},
					"reference":     {Name: "reference"},
					"eventId":       {Name: "event_id"},
					"eventKind":     {Name: "event_kind"},
					"urgency":       {Name: "urgency"},
					"subjectTable":  {Name: "subject_table"},
					"subjectKey":    {Name: "subject_key"},
					"title":         {Name: "title"},
					"payload":       {Name: "payload"},
					"route":         {Name: "route"},
					"state":         {Name: "state"},
				},
			},
			"deliveries": {
				Type:    "Delivery",
				Table:   "delivery",
				Columns: map[string]notifications.Column{"id": {Name: "id"}},
			},
			"routes": {
				Type:  "NoticeRoute",
				Table: "notice_route",
				Columns: map[string]notifications.Column{
					"id":           {Name: "id"},
					"name":         {Name: `"name"`},
					"eventKind":    {Name: "event_kind"},
					"subjectTable": {Name: "subject_table"},
					"filter":       {Name: "filter"},
					"recipients":   {Name: "recipients"},
					"urgency":      {Name: "urgency"},
					"escalation":   {Name: "escalation"},
					"enabled":      {Name: "enabled"},
				},
			},
		},
		Tables: map[string]notifications.Table{
			"Account": {Key: "id"},
			"Project": {
				Key: "id",
				Relations: map[string]notifications.Relation{
					"lead": {Target: "Account", Member: "lead"},
				},
			},
			"Ticket": {
				Key:    "id",
				Events: []notifications.Event{{Kind: "ticket.assigned", Title: "title", Urgency: Normal}},
				Relations: map[string]notifications.Relation{
					"assignee": {Target: "Account", Member: "assignee"},
					"project":  {Target: "Project", Member: "project"},
				},
			},
		},
	}
}

func TestFollowPathRelationParity(t *testing.T) {
	host := &stubRouteHost{
		defs: routeTestDefs(),
		records: map[string]map[string]map[string]any{
			"Account": {"u-ben": {"id": "u-ben"}, "u-cal": {"id": "u-cal"}},
			"Project": {"p-1": {"id": "p-1", "lead": map[string]any{"id": "u-cal"}}},
			"Ticket": {
				"t-1": {
					"id":       "t-1",
					"title":    "Fix valve",
					"assignee": map[string]any{"id": "u-ben"},
					"project":  map[string]any{"id": "p-1"},
				},
			},
		},
	}
	n, err := New(host, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ev := raisedEvent{ID: "ev-1", Table: "Ticket", Key: "t-1", Kind: "ticket.assigned"}
	for path, want := range map[string][]string{
		"assignee":       {"u-ben"},
		"assigneeId":     {"u-ben"},
		"project.lead":   {"u-cal"},
		"project.leadId": {"u-cal"},
	} {
		got, err := n.followPath(context.Background(), host, ev, path)
		if err != nil {
			t.Fatalf("followPath(%q): %v", path, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("followPath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestRouteZeroRecipientsWarnsAndCompletes(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	host := &stubRouteHost{
		defs: routeTestDefs(),
		routes: []notifications.Row{
			{
				"id":           "r-missing",
				"name":         "Broken route",
				"eventKind":    "ticket.assigned",
				"subjectTable": "Ticket",
				"recipients":   []any{map[string]any{"path": "nonexistent"}},
				"enabled":      true,
			},
			{
				"id":           "r-null",
				"name":         "Unassigned route",
				"eventKind":    "ticket.assigned",
				"subjectTable": "Ticket",
				"recipients":   []any{map[string]any{"path": "assignee"}},
				"enabled":      true,
			},
		},
		records: map[string]map[string]map[string]any{
			"Ticket": {
				"t-1": {
					"id":       "t-1",
					"title":    "Fix valve",
					"assignee": map[string]any{},
				},
			},
		},
	}
	n, err := New(host, Options{Logger: zap.New(core)})
	if err != nil {
		t.Fatal(err)
	}
	eventJSON, err := json.Marshal(raisedEvent{ID: "ev-1", Table: "Ticket", Key: "t-1", Kind: "ticket.assigned"})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Handle(context.Background(), notifications.Work{Step: "route", Event: eventJSON}); err != nil {
		t.Fatalf("Handle(route) failed: %v", err)
	}
	if len(host.notices) != 0 {
		t.Fatalf("expected 0 notices, got %d", len(host.notices))
	}
	entries := logs.All()
	if len(entries) != 2 {
		t.Fatalf("expected 2 warn entries, got %d: %+v", len(entries), entries)
	}
	want := []struct {
		route string
		path  string
	}{
		{"Broken route", "nonexistent"},
		{"Unassigned route", "assignee"},
	}
	for i, w := range want {
		entry := entries[i]
		if entry.Message != "route resolved no recipients" {
			t.Errorf("entry %d message = %q", i, entry.Message)
		}
		fields := entry.ContextMap()
		if fields["route"] != w.route {
			t.Errorf("entry %d route = %v, want %q", i, fields["route"], w.route)
		}
		paths, _ := fields["paths"].([]any)
		if len(paths) != 1 || paths[0] != w.path {
			t.Errorf("entry %d paths = %#v, want [%q]", i, fields["paths"], w.path)
		}
	}
}
