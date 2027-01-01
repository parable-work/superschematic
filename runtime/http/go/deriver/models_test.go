package deriver

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// costs is an answer that costs micros each, recording the items it got.
func costs(micros int64, mu *sync.Mutex, asked *[]Item) func(context.Context, string, Item) (Answer, error) {
	return func(_ context.Context, _ string, item Item) (Answer, error) {
		mu.Lock()
		*asked = append(*asked, item)
		mu.Unlock()
		cost := micros
		return Answer{Value: json.RawMessage(`"bug"`), Usage: &Usage{CostMicros: &cost}}, nil
	}
}

// TestRunHandsTheProviderModel (#651): with Models set, each item reaches
// the answer with the provider's model of its label, and a Method's
// DerivedItem carries it; an item whose label the map lacks fails as
// unmapped_model, which counts an attempt, without an answer.
func TestRunHandsTheProviderModel(t *testing.T) {
	tickets := newTable("Ticket", "t1", "t2")
	tickets.items[1].Model = "deep"
	var mu sync.Mutex
	var asked []Item
	opts := Options{
		Tables: []Table{tickets.of()},
		Answer: costs(0, &mu, &asked),
		Models: map[string]string{"standard": "claude-haiku-4-5"},
		Idle:   10 * time.Millisecond,
	}
	if err := run(t, opts, func() bool {
		tickets.mu.Lock()
		defer tickets.mu.Unlock()
		return len(tickets.values) == 1 && len(tickets.failures["t2"]) > 0
	}); err != nil {
		t.Fatalf("Run = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) == 0 || asked[0].ID != "t1" || asked[0].Model != "standard" || asked[0].ProviderModel != "claude-haiku-4-5" {
		t.Errorf("asked %+v, want t1 with its label and claude-haiku-4-5", asked)
	}
	for _, item := range asked {
		if item.ID == "t2" {
			t.Errorf("asked t2, whose label deep no model maps")
		}
	}
	tickets.mu.Lock()
	failure := tickets.failures["t2"][0]
	tickets.mu.Unlock()
	if failure.Class != "unmapped_model" || !strings.Contains(failure.Message, "model label deep of Ticket.category has no provider's model in DERIVER_MODELS") {
		t.Errorf("t2 failed with %+v", failure)
	}

	type inputs struct{}
	var got DerivedItem[inputs]
	method := Method(func(_ context.Context, item DerivedItem[inputs]) (DerivedAnswer[string], error) {
		got = item
		return Value("x"), nil
	})
	if _, err := method(context.Background(), Item{ID: "t1", Model: "standard", ProviderModel: "claude-haiku-4-5"}); err != nil || got.ProviderModel != "claude-haiku-4-5" || got.Model != "standard" {
		t.Errorf("Method's item = %+v, %v", got, err)
	}
}

// TestRunStopsAtItsDailyCostCap (#651): once the day's answers have cost
// the cap, Run calls no answer, settles nothing for the items it did not
// answer, which stay stale and count no attempt, and logs, as an error,
// that it stopped; on the next UTC day it answers them.
func TestRunStopsAtItsDailyCostCap(t *testing.T) {
	tickets := newTable("Ticket", "t1", "t2", "t3", "t4", "t5")
	var mu sync.Mutex
	var asked []Item
	var clockMu sync.Mutex
	clock := time.Date(2026, 12, 5, 23, 0, 0, 0, time.UTC)
	core, logs := observer.New(zapcore.InfoLevel)
	opts := Options{
		Tables:             []Table{tickets.of()},
		Answer:             costs(400, &mu, &asked),
		Concurrency:        1,
		DailyCostCapMicros: 1000,
		Idle:               5 * time.Millisecond,
		Logger:             zap.New(core),
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return clock
		},
	}
	var askedAtCap int
	if err := run(t, opts, func() bool {
		if askedAtCap == 0 && tickets.settled() == 3 {
			// Give the loop a few idle waits at its cap before the day turns.
			for range 100 {
				if logs.FilterMessageSnippet("daily cost cap").Len() > 0 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			askedAtCap = len(asked)
			mu.Unlock()
			clockMu.Lock()
			clock = clock.Add(2 * time.Hour)
			clockMu.Unlock()
		}
		return tickets.settled() == 5
	}); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if askedAtCap != 3 {
		t.Errorf("asked %d items before the day turned, want 3: 1200 micros reach the cap of 1000", askedAtCap)
	}
	tickets.mu.Lock()
	for id, failures := range tickets.failures {
		t.Errorf("%s counted attempts %+v; an item the cap holds back settles nothing", id, failures)
	}
	for _, settle := range tickets.settles[:1] {
		if len(settle) != 3 {
			t.Errorf("the first settle held %d items, want the 3 answered", len(settle))
		}
	}
	tickets.mu.Unlock()
	capped := logs.FilterMessageSnippet("daily cost cap").All()
	if len(capped) != 1 || capped[0].Level != zapcore.ErrorLevel {
		t.Fatalf("cap logs = %+v, want one error", capped)
	}
	fields := capped[0].ContextMap()
	if fields["spentMicros"] != int64(1200) || fields["dailyCostCapMicros"] != int64(1000) || !fields["resumesAt"].(time.Time).Equal(time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("cap log fields = %v", fields)
	}
}

// A clock tick between checking the budget and logging the cap must not
// attribute yesterday's spend to today.
func TestDailyCostCapAcrossMidnight(t *testing.T) {
	tickets := newTable("Ticket", "t1", "t2", "t3")
	core, logs := observer.New(zapcore.InfoLevel)
	first := time.Date(2026, 12, 5, 23, 59, 59, 0, time.UTC)
	var lastRead atomic.Bool
	var asked []Item
	opts := Options{
		Tables:             []Table{tickets.of()},
		Answer:             costs(400, &sync.Mutex{}, &asked),
		Concurrency:        1,
		DailyCostCapMicros: 600,
		Idle:               time.Millisecond,
		Logger:             zap.New(core),
		Now: func() time.Time {
			// Leave exactly one clock reading in the old day after the
			// first cap warning, for the next check of the budget.
			if logs.FilterMessageSnippet("daily cost cap").Len() > 0 && lastRead.Swap(true) {
				return first.Add(time.Second)
			}
			return first
		},
	}
	if err := run(t, opts, func() bool { return tickets.settled() == 3 }); err != nil {
		t.Fatal(err)
	}
	if n := logs.FilterMessageSnippet("daily cost cap").Len(); n != 1 {
		t.Fatalf("got %d cap warnings, want one for the first day's two answers", n)
	}
}

// TestBudgetCountsAUTCDay (#651): the cap counts what answers cost in a
// UTC day, an answer that reports no cost costing nothing, and starts
// again at UTC midnight; no cap is never exhausted.
func TestBudgetCountsAUTCDay(t *testing.T) {
	cost := func(n int64) Answer { return Answer{Usage: &Usage{CostMicros: &n}} }
	b := &budget{capMicros: 1000}
	evening := time.Date(2026, 12, 5, 23, 59, 0, 0, time.FixedZone("EST", -5*3600))
	b.charge(evening, cost(600))
	b.charge(evening, Answer{})
	b.charge(evening, cost(-5))
	if capped, spent := b.exhausted(evening); capped || spent != 600 {
		t.Errorf("after 600 = %t, %d", capped, spent)
	}
	b.charge(evening, cost(400))
	if capped, _ := b.exhausted(evening); !capped {
		t.Error("1000 of 1000 is not exhausted")
	}
	if got, want := nextDay(evening), time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("nextDay = %v, want %v: 23:59 EST is 04:59 UTC on the 6th", got, want)
	}
	if capped, spent := b.exhausted(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)); capped || spent != 0 {
		t.Errorf("the next UTC day = %t, %d, want a new sum", capped, spent)
	}
	var none *budget
	none.charge(evening, cost(5))
	if capped, _ := (&budget{}).exhausted(evening); capped {
		t.Error("no cap is exhausted")
	}
}

// TestFromEnv (#651): the models and the cap are read from the variables
// a deriver platform sets; unset is none, and a value of no shape is
// refused.
func TestFromEnv(t *testing.T) {
	t.Setenv(ModelsVariable, `{"standard":"claude-haiku-4-5"}`)
	t.Setenv(DailyCostCapVariable, "2500000")
	models, capMicros, err := FromEnv()
	if err != nil || models["standard"] != "claude-haiku-4-5" || capMicros != 2_500_000 {
		t.Errorf("FromEnv = %v, %d, %v", models, capMicros, err)
	}
	t.Setenv(ModelsVariable, "")
	t.Setenv(DailyCostCapVariable, "")
	if models, capMicros, err := FromEnv(); err != nil || models != nil || capMicros != 0 {
		t.Errorf("unset = %v, %d, %v", models, capMicros, err)
	}
	t.Setenv(ModelsVariable, `["standard"]`)
	if _, _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "DERIVER_MODELS is no JSON object") {
		t.Errorf("a list = %v", err)
	}
	t.Setenv(ModelsVariable, "")
	t.Setenv(DailyCostCapVariable, "0")
	if _, _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), `DERIVER_DAILY_COST_CAP_MICROS is "0"`) {
		t.Errorf("a cap of zero = %v", err)
	}
}
