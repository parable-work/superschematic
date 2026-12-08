package subscribe

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

type sseFrame struct {
	ID    string
	Event string
	Data  string
}

type sseClient struct {
	resp   *http.Response
	frames chan sseFrame
	done   chan struct{}
}

func openSSE(t *testing.T, url string, headers map[string]string) (*sseClient, int, http.Header) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Cleanup(func() { _ = resp.Body.Close() })
		return nil, resp.StatusCode, resp.Header
	}
	c := &sseClient{
		resp:   resp,
		frames: make(chan sseFrame, 32),
		done:   make(chan struct{}),
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	go func() {
		defer close(c.done)
		defer close(c.frames)
		scanner := bufio.NewScanner(resp.Body)
		var frame sseFrame
		var dataLines []string
		hasFields := false
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				if hasFields {
					frame.Data = strings.Join(dataLines, "\n")
					if frame.Event == "" {
						frame.Event = "message"
					}
					c.frames <- frame
					frame = sseFrame{}
					dataLines = nil
					hasFields = false
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "id":
				frame.ID = value
				hasFields = true
			case "event":
				frame.Event = value
				hasFields = true
			case "data":
				dataLines = append(dataLines, value)
				hasFields = true
			}
		}
	}()
	return c, resp.StatusCode, resp.Header
}

func (c *sseClient) next(t *testing.T, timeout time.Duration) (sseFrame, bool) {
	t.Helper()
	select {
	case frame, ok := <-c.frames:
		return frame, ok
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for SSE frame after %v", timeout)
		return sseFrame{}, false
	}
}

func (c *sseClient) expectQuiet(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case frame, ok := <-c.frames:
		if ok {
			t.Fatalf("expected no SSE frame, got %+v", frame)
		}
	case <-time.After(wait):
	}
}

func (c *sseClient) close() {
	_ = c.resp.Body.Close()
}

func strPtr(s string) *string { return &s }

func TestAcceptsEventStream(t *testing.T) {
	cases := []struct {
		accept string
		want   bool
	}{
		{"", false},
		{"application/json", false},
		{"text/event-stream", true},
		{"application/json, text/event-stream;q=0.9", true},
		{"TEXT/EVENT-STREAM; charset=utf-8", true},
		{"text/event-stream;q=0", false},
		{"text/event-stream; q=0.0", false},
		{"text/event-stream;q=0, text/event-stream;q=0.5", true},
	}
	for _, tc := range cases {
		h := http.Header{}
		if tc.accept != "" {
			h.Set("Accept", tc.accept)
		}
		if got := AcceptsEventStream(h); got != tc.want {
			t.Errorf("AcceptsEventStream(%q) = %v, want %v", tc.accept, got, tc.want)
		}
	}
}

func TestParseNotice(t *testing.T) {
	n, ok := ParseNotice(`{"table":"order","key":"o-1","by":{"customer_id":"u-1","count":3,"flag":true,"empty":null}}`)
	if !ok {
		t.Fatal("expected valid notice")
	}
	if n.Table != "order" || n.Key != "o-1" {
		t.Fatalf("notice = %+v", n)
	}
	if n.By["customer_id"] == nil || *n.By["customer_id"] != "u-1" ||
		n.By["count"] == nil || *n.By["count"] != "3" ||
		n.By["flag"] == nil || *n.By["flag"] != "true" ||
		n.By["empty"] != nil {
		t.Fatalf("notice.By = %+v", n.By)
	}

	for _, bad := range []string{
		"",
		"not json",
		"[]",
		`{"table":"","key":"1"}`,
		`{"table":"order"}`,
		`{"table":"order","key":123}`,
		`{"table":"order","key":"1","by":null}`,
		`{"table":"order","key":"1","by":{"nested":{}}}`,
	} {
		if _, ok := ParseNotice(bad); ok {
			t.Errorf("ParseNotice(%q) = ok, want false", bad)
		}
	}
}

func TestMatchesWatch(t *testing.T) {
	watch := Watch{
		Table:              "Order",
		SQLTable:           "order",
		Key:                "id",
		OverridePermission: "orders.admin",
		By: []WatchFilter{
			{Column: "team_id", Param: "teamId"},
			{Column: "customer_id"},
			{Column: "assignee_id"},
		},
	}
	pathParams := map[string]string{"teamId": "t-1", "id": "o-1"}
	user := Caller{Key: "u-1", Subject: "u-1", Permissions: []string{"orders.read"}}
	admin := Caller{Key: "u-admin", Subject: "u-admin", Permissions: []string{"orders.admin"}}

	// Exact match on key, team_id, and caller customer_id.
	if !MatchesWatch(Notice{Table: "order", Key: "o-1", By: map[string]*string{"team_id": strPtr("t-1"), "customer_id": strPtr("u-1"), "assignee_id": nil}}, watch, pathParams, user, nil) {
		t.Fatal("expected exact match")
	}
	// Wrong key rejected.
	if MatchesWatch(Notice{Table: "order", Key: "o-2", By: map[string]*string{"team_id": strPtr("t-1"), "customer_id": strPtr("u-1"), "assignee_id": nil}}, watch, pathParams, user, nil) {
		t.Fatal("expected wrong key rejected")
	}
	// Table-level SQLite notice (empty key, no by) matches conservatively.
	if !MatchesWatch(Notice{Table: "order"}, watch, pathParams, user, nil) {
		t.Fatal("expected table-level SQLite notice to match")
	}
	// Wrong team_id rejected (ANDed).
	if MatchesWatch(Notice{Table: "order", Key: "o-1", By: map[string]*string{"team_id": strPtr("t-2"), "customer_id": strPtr("u-1"), "assignee_id": nil}}, watch, pathParams, user, nil) {
		t.Fatal("expected wrong team_id rejected")
	}
	// Different customer and assignee rejected for normal user, allowed for override permission.
	otherNotice := Notice{Table: "order", Key: "o-1", By: map[string]*string{"team_id": strPtr("t-1"), "customer_id": strPtr("u-2"), "assignee_id": strPtr("u-3")}}
	if MatchesWatch(otherNotice, watch, pathParams, user, nil) {
		t.Fatal("expected non-matching caller rejected")
	}
	if !MatchesWatch(otherNotice, watch, pathParams, admin, nil) {
		t.Fatal("expected override permission to bypass caller filter")
	}
}

// A notice holds a UUID key or by column as the trigger writes it,
// <column>::text, hyphenated; a client names the row by the id a response
// wrote, base62. The two name one row (#1078).
func TestMatchesWatchUUIDForms(t *testing.T) {
	const (
		orderDB    = "0b6d4e9a-5f3c-4c2e-9a1b-7d8e9f0a1b2c"
		teamDB     = "6a1f2e3d-4c5b-4a69-8877-665544332211"
		customerDB = "f0e1d2c3-b4a5-4968-8776-655443322110"
	)
	order, team, customer := rowrefs.UUIDFromDB(orderDB), rowrefs.UUIDFromDB(teamDB), rowrefs.UUIDFromDB(customerDB)
	if len(order) == 36 || len(team) == 36 || len(customer) == 36 {
		t.Fatalf("base62 forms = %q %q %q", order, team, customer)
	}
	keyed := Watch{Table: "Order", SQLTable: "order", Key: "id", By: []WatchFilter{{Column: "team_id", Param: "teamId"}}}
	notice := Notice{Table: "order", Key: orderDB, By: map[string]*string{"team_id": strPtr(teamDB)}}
	for name, params := range map[string]map[string]string{
		"base62":           {"id": order, "teamId": team},
		"hyphenated":       {"id": orderDB, "teamId": teamDB},
		"upper hyphenated": {"id": strings.ToUpper(orderDB), "teamId": strings.ToUpper(teamDB)},
	} {
		if !MatchesWatch(notice, keyed, params, Caller{}, nil) {
			t.Errorf("%s: a notice of the row did not match", name)
		}
	}
	if MatchesWatch(Notice{Table: "order", Key: customerDB, By: notice.By}, keyed, map[string]string{"id": order, "teamId": team}, Caller{}, nil) {
		t.Error("a notice of another row matched")
	}
	if MatchesWatch(Notice{Table: "order", Key: orderDB, By: map[string]*string{"team_id": strPtr(customerDB)}}, keyed, map[string]string{"id": order, "teamId": team}, Caller{}, nil) {
		t.Error("a notice of another parent matched")
	}

	owned := Watch{Table: "Order", SQLTable: "order", By: []WatchFilter{{Column: "customer_id"}}}
	ownerNotice := Notice{Table: "order", Key: orderDB, By: map[string]*string{"customer_id": strPtr(customerDB)}}
	if !MatchesWatch(ownerNotice, owned, nil, Caller{Key: customer, Subject: customer}, nil) {
		t.Error("the owner's base62 subject did not match its hyphenated column")
	}
	if MatchesWatch(ownerNotice, owned, nil, Caller{Key: team, Subject: team}, nil) {
		t.Error("another caller's subject matched")
	}
	// A text column compares as text.
	if MatchesWatch(Notice{Table: "order", Key: "o-1", By: map[string]*string{"customer_id": strPtr("u-2")}}, owned, nil, Caller{Key: "u-1", Subject: "u-1"}, nil) {
		t.Error("a text subject matched another")
	}
}

func TestCanonicalJSONAndHashParity(t *testing.T) {
	a, err := CanonicalJSON(map[string]any{"b": 2, "a": map[string]any{"d": 4, "c": 3}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := CanonicalJSON(map[string]any{"a": map[string]any{"c": 3, "d": 4}, "b": 2})
	if err != nil {
		t.Fatal(err)
	}
	if a != `{"a":{"c":3,"d":4},"b":2}` || a != b {
		t.Fatalf("canonical = %q / %q", a, b)
	}
	if HashResult(a) != HashResult(b) || len(HashResult(a)) != 16 {
		t.Fatalf("hash = %q", HashResult(a))
	}
	// Exact 64-bit FNV-1a offset basis on empty string.
	if got := HashResult(""); got != "cbf29ce484222325" {
		t.Fatalf("HashResult(\"\") = %q, want cbf29ce484222325", got)
	}
	// Units above 0xff count by their two bytes, as TypeScript's hashResult
	// and the Rust runtime's hash_result read them.
	if got := HashResult(`{"name":"Zoë 東京 😀"}`); got != "21207c99654a9ed9" {
		t.Fatalf("HashResult(non-Latin-1) = %q, want 21207c99654a9ed9", got)
	}
}

// A number cursor is its text padded to 20 characters, as TypeScript's
// String(n).padStart(20, '0') writes it: 3.0 and 3 alike, 3.5 unrounded.
func TestDeltaCursorParity(t *testing.T) {
	items, err := ExtractDeltaItems([]any{
		map[string]any{"id": "a", "n": 3.0},
		map[string]any{"id": "b", "n": 3},
		map[string]any{"id": "c", "n": 3.5},
		map[string]any{"id": "d", "n": "2026-01-02T03:04:05Z"},
	}, "n", 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, item := range items {
		got = append(got, item.Cursor)
	}
	want := []string{
		"00000000000000000003|a",
		"00000000000000000003|b",
		"000000000000000003.5|c",
		"2026-01-02T03:04:05Z|d",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("cursors = %v, want %v", got, want)
	}
}

func TestServeSSELifecycle(t *testing.T) {
	hub := NewHub()
	var (
		mu      sync.Mutex
		status  = "pending"
		revoked = false
		runs    atomic.Int32
	)

	authMW := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			isRevoked := revoked
			mu.Unlock()
			if isRevoked {
				response.Error(w, http.StatusUnauthorized, "Session revoked", "unauthorized")
				return
			}
			ctx := session.ContextWithPrincipalID(r.Context(), "u-1")
			ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "member", Permissions: []string{"orders.read"}}})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}

	srv := httptest.NewServer(authMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !AcceptsEventStream(r.Header) {
			response.JSON(w, http.StatusOK, map[string]any{"status": "json-fallback"})
			return
		}
		Serve(w, r, ServeParams{
			Config: Config{
				Watches:             []Watch{{Table: "Order", SQLTable: "order", Key: "id"}},
				MaxStreamsPerCaller: 2,
				MinInterval:         20 * time.Millisecond,
				MaxLifetime:         5 * time.Second,
			},
			Hub:        hub,
			PathParams: map[string]string{"id": "o-1"},
			RecheckAuth: func(req *http.Request) (*http.Request, *ErrorEvent) {
				return RecheckMiddlewares(req, authMW)
			},
			Run: func(_ context.Context, _ *http.Request) (any, error) {
				runs.Add(1)
				mu.Lock()
				s := status
				mu.Unlock()
				return map[string]any{"id": "o-1", "status": s}, nil
			},
		})
	})))
	defer srv.Close()

	// 1. Plain JSON request gets normal JSON response.
	jsonResp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(jsonResp.Body)
	_ = jsonResp.Body.Close()
	if !strings.Contains(string(body), "json-fallback") {
		t.Fatalf("JSON fallback = %s", body)
	}

	// 2. Open SSE stream and receive initial frame.
	client1, code, hdr := openSSE(t, srv.URL, nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if !strings.HasPrefix(hdr.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("Content-Type = %q", hdr.Get("Content-Type"))
	}
	f1, ok := client1.next(t, 2*time.Second)
	if !ok || f1.Event != "data" || !strings.HasPrefix(f1.ID, "1:") || f1.Data != `{"id":"o-1","status":"pending"}` {
		t.Fatalf("initial frame = %+v, ok=%v", f1, ok)
	}

	// 3. Matching notice with unchanged data is deduplicated (no frame).
	hub.Notify(Notice{Table: "order", Key: "o-1"})
	client1.expectQuiet(t, 80*time.Millisecond)

	// 4. Non-matching key notice does not re-run.
	runsBefore := runs.Load()
	hub.Notify(Notice{Table: "order", Key: "o-other"})
	time.Sleep(50 * time.Millisecond)
	if runs.Load() != runsBefore {
		t.Fatalf("expected non-matching notice not to run handler")
	}

	// 5. Mutate state + notify -> receives updated frame with seq 2.
	mu.Lock()
	status = "paid"
	mu.Unlock()
	hub.Notify(Notice{Table: "order", Key: "o-1"})
	f2, ok := client1.next(t, 2*time.Second)
	if !ok || f2.Event != "data" || !strings.HasPrefix(f2.ID, "2:") || f2.Data != `{"id":"o-1","status":"paid"}` {
		t.Fatalf("updated frame = %+v, ok=%v", f2, ok)
	}

	// 6. Last-Event-ID resume skips unchanged initial frame, then receives new changes.
	client2, code2, _ := openSSE(t, srv.URL, map[string]string{"Last-Event-ID": f2.ID})
	if code2 != http.StatusOK {
		t.Fatalf("resume status = %d", code2)
	}
	client2.expectQuiet(t, 80*time.Millisecond)

	// 7. Third concurrent stream hits MaxStreamsPerCaller=2 -> 429 JSON problem.
	_, code3, _ := openSSE(t, srv.URL, nil)
	if code3 != http.StatusTooManyRequests {
		t.Fatalf("3rd stream status = %d, want 429", code3)
	}

	// 8. Revoke auth + notify -> terminal `event: error` with status 401 and stream closes.
	mu.Lock()
	revoked = true
	mu.Unlock()
	hub.Notify(Notice{Table: "order", Key: "o-1"})
	errFrame, ok := client1.next(t, 2*time.Second)
	if !ok || errFrame.Event != "error" {
		t.Fatalf("expected error frame, got %+v ok=%v", errFrame, ok)
	}
	var ev ErrorEvent
	if err := json.Unmarshal([]byte(errFrame.Data), &ev); err != nil {
		t.Fatalf("unmarshal error event: %v", err)
	}
	if ev.Status != http.StatusUnauthorized || ev.Code != "unauthorized" {
		t.Fatalf("error event = %+v", ev)
	}
	client2.close()
}

func TestServeMaxLifetimeAndHubClose(t *testing.T) {
	t.Run("maxLifetime emits reconnect", func(t *testing.T) {
		hub := NewHub()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Serve(w, r, ServeParams{
				Config: Config{
					Watches:     []Watch{{Table: "Order", SQLTable: "order"}},
					MaxLifetime: 60 * time.Millisecond,
				},
				Hub: hub,
				Run: func(_ context.Context, _ *http.Request) (any, error) {
					return map[string]any{"v": 1}, nil
				},
			})
		}))
		defer srv.Close()

		c, code, _ := openSSE(t, srv.URL, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d", code)
		}
		_, _ = c.next(t, time.Second)
		rec, ok := c.next(t, time.Second)
		if !ok || rec.Event != "reconnect" {
			t.Fatalf("expected reconnect event, got %+v ok=%v", rec, ok)
		}
	})

	t.Run("hub close emits reconnect and handler error emits error event", func(t *testing.T) {
		hub := NewHub()
		var fail atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Serve(w, r, ServeParams{
				Config: Config{
					Watches:     []Watch{{Table: "Order", SQLTable: "order"}},
					MinInterval: 0,
					MaxLifetime: 5 * time.Second,
				},
				Hub: hub,
				Run: func(_ context.Context, _ *http.Request) (any, error) {
					if fail.Load() {
						return nil, apperror.NotFoundError("order gone", nil)
					}
					return map[string]any{"v": 1}, nil
				},
			})
		}))
		defer srv.Close()

		c1, _, _ := openSSE(t, srv.URL, nil)
		_, _ = c1.next(t, time.Second)
		hub.Close()
		rec, ok := c1.next(t, time.Second)
		if !ok || rec.Event != "reconnect" {
			t.Fatalf("expected reconnect on hub.Close(), got %+v ok=%v", rec, ok)
		}

		// New hub to verify handler 404 error event.
		hub = NewHub()
		fail.Store(true)
		c2, _, _ := openSSE(t, srv.URL, nil)
		ef, ok := c2.next(t, time.Second)
		if !ok || ef.Event != "error" || !strings.Contains(ef.Data, `"status":404`) {
			t.Fatalf("expected 404 error frame, got %+v ok=%v", ef, ok)
		}
	})
}

type fakePGConn struct {
	mu        sync.Mutex
	listenSQL string
	notifyCh  chan *pgconn.Notification
	errCh     chan error
	closed    atomic.Bool
}

func (f *fakePGConn) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.mu.Lock()
	f.listenSQL = sql
	f.mu.Unlock()
	return pgconn.CommandTag{}, nil
}

func (f *fakePGConn) WaitForNotification(ctx context.Context) (*pgconn.Notification, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-f.errCh:
		return nil, err
	case n := <-f.notifyCh:
		return n, nil
	}
}

func (f *fakePGConn) Close(_ context.Context) error {
	f.closed.Store(true)
	return nil
}

func withTestConnector(fn func(ctx context.Context) (pgNotificationConn, error)) PostgresOption {
	return func(o *postgresOptions) {
		o.connect = fn
	}
}

func TestPostgresListenerReconnectAndNotify(t *testing.T) {
	hub := NewHub()
	received := make(chan *Notice, 8)
	unsub := hub.Subscribe(func(n *Notice) {
		received <- n
	})
	defer unsub()

	var connCount atomic.Int32
	conn1 := &fakePGConn{notifyCh: make(chan *pgconn.Notification, 4), errCh: make(chan error, 1)}
	conn2 := &fakePGConn{notifyCh: make(chan *pgconn.Notification, 4), errCh: make(chan error, 1)}
	connected2 := make(chan struct{})

	listener, err := ListenPostgresDialer(
		context.Background(),
		nil,
		hub,
		WithBackoff(15*time.Millisecond, 50*time.Millisecond),
		withTestConnector(func(_ context.Context) (pgNotificationConn, error) {
			n := connCount.Add(1)
			if n == 1 {
				return conn1, nil
			}
			close(connected2)
			return conn2, nil
		}),
	)
	if err != nil {
		t.Fatalf("ListenPostgresDialer: %v", err)
	}

	conn1.notifyCh <- &pgconn.Notification{
		Channel: NotifyChannel,
		Payload: `{"table":"order","key":"o-42"}`,
	}
	select {
	case got := <-received:
		if got == nil || got.Table != "order" || got.Key != "o-42" {
			t.Fatalf("first notice = %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first pg_notify")
	}

	// Drop connection 1 -> listener reconnects and triggers NotifyAll (nil notice).
	conn1.errCh <- errors.New("connection reset")
	select {
	case <-connected2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect")
	}
	select {
	case got := <-received:
		if got != nil {
			t.Fatalf("expected NotifyAll (nil notice) on reconnect, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect NotifyAll")
	}

	if err := listener.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !conn2.closed.Load() {
		t.Fatal("expected active pgx connection to be closed")
	}
}

func TestOpenSQLiteLiveSSE(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "shop.sqlite")
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	hub := NewHub()
	db, err := OpenSQLite(dbPath, hub)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`CREATE TABLE "order" (id TEXT PRIMARY KEY, status TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO "order" (id, status) VALUES ('o-1', 'pending')`); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Serve(w, r, ServeParams{
			Config: Config{
				Watches:     []Watch{{Table: "Order", SQLTable: "order", Key: "id"}},
				MinInterval: 10 * time.Millisecond,
				MaxLifetime: 5 * time.Second,
			},
			Hub:        hub,
			PathParams: map[string]string{"id": "o-1"},
			Run: func(ctx context.Context, _ *http.Request) (any, error) {
				var status string
				if err := db.QueryRowContext(ctx, `SELECT status FROM "order" WHERE id = 'o-1'`).Scan(&status); err != nil {
					return nil, err
				}
				return map[string]any{"id": "o-1", "status": status}, nil
			},
		})
	}))
	defer srv.Close()

	client, code, _ := openSSE(t, srv.URL, nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	f1, ok := client.next(t, 2*time.Second)
	if !ok || f1.Data != `{"id":"o-1","status":"pending"}` {
		t.Fatalf("initial frame = %+v ok=%v", f1, ok)
	}

	// Rolled-back transaction must NOT notify subscribers.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE "order" SET status = 'rolled_back' WHERE id = 'o-1'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	client.expectQuiet(t, 80*time.Millisecond)

	// Committed transaction notifies subscribers and streams the updated row!
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE "order" SET status = 'shipped' WHERE id = 'o-1'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f2, ok := client.next(t, 2*time.Second)
	if !ok || f2.Event != "data" || f2.Data != `{"id":"o-1","status":"shipped"}` {
		t.Fatalf("committed update frame = %+v ok=%v", f2, ok)
	}
	client.close()
}
