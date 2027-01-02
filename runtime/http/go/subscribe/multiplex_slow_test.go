package subscribe

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// Exercise an actual write blocked inside Flush. The virtual clock
// distinguishes a slow peer from a slow or overloaded test runner.
func TestMultiplexSlowConsumer(t *testing.T) {
	for _, test := range []struct {
		name  string
		read  bool
		drain bool
	}{
		{"stalled", false, false},
		{"resumes", true, false},
		{"draining", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, peer := net.Pipe()
				defer peer.Close()
				hub := NewHub()
				defer hub.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var released, unsubscribed int
				s := &multiplexSession{
					conn:           &WSConn{conn: server, br: bufio.NewReader(server), bw: bufio.NewWriter(server), isServer: true},
					hub:            hub,
					subs:           map[string]*activeMuxSub{"test": {subID: "test", cancel: cancel, releaseSlot: func() { released++ }, unsubNotice: func() { unsubscribed++ }}},
					maxQueueFrames: 1, maxQueueBytes: 100, outCh: make(chan string, 1), doneCh: make(chan struct{}),
				}
				done := make(chan struct{})
				go func() { s.run(); close(done) }()
				if !s.enqueue("in flight", false) {
					t.Fatal("first frame refused")
				}
				synctest.Wait()
				if !s.enqueue("queued", false) {
					t.Fatal("queued frame refused")
				}
				start := time.Now()
				if test.drain {
					hub.Close()
				} else if s.enqueue("overflow", false) {
					t.Fatal("overflow accepted")
				}
				if time.Since(start) != 0 || ctx.Err() == nil || released != 1 || unsubscribed != 1 {
					t.Fatalf("cleanup blocked or incomplete: elapsed %s, err %v, released %d, unsubscribed %d", time.Since(start), ctx.Err(), released, unsubscribed)
				}
				if test.read {
					c := &WSConn{conn: peer, br: bufio.NewReader(peer), bw: bufio.NewWriter(peer)}
					if msg, err := c.ReadText(); err != nil || msg != "in flight" {
						t.Fatalf("in flight = %q, %v", msg, err)
					}
					msg, err := c.ReadText()
					var frame Frame
					if err != nil || json.Unmarshal([]byte(msg), &frame) != nil || frame.Type != "closed" || frame.SubID != "test" || frame.Code != "slow_consumer" {
						t.Fatalf("terminal = %q, %v", msg, err)
					}
					_, op, payload, err := c.readFrame()
					if err != nil || op != wsOpClose || len(payload) < 2 || binary.BigEndian.Uint16(payload) != 1008 || string(payload[2:]) != "slow_consumer" {
						t.Fatalf("close = %d %q, %v", op, payload, err)
					}
				}
				select {
				case <-done:
				case <-time.After(slowConsumerWriteGrace + time.Second):
					t.Fatal("reader and writer did not terminate")
				}
			})
		})
	}
}
