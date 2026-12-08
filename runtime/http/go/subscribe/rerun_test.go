package subscribe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A stream with a rerun interval runs again on the clock (#1053): with no
// notice at all it runs once the interval after its last run, sends nothing
// while the answer stands, sends the answer when it changed, and checks the
// caller again, as a run a notice asks for does.
func TestServeRerunInterval(t *testing.T) {
	hub := NewHub()
	var (
		runs    atomic.Int32
		quiet   atomic.Bool
		revoked atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Serve(w, r, ServeParams{
			Config: Config{
				Watches:       []Watch{{Table: "Presence", SQLTable: "presence"}},
				MinInterval:   20 * time.Millisecond,
				MaxLifetime:   time.Minute,
				RerunInterval: time.Second,
			},
			Hub: hub,
			RecheckAuth: func(r *http.Request) (*http.Request, *ErrorEvent) {
				if revoked.Load() {
					return nil, &ErrorEvent{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "Session revoked"}
				}
				return r, nil
			},
			Run: func(_ context.Context, _ *http.Request) (any, error) {
				runs.Add(1)
				return map[string]any{"quiet": quiet.Load()}, nil
			},
		})
	}))
	defer srv.Close()

	c, code, _ := openSSE(t, srv.URL, nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	first, ok := c.next(t, 2*time.Second)
	if !ok || first.Event != "data" || first.Data != `{"quiet":false}` {
		t.Fatalf("first frame = %+v ok=%v", first, ok)
	}

	// Before the interval is up the stream has run once, and it sends
	// nothing when it runs again and the answer stands.
	c.expectQuiet(t, 500*time.Millisecond)
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs half an interval in = %d, want 1", got)
	}
	c.expectQuiet(t, 900*time.Millisecond)
	if got := runs.Load(); got != 2 {
		t.Fatalf("runs after one interval = %d, want 2: the clock's run alone", got)
	}

	// The answer changes with the clock, and no table is written: the next
	// run on the clock sends it.
	quiet.Store(true)
	second, ok := c.next(t, 3*time.Second)
	if !ok || second.Event != "data" || second.Data != `{"quiet":true}` {
		t.Fatalf("second frame = %+v ok=%v, want the changed answer with no notice", second, ok)
	}

	// A run on the clock checks the caller again.
	revoked.Store(true)
	last, ok := c.next(t, 3*time.Second)
	if !ok || last.Event != "error" {
		t.Fatalf("frame after the caller was revoked = %+v ok=%v, want error", last, ok)
	}
	var ev ErrorEvent
	if err := json.Unmarshal([]byte(last.Data), &ev); err != nil || ev.Status != http.StatusUnauthorized {
		t.Fatalf("error event = %+v (%v), want 401", ev, err)
	}
}

// A run a notice asks for starts the wait again, so the clock fires only on
// a stream whose last run is a whole interval old, and a stream with no
// rerun interval never runs on the clock.
func TestServeRerunIntervalCountsFromTheLastRun(t *testing.T) {
	for name, tc := range map[string]struct {
		rerun time.Duration
		want  int32
	}{
		"a notice at 700ms puts the clock's run off to 1700ms": {time.Second, 2},
		"no rerun interval": {0, 2},
	} {
		t.Run(name, func(t *testing.T) {
			hub := NewHub()
			var runs atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				Serve(w, r, ServeParams{
					Config: Config{
						Watches:       []Watch{{Table: "Presence", SQLTable: "presence"}},
						MaxLifetime:   time.Minute,
						RerunInterval: tc.rerun,
					},
					Hub: hub,
					Run: func(_ context.Context, _ *http.Request) (any, error) {
						runs.Add(1)
						return map[string]any{"v": 1}, nil
					},
				})
			}))
			defer srv.Close()

			c, code, _ := openSSE(t, srv.URL, nil)
			if code != http.StatusOK {
				t.Fatalf("status = %d", code)
			}
			defer c.close()
			if _, ok := c.next(t, 2*time.Second); !ok {
				t.Fatal("no first frame")
			}
			// A clock that counted from the stream's opening would run at
			// 1000ms; one that counts from the notice's run, at 1700ms.
			c.expectQuiet(t, 700*time.Millisecond)
			hub.Notify(Notice{Table: "presence", Key: "p-1"})
			c.expectQuiet(t, 600*time.Millisecond)
			if got := runs.Load(); got != tc.want {
				t.Fatalf("runs at 1300ms = %d, want %d", got, tc.want)
			}
		})
	}
}

// A rerun interval below the floor is held to it: a Config built by hand
// cannot ask for a busy loop.
func TestEffectiveRerunInterval(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		0:                      0,
		-time.Second:           0,
		time.Millisecond:       MinRerunInterval,
		time.Second:            time.Second,
		90 * time.Second:       90 * time.Second,
		999 * time.Millisecond: MinRerunInterval,
	} {
		if got := (Config{RerunInterval: in}).EffectiveRerunInterval(); got != want {
			t.Errorf("EffectiveRerunInterval(%v) = %v, want %v", in, got, want)
		}
	}
}

// A subscription on the multiplexed socket runs on the clock too.
func TestMultiplexRerunInterval(t *testing.T) {
	hub := NewHub()
	defer hub.Close()
	var (
		runs  atomic.Int32
		quiet atomic.Bool
	)
	handler := MultiplexHandler(MultiplexConfig{
		Hub: hub,
		Operations: map[string]MultiplexOperation{
			"presence": {
				Config: Config{
					Watches:       []Watch{{Table: "Presence", SQLTable: "presence"}},
					MaxLifetime:   time.Minute,
					RerunInterval: time.Second,
				},
				Run: func(_ context.Context, _ *http.Request, _ map[string]any) (any, error) {
					runs.Add(1)
					return map[string]any{"quiet": quiet.Load()}, nil
				},
			},
		},
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()

	conn, err := DialWebSocket(context.Background(), srv.URL, nil)
	if err != nil {
		t.Fatalf("DialWebSocket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	received := make(chan Frame, 16)
	go func() {
		defer close(received)
		for {
			text, err := conn.ReadText()
			if err != nil {
				return
			}
			var f Frame
			if json.Unmarshal([]byte(text), &f) == nil {
				received <- f
			}
		}
	}()
	next := func(wait time.Duration) (Frame, bool) {
		select {
		case f, ok := <-received:
			return f, ok
		case <-time.After(wait):
			return Frame{}, false
		}
	}

	if err := conn.WriteText(`["SUB","s1","presence",{}]`); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"snapshot", "eose"} {
		if f, ok := next(2 * time.Second); !ok || f.Type != want {
			t.Fatalf("frame = %+v ok=%v, want %s", f, ok, want)
		}
	}
	if f, ok := next(1400 * time.Millisecond); ok {
		t.Fatalf("frame with the answer unchanged = %+v, want none", f)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("runs after one interval = %d, want 2", got)
	}
	quiet.Store(true)
	f, ok := next(3 * time.Second)
	if !ok || f.Type != "snapshot" {
		t.Fatalf("frame = %+v ok=%v, want the changed answer with no notice", f, ok)
	}
}
