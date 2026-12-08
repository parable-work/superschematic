package subscribe

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestServeSlowConsumerClosesTheStream holds a stream's client from reading
// while its results change: Serve queues no more than MaxQueueFrames, then
// drops what it queued and ends the stream with closed("slow_consumer"), as
// the TypeScript runtime does, and releases the caller's stream slot.
func TestServeSlowConsumerClosesTheStream(t *testing.T) {
	hub := NewHub()
	defer hub.Close()
	var runs atomic.Int64
	served := make(chan struct{})
	// Each result is large, so the connection's buffers fill after a few.
	pad := strings.Repeat("x", 256*1024)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		Serve(w, r, ServeParams{
			Config: Config{
				Watches:             []Watch{{Table: "Order", SQLTable: "order"}},
				MaxStreamsPerCaller: 1,
				MaxLifetime:         time.Minute,
			},
			Hub:            hub,
			SubID:          "listOrders",
			MaxQueueFrames: 2,
			MaxQueueBytes:  8 * 1024 * 1024,
			Run: func(context.Context, *http.Request) (any, error) {
				return map[string]any{"run": runs.Add(1), "pad": pad}, nil
			},
		})
	}))
	defer srv.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: test\r\nAccept: text/event-stream\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	// The client reads nothing while the results change many times.
	// It stops notifying once the runs stop: the stream ended. It reads
	// well within slowConsumerWriteGrace.
	deadline := time.Now().Add(3 * time.Second)
	lastRuns, stillSince := int64(-1), time.Now()
	for time.Now().Before(deadline) {
		hub.Notify(Notice{Table: "order", Key: "o-1"})
		time.Sleep(time.Millisecond)
		if n := runs.Load(); n != lastRuns {
			lastRuns, stillSince = n, time.Now()
		} else if time.Since(stillSince) > 150*time.Millisecond {
			break
		}
	}
	sentRuns := runs.Load()

	// Then it reads what the server wrote: some results, then the close.
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReaderSize(conn, 1<<20)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := bufio.NewReaderSize(resp.Body, 1<<20)
	var events []string
	var last string
	for {
		line, err := body.ReadString('\n')
		if err != nil {
			break
		}
		if ev, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "event: "); ok {
			events = append(events, ev)
		}
		if data, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data: "); ok {
			last = data
		}
	}
	if len(events) == 0 || events[len(events)-1] != "closed" {
		t.Fatalf("stream's events end %v, want closed last", tail(events))
	}
	if last != `{"subId":"listOrders","code":"slow_consumer"}` {
		t.Fatalf("closing frame = %s", last)
	}
	if data := len(events) - 1; int64(data) >= sentRuns {
		t.Fatalf("client read %d results of %d runs; the slow stream dropped none", data, sentRuns)
	}
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after the slow consumer's close")
	}
	// The caller's one stream slot is free again.
	release, ok := hub.AcquireSlot(CallerFromRequest(httptest.NewRequest(http.MethodGet, "/", nil)).Key, 1)
	if !ok {
		t.Fatal("the slow stream kept its caller's slot")
	}
	release()
}

func tail(events []string) []string {
	if len(events) > 5 {
		return events[len(events)-5:]
	}
	return events
}
