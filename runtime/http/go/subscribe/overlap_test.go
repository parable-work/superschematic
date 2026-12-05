package subscribe_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/subscribe"
)

type sseFrame struct {
	ID    string
	Event string
	Data  string
}

func readSSEFrames(r *bufio.Reader, out chan<- sseFrame) {
	defer close(out)
	var id, ev string
	var lines []string
	for {
		line, err := r.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if len(lines) > 0 || ev != "" || id != "" {
				if ev == "" {
					ev = "message"
				}
				out <- sseFrame{ID: id, Event: ev, Data: strings.Join(lines, "\n")}
				id, ev, lines = "", "", nil
			}
		} else if strings.HasPrefix(trimmed, "id:") {
			id = strings.TrimSpace(trimmed[3:])
		} else if strings.HasPrefix(trimmed, "event:") {
			ev = strings.TrimSpace(trimmed[6:])
		} else if strings.HasPrefix(trimmed, "data:") {
			lines = append(lines, strings.TrimPrefix(trimmed[5:], " "))
		}
		if err != nil {
			return
		}
	}
}

func TestOverlapRace100ParallelSubscriptions(t *testing.T) {
	hub := subscribe.NewHub()
	defer hub.Close()

	type row struct {
		ID        string `json:"id"`
		UpdatedAt int64  `json:"updatedAt"`
	}

	var mu sync.RWMutex
	rows := make(map[string]row)
	var seq atomic.Int64
	for i := 1; i <= 5; i++ {
		s := seq.Add(1)
		id := fmt.Sprintf("init-%d", i)
		rows[id] = row{ID: id, UpdatedAt: 1000 + s}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subID := r.URL.Query().Get("subId")
		subscribe.Serve(w, r, subscribe.ServeParams{
			Config: subscribe.Config{
				Watches:             []subscribe.Watch{{Table: "Issue", SQLTable: "issue", AudienceScoped: true}},
				Mode:                subscribe.ModeDelta,
				CursorField:         "updatedAt",
				MaxBackfillRows:     500,
				MaxStreamsPerCaller: 200,
				MinInterval:         0,
				MaxLifetime:         time.Minute,
			},
			Hub:   hub,
			SubID: subID,
			Caller: subscribe.Caller{
				Key:     subID,
				Subject: subID,
			},
			Run: func(_ context.Context, _ *http.Request) (any, error) {
				// Intentional backfill delay widens the overlap window.
				time.Sleep(2 * time.Millisecond)
				mu.RLock()
				snap := make([]row, 0, len(rows))
				for _, v := range rows {
					snap = append(snap, v)
				}
				mu.RUnlock()
				return snap, nil
			},
		})
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Start concurrent writer landing writes right across the 100 parallel opens.
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for w := 1; w <= 10; w++ {
			time.Sleep(1 * time.Millisecond)
			s := seq.Add(1)
			id := fmt.Sprintf("live-%d", w)
			mu.Lock()
			rows[id] = row{ID: id, UpdatedAt: 2000 + s}
			mu.Unlock()
			hub.Notify(subscribe.Notice{Table: "issue", Key: id, Seq: s})
		}
	}()

	type clientSub struct {
		resp   *http.Response
		frames chan sseFrame
	}
	subs := make([]clientSub, 100)
	var openWG sync.WaitGroup
	openErrs := make(chan error, 100)
	for i := range 100 {
		openWG.Add(1)
		go func(idx int) {
			defer openWG.Done()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/?subId=sub-%d", srv.URL, idx), nil)
			req.Header.Set("Accept", "text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				openErrs <- err
				return
			}
			ch := make(chan sseFrame, 64)
			go readSSEFrames(bufio.NewReader(resp.Body), ch)
			subs[idx] = clientSub{resp: resp, frames: ch}
		}(i)
	}
	openWG.Wait()
	<-writerDone
	close(openErrs)
	for err := range openErrs {
		t.Fatal(err)
	}

	// One final live write after all opens finished.
	s := seq.Add(1)
	mu.Lock()
	rows["after-all"] = row{ID: "after-all", UpdatedAt: 3000 + s}
	expectedIDs := make([]string, 0, len(rows))
	for k := range rows {
		expectedIDs = append(expectedIDs, k)
	}
	mu.Unlock()
	slices.Sort(expectedIDs)
	hub.Notify(subscribe.Notice{Table: "issue", Key: "after-all", Seq: s})

	var checkWG sync.WaitGroup
	checkErrs := make(chan error, 100)
	for i := range 100 {
		checkWG.Add(1)
		go func(idx int) {
			defer checkWG.Done()
			defer func() { _ = subs[idx].resp.Body.Close() }()
			seen := make(map[string]bool)
			sawEose := false
			deadline := time.After(5 * time.Second)
			for len(seen) < len(expectedIDs) || !sawEose {
				select {
				case f, ok := <-subs[idx].frames:
					if !ok {
						checkErrs <- fmt.Errorf("sub-%d closed early: saw %d/%d eose=%v", idx, len(seen), len(expectedIDs), sawEose)
						return
					}
					switch f.Event {
					case "item":
						var payload struct {
							Data struct {
								ID string `json:"id"`
							} `json:"data"`
						}
						if err := json.Unmarshal([]byte(f.Data), &payload); err == nil && payload.Data.ID != "" {
							seen[payload.Data.ID] = true
						}
					case "eose":
						sawEose = true
					}
				case <-deadline:
					checkErrs <- fmt.Errorf("sub-%d timed out: saw %d/%d eose=%v", idx, len(seen), len(expectedIDs), sawEose)
					return
				}
			}
		}(i)
	}
	checkWG.Wait()
	close(checkErrs)
	for err := range checkErrs {
		t.Fatal(err)
	}
}

func TestAudienceRevocationGoneRedaction(t *testing.T) {
	hub := subscribe.NewHub()
	defer hub.Close()

	type row struct {
		ID         string `json:"id"`
		UpdatedAt  string `json:"updatedAt"`
		Title      string `json:"title"`
		SecretBody string `json:"secretBody"`
		bobAllowed bool
	}

	var mu sync.Mutex
	store := []row{
		{ID: "issue-1", UpdatedAt: "2026-01-01T00:00:01Z", Title: "Shared", SecretBody: "TOP SECRET", bobAllowed: true},
		{ID: "issue-2", UpdatedAt: "2026-01-01T00:00:02Z", Title: "MidBackfill", SecretBody: "CLASSIFIED", bobAllowed: true},
	}
	var calls atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subscribe.Serve(w, r, subscribe.ServeParams{
			Config: subscribe.Config{
				Watches:             []subscribe.Watch{{Table: "Issue", SQLTable: "issue", AudienceScoped: true}},
				Mode:                subscribe.ModeDelta,
				CursorField:         "updatedAt",
				MaxStreamsPerCaller: 8,
				MinInterval:         0,
				MaxLifetime:         time.Minute,
			},
			Hub:    hub,
			SubID:  "bob-sub",
			Caller: subscribe.Caller{Key: "bob", Subject: "bob"},
			Run: func(_ context.Context, _ *http.Request) (any, error) {
				n := calls.Add(1)
				mu.Lock()
				var out []row
				for _, r := range store {
					if r.bobAllowed {
						out = append(out, r)
					}
				}
				if n == 1 {
					// Narrow issue-2 to Alice-only DURING Step 3 backfill!
					store[1].bobAllowed = false
					mu.Unlock()
					hub.Notify(subscribe.Notice{Table: "issue", Key: "issue-2"})
					return out, nil
				}
				mu.Unlock()
				return out, nil
			},
		})
	}))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	ch := make(chan sseFrame, 16)
	go readSSEFrames(bufio.NewReader(resp.Body), ch)

	next := func() sseFrame {
		select {
		case f := <-ch:
			return f
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for SSE frame")
			return sseFrame{}
		}
	}

	if f := next(); f.Event != "item" {
		t.Fatalf("expected item, got %+v", f)
	}
	if f := next(); f.Event != "item" {
		t.Fatalf("expected item, got %+v", f)
	}
	if f := next(); f.Event != "eose" {
		t.Fatalf("expected eose, got %+v", f)
	}

	// Step 4 flush must emit minimal `gone` for issue-2 with zero row fields.
	flushGone := next()
	if flushGone.Event != "gone" {
		t.Fatalf("expected gone during flush, got %+v", flushGone)
	}
	var flushMap map[string]any
	if err := json.Unmarshal([]byte(flushGone.Data), &flushMap); err != nil {
		t.Fatal(err)
	}
	if len(flushMap) != 3 || flushMap["id"] != "issue-2" || strings.Contains(flushGone.Data, "CLASSIFIED") {
		t.Fatalf("unexpected gone payload: %s", flushGone.Data)
	}

	// Now narrow issue-1 to Alice-only while live.
	mu.Lock()
	store[0].bobAllowed = false
	mu.Unlock()
	hub.Notify(subscribe.Notice{Table: "issue", Key: "issue-1"})

	liveGone := next()
	if liveGone.Event != "gone" {
		t.Fatalf("expected gone while live, got %+v", liveGone)
	}
	var liveMap map[string]any
	if err := json.Unmarshal([]byte(liveGone.Data), &liveMap); err != nil {
		t.Fatal(err)
	}
	if len(liveMap) != 3 || liveMap["id"] != "issue-1" || strings.Contains(liveGone.Data, "TOP SECRET") || strings.Contains(liveGone.Data, "Shared") {
		t.Fatalf("gone frame leaked row fields: %s", liveGone.Data)
	}
}

func TestMultiplexWebSocket20SubsUnsubAndAuthExpiry(t *testing.T) {
	hub := subscribe.NewHub()
	defer hub.Close()

	type msg struct {
		ID        string `json:"id"`
		UpdatedAt string `json:"updatedAt"`
		Body      string `json:"body"`
	}

	var mu sync.Mutex
	channels := make(map[string][]msg)
	for i := range 20 {
		ch := fmt.Sprintf("ch-%d", i)
		channels[ch] = []msg{{ID: fmt.Sprintf("m-%d-1", i), UpdatedAt: "2026-01-01T00:00:01Z", Body: "hi"}}
	}
	var authValid atomic.Bool
	authValid.Store(true)

	handler := subscribe.MultiplexHandler(subscribe.MultiplexConfig{
		Hub:                  hub,
		MaxSubsPerConnection: 20,
		RecheckConnectionAuth: func(r *http.Request) (*http.Request, *subscribe.ErrorEvent) {
			if !authValid.Load() {
				return nil, &subscribe.ErrorEvent{Status: 401, Code: "unauthorized", Message: "Session expired"}
			}
			return r, nil
		},
		Operations: map[string]subscribe.MultiplexOperation{
			"listMessages": {
				Config: subscribe.Config{
					Watches: []subscribe.Watch{{
						Table:    "Message",
						SQLTable: "message",
						By:       []subscribe.WatchFilter{{Column: "channel_id", Param: "channelId"}},
					}},
					Mode:                subscribe.ModeDelta,
					CursorField:         "updatedAt",
					MaxStreamsPerCaller: 64,
					MinInterval:         0,
					MaxLifetime:         time.Minute,
				},
				Run: func(_ context.Context, _ *http.Request, params map[string]any) (any, error) {
					ch := fmt.Sprint(params["channelId"])
					mu.Lock()
					out := append([]msg(nil), channels[ch]...)
					mu.Unlock()
					return out, nil
				},
			},
		},
	})

	srv := httptest.NewServer(handler)
	defer srv.Close()

	conn, err := subscribe.DialWebSocket(context.Background(), srv.URL, nil)
	if err != nil {
		t.Fatalf("DialWebSocket: %v", err)
	}
	defer func() { _ = conn.Close() }()

	received := make(chan subscribe.Frame, 256)
	go func() {
		defer close(received)
		for {
			text, err := conn.ReadText()
			if err != nil {
				return
			}
			var f subscribe.Frame
			if json.Unmarshal([]byte(text), &f) == nil {
				received <- f
			}
		}
	}()

	// Open 20 independent subscriptions.
	for i := range 20 {
		cmd := fmt.Sprintf(`["SUB","sub-%d","listMessages",{"channelId":"ch-%d"}]`, i, i)
		if err := conn.WriteText(cmd); err != nil {
			t.Fatal(err)
		}
	}

	// Wait for 20 eose frames (one per sub).
	eoseCount := 0
	deadline := time.After(3 * time.Second)
	for eoseCount < 20 {
		select {
		case f := <-received:
			if f.Type == "eose" {
				eoseCount++
			}
		case <-deadline:
			t.Fatalf("timed out waiting for 20 eose frames, got %d", eoseCount)
		}
	}

	// 21st subscription exceeds MaxSubsPerConnection -> closed("too_many_subscriptions", 429).
	_ = conn.WriteText(`["SUB","sub-21","listMessages",{"channelId":"ch-0"}]`)
	var gotOverflow bool
	for !gotOverflow {
		select {
		case f := <-received:
			if f.Type == "closed" && f.SubID == "sub-21" && f.Code == "too_many_subscriptions" && f.Status == 429 {
				gotOverflow = true
			}
		case <-time.After(2 * time.Second):
			t.Fatal("expected too_many_subscriptions closed frame")
		}
	}

	// Update only ch-5 -> only sub-5 gets item.
	mu.Lock()
	channels["ch-5"] = append(channels["ch-5"], msg{ID: "m-5-2", UpdatedAt: "2026-01-01T00:00:02Z", Body: "new"})
	mu.Unlock()
	ch5 := "ch-5"
	hub.Notify(subscribe.Notice{Table: "message", Key: "m-5-2", By: map[string]*string{"channel_id": &ch5}})

	select {
	case f := <-received:
		if f.Type != "item" || f.SubID != "sub-5" {
			t.Fatalf("expected item for sub-5, got %+v", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for sub-5 item")
	}

	// UNSUB sub-5.
	_ = conn.WriteText(`["UNSUB","sub-5"]`)
	select {
	case f := <-received:
		if f.Type != "closed" || f.SubID != "sub-5" || f.Code != "unsubscribed" {
			t.Fatalf("expected unsubscribed closed frame for sub-5, got %+v", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for unsub closed")
	}

	// Expire auth -> trigger notice on ch-0 -> ALL 19 remaining subs close with unauthorized!
	authValid.Store(false)
	ch0 := "ch-0"
	hub.Notify(subscribe.Notice{Table: "message", Key: "m-0-2", By: map[string]*string{"channel_id": &ch0}})

	closedCount := 0
	expireDeadline := time.After(3 * time.Second)
	for closedCount < 19 {
		select {
		case f, ok := <-received:
			if !ok {
				break
			}
			if f.Type == "closed" && f.Code == "unauthorized" {
				closedCount++
			}
		case <-expireDeadline:
			t.Fatalf("expected 19 unauthorized closed frames, got %d", closedCount)
		}
	}
}

func TestDrainJitter500ClientsAndLocalEchoDedupAndExpiredCursor(t *testing.T) {
	// 1. Drain jitter over 500 clients.
	hub := subscribe.NewHub()
	var mu sync.Mutex
	times := make([]time.Duration, 0, 500)
	start := time.Now()
	for range 500 {
		hub.OnClose(func() {
			mu.Lock()
			times = append(times, time.Since(start))
			mu.Unlock()
		})
	}
	hub.Drain(context.Background(), 80*time.Millisecond)
	if len(times) != 500 {
		t.Fatalf("expected 500 drain callbacks, got %d", len(times))
	}
	slices.Sort(times)
	spread := times[len(times)-1] - times[0]
	if spread < 30*time.Millisecond {
		t.Fatalf("expected jitter spread >= 30ms, got %v", spread)
	}

	// 2. Local-echo deduplication over MemoryStore.
	store := memorystore.NewInProcess("sub-bus")
	ref := memorystore.Ref{Declaration: "changes", Name: "changes:all"}
	hubA := subscribe.NewHubWithOptions(subscribe.WithReplicaID("rep-a"))
	hubB := subscribe.NewHubWithOptions(subscribe.WithReplicaID("rep-b"))
	defer hubA.Close()
	defer hubB.Close()

	var seenA, seenB atomic.Int64
	hubA.Register([]string{"issue"}, "", func(_ *subscribe.Notice) { seenA.Add(1) })
	hubB.Register([]string{"issue"}, "", func(_ *subscribe.Notice) { seenB.Add(1) })

	detachA, err := subscribe.AttachMemoryStore(context.Background(), store, ref, hubA)
	if err != nil {
		t.Fatal(err)
	}
	detachB, err := subscribe.AttachMemoryStore(context.Background(), store, ref, hubB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = detachA()
		_ = detachB()
	}()

	hubA.NotifyLocal(subscribe.Notice{Table: "issue", Key: "k-1", EventID: "evt-1"})
	time.Sleep(30 * time.Millisecond)
	if seenA.Load() != 1 || seenB.Load() != 1 {
		t.Fatalf("expected local=1 remote=1 (no echo), got A=%d B=%d", seenA.Load(), seenB.Load())
	}

	// 3. Expired cursor emits reset("cursor_expired").
	nowFixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	resetHub := subscribe.NewHub()
	defer resetHub.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subscribe.Serve(w, r, subscribe.ServeParams{
			Config: subscribe.Config{
				Watches:             []subscribe.Watch{{Table: "Issue", SQLTable: "issue"}},
				Mode:                subscribe.ModeDelta,
				CursorField:         "updatedAt",
				RetentionWindow:     time.Hour,
				MaxStreamsPerCaller: 8,
				MaxLifetime:         time.Minute,
			},
			Hub:   resetHub,
			SubID: "s-reset",
			Now:   func() time.Time { return nowFixed },
			Run: func(_ context.Context, _ *http.Request) (any, error) {
				return []map[string]any{{"id": "fresh-1", "updatedAt": "2026-06-01T11:59:00Z"}}, nil
			},
		})
	}))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Last-Event-ID", "2026-06-01T09:00:00Z|old-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	ch := make(chan sseFrame, 8)
	go readSSEFrames(bufio.NewReader(resp.Body), ch)

	f1 := <-ch
	if f1.Event != "reset" || !strings.Contains(f1.Data, "cursor_expired") {
		t.Fatalf("expected reset cursor_expired, got %+v", f1)
	}
	f2 := <-ch
	if f2.Event != "item" || !strings.Contains(f2.Data, "fresh-1") {
		t.Fatalf("expected fresh item after reset, got %+v", f2)
	}
	f3 := <-ch
	if f3.Event != "eose" {
		t.Fatalf("expected eose after reset resync, got %+v", f3)
	}
}
