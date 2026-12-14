package subscribe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
)

// The behavior signals a committed transaction sent reach the streams open
// on their rows (#697, #1169), as the TypeScript runtime's
// subscribe.test.ts holds them: subscriptionSignalNotices.

// TestPublishBehaviorSignalsNotifiesTheRow: PublishBehaviorSignals hands
// the hub a notice per signal on the row's table and hyphenated key,
// carrying the signal, as behaviorSignalHook does; a signal about no row
// reaches no stream.
func TestPublishBehaviorSignalsNotifiesTheRow(t *testing.T) {
	hub := NewHubWithOptions(WithReplicaID("rep-a"))
	defer hub.Close()
	var heard []Notice
	hub.Register([]string{"order"}, "", func(n *Notice) {
		if n != nil {
			heard = append(heard, *n)
		}
	})
	order := "0b9cd8e4-1f43-4a6e-9a51-2f0f6f0d2a10"
	PublishBehaviorSignals(hub, []BehaviorSignal{
		{Table: "order", Key: order, UseID: "Collaborative", Name: "presence", Data: json.RawMessage(`{"clientId":"b-1"}`), Ephemeral: true},
		{Table: "order", Key: order, UseID: "Collaborative", Name: "draftCommitted", Data: json.RawMessage(`{"seq":1}`)},
		{Table: "order", Key: "", UseID: "Collaborative", Name: "draftUpdate", Data: json.RawMessage(`{}`)},
	})
	if len(heard) != 2 {
		t.Fatalf("the hub heard %d notices, want 2: %+v", len(heard), heard)
	}
	for i, want := range []string{
		`{"useId":"Collaborative","name":"presence","data":{"clientId":"b-1"},"ephemeral":true}`,
		`{"useId":"Collaborative","name":"draftCommitted","data":{"seq":1}}`,
	} {
		got, err := json.Marshal(heard[i].Signal)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("notice %d's signal = %s, want %s", i, got, want)
		}
		if heard[i].Origin != "rep-a" || heard[i].Table != "order" || heard[i].Key != order {
			t.Errorf("notice %d = %+v, want the row's, from rep-a", i, heard[i])
		}
		if !MatchesWatch(heard[i], Watch{Table: "Order", SQLTable: "order", Key: "id"}, map[string]string{"id": order}, Caller{}, nil) {
			t.Errorf("notice %d wakes no stream on the row", i)
		}
	}
}

// TestParseNoticeKeepsTheSignal: a notice a memory store carries between
// replicas keeps its signal, and a malformed one is refused, as
// parseSubscriptionNotice reads it.
func TestParseNoticeKeepsTheSignal(t *testing.T) {
	n, ok := ParseNotice(`{"table":"note","key":"n-1","origin":"rep-a","signal":{"useId":"Collaborative","name":"presence","data":{"clientId":"tab-b","n":12},"ephemeral":true}}`)
	if !ok || n.Signal == nil {
		t.Fatalf("ParseNotice = %+v, %v; want a signal", n, ok)
	}
	if n.Signal.UseID != "Collaborative" || n.Signal.Name != "presence" || !n.Signal.Ephemeral || string(n.Signal.Data) != `{"clientId":"tab-b","n":12}` {
		t.Fatalf("signal = %+v (data %s)", n.Signal, n.Signal.Data)
	}
	if n, ok := ParseNotice(`{"table":"note","key":"n-1"}`); !ok || n.Signal != nil {
		t.Fatalf("a change notice = %+v, %v; want no signal", n, ok)
	}
	for _, bad := range []string{
		`{"table":"note","key":"n-1","signal":"presence"}`,
		`{"table":"note","key":"n-1","signal":null}`,
		`{"table":"note","key":"n-1","signal":{"name":"presence"}}`,
		`{"table":"note","key":"n-1","signal":{"useId":"Collaborative","name":3}}`,
	} {
		if _, ok := ParseNotice(bad); ok {
			t.Errorf("ParseNotice(%s) = ok, want false", bad)
		}
	}
}

// TestServeSendsBehaviorSignals: a stream open on a row is sent each
// signal about it as event: signal; an ephemeral one runs no read, and one
// that is not runs the read again, after the signal. A signal about
// another row reaches the stream not at all.
func TestServeSendsBehaviorSignals(t *testing.T) {
	hub := NewHub()
	defer hub.Close()
	var runs atomic.Int32
	var seq atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Serve(w, r, ServeParams{
			Config: Config{
				Watches:     []Watch{{Table: "Note", SQLTable: "note", Key: "id"}},
				MaxLifetime: 5 * time.Second,
			},
			Hub:        hub,
			PathParams: map[string]string{"id": "n-1"},
			Run: func(context.Context, *http.Request) (any, error) {
				runs.Add(1)
				return map[string]any{"draftSeq": seq.Load()}, nil
			},
		})
	}))
	defer srv.Close()

	client, code, _ := openSSE(t, srv.URL, nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if f, ok := client.next(t, 2*time.Second); !ok || f.Event != "data" || f.Data != `{"draftSeq":0}` {
		t.Fatalf("initial frame = %+v, %v", f, ok)
	}

	PublishBehaviorSignals(hub, []BehaviorSignal{{Table: "note", Key: "n-1", UseID: "Collaborative", Name: "presence", Data: json.RawMessage(`{"clientId":"tab-b","state":{"cursor":12}}`), Ephemeral: true}})
	f, ok := client.next(t, 2*time.Second)
	if !ok || f.Event != "signal" || f.Data != `{"useId":"Collaborative","name":"presence","data":{"clientId":"tab-b","state":{"cursor":12}},"ephemeral":true}` {
		t.Fatalf("presence frame = %+v, %v", f, ok)
	}
	client.expectQuiet(t, 80*time.Millisecond)
	if runs.Load() != 1 {
		t.Fatalf("an ephemeral signal ran the read: %d runs, want 1", runs.Load())
	}

	PublishBehaviorSignals(hub, []BehaviorSignal{{Table: "note", Key: "n-other", UseID: "Collaborative", Name: "draftUpdate", Data: json.RawMessage(`{"seq":9}`)}})
	client.expectQuiet(t, 80*time.Millisecond)

	seq.Store(1)
	PublishBehaviorSignals(hub, []BehaviorSignal{{Table: "note", Key: "n-1", UseID: "Collaborative", Name: "draftUpdate", Data: json.RawMessage(`{"seq":1}`)}})
	if f, ok := client.next(t, 2*time.Second); !ok || f.Event != "signal" || !strings.Contains(f.Data, `"name":"draftUpdate"`) {
		t.Fatalf("draftUpdate frame = %+v, %v", f, ok)
	}
	if f, ok := client.next(t, 2*time.Second); !ok || f.Event != "data" || f.Data != `{"draftSeq":1}` {
		t.Fatalf("the refreshed frame = %+v, %v", f, ok)
	}
	client.close()
}

// TestMultiplexSendsBehaviorSignals: a subscription on the multiplexed
// socket is sent a signal about its row as a signal frame.
func TestMultiplexSendsBehaviorSignals(t *testing.T) {
	hub := NewHub()
	defer hub.Close()
	var runs atomic.Int32
	srv := httptest.NewServer(MultiplexHandler(MultiplexConfig{
		Hub: hub,
		Operations: map[string]MultiplexOperation{
			"noteDraft": {
				Config: Config{
					Watches:     []Watch{{Table: "Note", SQLTable: "note", Key: "id"}},
					MaxLifetime: 5 * time.Second,
				},
				Run: func(context.Context, *http.Request, map[string]any) (any, error) {
					runs.Add(1)
					return map[string]any{"draftSeq": 0}, nil
				},
			},
		},
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := DialWebSocket(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteText(`["SUB","s1","noteDraft",{"id":"n-1"}]`); err != nil {
		t.Fatal(err)
	}
	read := func(want string) map[string]any {
		t.Helper()
		for {
			text, err := conn.ReadText()
			if err != nil {
				t.Fatalf("read the socket waiting for %s: %v", want, err)
			}
			var frame map[string]any
			if err := json.Unmarshal([]byte(text), &frame); err != nil {
				t.Fatal(err)
			}
			if frame["type"] == want {
				return frame
			}
		}
	}
	read("snapshot")
	PublishBehaviorSignals(hub, []BehaviorSignal{{Table: "note", Key: "n-1", UseID: "Collaborative", Name: "presence", Data: json.RawMessage(`{"clientId":"tab-b"}`), Ephemeral: true}})
	frame := read("signal")
	raw, _ := json.Marshal(frame)
	if string(raw) != `{"signal":{"data":{"clientId":"tab-b"},"ephemeral":true,"name":"presence","useId":"Collaborative"},"subId":"s1","type":"signal"}` {
		t.Fatalf("signal frame = %s", raw)
	}
	if runs.Load() != 1 {
		t.Fatalf("an ephemeral signal ran the read: %d runs, want 1", runs.Load())
	}
}

// TestMemoryStoreCarriesBehaviorSignals: a signal one replica publishes
// reaches a stream on another through their memory store (#696), its
// signal intact.
func TestMemoryStoreCarriesBehaviorSignals(t *testing.T) {
	store := memorystore.NewInProcess("shop-cache")
	ref, err := MemoryStoreChannel("shop-db")
	if err != nil {
		t.Fatal(err)
	}
	hubA := NewHubWithOptions(WithReplicaID("rep-a"))
	hubB := NewHubWithOptions(WithReplicaID("rep-b"))
	defer hubA.Close()
	defer hubB.Close()
	heard := make(chan Notice, 4)
	hubB.Register([]string{"note"}, "", func(n *Notice) {
		if n != nil {
			heard <- *n
		}
	})
	for _, hub := range []*InProcessHub{hubA, hubB} {
		detach, err := AttachMemoryStore(context.Background(), store, ref, hub)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = detach() }()
	}
	PublishBehaviorSignals(hubA, []BehaviorSignal{{Table: "note", Key: "n-1", UseID: "Collaborative", Name: "draftCommitted", Data: json.RawMessage(`{"committedBy":"bob","seq":2}`)}})
	select {
	case n := <-heard:
		if n.Signal == nil || n.Signal.Name != "draftCommitted" || string(n.Signal.Data) != `{"committedBy":"bob","seq":2}` || n.Origin != "rep-a" {
			t.Fatalf("replica B heard %+v (signal %+v)", n, n.Signal)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("replica B heard no signal")
	}
}
