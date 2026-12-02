package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// fakeQueue is a queue in memory: messages to claim, and what the loop did
// with each.
type fakeQueue struct {
	mu        sync.Mutex
	ready     []Message
	claimed   int
	maxBatch  int
	completed []string
	failed    map[string]string
	released  []string
	extended  map[string]int
	claimErr  error
	claimErrs int
}

func (f *fakeQueue) queue(lease time.Duration) Queue {
	return Queue{
		Name:  "Fake",
		Lease: lease,
		Claim: func(_ context.Context, n int, _ time.Duration) ([]Message, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.claimErrs > 0 {
				f.claimErrs--
				return nil, f.claimErr
			}
			f.maxBatch = max(f.maxBatch, n)
			n = min(n, len(f.ready))
			out := f.ready[:n]
			f.ready = f.ready[n:]
			f.claimed += n
			return out, nil
		},
		Extend: func(_ context.Context, id, _ string, _ time.Duration) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.extended[id]++
			return nil
		},
		Complete: func(_ context.Context, id, _ string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.completed = append(f.completed, id)
			return nil
		},
		Fail: func(_ context.Context, id, _, cause string) (bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.failed[id] = cause
			return strings.Contains(cause, "fatal"), nil
		},
		Release: func(_ context.Context, id, _ string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.released = append(f.released, id)
			return nil
		},
	}
}

func newFake() *fakeQueue {
	return &fakeQueue{failed: map[string]string{}, extended: map[string]int{}}
}

func (f *fakeQueue) add(id string, handle func(context.Context) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ready = append(f.ready, Message{ID: id, Token: "token-" + id, Attempt: 1, Handle: handle})
}

// waitFor polls cond until it holds or a few seconds pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRunHandlesEachMessage: a handler that returns nil completes its
// message, one that fails or panics fails it, and each outcome is logged.
func TestRunHandlesEachMessage(t *testing.T) {
	f := newFake()
	f.add("ok", func(context.Context) error { return nil })
	f.add("retry", func(context.Context) error { return errors.New("try later") })
	f.add("dead", func(context.Context) error { return errors.New("fatal: no such order") })
	f.add("panics", func(context.Context) error { panic("boom") })
	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		stopped <- Run(ctx, f.queue(time.Minute), Options{Concurrency: 2, Idle: 10 * time.Millisecond, Logger: zap.New(core)})
	}()
	waitFor(t, "every message's outcome", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.completed)+len(f.failed) == 4
	})
	cancel()
	if err := <-stopped; err != nil {
		t.Fatalf("Run = %v", err)
	}
	if fmt.Sprint(f.completed) != "[ok]" || f.failed["retry"] != "try later" || f.failed["dead"] != "fatal: no such order" ||
		!strings.HasPrefix(f.failed["panics"], "panic: boom") {
		t.Fatalf("completed %v, failed %v", f.completed, f.failed)
	}
	if f.maxBatch > 2 {
		t.Fatalf("a claim asked for %d messages, more than the concurrency, 2", f.maxBatch)
	}
	for msg, want := range map[string]string{
		"ok":     "message handled",
		"retry":  "message failed and will be retried",
		"dead":   "message failed and is dead: its retries are spent",
		"panics": "message failed and will be retried",
	} {
		found := false
		for _, entry := range logs.All() {
			if entry.Message == want && entry.ContextMap()["message"] == msg && entry.ContextMap()["queue"] == "Fake" {
				found = true
			}
		}
		if !found {
			t.Errorf("no %q logged for %s", want, msg)
		}
	}
}

// TestRunRunsAtMostItsConcurrency: no more handlers run at once than the
// concurrency, and a slot that frees is claimed for.
func TestRunRunsAtMostItsConcurrency(t *testing.T) {
	f := newFake()
	var mu sync.Mutex
	running, most := 0, 0
	for i := range 9 {
		f.add(fmt.Sprint(i), func(context.Context) error {
			mu.Lock()
			running++
			most = max(most, running)
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			running--
			mu.Unlock()
			return nil
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- Run(ctx, f.queue(time.Minute), Options{Concurrency: 3, Idle: 5 * time.Millisecond}) }()
	waitFor(t, "nine messages handled", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.completed) == 9
	})
	cancel()
	<-stopped
	if most != 3 {
		t.Fatalf("at most %d handlers ran at once, want 3", most)
	}
}

// TestRunExtendsALongHandlersClaim: a handler longer than a third of the
// lease has its claim extended.
func TestRunExtendsALongHandlersClaim(t *testing.T) {
	f := newFake()
	f.add("long", func(context.Context) error { time.Sleep(200 * time.Millisecond); return nil })
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- Run(ctx, f.queue(90*time.Millisecond), Options{Idle: 5 * time.Millisecond}) }()
	waitFor(t, "the long message handled", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.completed) == 1
	})
	cancel()
	<-stopped
	if f.extended["long"] < 2 {
		t.Fatalf("the claim was extended %d times, want two or more", f.extended["long"])
	}
}

// TestRunStopsWithinTheGrace: once its context ends, Run claims no more,
// lets a handler that finishes within the grace complete its message,
// cancels the one that does not and releases its message.
func TestRunStopsWithinTheGrace(t *testing.T) {
	f := newFake()
	started := make(chan string, 2)
	f.add("quick", func(context.Context) error {
		started <- "quick"
		time.Sleep(30 * time.Millisecond)
		return nil
	})
	cancelled := make(chan struct{})
	f.add("stuck", func(ctx context.Context) error {
		started <- "stuck"
		<-ctx.Done()
		close(cancelled)
		return ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		stopped <- Run(ctx, f.queue(time.Minute), Options{Concurrency: 2, Grace: 150 * time.Millisecond, Idle: 5 * time.Millisecond})
	}()
	<-started
	<-started
	f.add("late", func(context.Context) error { return nil })
	began := time.Now()
	cancel()
	if err := <-stopped; err != nil {
		t.Fatalf("Run = %v", err)
	}
	if took := time.Since(began); took < 150*time.Millisecond || took > 2*time.Second {
		t.Fatalf("Run stopped in %s, want about the grace", took)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("the stuck handler's context was not cancelled")
	}
	time.Sleep(20 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	if fmt.Sprint(f.completed) != "[quick]" || fmt.Sprint(f.released) != "[stuck]" || len(f.failed) != 0 {
		t.Fatalf("completed %v, released %v, failed %v; want quick completed and stuck released", f.completed, f.released, f.failed)
	}
	if len(f.ready) != 1 {
		t.Fatalf("a stopping worker claimed %d more messages", 1-len(f.ready))
	}
}

// TestRunBacksOffAFailedClaim: a claim that fails is logged and tried
// again, after a longer wait each time.
func TestRunBacksOffAFailedClaim(t *testing.T) {
	f := newFake()
	f.claimErr, f.claimErrs = errors.New("the database is down"), 2
	f.add("after", func(context.Context) error { return nil })
	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		stopped <- Run(ctx, f.queue(time.Minute), Options{Idle: 5 * time.Millisecond, Logger: zap.New(core)})
	}()
	waitFor(t, "the message handled after the database came back", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.completed) == 1
	})
	cancel()
	<-stopped
	if n := logs.FilterMessage("claim failed").Len(); n != 2 {
		t.Fatalf("logged %d failed claims, want 2", n)
	}
}

// pruner is a queue's Prune in memory: each call takes the next of its
// answers, a count or an error, and answers 0 once they run out.
type pruner struct {
	mu      sync.Mutex
	answers []any
	limits  []int
}

func (p *pruner) prune(_ context.Context, limit int) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.limits = append(p.limits, limit)
	if len(p.answers) == 0 {
		return 0, nil
	}
	answer := p.answers[0]
	p.answers = p.answers[1:]
	if err, ok := answer.(error); ok {
		return 0, err
	}
	return answer.(int), nil
}

func (p *pruner) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.limits)
}

// TestRunPrunesWhenItStartsAndThenEveryPeriod: Run prunes as it starts,
// a batch at a time while a batch is whole, logging the total once, then
// again every PruneEvery; a failed prune is logged, and the next one runs
// all the same (D68).
func TestRunPrunesWhenItStartsAndThenEveryPeriod(t *testing.T) {
	p := &pruner{answers: []any{PruneBatch, PruneBatch, 7, errors.New("the database is down"), 3}}
	q := newFake().queue(time.Minute)
	q.Prune = p.prune
	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		stopped <- Run(ctx, q, Options{Idle: 5 * time.Millisecond, PruneEvery: 20 * time.Millisecond, Logger: zap.New(core)})
	}()
	waitFor(t, "three prunes", func() bool { return p.calls() >= 6 })
	cancel()
	if err := <-stopped; err != nil {
		t.Fatalf("Run = %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, limit := range p.limits {
		if limit != PruneBatch {
			t.Fatalf("prune %d asked for %d messages, want a batch of %d", i, limit, PruneBatch)
		}
	}
	var pruned []any
	for _, entry := range logs.FilterMessage("done messages pruned").All() {
		pruned = append(pruned, entry.ContextMap()["pruned"])
		if entry.ContextMap()["queue"] != "Fake" {
			t.Errorf("the prune's line names no queue: %v", entry.ContextMap())
		}
	}
	if fmt.Sprint(pruned) != fmt.Sprint([]any{int64(2*PruneBatch + 7), int64(3)}) {
		t.Errorf("logged %v pruned, want the first prune's batches together, then the third's", pruned)
	}
	failed := logs.FilterMessage("pruning the done messages failed").All()
	if len(failed) != 1 || failed[0].ContextMap()["error"] != "the database is down" {
		t.Errorf("logged %d failed prunes, %v, want the second", len(failed), failed)
	}
}

// TestRunStopsPruningWhenItStops: a stopping worker cancels its prune,
// logs no failure for it, and returns.
func TestRunStopsPruningWhenItStops(t *testing.T) {
	started := make(chan struct{})
	q := newFake().queue(time.Minute)
	q.Prune = func(ctx context.Context, _ int) (int, error) {
		close(started)
		<-ctx.Done()
		return 0, ctx.Err()
	}
	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		stopped <- Run(ctx, q, Options{Idle: 5 * time.Millisecond, Logger: zap.New(core)})
	}()
	<-started
	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop while its prune ran")
	}
	if n := logs.FilterMessage("pruning the done messages failed").Len(); n != 0 {
		t.Errorf("logged %d failed prunes for a prune the stop cancelled", n)
	}
}

// TestConcurrency reads the environment's concurrency, or the default.
func TestConcurrency(t *testing.T) {
	t.Setenv(ConcurrencyVariable, "")
	if n, err := Concurrency(4); n != 4 || err != nil {
		t.Fatalf("Concurrency = %d, %v, want the default", n, err)
	}
	t.Setenv(ConcurrencyVariable, "7")
	if n, err := Concurrency(4); n != 7 || err != nil {
		t.Fatalf("Concurrency = %d, %v, want 7", n, err)
	}
	t.Setenv(ConcurrencyVariable, "0")
	if _, err := Concurrency(4); err == nil {
		t.Fatal("a concurrency of 0 was taken")
	}
}

// TestRunRefusesAnIncompleteQueue: a queue without its functions or lease
// does not run.
func TestRunRefusesAnIncompleteQueue(t *testing.T) {
	if err := Run(context.Background(), Queue{Name: "Fake", Lease: time.Minute}, Options{}); err == nil {
		t.Fatal("a queue without claims ran")
	}
	q := newFake().queue(0)
	if err := Run(context.Background(), q, Options{}); err == nil {
		t.Fatal("a queue without a lease ran")
	}
}

// TestRunAllRunsEveryQueue: RunAll runs each queue's loop at once, each
// handling its own messages, and returns once all stopped; a queue it
// cannot run stops the others and is its error.
func TestRunAllRunsEveryQueue(t *testing.T) {
	deadlines, outbox := newFake(), newFake()
	deadlines.add("d1", func(context.Context) error { return nil })
	outbox.add("o1", func(context.Context) error { return nil })
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		stopped <- RunAll(ctx, []Queue{deadlines.queue(time.Minute), outbox.queue(time.Minute)}, Options{Idle: 10 * time.Millisecond})
	}()
	waitFor(t, "each queue's message", func() bool {
		deadlines.mu.Lock()
		defer deadlines.mu.Unlock()
		outbox.mu.Lock()
		defer outbox.mu.Unlock()
		return len(deadlines.completed) == 1 && len(outbox.completed) == 1
	})
	cancel()
	if err := <-stopped; err != nil {
		t.Fatalf("RunAll = %v", err)
	}

	broken := newFake().queue(0)
	done := make(chan error, 1)
	go func() {
		done <- RunAll(context.Background(), []Queue{newFake().queue(time.Minute), broken}, Options{Idle: 10 * time.Millisecond})
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("RunAll ran a queue without a lease")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a queue RunAll could not run did not stop the others")
	}
	if err := RunAll(context.Background(), nil, Options{}); err == nil {
		t.Fatal("RunAll ran no queue")
	}
}

// TestEachMessageIsASpan: each message's handling is a consumer span of the
// global tracer, the root of a trace of its own, which the handler's
// context carries and whose status records its error (D67).
func TestEachMessageIsASpan(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer otel.SetTracerProvider(previous)

	f := newFake()
	var handledIn trace.SpanContext
	f.add("ok", func(ctx context.Context) error {
		handledIn = trace.SpanContextFromContext(ctx)
		return nil
	})
	f.add("retry", func(context.Context) error { return errors.New("try later") })
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		stopped <- Run(ctx, f.queue(time.Minute), Options{Concurrency: 2, Idle: 10 * time.Millisecond})
	}()
	waitFor(t, "both messages' outcomes", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.completed)+len(f.failed) == 2
	})
	cancel()
	if err := <-stopped; err != nil {
		t.Fatalf("Run = %v", err)
	}

	spans := exporter.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("got %d spans, want one per message", len(spans))
	}
	byID := map[string]tracetest.SpanStub{}
	for _, s := range spans {
		if s.Name != "process Fake" || s.SpanKind != trace.SpanKindConsumer || s.Parent.IsValid() {
			t.Errorf("span %q of kind %v and parent %v; want process Fake, a consumer, with no parent", s.Name, s.SpanKind, s.Parent)
		}
		for _, a := range s.Attributes {
			if a.Key == "messaging.message.id" {
				byID[a.Value.AsString()] = s
			}
		}
	}
	if byID["ok"].SpanContext.SpanID() != handledIn.SpanID() {
		t.Errorf("the handler ran in span %v; want the message's, %v", handledIn.SpanID(), byID["ok"].SpanContext.SpanID())
	}
	if byID["ok"].Status.Code == codes.Error || byID["retry"].Status.Code != codes.Error {
		t.Errorf("statuses %v and %v; want ok unset and retry an error", byID["ok"].Status, byID["retry"].Status)
	}
}

// TestRunReleasesAClaimInFlightAtAStop: a stop that comes while a claim
// runs lets the claim answer, not cancelling it, and releases what it
// claimed, whose handlers never start, so the messages are due again at
// once rather than when their lease runs out (D187).
func TestRunReleasesAClaimInFlightAtAStop(t *testing.T) {
	f := newFake()
	handled := make(chan string, 1)
	f.add("late", func(context.Context) error { handled <- "late"; return nil })
	q := f.queue(time.Minute)
	claiming, answer := make(chan struct{}), make(chan struct{})
	claim := q.Claim
	q.Claim = func(ctx context.Context, n int, lease time.Duration) ([]Message, error) {
		close(claiming)
		<-answer
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return claim(ctx, n, lease)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- Run(ctx, q, Options{Concurrency: 1, Idle: 5 * time.Millisecond}) }()
	<-claiming
	cancel()
	close(answer)
	if err := <-stopped; err != nil {
		t.Fatalf("Run = %v", err)
	}
	select {
	case id := <-handled:
		t.Fatalf("the handler of %s ran after the stop", id)
	default:
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.claimed != 1 || fmt.Sprint(f.released) != "[late]" {
		t.Fatalf("claimed %d, released %v; want the claim answered and its message released", f.claimed, f.released)
	}
}

// TestMessageContinuesEnqueuerTrace: when a claimed message carries a W3C
// traceparent, its consumer span continues the enqueuer's trace and logs
// carry the message span's W3C hex trace_id and span_id.
func TestMessageContinuesEnqueuerTrace(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	defer func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	}()

	const parentTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	const parentSpan = "00f067aa0ba902b7"

	f := newFake()
	f.mu.Lock()
	f.ready = append(f.ready, Message{
		ID:          "traced-1",
		Token:       "token-traced-1",
		Attempt:     1,
		Traceparent: "00-" + parentTrace + "-" + parentSpan + "-01",
		Handle:      func(context.Context) error { return nil },
	})
	f.mu.Unlock()

	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() {
		stopped <- Run(ctx, f.queue(time.Minute), Options{Concurrency: 1, Idle: 5 * time.Millisecond, Logger: zap.New(core)})
	}()
	waitFor(t, "traced message handled", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.completed) == 1
	})
	cancel()
	if err := <-stopped; err != nil {
		t.Fatalf("Run = %v", err)
	}

	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	s := spans[0]
	if s.SpanContext.TraceID().String() != parentTrace {
		t.Errorf("span trace_id = %s, want %s", s.SpanContext.TraceID(), parentTrace)
	}
	if s.Parent.SpanID().String() != parentSpan {
		t.Errorf("span parent_span_id = %s, want %s", s.Parent.SpanID(), parentSpan)
	}

	handled := logs.FilterMessage("message handled").All()
	if len(handled) != 1 {
		t.Fatalf("got %d 'message handled' logs, want 1", len(handled))
	}
	if got := handled[0].ContextMap()["trace_id"]; got != parentTrace {
		t.Errorf("log trace_id = %v, want %s", got, parentTrace)
	}
	if got := handled[0].ContextMap()["span_id"]; got != s.SpanContext.SpanID().String() {
		t.Errorf("log span_id = %v, want %s", got, s.SpanContext.SpanID())
	}
}
