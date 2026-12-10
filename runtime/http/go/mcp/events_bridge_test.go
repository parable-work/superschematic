package mcp_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/subscribe"
	"github.com/parable-work/superschematic/runtime/http/go/worker"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// The bridge of a database's @event into the MCP event log and its
// webhook fan-out (#1106), through a notifications.Host over the test's
// database, as the notifier's route runs it; and the deliveries worker's
// handler, which signs and POSTs each delivery, retries a transient
// failure through the queue, and marks a permanent one dead.

// bridgeHost is a notifications.Host over a database/sql handle, whose
// rows of Task are in memory: the system reads every one, a user one
// whose readers name them, and a party one its grants reach.
type bridgeHost struct {
	db      *sql.DB
	tx      *sql.Tx
	sqlite  bool
	tasks   map[string]map[string]any
	readers map[string][]string
	perms   map[string][]string
	grants  map[string][]access.GrantReach
}

type (
	principalKey struct{}
	systemKey    struct{}
)

func (h *bridgeHost) Dialect() string {
	if h.sqlite {
		return notifications.DialectSQLite
	}
	return notifications.DialectPostgres
}

func (h *bridgeHost) Query(ctx context.Context, query string, args ...any) ([]notifications.Row, error) {
	var rows *sql.Rows
	var err error
	if h.tx != nil {
		rows, err = h.tx.QueryContext(ctx, query, args...)
	} else {
		rows, err = h.db.QueryContext(ctx, query, args...)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []notifications.Row
	for rows.Next() {
		cells := make([]any, len(columns))
		ptrs := make([]any, len(columns))
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := notifications.Row{}
		for i, column := range columns {
			row[column] = cells[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (h *bridgeHost) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	var result sql.Result
	var err error
	if h.tx != nil {
		result, err = h.tx.ExecContext(ctx, query, args...)
	} else {
		result, err = h.db.ExecContext(ctx, query, args...)
	}
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (h *bridgeHost) Transaction(ctx context.Context, fn func(notifications.Host) error) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	in := *h
	in.tx = tx
	if err := fn(&in); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (h *bridgeHost) In(any) (notifications.Host, error) { return h, nil }
func (h *bridgeHost) Tx() any                            { return h.tx }
func (h *bridgeHost) As(ctx context.Context, p access.Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}
func (h *bridgeHost) System(ctx context.Context) context.Context {
	return context.WithValue(ctx, systemKey{}, true)
}
func (h *bridgeHost) Acting(ctx context.Context, p access.Principal, _ []string) context.Context {
	return h.As(ctx, p)
}
func (h *bridgeHost) Definitions() *notifications.Definitions { return &notifications.Definitions{} }
func (h *bridgeHost) Enqueue(context.Context, notifications.Work, time.Duration) error {
	return nil
}
func (h *bridgeHost) Dispatch() notifications.Queue { return nil }

func (h *bridgeHost) Record(ctx context.Context, typeName, key string) (map[string]any, bool, error) {
	row, ok := h.tasks[key]
	if typeName != "Task" || !ok {
		return nil, false, nil
	}
	if system, _ := ctx.Value(systemKey{}).(bool); system {
		return row, true, nil
	}
	p, _ := ctx.Value(principalKey{}).(access.Principal)
	if p.Grants != nil {
		for _, g := range p.Grants {
			if g.TargetType == "Task" && g.TargetID == key {
				return row, true, nil
			}
		}
		return nil, false, nil
	}
	if p.Subject != "" && slices.Contains(h.readers[key], p.Subject) {
		return row, true, nil
	}
	// A row whose audience names a team the principal is in (#1167).
	for _, team := range p.Teams {
		if slices.Contains(h.readers[key], team) {
			return row, true, nil
		}
	}
	return nil, false, nil
}

func (h *bridgeHost) Find(context.Context, string, json.RawMessage, int) ([]map[string]any, error) {
	return nil, nil
}
func (h *bridgeHost) Update(context.Context, string, string, json.RawMessage) error { return nil }
func (h *bridgeHost) Permissions(_ context.Context, user string) ([]string, error) {
	return h.perms[user], nil
}
func (h *bridgeHost) RoleHolders(context.Context, string) ([]string, error) { return nil, nil }
func (h *bridgeHost) ActiveGrants(_ context.Context, holder string, _ time.Time) ([]access.GrantReach, error) {
	return h.grants[holder], nil
}
func (h *bridgeHost) Seated(context.Context, string, string, string) ([]string, bool, error) {
	return nil, false, nil
}

var bridgeTables = mcp.EventTables{
	Log:              "mcp_event_log",
	Subscriptions:    "mcp_event_subscription",
	SubscriptionType: "McpEventSubscription",
	Deliveries:       "mcp_event_delivery_queue",
}

var bridgeDefs = []mcp.EventDefinition{{
	Name:          "task.changed",
	Description:   "A task changed.",
	DeliveryModes: []string{mcp.EventDeliveryPoll, mcp.EventDeliveryPush, mcp.EventDeliveryWebhook},
}}

var bridgeAccess = map[string]mcp.EventAccess{"task.changed": {RequiresAuth: true, Permissions: []string{"tasks.read"}}}

// caller is a request's context as the endpoint authenticated it.
func caller(subject string, kind access.Kind, permissions ...string) context.Context {
	ctx := session.ContextWithPrincipalID(context.Background(), subject)
	ctx = session.ContextWithCaller(ctx, access.Principal{Subject: subject, Kind: kind})
	return session.ContextWithRoles(ctx, []session.Role{{Name: "role", Permissions: permissions}})
}

func newBridge(t *testing.T) *mcp.EventBridge {
	t.Helper()
	bridge, err := mcp.NewEventBridge(mcp.EventBridgeOptions{
		Tables:      bridgeTables,
		Definitions: bridgeDefs,
		Sources: []mcp.EventSource{{Name: "task.changed", Table: "Task", Kind: "changed", Project: func(record map[string]any) (any, error) {
			return map[string]any{"id": record["id"], "state": record["state"]}, nil
		}}},
		Access:    bridgeAccess,
		UserRoles: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return bridge
}

// count is the number of rows of table where holds.
func count(t *testing.T, db *sql.DB, d sqlDatabase, table, where string, args ...any) int {
	t.Helper()
	query := "SELECT COUNT(*) FROM " + table
	if where != "" {
		query += " WHERE " + where
	}
	if d.dialect == mcp.Postgres {
		for i := range args {
			query = strings.Replace(query, "?", fmt.Sprintf("$%d", i+1), 1)
		}
	}
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestEventBridgeLogsAndFansOutADatabaseEvent: a database event of a
// bridged table and kind lands in the log once, however often its route
// runs, with its row as its subject, and wakes a stream of another store;
// it fans out to the one subscription whose subscriber holds the event's
// permission, reads the row and whose filter the data matches.
func TestEventBridgeLogsAndFansOutADatabaseEvent(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		ctx := context.Background()
		db := d.open(t)
		host := &bridgeHost{
			db: db, sqlite: d.dialect == mcp.SQLite,
			tasks:   map[string]map[string]any{"t1": {"id": "t1", "title": "Pump", "state": "open"}},
			readers: map[string][]string{"t1": {"ada", "bea", "dot"}},
			perms:   map[string][]string{"ada": {"tasks.read"}, "bea": {}, "cal": {"tasks.read"}, "dot": {"tasks.read"}},
			grants:  map[string][]access.GrantReach{"cus": {{ID: "g1", TargetType: "Task", TargetID: "t1"}}},
		}
		policy := &mcp.WebhookPolicy{AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, AllowHTTP: true}
		readerOpts := mcp.SQLEventStoreOptions{Definitions: bridgeDefs, AuthorizeSubject: mcp.AuthorizeSubjectsIn(host), WebhookPolicy: policy}
		if d.dialect == mcp.Postgres {
			hub := subscribe.NewHub()
			t.Cleanup(hub.Close)
			listenCtx, stop := context.WithCancel(ctx)
			t.Cleanup(stop)
			listener, err := subscribe.ListenPostgresConfig(listenCtx, d.connConfig, hub, subscribe.WithChannel(mcp.EventsNotifyChannel), subscribe.WithRawPayloads())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			readerOpts.Wake, readerOpts.StreamPoll = mcp.EventWake(hub, "mcp_event_log"), time.Hour
		} else {
			// Another process's commit wakes no hook of this one: the
			// stream reads the log again on its poll.
			readerOpts.StreamPoll = 50 * time.Millisecond
		}
		reader := eventStore(t, d, d.open(t), readerOpts)

		// Subscriptions: ada may see the event and reads the row; bea
		// reads it without the permission; cal holds it and does not read
		// the row; dot's filter wants another state; cus, a party, reaches
		// the row through a grant.
		subscribeAs := func(ctx context.Context, args map[string]any) string {
			t.Helper()
			res, err := reader.Subscribe(ctx, mcp.CallerOf(ctx), mcp.EventSubscribeRequest{Name: "task.changed", Arguments: args, CallbackURL: "http://127.0.0.1:9/hook", Secret: "0123456789abcdef0123"})
			if err != nil {
				t.Fatal(err)
			}
			return res.SubscriptionID
		}
		ada := subscribeAs(caller("ada", access.KindUser, "tasks.read"), map[string]any{"state": "open"})
		subscribeAs(caller("bea", access.KindUser, "tasks.read"), nil)
		subscribeAs(caller("cal", access.KindUser, "tasks.read"), nil)
		subscribeAs(caller("dot", access.KindUser, "tasks.read"), map[string]any{"state": "closed"})
		cus := subscribeAs(caller("cus", access.KindParty, "tasks.read"), nil)
		if _, err := reader.Subscribe(caller("eve", access.KindUser, "tasks.read"), "eve", mcp.EventSubscribeRequest{Name: "task.changed", CallbackURL: "http://10.1.2.3/hook", Secret: "0123456789abcdef0123"}); err == nil {
			t.Error("events/subscribe took a callback the policy refuses")
		}

		got := make(chan mcp.EventOccurrence, 4)
		streamCtx, stopStream := context.WithCancel(caller("ada", access.KindUser, "tasks.read"))
		defer stopStream()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = reader.Stream(streamCtx, mcp.CallerOf(streamCtx), mcp.EventStreamRequest{Name: "task.changed"}, func(o mcp.EventOccurrence) error {
				got <- o
				return nil
			})
		}()

		bridge := newBridge(t)
		route := func(event mcp.BridgedEvent) {
			t.Helper()
			if err := host.Transaction(ctx, func(h notifications.Host) error { return bridge.Bridge(ctx, h, event) }); err != nil {
				t.Fatal(err)
			}
		}
		event := mcp.BridgedEvent{ID: "e1", Table: "Task", Key: "t1", Kind: "changed"}
		// The LISTEN connects in the background: give it a moment, then
		// route the event twice, as a retried route step would.
		time.Sleep(300 * time.Millisecond)
		route(event)
		route(event)
		route(mcp.BridgedEvent{ID: "e2", Table: "Task", Key: "t1", Kind: "closed"})
		route(mcp.BridgedEvent{ID: "e3", Table: "Task", Key: "gone", Kind: "changed"})

		select {
		case o := <-got:
			data, _ := o.Data.(map[string]any)
			if o.Name != "task.changed" || data["id"] != "t1" || data["state"] != "open" || o.Cursor != "1" {
				t.Errorf("streamed %+v", o)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the stream never woke for the bridged event")
		}
		if n := count(t, db, d, "mcp_event_log", ""); n != 1 {
			t.Errorf("the log holds %d occurrences, want 1", n)
		}
		if n := count(t, db, d, "mcp_event_log", "subject_table = ? AND subject_key = ?", "Task", "t1"); n != 1 {
			t.Errorf("the occurrence's subject is not its row: %d", n)
		}
		var subs []string
		rows, err := db.Query("SELECT CAST(subscription_id AS TEXT) FROM mcp_event_delivery_queue ORDER BY subscription_id")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			subs = append(subs, id)
		}
		_ = rows.Close()
		want := []string{rowID(ada), rowID(cus)}
		slices.Sort(want)
		if !slices.Equal(subs, want) {
			t.Errorf("deliveries to %v, want %v (ada and cus)", subs, want)
		}

		// Bob, who does not read the row, polls nothing.
		cursor := "0"
		poll, err := reader.Poll(caller("bob", access.KindUser, "tasks.read"), "bob", mcp.EventPollRequest{Name: "task.changed", Cursor: &cursor})
		if err != nil {
			t.Fatal(err)
		}
		if len(poll.Events) != 0 {
			t.Errorf("a caller who does not read the row polled %+v", poll.Events)
		}
		stopStream()
		<-done
	})
}

// rowID is a wire id as the key column holds it.
func rowID(wire string) string {
	return rowrefs.UUIDToDB(wire)
}

// receiver is a webhook receiver that answers each POST with the next of
// its statuses (the last again once they run out) and keeps what it got.
type receiver struct {
	server   *httptest.Server
	mu       sync.Mutex
	statuses []int
	got      []receivedHook
	hits     atomic.Int64
}

type receivedHook struct {
	headers map[string]string
	body    []byte
}

func newReceiver(t *testing.T, statuses ...int) *receiver {
	t.Helper()
	r := &receiver{statuses: statuses}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.hits.Add(1)
		r.mu.Lock()
		r.got = append(r.got, receivedHook{headers: map[string]string{
			"webhook-id":        req.Header.Get("webhook-id"),
			"webhook-timestamp": req.Header.Get("webhook-timestamp"),
			"webhook-signature": req.Header.Get("webhook-signature"),
		}, body: body})
		status := r.statuses[0]
		if len(r.statuses) > 1 {
			r.statuses = r.statuses[1:]
		}
		r.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(r.server.Close)
	return r
}

// testQueue is the deliveries queue as a worker claims it, over the
// test's table: a failure is due again at once, and dead after retries.
type testQueue struct {
	t       *testing.T
	db      *sql.DB
	d       sqlDatabase
	retries int
}

func (q testQueue) bind(query string) string {
	if q.d.dialect != mcp.Postgres {
		return query
	}
	for i := 1; strings.Contains(query, "?"); i++ {
		query = strings.Replace(query, "?", fmt.Sprintf("$%d", i), 1)
	}
	return query
}

// claim claims the delivery id with a new token, counting the attempt.
func (q testQueue) claim(id string) string {
	token := uuid.NewString()
	if _, err := q.db.Exec(q.bind("UPDATE mcp_event_delivery_queue SET state = 'claimed', claim_token = ?, attempts = attempts + 1 WHERE id = ?"), token, id); err != nil {
		q.t.Fatal(err)
	}
	return token
}

func (q testQueue) queue() worker.Queue {
	return worker.Queue{
		Name: "McpEventDelivery",
		Complete: func(_ context.Context, id, token string) error {
			_, err := q.db.Exec(q.bind("UPDATE mcp_event_delivery_queue SET state = 'done', claim_token = NULL WHERE id = ? AND claim_token = ?"), id, token)
			return err
		},
		Fail: func(_ context.Context, id, token, cause string) (bool, error) {
			if _, err := q.db.Exec(q.bind("UPDATE mcp_event_delivery_queue SET state = CASE WHEN attempts > ? THEN 'dead' ELSE 'ready' END, last_error = ?, claim_token = NULL, updated_at = ? WHERE id = ? AND claim_token = ?"), q.retries, cause, nowArg(q.d), id, token); err != nil {
				return false, err
			}
			return q.state(id) == "dead", nil
		},
		Release: func(context.Context, string, string) error { return nil },
	}
}

func (q testQueue) state(id string) string {
	var state string
	if err := q.db.QueryRow(q.bind("SELECT state FROM mcp_event_delivery_queue WHERE id = ?"), id).Scan(&state); err != nil {
		q.t.Fatal(err)
	}
	return state
}

// handle runs a worker's handling of the delivery id: it claims it,
// delivers it and records the outcome; the error Deliver returned.
func (q testQueue) handle(deliveries *mcp.WebhookDeliveries, id string) error {
	token := q.claim(id)
	wq := deliveries.WorkerQueue(q.queue())
	err := deliveries.Deliver(context.Background(), id)
	if err == nil {
		if cerr := wq.Complete(context.Background(), id, token); cerr != nil {
			q.t.Fatal(cerr)
		}
		return nil
	}
	if _, ferr := wq.Fail(context.Background(), id, token, err.Error()); ferr != nil {
		q.t.Fatal(ferr)
	}
	return err
}

func nowArg(d sqlDatabase) any {
	now := time.Now().UTC().Truncate(time.Millisecond)
	if d.dialect == mcp.SQLite {
		return now.Format("2006-01-02T15:04:05.000Z")
	}
	return now
}

// TestWebhookDeliveriesSignRetryAndDeadLetter: a delivery to a receiver
// the policy's allowlist admits is POSTed signed with the subscription's
// secret, which the runtime's verifier accepts; a 5xx is retried through
// the queue and dead once its retries are spent; a 4xx is dead at once;
// a callback the policy refuses is never contacted; and the deaths in a
// row disable the subscription.
func TestWebhookDeliveriesSignRetryAndDeadLetter(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		ctx := context.Background()
		db := d.open(t)
		host := &bridgeHost{
			db: db, sqlite: d.dialect == mcp.SQLite,
			tasks:   map[string]map[string]any{"t1": {"id": "t1", "state": "open"}},
			readers: map[string][]string{"t1": {"ada"}},
			perms:   map[string][]string{"ada": {"tasks.read"}},
		}
		ok, failing, rejecting, refused := newReceiver(t, 204), newReceiver(t, 503), newReceiver(t, 410), newReceiver(t, 204)
		policy := mcp.WebhookPolicy{AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, AllowHTTP: true}
		store := eventStore(t, d, db, mcp.SQLEventStoreOptions{Definitions: bridgeDefs, WebhookPolicy: &policy, SealSecret: func(row, secret string) (string, error) { return "sealed:" + row + ":" + secret, nil }})
		secret := "whsec_" + "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
		subscribe := func(url string) string {
			t.Helper()
			ctx := caller("ada", access.KindUser, "tasks.read")
			res, err := store.Subscribe(ctx, mcp.CallerOf(ctx), mcp.EventSubscribeRequest{Name: "task.changed", CallbackURL: url, Secret: secret})
			if err != nil {
				t.Fatal(err)
			}
			return rowID(res.SubscriptionID)
		}
		okSub, failingSub, rejectingSub, refusedSub := subscribe(ok.server.URL+"/hook"), subscribe(failing.server.URL+"/hook"), subscribe(rejecting.server.URL+"/hook"), subscribe(refused.server.URL+"/hook")
		// The refused subscription's callback moves to an address the
		// policy refuses after it subscribed: the IPv6 loopback, which
		// the allowlist does not name.
		_, port, _ := strings.Cut(strings.TrimPrefix(refused.server.URL, "http://"), ":")
		q := testQueue{t: t, db: db, d: d, retries: 1}
		if _, err := db.Exec(q.bind("UPDATE mcp_event_subscription SET callback_url = ? WHERE id = ?"), "http://[::1]:"+port+"/hook", refusedSub); err != nil {
			t.Fatal(err)
		}

		bridge := newBridge(t)
		if err := host.Transaction(ctx, func(h notifications.Host) error {
			return bridge.Bridge(ctx, h, mcp.BridgedEvent{ID: "e1", Table: "Task", Key: "t1", Kind: "changed"})
		}); err != nil {
			t.Fatal(err)
		}
		deliveryOf := func(sub string) string {
			var id string
			if err := db.QueryRow(q.bind("SELECT CAST(id AS TEXT) FROM mcp_event_delivery_queue WHERE subscription_id = ?"), sub).Scan(&id); err != nil {
				t.Fatalf("no delivery to %s: %v", sub, err)
			}
			return id
		}
		deliveries, err := mcp.NewWebhookDeliveries(db, mcp.WebhookDeliveryOptions{
			Dialect: d.dialect, Tables: bridgeTables, Policy: policy, Timeout: 5 * time.Second, DisableAfter: 2,
			OpenSecret: func(row, sealed string) (string, error) {
				if !strings.HasPrefix(sealed, "sealed:"+row+":") {
					return "", errors.New("sealed for another row")
				}
				return strings.TrimPrefix(sealed, "sealed:"+row+":"), nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		// Delivered, signed.
		okID := deliveryOf(okSub)
		if err := q.handle(deliveries, okID); err != nil {
			t.Fatalf("delivery = %v", err)
		}
		if q.state(okID) != "done" || len(ok.got) != 1 {
			t.Fatalf("state %s, %d POSTs", q.state(okID), len(ok.got))
		}
		hook := ok.got[0]
		if !mcp.VerifyStandardWebhook(secret, hook.headers, hook.body, time.Now().Unix(), 0) {
			t.Errorf("the signature does not verify: %+v", hook.headers)
		}
		var body map[string]any
		if err := json.Unmarshal(hook.body, &body); err != nil {
			t.Fatal(err)
		}
		if body["name"] != "task.changed" || body["eventId"] != hook.headers["webhook-id"] || body["subscriptionId"] == "" || body["cursor"] != "1" {
			t.Errorf("POSTed %s", hook.body)
		}
		var lastSeq int64
		if err := db.QueryRow(q.bind("SELECT last_seq FROM mcp_event_subscription WHERE id = ?"), okSub).Scan(&lastSeq); err != nil || lastSeq != 1 {
			t.Errorf("lastSeq = %d, %v", lastSeq, err)
		}

		// A 503 is retried, then dead.
		failingID := deliveryOf(failingSub)
		var deliveryErr *mcp.WebhookDeliveryError
		if err := q.handle(deliveries, failingID); !errors.As(err, &deliveryErr) || deliveryErr.Permanent || q.state(failingID) != "ready" {
			t.Fatalf("first 503: %v, state %s", err, q.state(failingID))
		}
		if err := q.handle(deliveries, failingID); err == nil || q.state(failingID) != "dead" {
			t.Fatalf("second 503: %v, state %s", err, q.state(failingID))
		}
		if failing.hits.Load() != 2 {
			t.Errorf("the failing receiver got %d POSTs, want 2", failing.hits.Load())
		}

		// A 410 is dead at once.
		rejectingID := deliveryOf(rejectingSub)
		if err := q.handle(deliveries, rejectingID); !errors.As(err, &deliveryErr) || !deliveryErr.Permanent || q.state(rejectingID) != "dead" {
			t.Fatalf("410: %v, state %s", err, q.state(rejectingID))
		}

		// A refused callback is never contacted, and is dead at once.
		refusedID := deliveryOf(refusedSub)
		if err := q.handle(deliveries, refusedID); !errors.As(err, &deliveryErr) || !deliveryErr.Permanent || q.state(refusedID) != "dead" {
			t.Fatalf("refused: %v, state %s", err, q.state(refusedID))
		}
		if refused.hits.Load() != 0 {
			t.Errorf("the refused receiver got %d POSTs", refused.hits.Load())
		}

		// Two deaths in a row disable the subscription: the next event
		// fans out to every subscription but the rejecting one's... once
		// it dies again.
		if err := host.Transaction(ctx, func(h notifications.Host) error {
			return bridge.Bridge(ctx, h, mcp.BridgedEvent{ID: "e2", Table: "Task", Key: "t1", Kind: "changed"})
		}); err != nil {
			t.Fatal(err)
		}
		var second string
		if err := db.QueryRow(q.bind("SELECT CAST(id AS TEXT) FROM mcp_event_delivery_queue WHERE subscription_id = ? AND state = 'ready'"), rejectingSub).Scan(&second); err != nil {
			t.Fatal(err)
		}
		if err := q.handle(deliveries, second); err == nil {
			t.Fatal("the second 410 delivered")
		}
		if n := count(t, db, d, "mcp_event_subscription", "id = ? AND expires_at > ?", rejectingSub, nowArg(d)); n != 0 {
			t.Error("two deliveries died in a row and the subscription is still active")
		}
		if n := count(t, db, d, "mcp_event_subscription", "id = ? AND expires_at > ?", okSub, nowArg(d)); n != 1 {
			t.Error("the subscription that took its delivery was disabled")
		}
		if err := host.Transaction(ctx, func(h notifications.Host) error {
			return bridge.Bridge(ctx, h, mcp.BridgedEvent{ID: "e3", Table: "Task", Key: "t1", Kind: "changed"})
		}); err != nil {
			t.Fatal(err)
		}
		if n := count(t, db, d, "mcp_event_delivery_queue", "subscription_id = ?", rejectingSub); n != 2 {
			t.Errorf("the disabled subscription has %d deliveries, want the 2 before it was disabled", n)
		}
	})
}

// teamHost is a routing transaction's host over a database with teams,
// which it reads a subscriber's in, as the generated ORM's host does.
type teamHost struct {
	*bridgeHost
	*teamAuthority
}

// teamAuthority is a database's teams, by member, which a test changes.
type teamAuthority struct {
	mu      sync.Mutex
	members map[string][]string
	reads   int
}

func (a *teamAuthority) Teams(_ context.Context, ids []string) ([]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	var out []string
	for _, id := range ids {
		out = append(out, a.members[id]...)
	}
	return out, nil
}

// TestEventBridgeReadsASubscribersTeamsAtEachFanOut: a subscriber in a
// team is delivered the event of a row whose audience names the team, as
// a poll of theirs reads it; one outside the team is not, and a member
// removed from the team after subscribing and before the event is not
// (#1167).
func TestEventBridgeReadsASubscribersTeamsAtEachFanOut(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		ctx := context.Background()
		db := d.open(t)
		host := &bridgeHost{
			db: db, sqlite: d.dialect == mcp.SQLite,
			tasks:   map[string]map[string]any{"t1": {"id": "t1", "state": "open"}},
			readers: map[string][]string{"t1": {"team-ops"}},
			perms:   map[string][]string{"mem": {"tasks.read"}, "out": {"tasks.read"}, "gone": {"tasks.read"}},
		}
		teams := &teamAuthority{members: map[string][]string{"mem": {"team-ops"}, "gone": {"team-ops"}}}
		store := eventStore(t, d, db, mcp.SQLEventStoreOptions{Definitions: bridgeDefs, WebhookPolicy: &mcp.WebhookPolicy{AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, AllowHTTP: true}})
		subscribed := map[string]string{}
		for _, who := range []string{"mem", "out", "gone"} {
			res, err := store.Subscribe(caller(who, access.KindUser, "tasks.read"), who, mcp.EventSubscribeRequest{Name: "task.changed", CallbackURL: "http://127.0.0.1:9/" + who, Secret: "0123456789abcdef0123"})
			if err != nil {
				t.Fatal(err)
			}
			subscribed[rowID(res.SubscriptionID)] = who
		}
		// Gone leaves the team before the event.
		teams.mu.Lock()
		delete(teams.members, "gone")
		teams.mu.Unlock()
		bridge, err := mcp.NewEventBridge(mcp.EventBridgeOptions{
			Tables:      bridgeTables,
			Definitions: bridgeDefs,
			Sources:     []mcp.EventSource{{Name: "task.changed", Table: "Task", Kind: "changed"}},
			Access:      bridgeAccess,
			UserRoles:   true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := host.Transaction(ctx, func(h notifications.Host) error {
			return bridge.Bridge(ctx, teamHost{h.(*bridgeHost), teams}, mcp.BridgedEvent{ID: "e1", Table: "Task", Key: "t1", Kind: "changed"})
		}); err != nil {
			t.Fatal(err)
		}
		rows, err := db.Query("SELECT CAST(subscription_id AS TEXT) FROM mcp_event_delivery_queue")
		if err != nil {
			t.Fatal(err)
		}
		var to []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			to = append(to, subscribed[id])
		}
		_ = rows.Close()
		if !slices.Equal(to, []string{"mem"}) {
			t.Errorf("delivered to %v, want the team's member alone", to)
		}
		if teams.reads == 0 {
			t.Error("the fan-out read no subscriber's teams")
		}
	})
}
