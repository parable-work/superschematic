package deriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// table is a table in memory whose derived fields are stale until a settle
// writes a value or counts an attempt, as Derived's core would: an item's
// attempt rises with each failure, and a settle of a hash it did not hand
// out is skipped.
type table struct {
	mu       sync.Mutex
	name     string
	items    []Item
	values   map[string]json.RawMessage
	failures map[string][]Failure
	settles  [][]Settlement
	pulls    []int
	staleErr []error
	// settleErr fails the next settles, one each.
	settleErr []error
}

func newTable(name string, ids ...string) *table {
	t := &table{name: name, values: map[string]json.RawMessage{}, failures: map[string][]Failure{}}
	for _, id := range ids {
		t.items = append(t.items, Item{ID: id, Field: "category", SourceHash: "h-" + id, Attempt: 1, Model: "standard", Instruction: "Classify it.", Inputs: json.RawMessage(`{"subject":"` + id + `"}`), Output: json.RawMessage(`{"type":"string"}`)})
	}
	return t
}

func (t *table) stale(_ context.Context, limit int, cursor *string) (Page, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pulls = append(t.pulls, limit)
	if len(t.staleErr) > 0 {
		err := t.staleErr[0]
		t.staleErr = t.staleErr[1:]
		return Page{}, err
	}
	var open []Item
	for _, item := range t.items {
		if _, done := t.values[item.ID]; !done && len(t.failures[item.ID]) < 2 {
			item.Attempt = int64(len(t.failures[item.ID]) + 1)
			open = append(open, item)
		}
	}
	start := 0
	if cursor != nil {
		fmt.Sscan(*cursor, &start)
	}
	end := min(start+limit, len(open))
	page := Page{Items: open[start:end]}
	if end < len(open) {
		next := fmt.Sprint(end)
		page.Next = &next
	}
	return page, nil
}

func (t *table) settle(_ context.Context, items []Settlement) (SettleResult, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.settleErr) > 0 {
		err := t.settleErr[0]
		t.settleErr = t.settleErr[1:]
		return SettleResult{}, err
	}
	t.settles = append(t.settles, items)
	var out SettleResult
	for _, s := range items {
		switch {
		case s.SourceHash != "h-"+s.ID:
			out.Skipped = append(out.Skipped, Skipped{ID: s.ID, Field: s.Field, Reason: "moved"})
		case s.Failure != nil:
			t.failures[s.ID] = append(t.failures[s.ID], *s.Failure)
			out.Failed++
		default:
			t.values[s.ID] = s.Value
			out.Settled++
		}
	}
	return out, nil
}

func (t *table) of() Table { return Table{Name: t.name, Stale: t.stale, Settle: t.settle} }

func (t *table) settled() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.values)
}

// run runs the deriver until done reports true, then stops it, and returns
// what Run returned.
func run(t *testing.T, opts Options, done func() bool) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- Run(ctx, opts) }()
	deadline := time.After(5 * time.Second)
	for !done() {
		select {
		case err := <-stopped:
			return err
		case <-deadline:
			cancel()
			t.Fatal("the deriver did not get there in five seconds")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-stopped:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the deriver did not stop with its context")
	}
	return nil
}

func value(v string) Answer { return Answer{Value: json.RawMessage(`"` + v + `"`)} }

// TestRunPullsAnswersAndSettles: each table's stale fields go to the answer
// with their table's name, and settle with the hash they were pulled with.
func TestRunPullsAnswersAndSettles(t *testing.T) {
	tickets, articles := newTable("Ticket", "t1", "t2"), newTable("Article", "a1")
	var mu sync.Mutex
	var asked []string
	opts := Options{
		Tables: []Table{tickets.of(), articles.of()},
		Answer: func(_ context.Context, table string, item Item) (Answer, error) {
			mu.Lock()
			asked = append(asked, table+"/"+item.ID)
			mu.Unlock()
			return value("bug-" + item.ID), nil
		},
		Idle: 10 * time.Millisecond,
	}
	if err := run(t, opts, func() bool { return tickets.settled() == 2 && articles.settled() == 1 }); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got := string(tickets.values["t2"]); got != `"bug-t2"` {
		t.Errorf("t2 = %s", got)
	}
	for _, s := range tickets.settles[0] {
		if s.SourceHash != "h-"+s.ID {
			t.Errorf("settled %s with %s, not the hash it pulled", s.ID, s.SourceHash)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(asked, " ") != "Ticket/t1 Ticket/t2 Article/a1" && strings.Join(asked, " ") != "Ticket/t2 Ticket/t1 Article/a1" {
		t.Errorf("asked %v", asked)
	}
}

// TestRunPagesByCursor: a table is pulled a batch at a time by its cursor,
// and each page settles in one call.
func TestRunPagesByCursor(t *testing.T) {
	tickets := newTable("Ticket", "t1", "t2", "t3", "t4", "t5")
	opts := Options{
		Tables:    []Table{tickets.of()},
		Answer:    func(_ context.Context, _ string, item Item) (Answer, error) { return value(item.ID), nil },
		BatchSize: 2,
		Idle:      10 * time.Millisecond,
	}
	if err := run(t, opts, func() bool { return tickets.settled() == 5 }); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got := len(tickets.settles[0]); got != 2 {
		t.Errorf("the first settle took %d items, want a page of 2", got)
	}
	if tickets.pulls[0] != 2 {
		t.Errorf("pulled %d at a time, want 2", tickets.pulls[0])
	}
}

// TestRunFailsWhatFails: an answer that returns an error, one that panics,
// one that gives a failure, and one of no shape a settle takes each settle
// as their own item's failure, which counts an attempt, and the page still
// settles the item that answered.
func TestRunFailsWhatFails(t *testing.T) {
	tickets := newTable("Ticket", "err", "panic", "failure", "empty", "sure", "ok")
	bad := 1.5
	opts := Options{
		Tables: []Table{tickets.of()},
		Answer: func(_ context.Context, _ string, item Item) (Answer, error) {
			switch item.ID {
			case "err":
				return Answer{}, errors.New("the model is down")
			case "panic":
				panic("boom")
			case "failure":
				return Answer{Failure: &Failure{Class: "refused", Message: strings.Repeat("x", 3000)}}, nil
			case "empty":
				return Answer{}, nil
			case "sure":
				return Answer{Value: json.RawMessage(`"x"`), Confidence: &bad}, nil
			}
			return value("ok"), nil
		},
		Idle: 10 * time.Millisecond,
	}
	if err := run(t, opts, func() bool {
		tickets.mu.Lock()
		defer tickets.mu.Unlock()
		return len(tickets.failures["sure"]) == 2 && len(tickets.values) == 1
	}); err != nil {
		t.Fatalf("Run = %v", err)
	}
	classes := map[string]string{}
	for id, failures := range tickets.failures {
		classes[id] = failures[0].Class
	}
	want := map[string]string{"err": "error", "panic": "panicked", "failure": "refused", "empty": "invalid_answer", "sure": "invalid_answer"}
	for id, class := range want {
		if classes[id] != class {
			t.Errorf("%s failed as %q, want %q", id, classes[id], class)
		}
	}
	if got := len(tickets.failures["failure"][0].Message); got != maxFailure {
		t.Errorf("a failure's message is %d long, want it cut to %d", got, maxFailure)
	}
}

// TestRunKeepsItsConcurrency: no more than Concurrency answers run at once.
func TestRunKeepsItsConcurrency(t *testing.T) {
	tickets := newTable("Ticket", "1", "2", "3", "4", "5", "6", "7", "8")
	var running, most atomic.Int32
	opts := Options{
		Tables: []Table{tickets.of()},
		Answer: func(_ context.Context, _ string, item Item) (Answer, error) {
			n := running.Add(1)
			defer running.Add(-1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
			return value(item.ID), nil
		},
		Concurrency: 3,
		Idle:        10 * time.Millisecond,
	}
	if err := run(t, opts, func() bool { return tickets.settled() == 8 }); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got := most.Load(); got != 3 {
		t.Errorf("at most %d answers ran at once, want 3", got)
	}
	for i, s := range tickets.settles[0] {
		if s.ID != tickets.items[i].ID {
			t.Errorf("the settle's item %d is %s, want the pull's order", i, s.ID)
		}
	}
}

// TestRunWaitsOutWhatTimeCures: a pull and a settle that fail are waited
// out and tried again, the table that fails waiting while the next goes
// on; a failure Permanent reports ends Run with the table's name.
func TestRunWaitsOutWhatTimeCures(t *testing.T) {
	tickets, articles := newTable("Ticket", "t1"), newTable("Article", "a1")
	tickets.staleErr = []error{errors.New("connection refused"), errors.New("connection refused")}
	articles.settleErr = []error{errors.New("busy")}
	opts := Options{
		Tables:   []Table{tickets.of(), articles.of()},
		Answer:   func(_ context.Context, _ string, item Item) (Answer, error) { return value(item.ID), nil },
		Idle:     time.Hour,
		RetryMin: 10 * time.Millisecond,
		RetryMax: 20 * time.Millisecond,
	}
	if err := run(t, opts, func() bool { return tickets.settled() == 1 && articles.settled() == 1 }); err != nil {
		t.Fatalf("Run = %v", err)
	}

	refused := errors.New("forbidden: the caller holds no tickets.derive")
	denied := newTable("Ticket", "t1")
	denied.staleErr = []error{refused}
	err := Run(context.Background(), Options{
		Tables:    []Table{denied.of()},
		Answer:    func(context.Context, string, Item) (Answer, error) { return value("x"), nil },
		Permanent: func(err error) bool { return errors.Is(err, refused) },
	})
	if err == nil || !errors.Is(err, refused) || !strings.Contains(err.Error(), "table Ticket") {
		t.Errorf("Run = %v, want the refusal with the table's name", err)
	}
}

// TestRunWaitsWhenNothingProgresses: a pass that settles and fails nothing,
// one whose items the core skips, waits Idle before it pulls again.
func TestRunWaitsWhenNothingProgresses(t *testing.T) {
	tickets := newTable("Ticket", "t1")
	opts := Options{
		Tables: []Table{tickets.of()},
		Answer: func(_ context.Context, _ string, item Item) (Answer, error) { return value(item.ID), nil },
		Idle:   time.Hour,
	}
	// Every settle is skipped: the hash moved.
	moved := Table{Name: "Ticket", Stale: tickets.stale, Settle: func(ctx context.Context, items []Settlement) (SettleResult, error) {
		for i := range items {
			items[i].SourceHash = "moved"
		}
		return tickets.settle(ctx, items)
	}}
	opts.Tables = []Table{moved}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := Run(ctx, opts); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got := len(tickets.pulls); got != 1 {
		t.Errorf("pulled %d times in 100ms, want once, then the idle wait", got)
	}
}

// TestTableOfReadsTypedOperations: TableOf reads a repository's typed
// operations, its parameters a limit and a cursor and its items, and a
// result of no shape the loop reads ends Run.
func TestTableOfReadsTypedOperations(t *testing.T) {
	type staleParams struct {
		Cursor *string `json:"cursor,omitempty"`
		Limit  *int64  `json:"limit,omitempty"`
	}
	type settleParams struct {
		Items []struct {
			ID    string          `json:"id"`
			Value json.RawMessage `json:"value"`
		} `json:"items"`
	}
	var gotLimit int64
	var gotSettle settleParams
	tab := TableOf("Ticket",
		func(_ context.Context, p staleParams) (*Page, error) {
			gotLimit = *p.Limit
			return &Page{Items: []Item{{ID: "t1", Field: "category", SourceHash: "h"}}}, nil
		},
		func(_ context.Context, p settleParams) (map[string]any, error) {
			gotSettle = p
			return map[string]any{"settled": 1, "failed": 0, "skipped": []any{}}, nil
		})
	page, err := tab.Stale(context.Background(), 7, nil)
	if err != nil || len(page.Items) != 1 || gotLimit != 7 {
		t.Fatalf("Stale = %+v, %v; limit %d", page, err, gotLimit)
	}
	result, err := tab.Settle(context.Background(), []Settlement{{ID: "t1", Value: json.RawMessage(`"bug"`)}})
	if err != nil || result.Settled != 1 || len(gotSettle.Items) != 1 || string(gotSettle.Items[0].Value) != `"bug"` {
		t.Fatalf("Settle = %+v, %v; params %+v", result, err, gotSettle)
	}

	broken := TableOf("Ticket",
		func(context.Context, staleParams) (string, error) { return "no page", nil },
		func(context.Context, settleParams) (SettleResult, error) { return SettleResult{}, nil })
	err = Run(context.Background(), Options{Tables: []Table{broken}, Answer: func(context.Context, string, Item) (Answer, error) { return value("x"), nil }})
	if err == nil || !strings.Contains(err.Error(), "the result of Ticket's staleDerivations") {
		t.Errorf("Run = %v, want the result of no shape to end it", err)
	}
}

// TestMethodTypesAnItem: Method reads an item's inputs into the method's
// struct and writes its value as JSON; a failure passes through, inputs
// the struct does not read fail the item, and Methods fails a field with
// no method.
func TestMethodTypesAnItem(t *testing.T) {
	type inputs struct {
		Subject *string `json:"subject,omitempty"`
	}
	type category string
	answer := Methods("TriageTickets", map[string]func(context.Context, Item) (Answer, error){
		"Ticket.category": Method(func(_ context.Context, item DerivedItem[inputs]) (DerivedAnswer[category], error) {
			if item.Inputs.Subject == nil {
				return Failed[category]("inputs", "no subject"), nil
			}
			sure := 0.9
			return DerivedAnswer[category]{Value: category("bug:" + *item.Inputs.Subject), Confidence: &sure}, nil
		}),
	})
	got, err := answer(context.Background(), "Ticket", Item{ID: "t1", Field: "category", Inputs: json.RawMessage(`{"subject":"crash"}`)})
	if err != nil || string(got.Value) != `"bug:crash"` || *got.Confidence != 0.9 {
		t.Errorf("answer = %+v, %v", got, err)
	}
	if got, _ := answer(context.Background(), "Ticket", Item{Field: "category", Inputs: json.RawMessage(`{}`)}); got.Failure == nil || got.Failure.Message != "no subject" {
		t.Errorf("a failure = %+v", got)
	}
	if got, _ := answer(context.Background(), "Ticket", Item{Field: "category", Inputs: json.RawMessage(`{"subject":7}`)}); got.Failure == nil || got.Failure.Class != "inputs" {
		t.Errorf("unread inputs = %+v", got)
	}
	if got, _ := answer(context.Background(), "Ticket", Item{Field: "priority"}); got.Failure == nil || got.Failure.Message != "deriver TriageTickets has no method for Ticket.priority" {
		t.Errorf("no method = %+v", got)
	}
}

// TestRunBacksOffSkippedItems: a vetoed item backs off exponentially per
// (table, id, field) up to RetryMax without calling Answer while its wait
// lasts, while unblocked items on the same table still settle immediately.
func TestRunBacksOffSkippedItems(t *testing.T) {
	var mu sync.Mutex
	held := map[string]bool{"t1": true}
	items := []Item{
		{ID: "t1", Field: "category", SourceHash: "h1", Attempt: 1},
		{ID: "t2", Field: "category", SourceHash: "h2", Attempt: 1},
	}
	settled := map[string]bool{}
	var pulls int
	var answerTimes []time.Time
	tab := Table{
		Name: "Ticket",
		Stale: func(_ context.Context, _ int, _ *string) (Page, error) {
			mu.Lock()
			defer mu.Unlock()
			pulls++
			var open []Item
			for _, it := range items {
				if !settled[it.ID] {
					open = append(open, it)
				}
			}
			return Page{Items: open}, nil
		},
		Settle: func(_ context.Context, batch []Settlement) (SettleResult, error) {
			mu.Lock()
			defer mu.Unlock()
			var res SettleResult
			for _, s := range batch {
				if held[s.ID] {
					res.Skipped = append(res.Skipped, Skipped{ID: s.ID, Field: s.Field, Reason: "vetoed"})
				} else {
					settled[s.ID] = true
					res.Settled++
				}
			}
			return res, nil
		},
	}
	opts := Options{
		Tables:   []Table{tab},
		Idle:     10 * time.Millisecond,
		RetryMin: 40 * time.Millisecond,
		RetryMax: 80 * time.Millisecond,
		Answer: func(_ context.Context, _ string, item Item) (Answer, error) {
			if item.ID == "t1" {
				mu.Lock()
				answerTimes = append(answerTimes, time.Now())
				mu.Unlock()
			}
			return value(item.ID), nil
		},
	}
	if err := run(t, opts, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(answerTimes) >= 4
	}); err != nil {
		t.Fatalf("Run = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !settled["t2"] {
		t.Fatal("t2 did not settle while t1 was vetoed")
	}
	if pulls <= len(answerTimes) {
		t.Errorf("expected pulls (%d) > answers (%d) because t1 was skipped during backoff", pulls, len(answerTimes))
	}
	// Backoff sequence: 40ms, 80ms, 80ms (capped at RetryMax).
	gap1 := answerTimes[1].Sub(answerTimes[0])
	gap2 := answerTimes[2].Sub(answerTimes[1])
	gap3 := answerTimes[3].Sub(answerTimes[2])
	if gap1 < 30*time.Millisecond {
		t.Errorf("first backoff gap = %v, want >= 30ms (RetryMin=40ms)", gap1)
	}
	if gap2 < 65*time.Millisecond {
		t.Errorf("second backoff gap = %v, want >= 65ms (2*RetryMin=80ms)", gap2)
	}
	if gap3 < 65*time.Millisecond || gap3 > 200*time.Millisecond {
		t.Errorf("third backoff gap = %v, want ~80ms capped at RetryMax", gap3)
	}
}

// TestRunClearsSkipBackoffOnHashMoveSettleAndAbsence: a huge RetryMin proves
// that a changed sourceHash, a settled item reappearing, or an item absent
// from a complete staleDerivations pass clears backoff immediately.
func TestRunClearsSkipBackoffOnHashMoveSettleAndAbsence(t *testing.T) {
	var mu sync.Mutex
	var open []Item
	held := map[string]bool{}
	answered := map[string]int{}
	settled := map[string]int{}
	var pulls int

	tab := Table{
		Name: "Ticket",
		Stale: func(_ context.Context, _ int, _ *string) (Page, error) {
			mu.Lock()
			defer mu.Unlock()
			pulls++
			return Page{Items: append([]Item(nil), open...)}, nil
		},
		Settle: func(_ context.Context, batch []Settlement) (SettleResult, error) {
			mu.Lock()
			defer mu.Unlock()
			var res SettleResult
			for _, s := range batch {
				if held[s.ID] {
					res.Skipped = append(res.Skipped, Skipped{ID: s.ID, Field: s.Field, Reason: "vetoed"})
				} else {
					settled[s.ID]++
					res.Settled++
					var kept []Item
					for _, it := range open {
						if it.ID != s.ID || it.Field != s.Field {
							kept = append(kept, it)
						}
					}
					open = kept
				}
			}
			return res, nil
		},
	}

	// Start with t1 and t2 vetoed and backed off for an hour.
	open = []Item{
		{ID: "t1", Field: "category", SourceHash: "h1", Attempt: 1},
		{ID: "t2", Field: "category", SourceHash: "h2", Attempt: 1},
	}
	held["t1"] = true
	held["t2"] = true

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- Run(ctx, Options{
			Tables:   []Table{tab},
			Idle:     10 * time.Millisecond,
			RetryMin: time.Hour,
			RetryMax: time.Hour,
			Answer: func(_ context.Context, _ string, item Item) (Answer, error) {
				mu.Lock()
				answered[item.ID]++
				mu.Unlock()
				return value(item.SourceHash), nil
			},
		})
	}()

	waitFor := func(cond func() bool, desc string) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			mu.Lock()
			ok := cond()
			mu.Unlock()
			if ok {
				return
			}
			select {
			case err := <-doneCh:
				t.Fatalf("Run exited early (%s): %v", desc, err)
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			case <-time.After(5 * time.Millisecond):
			}
		}
	}

	// 1. Both t1 and t2 are answered once and backed off for 1 hour.
	waitFor(func() bool { return answered["t1"] == 1 && answered["t2"] == 1 }, "initial skips")
	mu.Lock()
	pullsBefore := pulls
	mu.Unlock()
	waitFor(func() bool { return pulls >= pullsBefore+2 }, "idle pulls while backed off")
	mu.Lock()
	if answered["t1"] != 1 || answered["t2"] != 1 {
		t.Fatalf("backed-off items answered during 1h wait: %v", answered)
	}
	// 2. Changing t1's sourceHash clears its backoff immediately (even during 1h wait).
	held["t1"] = false
	open[0].SourceHash = "h1-moved"
	mu.Unlock()
	waitFor(func() bool { return settled["t1"] == 1 }, "t1 settles after sourceHash change")

	// 3. Clearing on settle: if t1 reappears with the same hash, it settles
	// immediately because its backoff entry was cleared when it settled.
	mu.Lock()
	open = append(open, Item{ID: "t1", Field: "category", SourceHash: "h1-moved", Attempt: 1})
	mu.Unlock()
	waitFor(func() bool { return settled["t1"] == 2 }, "t1 settles again after prior settle cleared backoff")

	// 4. Clearing on absence from a complete staleDerivations pass: remove t2
	// for a full pass, then restore it with the SAME sourceHash h2. It must
	// be answered immediately despite the 1h RetryMin.
	mu.Lock()
	open = nil
	pullsBefore = pulls
	mu.Unlock()
	waitFor(func() bool { return pulls >= pullsBefore+2 }, "complete pass without t2")
	mu.Lock()
	held["t2"] = false
	open = []Item{{ID: "t2", Field: "category", SourceHash: "h2", Attempt: 1}}
	mu.Unlock()
	waitFor(func() bool { return settled["t2"] == 1 }, "t2 settles immediately after absence cleared backoff")

	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("Run = %v", err)
	}
}

// TestDeriveDoesNotPruneSkipBackoffOnMidPageError verifies that an error
// mid-pagination preserves skip backoff entries for items on unseen pages.
func TestDeriveDoesNotPruneSkipBackoffOnMidPageError(t *testing.T) {
	next := "1"
	tab := Table{
		Name: "Ticket",
		Stale: func(_ context.Context, _ int, cursor *string) (Page, error) {
			if cursor == nil {
				return Page{Items: []Item{{ID: "t1", Field: "category", SourceHash: "h1", Attempt: 1}}, Next: &next}, nil
			}
			return Page{}, errors.New("page 2 failed")
		},
		Settle: func(_ context.Context, _ []Settlement) (SettleResult, error) {
			t.Fatal("Settle must not be called for backed-off items")
			return SettleResult{}, nil
		},
	}
	backedOff := map[itemKey]itemBackoff{
		{table: "Ticket", id: "t1", field: "category"}: {sourceHash: "h1", backoff: time.Hour, retryAt: time.Now().Add(time.Hour)},
		{table: "Ticket", id: "t2", field: "category"}: {sourceHash: "h2", backoff: time.Hour, retryAt: time.Now().Add(time.Hour)},
	}
	_, err := derive(context.Background(), func(context.Context, string, Item) (Answer, error) {
		t.Fatal("Answer must not be called for backed-off items")
		return Answer{}, nil
	}, nil, time.Now, tab, 1, 1, backedOff, time.Second, 30*time.Second, nil)
	if err == nil {
		t.Fatal("expected page 2 error")
	}
	if _, ok := backedOff[itemKey{table: "Ticket", id: "t2", field: "category"}]; !ok {
		t.Fatal("mid-pagination error pruned t2's backoff entry")
	}
}
