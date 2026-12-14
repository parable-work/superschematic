package ruleshandler

// The binding's error documents and the host loop's own answers: a fence
// that never holds is refused as busy, a store's refusal is the request's,
// and the runner runs the deadlines due and the changes they queue.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestAnInputTheHandlerCannotReadIsAnError(t *testing.T) {
	for _, op := range []Operation{OpRun, OpRoute, OpRespond, OpEvents, OpTool, OpBridge, OpCore, OpDeclare} {
		_, err := Call(op, []byte("{not json"))
		var refused *Error
		if !errors.As(err, &refused) || refused.Code != "invalid_json" {
			t.Errorf("%s: %v, not an invalid_json error", op, err)
		}
	}
	if _, err := Call("nothing", nil); err == nil {
		t.Error("an unknown operation ran")
	}
	layout, err := LayoutOf("")
	if err != nil {
		t.Fatal(err)
	}
	if layout.MaxAttempts < 1 || layout.MaxReadRounds < 1 || layout.MaxRuns < 1 || len(layout.Behaviors) == 0 {
		t.Fatalf("the layout reads %+v", layout)
	}
}

// moving is a store whose fences never hold.
type moving struct {
	*SqliteStore
	applied int
}

func (m *moving) Apply(context.Context, Unit) (bool, error) {
	m.applied++
	return false, nil
}

func serveAs(t *testing.T, store Store, now int64, request string) Outcome {
	t.Helper()
	id, key := fresh()
	outcome, err := Serve(context.Background(), store, json.RawMessage(request), Context{Caller: alice, Now: now, Request: id, ID: key}, ServeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return outcome
}

func TestRowsThatKeepMovingAreRefusedAsBusy(t *testing.T) {
	store := &moving{SqliteStore: openStore(t, ":memory:")}
	outcome := serveAs(t, store, 1, `{"kind":"define","document":`+invoiceType+`}`)
	layout, err := LayoutOf("")
	if err != nil {
		t.Fatal(err)
	}
	if outcome.OK() || outcome.Refused.Code != "busy" || outcome.Refused.Status != 503 {
		t.Fatalf("the define came to %s", text(t, outcome))
	}
	if store.applied != layout.MaxAttempts {
		t.Fatalf("the define ran %d times, not %d", store.applied, layout.MaxAttempts)
	}
	if !strings.HasPrefix(outcome.Refused.Message, "define: ") {
		t.Fatalf("the refusal reads %q", outcome.Refused.Message)
	}
}

func TestAStoresRefusalIsTheRequests(t *testing.T) {
	store := openStore(t, ":memory:")
	for _, request := range []string{
		`{"kind":"define","document":` + invoiceType + `}`,
		`{"kind":"publish","type":"Invoice"}`,
		`{"kind":"create","type":"Invoice","data":{"id":"i1","title":"a"}}`,
	} {
		if outcome := serveAs(t, store, 1, request); !outcome.OK() {
			t.Fatalf("%s: %s", request, text(t, outcome.Refused))
		}
	}
	// A row of the id written past the handler, between its read and its
	// unit, is the store's conflict.
	if err := store.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := store.Apply(context.Background(), Unit{Writes: []StoreWrite{{Write: "insert", Type: "Invoice", ID: "i1", Data: json.RawMessage(`{}`), Owned: json.RawMessage(`{}`)}}})
	var refused *RefusalError
	if !errors.As(err, &refused) || refused.Refusal.Code != "conflict" || refused.Refusal.Status != 409 {
		t.Fatalf("a second i1 came to %v", err)
	}
	if err := store.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestTheRunnerRunsTheDeadlinesDue(t *testing.T) {
	ctx := context.Background()
	store := openStore(t, ":memory:")
	const start = 1_000_000
	for _, request := range []string{
		`{"kind":"define","document":` + taskType + `}`,
		`{"kind":"publish","type":"Task"}`,
		`{"kind":"create","type":"Task","data":{"id":"t1","title":"Write"}}`,
	} {
		if outcome := serveAs(t, store, start, request); !outcome.OK() {
			t.Fatalf("%s: %s", request, text(t, outcome.Refused))
		}
	}
	due, err := store.Due(ctx, start+86_400_000)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].Name != "nudge" {
		t.Fatalf("due a day later: %s", text(t, due))
	}
	// Before the nudge is due the runner runs the create's change alone.
	ran, err := RunDue(ctx, store, start+1, SystemCaller(), fresh, ServeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range ran {
		if !strings.Contains(string(run.Request), `"kind":"change"`) || !run.Outcome.OK() {
			t.Fatalf("the runner ran %s before the nudge was due", text(t, ran))
		}
	}
	if queued, err := store.Queued(ctx); err != nil || len(queued) != 0 {
		t.Fatalf("the change queue holds %s (%v)", text(t, queued), err)
	}
	ran, err = RunDue(ctx, store, start+86_400_000, SystemCaller(), fresh, ServeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ran) == 0 || !strings.Contains(string(ran[0].Request), `"kind":"deadline"`) || !ran[0].Outcome.OK() {
		t.Fatalf("the runner ran %s", text(t, ran))
	}
	got := serveAs(t, store, start+86_400_001, `{"kind":"get","type":"Task","id":"t1"}`)
	var row struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(got.Response, &row); err != nil || row.Status != "doing" {
		t.Fatalf("t1 after its nudge: %s", got.Response)
	}
	if armed, err := store.Armed(ctx, "Task", "t1"); err != nil || len(armed) != 0 {
		t.Fatalf("t1 still holds %s (%v)", text(t, armed), err)
	}
}
