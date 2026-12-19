package mcp_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
)

// An events/stream its client ended is no error of the server's (#1270):
// the endpoint logs nothing for it, while a store's error during an open
// stream is still logged once and sent as the stream's last message.

// streamResponse is an events/stream's response as a test reads it while
// the handler writes.
type streamResponse struct {
	mu     sync.Mutex
	header http.Header
	body   bytes.Buffer
}

func (r *streamResponse) Header() http.Header { return r.header }
func (r *streamResponse) WriteHeader(int)     {}
func (r *streamResponse) Flush()              {}

func (r *streamResponse) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.Write(p)
}

func (r *streamResponse) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.String()
}

// openStream serves an events/stream of ticket.changed from the log's
// start through an endpoint over events, on a request ctx ends, with a
// logger of its own: the response, the entries logged, and a channel
// closed when the handler returned.
func openStream(t *testing.T, ctx context.Context, events mcp.EventSet) (*streamResponse, *observer.ObservedLogs, <-chan struct{}) {
	t.Helper()
	handler, err := mcp.Mount{API: "tickets-api", Version: "1.0.0", Routes: http.NotFoundHandler()}.Handler(mcp.EndpointOptions{Events: events})
	if err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zapcore.DebugLevel)
	req := modernMCPRequest(t, 1, "events/stream", map[string]any{"name": "ticket.changed", "cursor": "0"}, false)
	req = req.WithContext(requestctx.ContextWithLogger(ctx, zap.New(core)))
	resp := &streamResponse{header: http.Header{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(resp, req)
	}()
	return resp, logs, done
}

func waitStream(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not end within 10s of its client's close")
	}
}

// TestMountLogsNothingForAnEventStreamItsClientEnded: a client that ends
// an events/stream it holds open, after an occurrence or before the
// stream read the log at all, leaves no entry on the request's logger and
// no error on the stream, over the durable store and the one in memory.
func TestMountLogsNothingForAnEventStreamItsClientEnded(t *testing.T) {
	defs := loadEventsCorpus(t).Definitions
	check := func(t *testing.T, events mcp.EventSet, publish func()) {
		t.Helper()
		ctx, closeClient := context.WithCancel(context.Background())
		defer closeClient()
		resp, logs, done := openStream(t, ctx, events)
		publish()
		for deadline := time.Now().Add(10 * time.Second); !strings.Contains(resp.text(), "notifications/events/occurrence"); {
			if time.Now().After(deadline) {
				t.Fatalf("the stream sent no occurrence: %q", resp.text())
			}
			time.Sleep(5 * time.Millisecond)
		}
		closeClient()
		waitStream(t, done)
		if entries := logs.All(); len(entries) != 0 {
			t.Errorf("a stream its client ended logged %d entries: %+v", len(entries), entries)
		}
		if body := resp.text(); strings.Contains(body, `"error"`) {
			t.Errorf("a stream its client ended sent an error: %s", body)
		}

		// A client gone before the stream read the log.
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		resp, logs, done = openStream(t, gone, events)
		waitStream(t, done)
		if entries := logs.All(); len(entries) != 0 {
			t.Errorf("a stream whose client was gone at its start logged %d entries: %+v", len(entries), entries)
		}
		if body := resp.text(); strings.Contains(body, `"error"`) {
			t.Errorf("a stream whose client was gone at its start sent an error: %s", body)
		}
	}
	t.Run("memory", func(t *testing.T) {
		store := mcp.NewMemoryEventStore(mcp.MemoryEventStoreOptions{Definitions: defs})
		check(t, store, func() { store.Publish("ticket.changed", map[string]any{"id": "a", "status": "open"}, "", "", nil) })
	})
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		store := eventStore(t, d, d.open(t), mcp.SQLEventStoreOptions{Definitions: defs, StreamPoll: 20 * time.Millisecond})
		check(t, store, func() {
			if _, err := store.Publish(context.Background(), mcp.PublishRequest{Name: "ticket.changed", Data: map[string]any{"id": "a", "status": "open"}}); err != nil {
				t.Fatal(err)
			}
		})
	})
}

// failingStream is an event set whose stream fails once it sent what the
// log held.
type failingStream struct {
	mcp.EventSet
	err error
}

func (f failingStream) Stream(ctx context.Context, caller string, req mcp.EventStreamRequest, emit func(mcp.EventOccurrence) error) (string, error) {
	streamCtx, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	cursor, err := f.EventSet.Stream(streamCtx, caller, req, emit)
	if err != nil {
		return cursor, err
	}
	return cursor, f.err
}

// TestMountLogsAStoreErrorOfAnOpenEventStreamOnce: a store's failure while
// the stream is open, its client still there, is logged once at error
// level, and the internal error is the stream's last message.
func TestMountLogsAStoreErrorOfAnOpenEventStreamOnce(t *testing.T) {
	store := mcp.NewMemoryEventStore(mcp.MemoryEventStoreOptions{Definitions: loadEventsCorpus(t).Definitions})
	store.Publish("ticket.changed", map[string]any{"id": "a", "status": "open"}, "", "", nil)
	resp, logs, done := openStream(t, context.Background(), failingStream{EventSet: store, err: errors.New("the log's connection is lost")})
	waitStream(t, done)
	entries := logs.All()
	if len(entries) != 1 || entries[0].Level != zapcore.ErrorLevel || entries[0].ContextMap()["mcpMethod"] != "events/stream" || entries[0].ContextMap()["error"] != "the log's connection is lost" {
		t.Fatalf("logged %+v, want the store's error once", entries)
	}
	frames := strings.Split(strings.TrimSpace(resp.text()), "\n\n")
	if len(frames) != 2 || !strings.Contains(frames[0], "notifications/events/occurrence") || !strings.Contains(frames[1], `"code":-32603`) || strings.Contains(frames[1], "connection is lost") {
		t.Errorf("the stream sent %q, want the occurrence and then the internal error", frames)
	}
}
