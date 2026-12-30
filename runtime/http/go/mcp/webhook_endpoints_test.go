package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/paging"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// What the webhook endpoints' parity file does not hold (#821): the service,
// the bridge and the deliverer over one database, an endpoint's row beside
// what events/subscribe and events/unsubscribe do to theirs, and a tenant's.

var webhookGoDefs = []mcp.EventDefinition{{
	Name:          "ticket.changed",
	InputSchema:   json.RawMessage(`{"type":"object","properties":{"status":{"type":"string"}}}`),
	PayloadSchema: json.RawMessage(`{"type":"object"}`),
	DeliveryModes: []string{mcp.EventDeliveryWebhook},
}}

// webhookGoLoopback admits the receivers of a test.
var webhookGoLoopback = mcp.WebhookPolicy{AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, AllowHTTP: true}

// webhookGoServer is a database's webhook endpoints, the event store beside
// them, the bridge and the deliverer, on one clock.
type webhookGoServer struct {
	t       *testing.T
	d       webhookGoDatabase
	clock   *clock
	store   *mcp.SQLEventStore
	served  *mcp.WebhookEndpoints
	bridge  *mcp.EventBridge
	deliver *mcp.WebhookDeliveries
	host    webhookGoHost
}

func newWebhookGoServer(t *testing.T, d webhookGoDatabase, disableAfter int) *webhookGoServer {
	t.Helper()
	s := &webhookGoServer{t: t, d: d, clock: &clock{now: time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)}, host: webhookGoHost{&bridgeHost{db: d.db, sqlite: d.dialect == mcp.SQLite}}}
	var err error
	if s.store, err = mcp.NewSQLEventStore(d.db, mcp.SQLEventStoreOptions{Dialect: d.dialect, Tables: d.tables, Definitions: webhookGoDefs, WebhookPolicy: &webhookGoLoopback, Now: s.clock.Now, SealSecret: func(row, secret string) (string, error) { return webhookGoSeal(row, "secret", secret) }}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.store.Close)
	if s.served, err = mcp.NewWebhookEndpoints(d.db, mcp.WebhookEndpointsOptions{Dialect: d.dialect, Tables: d.tables, Definitions: webhookGoDefs, WebhookPolicy: &webhookGoLoopback, Now: s.clock.Now, SealSecret: webhookGoSeal, OpenSecret: webhookGoUnseal}); err != nil {
		t.Fatal(err)
	}
	if s.bridge, err = mcp.NewEventBridge(mcp.EventBridgeOptions{Tables: d.tables, Definitions: webhookGoDefs, Now: s.clock.Now}); err != nil {
		t.Fatal(err)
	}
	if s.deliver, err = mcp.NewWebhookDeliveries(d.db, mcp.WebhookDeliveryOptions{Dialect: d.dialect, Tables: d.tables, Policy: webhookGoLoopback, Timeout: 5 * time.Second, DisableAfter: disableAfter, Now: s.clock.Now, OpenSecret: webhookGoOpener("secret"), OpenPreviousSecret: webhookGoOpener("previousSecret")}); err != nil {
		t.Fatal(err)
	}
	return s
}

// create registers url for ticket.changed as ctx's caller.
func (s *webhookGoServer) create(ctx context.Context, url string) mcp.WebhookEndpointSecret {
	s.t.Helper()
	out, err := s.served.CreateWebhookEndpoint(ctx, mcp.CreateWebhookEndpointInput{Event: "ticket.changed", URL: url})
	if err != nil {
		s.t.Fatal(err)
	}
	return out
}

// change raises ticket.changed.
func (s *webhookGoServer) change(ctx context.Context) {
	s.t.Helper()
	if err := s.host.Transaction(ctx, func(h notifications.Host) error {
		return s.bridge.Occur(ctx, webhookGoHost{h.(*bridgeHost)}, "ticket.changed", mcp.BridgedEvent{Table: "Ticket", Key: "t1"}, uuid.NewString(), map[string]any{"status": "open"})
	}); err != nil {
		s.t.Fatal(err)
	}
}

// work takes the delivery id as the worker does, once.
func (s *webhookGoServer) work(ctx context.Context, id string) {
	s.t.Helper()
	q := testQueue{t: s.t, db: s.d.admin, d: s.d.sqlDatabase}
	key := rowID(id)
	token := q.claim(key)
	queue := s.deliver.WorkerQueue(q.queue())
	err := s.deliver.Deliver(ctx, key)
	if err == nil {
		err = queue.Complete(ctx, key, token)
	} else {
		_, err = queue.Fail(ctx, key, token, err.Error())
	}
	if err != nil {
		s.t.Fatal(err)
	}
}

// deliveries are the endpoint's, newest first.
func (s *webhookGoServer) deliveries(ctx context.Context, endpoint string) []mcp.WebhookDelivery {
	s.t.Helper()
	page, err := s.served.ListWebhookDeliveries(ctx, endpoint, "", paging.Request{})
	if err != nil {
		s.t.Fatal(err)
	}
	return page.Items
}

func webhookGoStatus(err error) int {
	var refused *apperror.AppError
	if errors.As(err, &refused) {
		return refused.HTTPStatus()
	}
	return 0
}

// TestWebhookGoOneDeliveryHasOneID: for one delivery the webhook-id header,
// the body's eventId and WebhookDelivery.eventId are the same text, for an
// event, for a test and for a delivery sent again, which keeps the first's.
// An older event sent again after a later one was taken leaves the endpoint's
// lastSeq, and none of it changes when the endpoint was last changed.
func TestWebhookGoOneDeliveryHasOneID(t *testing.T) {
	webhookGoEach(t, func(t *testing.T, dialect mcp.Dialect) {
		ada := caller("ada", access.KindUser)
		s := newWebhookGoServer(t, webhookGoOpen(t, dialect, false), 0)
		// The first event is answered 410, and what comes after it taken.
		receiver := newReceiver(t, 410, 204)
		endpoint := s.create(ada, receiver.server.URL+"/in").Endpoint
		s.clock.advance(time.Minute)
		take := func(id string) (posted string) {
			t.Helper()
			posts := len(receiver.got)
			s.work(ada, id)
			if len(receiver.got) != posts+1 {
				t.Fatalf("%d POSTs, want one more than %d", len(receiver.got), posts)
			}
			hook := receiver.got[posts]
			answered, err := s.served.GetWebhookDelivery(ada, endpoint.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			var body, payload struct {
				EventID        string `json:"eventId"`
				SubscriptionID string `json:"subscriptionId"`
			}
			if err := errors.Join(json.Unmarshal(hook.body, &body), json.Unmarshal(answered.Payload, &payload)); err != nil {
				t.Fatal(err)
			}
			if id := hook.headers["webhook-id"]; id == "" || body.EventID != id || answered.EventID != id || payload.EventID != id {
				t.Errorf("webhook-id is %q, the body's eventId %q, the delivery's %q and its payload's %q", id, body.EventID, answered.EventID, payload.EventID)
			}
			if body.SubscriptionID != endpoint.ID {
				t.Errorf("the body's subscriptionId is %q, want the endpoint's id %q", body.SubscriptionID, endpoint.ID)
			}
			return hook.headers["webhook-id"]
		}
		s.change(ada)
		first := s.deliveries(ada, endpoint.ID)[0].ID
		firstEvent := take(first)
		s.change(ada)
		second := s.deliveries(ada, endpoint.ID)
		i := slices.IndexFunc(second, func(d mcp.WebhookDelivery) bool { return d.ID != first })
		secondEvent := take(second[i].ID)
		test, err := s.served.TestWebhookEndpoint(ada, endpoint.ID)
		if err != nil {
			t.Fatal(err)
		}
		if testEvent := take(test.ID); testEvent == firstEvent || testEvent == secondEvent || firstEvent == secondEvent {
			t.Errorf("three events have the ids %s, %s and %s", firstEvent, secondEvent, testEvent)
		}

		// The dead one, whose cursor is 1 and the endpoint's lastSeq 2.
		again, err := s.served.RedeliverWebhookDelivery(ada, endpoint.ID, first)
		if err != nil || again.ID != first || again.State != ir.WebhookDeliveryWaiting || again.Attempts != 0 {
			t.Fatalf("the dead one sent again = %+v, %v", again, err)
		}
		if id := take(first); id != firstEvent {
			t.Errorf("the dead one sent again has the id %s, want %s", id, firstEvent)
		}
		// The delivered one, a new message.
		copied, err := s.served.RedeliverWebhookDelivery(ada, endpoint.ID, second[i].ID)
		if err != nil || copied.ID == second[i].ID {
			t.Fatalf("the delivered one sent again = %+v, %v", copied, err)
		}
		if id := take(copied.ID); id != secondEvent {
			t.Errorf("the delivered one sent again has the id %s, want %s", id, secondEvent)
		}
		row := s.d.row(t, "mcp_event_subscription", rowID(endpoint.ID))
		if last := row["last_seq"]; last != int64(2) {
			t.Errorf("lastSeq = %v, want 2: it never goes back", last)
		}
		now, err := s.served.GetWebhookEndpoint(ada, endpoint.ID)
		if err != nil || !now.UpdatedAt.Equal(endpoint.UpdatedAt) || now.Status != ir.WebhookEndpointActive {
			t.Errorf("after its deliveries the endpoint is %+v, %v; want it as it was made", now, err)
		}
	})
}

// TestWebhookGoSubscribeKeepsADisabledEndpoint: events/subscribe deletes the
// subscriptions whose time is up, and an endpoint that is disabled, whose
// expiresAt has passed as well, is none of them.
func TestWebhookGoSubscribeKeepsADisabledEndpoint(t *testing.T) {
	webhookGoEach(t, func(t *testing.T, dialect mcp.Dialect) {
		ada := caller("ada", access.KindUser)
		s := newWebhookGoServer(t, webhookGoOpen(t, dialect, false), 0)
		subscribe := func() string {
			t.Helper()
			got, err := s.store.Subscribe(ada, mcp.CallerOf(ada), mcp.EventSubscribeRequest{Name: "ticket.changed", CallbackURL: "http://127.0.0.1:9/in", Secret: "0123456789abcdef", TTLSeconds: 60})
			if err != nil {
				t.Fatal(err)
			}
			return got.SubscriptionID
		}
		expired := subscribe()
		endpoint := s.create(ada, "http://127.0.0.1:9/in").Endpoint
		if _, err := s.served.DisableWebhookEndpoint(ada, endpoint.ID); err != nil {
			t.Fatal(err)
		}
		s.clock.advance(time.Hour)
		subscribe()
		if row := s.d.row(t, "mcp_event_subscription", rowID(expired)); row != nil {
			t.Error("the subscription whose time was up stays")
		}
		enabled, err := s.served.EnableWebhookEndpoint(ada, endpoint.ID)
		if err != nil || enabled.Status != ir.WebhookEndpointActive {
			t.Errorf("enabling it after another subscribed = %+v, %v", enabled, err)
		}
	})
}

// TestWebhookGoLastErrorShowsNoPath: why a delivery failed names no path or
// query of its URL, whichever check it failed at, since a manager reads it.
func TestWebhookGoLastErrorShowsNoPath(t *testing.T) {
	webhookGoEach(t, func(t *testing.T, dialect mcp.Dialect) {
		ada := caller("ada", access.KindUser)
		s := newWebhookGoServer(t, webhookGoOpen(t, dialect, false), 0)
		// An address the policy no longer admits, a URL it cannot read, and a
		// receiver that breaks the connection off.
		receiver := newReceiver(t, 204)
		receiver.server.Close()
		for _, target := range []string{"https://10.0.0.1/hidden-path?token=hidden-query", "http://127.0.0.1:99999/hidden-path?token=hidden-query", "http://127.0.0.1:9/hidden-path%zz?token=hidden-query", receiver.server.URL + "/hidden-path?token=hidden-query"} {
			endpoint := s.create(ada, "http://127.0.0.1:9/in").Endpoint
			if _, err := s.d.admin.Exec(s.d.bind("UPDATE mcp_event_subscription SET callback_url = ? WHERE id = ?"), target, rowID(endpoint.ID)); err != nil {
				t.Fatal(err)
			}
			test, err := s.served.TestWebhookEndpoint(ada, endpoint.ID)
			if err != nil {
				t.Fatal(err)
			}
			s.work(ada, test.ID)
			got, err := s.served.GetWebhookDelivery(ada, endpoint.ID, test.ID)
			if err != nil || got.State != ir.WebhookDeliveryDead || got.LastError == "" {
				t.Fatalf("a delivery to %s = %+v, %v", target, got, err)
			}
			if strings.Contains(got.LastError, "hidden") {
				t.Errorf("lastError holds the URL: %s", got.LastError)
			}
		}
	})
}

// TestWebhookGoWhichDeathDisables: a server started with a lower DisableAfter
// disables an endpoint at the next delivery that counts, and neither a test's
// death nor that of one older than the endpoint's lastSeq is one.
func TestWebhookGoWhichDeathDisables(t *testing.T) {
	webhookGoEach(t, func(t *testing.T, dialect mcp.Dialect) {
		ada := caller("ada", access.KindUser)
		d := webhookGoOpen(t, dialect, false)
		s := newWebhookGoServer(t, d, 9)
		receiver := newReceiver(t, 410, 204, 410)
		endpoint := s.create(ada, receiver.server.URL+"/in").Endpoint
		seen := map[string]bool{}
		change := func() (id string) {
			t.Helper()
			s.change(ada)
			for _, delivery := range s.deliveries(ada, endpoint.ID) {
				if !seen[delivery.ID] {
					id = delivery.ID
				}
			}
			seen[id] = true
			s.work(ada, id)
			return id
		}
		// The first dies, the second is taken, and the third and fourth die.
		first := change()
		change()
		change()
		change()
		s.deliver = newWebhookGoServer(t, d, 2).deliver
		status := func(want string) {
			t.Helper()
			if got, err := s.served.GetWebhookEndpoint(ada, endpoint.ID); err != nil || got.Status != want {
				t.Fatalf("the endpoint is %+v, %v; want it %s", got, err, want)
			}
		}
		test, err := s.served.TestWebhookEndpoint(ada, endpoint.ID)
		if err != nil {
			t.Fatal(err)
		}
		seen[test.ID] = true
		s.work(ada, test.ID)
		status(ir.WebhookEndpointActive)
		if _, err := s.served.RedeliverWebhookDelivery(ada, endpoint.ID, first); err != nil {
			t.Fatal(err)
		}
		s.work(ada, first)
		status(ir.WebhookEndpointActive)
		change()
		status(ir.WebhookEndpointDisabled)
	})
}

// TestWebhookGoTenantsEndpoint: on tables tenancy scopes the deliverer signs
// for the tenant's endpoint and disables it for its failures, and a cursor of
// one list is none of the other's.
func TestWebhookGoTenantsEndpoint(t *testing.T) {
	webhookGoEach(t, func(t *testing.T, dialect mcp.Dialect) {
		ada := inTenant(caller("ada", access.KindUser), alphaTenant)
		s := newWebhookGoServer(t, webhookGoOpen(t, dialect, true), 1)
		receiver := newReceiver(t, 410)
		made := s.create(ada, receiver.server.URL+"/in")
		s.create(ada, receiver.server.URL+"/in")
		overlap := int64(60)
		rotated, err := s.served.RotateWebhookEndpointSecret(ada, made.Endpoint.ID, mcp.RotateWebhookEndpointSecretInput{OverlapSeconds: &overlap})
		if err != nil {
			t.Fatal(err)
		}
		s.change(inTenant(context.Background(), betaTenant))
		if got := s.deliveries(ada, made.Endpoint.ID); len(got) != 0 {
			t.Fatalf("another tenant's event reached the endpoint: %+v", got)
		}
		s.change(ada)
		s.work(ada, s.deliveries(ada, made.Endpoint.ID)[0].ID)
		if len(receiver.got) != 1 {
			t.Fatalf("%d POSTs, want 1", len(receiver.got))
		}
		for _, secret := range []string{rotated.Secret, made.Secret} {
			if !mcp.VerifyStandardWebhook(secret, receiver.got[0].headers, receiver.got[0].body, s.clock.Now().Unix(), 0) {
				t.Error("a receiver that knows one of a rotation's secrets does not verify the delivery")
			}
		}
		got, err := s.served.GetWebhookEndpoint(ada, made.Endpoint.ID)
		if err != nil || got.Status != ir.WebhookEndpointDisabled || got.DisabledReason != ir.WebhookEndpointDisabledByFailures || got.DisabledAt == nil {
			t.Errorf("after its delivery died the endpoint is %+v, %v", got, err)
		}
		if _, err := s.served.GetWebhookEndpoint(inTenant(caller("ada", access.KindUser), betaTenant), made.Endpoint.ID); webhookGoStatus(err) != 404 {
			t.Errorf("the same person in another tenant reads the endpoint: %v", err)
		}

		page, err := s.served.ListWebhookEndpoints(ada, false, paging.Request{Limit: 1})
		if err != nil || page.Next == nil {
			t.Fatalf("a page of one of two endpoints = %+v, %v", page, err)
		}
		if _, err := s.served.ListWebhookDeliveries(ada, made.Endpoint.ID, "", paging.Request{Cursor: *page.Next}); webhookGoStatus(err) != 400 {
			t.Errorf("the deliveries take a cursor of the endpoints: %v", err)
		}
	})
}

// TestWebhookGoManagerSeesTheOrigin: of an endpoint that is not theirs a
// manager sees the scheme, host and port of its URL, and no more.
func TestWebhookGoManagerSeesTheOrigin(t *testing.T) {
	d := webhookGoOpen(t, mcp.SQLite, false)
	s := newWebhookGoServer(t, d, 0)
	manages, err := mcp.NewWebhookEndpoints(d.db, mcp.WebhookEndpointsOptions{Dialect: d.dialect, Tables: d.tables, Definitions: webhookGoDefs, SealSecret: webhookGoSeal, OpenSecret: webhookGoUnseal, Manage: &mcp.EventAccess{Permissions: []string{"webhooks.manage"}}})
	if err != nil {
		t.Fatal(err)
	}
	mel := caller("mel", access.KindUser, "webhooks.manage")
	for given, want := range map[string]string{
		"https://Hooks.Example.com/in?token=1":  "https://hooks.example.com",
		"https://hooks.example.com:8443/in#top": "https://hooks.example.com:8443",
		"http://127.0.0.1:9/in":                 "http://127.0.0.1:9",
	} {
		made := s.create(caller("ada", access.KindUser), given)
		got, err := manages.GetWebhookEndpoint(mel, made.Endpoint.ID)
		if err != nil || got.URL != want || got.Mine {
			t.Errorf("a manager sees %s as %+v, %v; want %s", given, got, err, want)
		}
		if origin, err := url.Parse(got.URL); err != nil || origin.Path != "" || origin.RawQuery != "" {
			t.Errorf("a manager sees %s", got.URL)
		}
	}
}

// TestWebhookGoWhoOwns: an endpoint belongs to a user, a party or an agent. A
// share link and a caller without a subject are refused each operation before
// a row is read or written.
func TestWebhookGoWhoOwns(t *testing.T) {
	s := newWebhookGoServer(t, webhookGoOpen(t, mcp.SQLite, false), 0)
	for _, kind := range []access.Kind{access.KindUser, access.KindParty, access.KindAgent, ""} {
		want := "user:ada"
		if kind != "" {
			want = string(kind) + ":ada"
		}
		if got := s.create(caller("ada", kind), "https://hooks.example.com/in"); got.Endpoint.Owner != want {
			t.Errorf("an endpoint of the kind %q has the owner %s, want %s", kind, got.Endpoint.Owner, want)
		}
	}
	for name, ctx := range map[string]context.Context{
		"a share link": caller("ada", access.KindLink),
		"an extension": caller("ada", access.KindExtension),
		"no subject":   caller("", access.KindUser),
	} {
		_, listed := s.served.ListWebhookEndpoints(ctx, false, paging.Request{})
		_, created := s.served.CreateWebhookEndpoint(ctx, mcp.CreateWebhookEndpointInput{Event: "ticket.changed", URL: "https://hooks.example.com/in"})
		for op, err := range map[string]error{"list": listed, "create": created} {
			var refused *apperror.AppError
			if !errors.As(err, &refused) || refused.Code != apperror.ErrCodeForbidden {
				t.Errorf("%s of %s answers %v, want a 403", op, name, err)
			}
		}
	}
}

// TestWebhookGoOptions: the service and the deliverer refuse to start without
// what an endpoint needs.
func TestWebhookGoOptions(t *testing.T) {
	d := webhookGoOpen(t, mcp.SQLite, false)
	without := d.tables
	without.Endpoints = false
	for name, opts := range map[string]mcp.WebhookEndpointsOptions{
		"tables without endpoints": {Dialect: d.dialect, Tables: without, SealSecret: webhookGoSeal, OpenSecret: webhookGoUnseal},
		"no key to seal with":      {Dialect: d.dialect, Tables: d.tables, OpenSecret: webhookGoUnseal},
		"no key to open with":      {Dialect: d.dialect, Tables: d.tables, SealSecret: webhookGoSeal},
	} {
		if _, err := mcp.NewWebhookEndpoints(d.db, opts); err == nil {
			t.Errorf("%s: the service starts", name)
		}
	}
	if _, err := mcp.NewWebhookDeliveries(d.db, mcp.WebhookDeliveryOptions{Dialect: d.dialect, Tables: d.tables, OpenSecret: webhookGoOpener("secret")}); err == nil {
		t.Error("the deliverer of endpoints starts without a key that opens a rotated secret")
	}
}

// TestWebhookGoWireIDs: the ids of the parity file map to Go's and back to
// the same UUID, and nothing else does.
func TestWebhookGoWireIDs(t *testing.T) {
	id := uuid.MustParse("018f0000-0000-7000-8000-0000000000d1")
	wire, ok := webhookGoEventID("evt_018f00000000700080000000000000d1")
	if !ok || wire != rowrefs.UUIDFromDB(id.String()) {
		t.Errorf("evt_018f… is %q on Go's wire, want %q", wire, rowrefs.UUIDFromDB(id.String()))
	}
	if back, ok := webhookGoFileEventID(wire); !ok || back != "evt_018f00000000700080000000000000d1" {
		t.Errorf("and back %q", back)
	}
	for _, other := range []string{"evt_1", "evt_018F00000000700080000000000000D1", id.String(), wire} {
		if got, ok := webhookGoEventID(other); ok {
			t.Errorf("%q maps to %q", other, got)
		}
	}
	for _, other := range []string{id.String(), "evt_018f00000000700080000000000000d1", ""} {
		if got, ok := webhookGoFileEventID(other); ok {
			t.Errorf("%q maps back to %q", other, got)
		}
	}
}
