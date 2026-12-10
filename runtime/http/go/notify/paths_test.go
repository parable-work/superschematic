package notify

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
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
	// seats are the subjects seated in each seat of a table's Seats, by
	// table and seat (#825).
	seats map[string]map[string][]string
	// dispatch is the dispatch queue a worker claims, nil for none.
	dispatch *stubDispatch
}

// stubDispatch is a dispatch queue that hands out its claims once.
type stubDispatch struct {
	claims []notifications.Claim
}

func (q *stubDispatch) Name() string         { return "NoticeWork" }
func (q *stubDispatch) Lease() time.Duration { return time.Minute }
func (q *stubDispatch) Claim(context.Context, int, time.Duration) ([]notifications.Claim, error) {
	claims := q.claims
	q.claims = nil
	return claims, nil
}
func (q *stubDispatch) Complete(context.Context, string, string) error { return nil }
func (q *stubDispatch) Fail(context.Context, string, string, string) (bool, error) {
	return false, nil
}
func (q *stubDispatch) Extend(context.Context, string, string, time.Duration) error { return nil }
func (q *stubDispatch) Release(context.Context, string, string) error               { return nil }
func (q *stubDispatch) Prune(context.Context, int) (int, error)                     { return 0, nil }
func (q *stubDispatch) Slot(context.Context, int) (func(), bool, error) {
	return func() {}, true, nil
}
func (q *stubDispatch) NextDue(context.Context) (time.Duration, bool, error) { return 0, false, nil }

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
func (h *stubRouteHost) Seated(_ context.Context, typeName, _, seat string) ([]string, bool, error) {
	subjects, ok := h.seats[typeName][seat]
	return subjects, ok, nil
}
func (h *stubRouteHost) ActiveGrants(_ context.Context, _ string, _ time.Time) ([]access.GrantReach, error) {
	return nil, nil
}
func (h *stubRouteHost) Enqueue(_ context.Context, _ notifications.Work, _ time.Duration) error {
	return nil
}
func (h *stubRouteHost) Dispatch() notifications.Queue {
	if h.dispatch != nil {
		return h.dispatch
	}
	return nil
}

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

// TestSeatRecipientsAreTheSeatsUsers (#825): a { seat } recipient reaches
// the subjects the record's Seats lists in the seat that are users' ids, a
// UUID keying a row of the User table, the UserCredential table's user
// relation's target; a subject that is no user, and a seat the table does
// not have, reach no one and are logged.
func TestSeatRecipientsAreTheSeatsUsers(t *testing.T) {
	const (
		ben      = "11111111-1111-4111-8111-111111111111"
		stranger = "22222222-2222-4222-8222-222222222222"
	)
	core, logs := observer.New(zap.WarnLevel)
	defs := routeTestDefs()
	defs.Tables["UserCredential"] = notifications.Table{Key: "id", Relations: map[string]notifications.Relation{"user": {Target: "Account", Member: "user"}}}
	host := &stubRouteHost{
		defs:    defs,
		records: map[string]map[string]map[string]any{"Account": {ben: {"id": ben}}},
		seats:   map[string]map[string][]string{"Ticket": {"watcher": {ben, stranger, "agent-x"}}},
	}
	n, err := New(host, Options{Logger: zap.New(core)})
	if err != nil {
		t.Fatal(err)
	}
	ev := raisedEvent{ID: "ev-1", Table: "Ticket", Key: "t-1", Kind: "ticket.assigned"}
	watcher, owners := "watcher", "owners"
	got, err := n.recipientsOf(context.Background(), host, ev, []recipientSpec{{Seat: &watcher}, {Seat: &owners}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []RecipientRef{User(ben)}; !slices.Equal(got, want) {
		t.Fatalf("recipients = %+v, want %+v", got, want)
	}
	var messages []string
	for _, entry := range logs.All() {
		fields := entry.ContextMap()
		subject, _ := fields["subject"].(string)
		seat, _ := fields["seat"].(string)
		messages = append(messages, entry.Message+" "+subject+seat)
	}
	want := []string{
		"a seated subject is no user, and is passed over " + stranger + "watcher",
		"a seated subject is no user, and is passed over agent-xwatcher",
	}
	if len(messages) != 3 || !slices.Equal(messages[:2], want) || !strings.HasPrefix(messages[2], "a route names a seat its record has none of") {
		t.Fatalf("logged %q", messages)
	}
}

// TestRouteHandsTheEventToEvents (#1106): the route of an event hands it
// to Options.Events through the route's host, before its routes, and an
// error there fails the route, so the dispatch queue retries it.
func TestRouteHandsTheEventToEvents(t *testing.T) {
	host := &stubRouteHost{defs: routeTestDefs(), records: map[string]map[string]map[string]any{"Ticket": {"t-1": {"id": "t-1"}}}}
	var got []RoutedEvent
	fail := false
	n, err := New(host, Options{Events: func(_ context.Context, h notifications.Host, event RoutedEvent) error {
		if h == nil {
			t.Error("Events was handed no host")
		}
		got = append(got, event)
		if fail {
			return errors.New("the log is down")
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	eventJSON, err := json.Marshal(raisedEvent{ID: "ev-1", Table: "Ticket", Key: "t-1", Kind: "ticket.assigned", At: 1700000000000})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Handle(context.Background(), notifications.Work{Step: "route", Event: eventJSON}); err != nil {
		t.Fatalf("Handle(route) = %v", err)
	}
	want := RoutedEvent{ID: "ev-1", Table: "Ticket", Key: "t-1", Kind: "ticket.assigned", At: time.UnixMilli(1700000000000).UTC()}
	if len(got) != 1 || got[0].ID != want.ID || got[0].Table != want.Table || got[0].Key != want.Key || got[0].Kind != want.Kind || !got[0].At.Equal(want.At) {
		t.Fatalf("Events got %+v, want %+v", got, want)
	}
	fail = true
	if err := n.Handle(context.Background(), notifications.Work{Step: "route", Event: eventJSON}); err == nil {
		t.Fatal("the route succeeded though Events failed")
	}
}

// TestWorkerRoutesAMessageInItsTenant (#1166): a message of the dispatch
// queue a tenant's change enqueued is routed in that tenant, as a worker
// of a tenant's queue handles one, so the route's transaction and the
// MCP event bridge it hands the event to are the tenant's; a message of
// no tenant is routed in none.
func TestWorkerRoutesAMessageInItsTenant(t *testing.T) {
	eventJSON, err := json.Marshal(raisedEvent{ID: "ev-1", Table: "Ticket", Key: "t-1", Kind: "ticket.assigned"})
	if err != nil {
		t.Fatal(err)
	}
	const tenant = "00000000-0000-4000-8000-0000000000a1"
	host := &stubRouteHost{defs: routeTestDefs(), records: map[string]map[string]map[string]any{"Ticket": {"t-1": {"id": "t-1"}}}, dispatch: &stubDispatch{claims: []notifications.Claim{
		{ID: "m-1", Token: "k-1", Attempt: 1, Work: notifications.Work{Step: "route", Event: eventJSON}, TenantID: tenant},
		{ID: "m-2", Token: "k-2", Attempt: 1, Work: notifications.Work{Step: "route", Event: eventJSON}},
	}}}
	var routedIn []string
	n, err := New(host, Options{Events: func(ctx context.Context, _ notifications.Host, _ RoutedEvent) error {
		tc, _ := tenancy.FromContext(ctx)
		routedIn = append(routedIn, tc.TenantID())
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	messages, err := n.WorkerQueue().Claim(context.Background(), 2, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range messages {
		if err := m.Handle(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{tenant, ""}; !slices.Equal(routedIn, want) {
		t.Fatalf("routed in tenants %q, want %q", routedIn, want)
	}
}
