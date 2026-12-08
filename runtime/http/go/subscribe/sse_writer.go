package subscribe

import (
	"net/http"
	"sync"
	"time"
)

// slowConsumerWriteGrace is how long a stream that ended keeps writing what
// it queued, its last frame included, to a client that stopped reading,
// before the write fails and the handler returns.
const slowConsumerWriteGrace = 5 * time.Second

// sseWriter writes one stream's frames from a goroutine of its own, over a
// queue bounded by MaxQueueFrames and MaxQueueBytes (#927). A frame that
// would pass either bound drops the frames still queued and ends the stream
// with closed("slow_consumer"), as the TypeScript runtime does: a client
// that reads too slowly never holds the server's runs or memory.
type sseWriter struct {
	w         http.ResponseWriter
	rc        *http.ResponseController
	maxFrames int
	maxBytes  int

	mu          sync.Mutex
	cond        *sync.Cond
	queue       [][]byte
	queuedBytes int
	ended       bool
	failed      bool
	done        chan struct{}
}

func newSSEWriter(w http.ResponseWriter, rc *http.ResponseController, maxFrames, maxBytes int) *sseWriter {
	if maxFrames <= 0 {
		maxFrames = DefaultMaxQueueFrames
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxQueueBytes
	}
	sw := &sseWriter{
		w:         w,
		rc:        rc,
		maxFrames: maxFrames,
		maxBytes:  maxBytes,
		done:      make(chan struct{}),
	}
	sw.cond = sync.NewCond(&sw.mu)
	go sw.run()
	return sw
}

func (sw *sseWriter) run() {
	defer close(sw.done)
	for {
		sw.mu.Lock()
		for len(sw.queue) == 0 && !sw.ended && !sw.failed {
			sw.cond.Wait()
		}
		if sw.failed || len(sw.queue) == 0 {
			sw.mu.Unlock()
			return
		}
		next := sw.queue[0]
		sw.queue[0] = nil
		sw.queue = sw.queue[1:]
		sw.queuedBytes -= len(next)
		sw.mu.Unlock()

		_, err := sw.w.Write(next)
		if err == nil {
			err = sw.rc.Flush()
		}
		if err != nil {
			sw.mu.Lock()
			sw.failed = true
			sw.queue = nil
			sw.queuedBytes = 0
			sw.mu.Unlock()
			return
		}
	}
}

// write queues one frame. It reports false when the stream cannot go on:
// the client went away, or it read too slowly, in which case the frames
// still queued are dropped and closed("slow_consumer") is queued for subID.
func (sw *sseWriter) write(frame string, subID string) bool {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if sw.ended || sw.failed {
		return false
	}
	if len(sw.queue) >= sw.maxFrames || sw.queuedBytes+len(frame) > sw.maxBytes {
		sw.queue = [][]byte{[]byte(FormatSSEEvent("closed", string(sseFrameJSON(Frame{
			Type:  "closed",
			SubID: subID,
			Code:  "slow_consumer",
		})), ""))}
		sw.queuedBytes = len(sw.queue[0])
		sw.ended = true
		sw.cond.Signal()
		return false
	}
	sw.queue = append(sw.queue, []byte(frame))
	sw.queuedBytes += len(frame)
	sw.cond.Signal()
	return true
}

// writeTerminal queues the stream's last frame past the bounds.
func (sw *sseWriter) writeTerminal(frame string) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if sw.ended || sw.failed {
		return
	}
	sw.queue = append(sw.queue, []byte(frame))
	sw.queuedBytes += len(frame)
	sw.cond.Signal()
}

// finish ends the stream and waits for the writer to write what it queued.
// A client that does not read it within slowConsumerWriteGrace has the
// write fail, so the handler does not outlive it for long.
func (sw *sseWriter) finish() {
	sw.mu.Lock()
	sw.ended = true
	sw.cond.Signal()
	sw.mu.Unlock()
	select {
	case <-sw.done:
		return
	case <-time.After(slowConsumerWriteGrace):
	}
	_ = sw.rc.SetWriteDeadline(time.Now())
	sw.mu.Lock()
	sw.failed = true
	sw.cond.Signal()
	sw.mu.Unlock()
	<-sw.done
}
