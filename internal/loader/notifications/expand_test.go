package notifications_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/notifications"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

const fixtures = "../tsreader/testdata/services"

func fieldNames(td *ir.TypeDef) []string {
	var out []string
	for _, fd := range td.Fields {
		out = append(out, fd.Name)
	}
	return out
}

// TestNotificationsFixtureLoads (D153): fixture-notifications-db's events
// keep their kinds, urgencies and payloads, and every notifier class and
// the channel identities hold the fields the build fills, each with the
// notifications origin.
func TestNotificationsFixtureLoads(t *testing.T) {
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixtures, "fixture-notifications-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	ticket := db.Types["Ticket"]
	if ticket == nil || len(ticket.Events) != 4 {
		t.Fatalf("Ticket's events are %+v", ticket)
	}
	if overdue := ticket.EventOf("ticket.overdue"); overdue == nil || overdue.Urgency != ir.UrgencyUrgent || overdue.Title != "title" || !slices.Equal(overdue.Payload, []string{"title"}) || overdue.Raise != nil {
		t.Errorf("ticket.overdue = %+v", overdue)
	}
	// An event a change of its row raises (#824), its writes in their one
	// order.
	issue := db.Types["Issue"]
	if led := issue.EventOf("issue.led"); led == nil || led.Raise == nil || !slices.Equal(led.Raise.On, []string{"insert", "update"}) ||
		!slices.Equal(led.Raise.Fields, []string{"lead"}) || len(led.Raise.When) != 1 || led.Raise.When[0].Field != "lead" || !led.Raise.When[0].NotNull {
		t.Errorf("issue.led = %+v", led)
	}
	if moved := issue.EventOf("issue.moved"); moved == nil || moved.Raise == nil || !slices.Equal(moved.Raise.On, []string{"update"}) || moved.Urgency != ir.UrgencyRecord {
		t.Errorf("issue.moved = %+v", moved)
	}
	want := map[string][]string{
		ir.NotifierInbox:         {"recipient", "reference", "eventId", "eventKind", "urgency", "state", "acknowledgedAt"},
		ir.NotifierDeliveries:    {"notice", "channelKind", "slot", "address", "attempt", "state", "providerMessageId", "endedAt"},
		ir.NotifierRoutes:        {"eventKind", "filter", "recipients", "urgency", "escalation", "enabled"},
		ir.NotifierPreferences:   {"principal", "eventKind", "urgency", "channels", "quietStart", "quietEnd", "timeZone", "digest"},
		ir.NotifierSubscriptions: {"principal", "subjectTable", "filter", "rule", "start", "timeZone", "channels"},
		ir.NotifierChannelTrust:  {"channelKind", "level", "permissions"},
		ir.NotifierReplies:       {"channelKind", "address", "principal", "interpreter", "verb", "outcome", "undo"},
		ir.NotifierDispatch:      {"step", "event", "notice", "delivery", "recipient", "subscription"},
	}
	for part, fields := range want {
		td := db.NotifierTable(part)
		if td == nil {
			t.Errorf("no %s part", part)
			continue
		}
		for _, name := range fields {
			if !slices.Contains(fieldNames(td), name) {
				t.Errorf("%s (%s) has no %s: %v", td.Name, part, name, fieldNames(td))
			}
		}
		for _, fd := range td.Fields {
			if fd.Origin != ir.OriginNotifications {
				t.Errorf("%s.%s has origin %q", td.Name, fd.Name, fd.Origin)
			}
		}
	}
	identities := db.ChannelIdentitiesTable()
	if identities == nil {
		t.Fatal("no channel identities")
	}
	for _, name := range []string{"kind", "address", "principalKind", "principalTable", "principal", "trust", "verifiedAt", "codeHash"} {
		if !slices.Contains(fieldNames(identities), name) {
			t.Errorf("ChannelIdentity has no %s", name)
		}
	}
	if !db.UsesNotifications() {
		t.Error("the fixture uses no notifications")
	}
	used := reg.RuntimeFeaturesUsed(registry.RuntimeFeatureInput{API: &ir.Schema{Name: "api"}, Databases: map[string]*ir.Schema{db.Name: db}})
	if len(used) != 1 || used[0].Feature != "notifications" {
		t.Errorf("RuntimeFeaturesUsed = %v", used)
	}
}

// TestNotificationsRefusals (D153): the verification pass refuses an
// event's payload that names no field, a notifier class that declares its
// own fields, the dispatch part on no queue, and a schema that leaves out a
// part routing writes.
func TestNotificationsRefusals(t *testing.T) {
	base, err := os.ReadFile(filepath.Join(fixtures, "fixture-notifications-db", "src", "notices.schema.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ from, to, want string }{
		"a payload of no field": {
			`payload: ["title", "status"]`, `payload: ["title", "priority"]`,
			`"priority"`,
		},
		"a title of no field": {
			`kind: "ticket.summary", title: "title"`, `kind: "ticket.summary", title: "heading"`,
			`"heading"`,
		},
		"fields of its own": {
			"@notifier(\"inbox\")\nexport abstract class Notice {}", "@notifier(\"inbox\")\nexport abstract class Notice {\n  note: string;\n}",
			"the class declares note, and the build fills its fields",
		},
		"the dispatch part on no queue": {
			"@queue()\n@notifier(\"dispatch\")", "@notifier(\"dispatch\")",
			"mark the class @queue() too",
		},
		"no routes": {
			"@seedRows<NoticeRoute>(\n  [\n    { name: \"Assigned tickets reach their assignee\", eventKind: \"ticket.assigned\", subjectTable: \"Ticket\", recipients: [{ path: \"assignee\" }] },\n    { name: \"Status of what you watch\", eventKind: \"issue.statusChanged\", subjectTable: \"Issue\", recipients: [{ seat: \"watcher\" }, { seat: \"lead\" }] }\n  ],\n  { key: [\"name\"] }\n)\n@notifier(\"routes\")\nexport abstract class NoticeRoute {}", "",
			`declares no @notifier("routes")`,
		},
		"a kind of one word": {
			`kind: "ticket.assigned"`, `kind: "assigned"`,
			"dotted lower-camel words",
		},
		"a raise whose fields name no field": {
			`raise: { on: ["update"], fields: ["status"] }`, `raise: { on: ["update"], fields: ["stage"] }`,
			`Type '"stage"' is not assignable to type 'TableField<Issue>'`,
		},
		"a raise on a delete": {
			`raise: { on: ["update"], fields: ["status"] }`, `raise: { on: ["update", "delete"], fields: ["status"] }`,
			`Type '"delete"' is not assignable to type '"insert" | "update"'`,
		},
		"a raise on a write it does not know": {
			`raise: { on: ["update"], fields: ["status"] }`, `raise: { on: ["upsert"] }`,
			`Type '"upsert"' is not assignable to type '"insert" | "update"'`,
		},
		"a raise's fields with no update": {
			`raise: { on: ["update"], fields: ["status"] }`, `raise: { on: ["insert"], fields: ["status"] }`,
			"fields names the fields whose change makes an update raise the event, and on names no update",
		},
		"a raise's when on no column": {
			`when: [{ field: "lead", notNull: true }]`, `when: [{ field: "leader", notNull: true }]`,
			`Type '"leader"' is not assignable to type 'TableField<Issue>'`,
		},
		"a raise's when testing a required field for null": {
			`when: [{ field: "lead", notNull: true }]`, `when: [{ field: "title", notNull: true }]`,
			"when tests whether title is null, and it is required, so it never is",
		},
		"a raise with no dispatch queue": {
			"@queue()\n@notifier(\"dispatch\")\nexport abstract class NoticeWork {}", "",
			`@event issue.led on Issue: raise puts a raise step on the notifier's dispatch queue, and fixture-notifications-db declares none`,
		},
		"a raise of an option it does not take": {
			`raise: { on: ["update"], fields: ["status"] }`, `raise: { on: ["update"], message: { id: "id" } }`,
			`'message' does not exist in type 'EventRaise<Issue>'`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			text := string(base)
			if !strings.Contains(text, tc.from) {
				t.Fatalf("the fixture has no %q", tc.from)
			}
			dir, err := os.MkdirTemp(fixtures, "tmp-notifications-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			copyDir(t, filepath.Join(fixtures, "fixture-notifications-db"), dir)
			if err := os.WriteFile(filepath.Join(dir, "src", "notices.schema.ts"), []byte(strings.Replace(text, tc.from, tc.to, 1)), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err = loader.LoadService(dir, loader.WithRegistry(registry.New(naming.Default())))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("load = %v, want it to say %q", err, tc.want)
			}
		})
	}
}

// TestNotificationsExampleLoads: examples/notifications's schemas load
// (D153): tickets-db's tickets raise their events and its duties declare
// the urgency of Recurrence's, whose event queue the duty table keeps; and
// tickets-api runs the notifier on a worker of the dispatch queue, hears a
// cleared reference, and hands a duty's events to its Workers.
func TestNotificationsExampleLoads(t *testing.T) {
	services := filepath.Join("..", "..", "..", "examples", "notifications", "schemas", "services")
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(services, "tickets-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load tickets-db: %v", err)
	}
	if ticket := db.Types["Ticket"]; ticket == nil || len(ticket.Events) != 4 {
		t.Fatalf("tickets-db's Ticket raises %+v", ticket)
	}
	duty := db.Types["Duty"]
	if duty == nil || duty.EventOf("recurrence.missed") == nil || duty.EventOf("recurrence.missed").Urgency != ir.UrgencyUrgent {
		t.Fatalf("tickets-db's Duty declares %+v", duty)
	}
	if db.BehaviorQueueOf("Duty", ir.BehaviorQueueEvents) == nil {
		t.Error("Duty keeps no event queue for Recurrence's events")
	}
	for _, part := range ir.NotifierParts {
		if part == ir.NotifierPushDevices {
			continue
		}
		if db.NotifierTable(part) == nil {
			t.Errorf("tickets-db declares no %s", part)
		}
	}
	api, err := loader.LoadService(filepath.Join(services, "tickets-api"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load tickets-api: %v", err)
	}
	workers := map[string]*ir.Worker{}
	for _, w := range api.Workers {
		workers[w.Name] = w
	}
	if w := workers["Notify"]; w == nil || w.Queue != "NoticeWork" {
		t.Errorf("Notify is %+v", w)
	}
	if w := workers["DutyDeadlines"]; w == nil || len(w.Events) != 4 {
		t.Errorf("DutyDeadlines hands %+v", w)
	}
	used := reg.RuntimeFeaturesUsed(registry.RuntimeFeatureInput{API: api, Databases: map[string]*ir.Schema{db.Name: db}})
	if len(used) != 1 || used[0].Feature != "notifications" || used[0].Interface != ir.RuntimeChannel {
		t.Errorf("tickets-api uses %v", used)
	}
}

func TestPushDevicesExpandsAndEncryptsTokenWhenConfigured(t *testing.T) {
	makeSchema := func() *ir.Schema {
		return &ir.Schema{
			Name:    "wake-db",
			Enums:   map[string]*ir.EnumDef{},
			Scalars: map[string]*ir.ScalarDef{},
			Types: map[string]*ir.TypeDef{
				"Notice":      {Name: "Notice", Notifier: &ir.NotifierDef{Part: ir.NotifierInbox}},
				"Delivery":    {Name: "Delivery", Notifier: &ir.NotifierDef{Part: ir.NotifierDeliveries}},
				"NoticeRoute": {Name: "NoticeRoute", Notifier: &ir.NotifierDef{Part: ir.NotifierRoutes}},
				"PushDevice":  {Name: "PushDevice", Notifier: &ir.NotifierDef{Part: ir.NotifierPushDevices}},
			},
		}
	}

	for _, encrypt := range []bool{false, true} {
		s := makeSchema()
		if scalars := notifications.Expand(s, notifications.Options{EncryptFields: encrypt}); len(scalars) == 0 {
			t.Fatalf("Expand(encrypt=%v) returned no notifier scalars", encrypt)
		}
		td := s.NotifierTable(ir.NotifierPushDevices)
		if td == nil {
			t.Fatalf("expected pushDevices table")
		}
		fields := map[string]*ir.FieldDef{}
		for _, f := range td.Fields {
			fields[f.Name] = f
		}
		for _, required := range []string{
			"id",
			ir.PushDevicePrincipalField,
			ir.PushDevicePlatformField,
			ir.PushDeviceTokenField,
			ir.PushDeviceTokenHashField,
			ir.PushDeviceWakeCapabilityHashField,
			ir.PushDeviceKeyAttestationField,
			ir.PushDeviceSessionField,
			ir.PushDeviceLastSeenAtField,
			ir.PushDeviceFailedDeliveriesField,
			ir.PushDeviceRevokedAtField,
			ir.PushDeviceRevokedReasonField,
			ir.PushDeviceCreatedAtField,
		} {
			if fields[required] == nil {
				t.Errorf("encrypt=%v: missing auto-filled field %q", encrypt, required)
			}
		}
		tok := fields[ir.PushDeviceTokenField]
		if tok.EncryptedAtRest != encrypt || tok.Secret != encrypt {
			t.Errorf("encrypt=%v: deviceToken EncryptedAtRest=%v Secret=%v", encrypt, tok.EncryptedAtRest, tok.Secret)
		}
		if len(td.Indexes) < 2 {
			t.Errorf("expected active + token indexes on PushDevice, got %d", len(td.Indexes))
		}
	}
}

func copyDir(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.Walk(from, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, path)
		target := filepath.Join(to, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}
