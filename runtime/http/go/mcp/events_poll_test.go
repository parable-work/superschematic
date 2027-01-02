package mcp_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
)

type capturePoll struct {
	mcp.EventSet
	limit int
}

func (p *capturePoll) Poll(_ context.Context, _ string, req mcp.EventPollRequest) (mcp.EventPollResult, error) {
	p.limit = req.Limit
	return mcp.EventPollResult{Cursor: "0", Events: []mcp.EventOccurrence{}}, nil
}

func TestEventPollCapsTransportAndMemory(t *testing.T) {
	store := mcp.NewMemoryEventStore(mcp.MemoryEventStoreOptions{
		Definitions:       loadEventsCorpus(t).Definitions,
		MaxRetainedEvents: 2000,
	})
	capture := &capturePoll{EventSet: store}
	req := modernMCPRequest(t, 1, "events/poll", map[string]any{"name": "ticket.changed", "cursor": "0", "limit": 1000000000}, false)
	rec := httptest.NewRecorder()
	mcp.Serve(rec, req, &parityTaskToolSet{}, mcp.Options{Caller: "user:ada", Events: capture})
	if capture.limit != 1000 {
		t.Fatalf("custom EventSet received limit %d: %s", capture.limit, rec.Body)
	}
	for range 1001 {
		store.Publish("ticket.changed", nil, "", "", nil)
	}
	for _, tc := range []struct{ requested, want int }{{0, 100}, {1, 1}, {1000000000, 1000}} {
		cursor := "0"
		got, err := store.Poll(t.Context(), "user:ada", mcp.EventPollRequest{Name: "ticket.changed", Cursor: &cursor, Limit: tc.requested})
		if err != nil || len(got.Events) != tc.want || got.Cursor != fmt.Sprint(tc.want) {
			t.Fatalf("limit %d: %d events at %s, err %v", tc.requested, len(got.Events), got.Cursor, err)
		}
	}
}

func TestSQLEventPollBoundsWorkAndRechecksEachSubjectPerPoll(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		db := d.open(t)
		calls := map[string]int{}
		allowed := true
		store := eventStore(t, d, db, mcp.SQLEventStoreOptions{
			Definitions: loadEventsCorpus(t).Definitions,
			AuthorizeSubject: func(_ context.Context, caller, table, key string) bool {
				calls[table]++
				return allowed && caller == "ada" && table == "ticket" && key == "same"
			},
		})
		// A full scan of hidden occurrences, then more than a page of
		// visible ones. Reuse the key across tables to check isolation.
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		stmt, err := tx.Prepare(`INSERT INTO mcp_event_log(id,seq,event_id,name,subject_table,subject_key,payload_json) VALUES ($1,$2,$3,'ticket.changed',$4,'same',$5)`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stmt.Close() }()
		for i := 1; i <= 2001; i++ {
			table := "ticket"
			if i <= 1000 {
				table = "private"
			}
			id := mcp.EventRowID(fmt.Sprintf("row/%d", i))
			if _, err := stmt.Exec(id, i, id, table, fmt.Sprintf(`{"n":"%d"}`, i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		poll := func(caller, cursor string, limit int, args map[string]any) mcp.EventPollResult {
			t.Helper()
			clear(calls)
			got, err := store.Poll(t.Context(), caller, mcp.EventPollRequest{Name: "ticket.changed", Cursor: &cursor, Limit: limit, Arguments: args})
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		first := poll("ada", "0", 1000000000, nil)
		if len(first.Events) != 0 || first.Cursor != "1000" || calls["private"] != 1 || calls["ticket"] != 0 {
			t.Fatalf("hidden scan: %d events at %s, calls %v", len(first.Events), first.Cursor, calls)
		}
		visible := poll("ada", first.Cursor, 1000000000, nil)
		if len(visible.Events) != 1000 || visible.Cursor != "2000" || calls["ticket"] != 1 {
			t.Fatalf("visible scan: %d events at %s, calls %v", len(visible.Events), visible.Cursor, calls)
		}
		last := poll("ada", visible.Cursor, 1, nil)
		if len(last.Events) != 1 || last.Cursor != "2001" || calls["ticket"] != 1 {
			t.Fatalf("lost tail: %+v, calls %v", last, calls)
		}
		one := poll("ada", "999", 1, map[string]any{"n": "1002"})
		if len(one.Events) != 1 || one.Cursor != "1002" || calls["private"] != 1 || calls["ticket"] != 1 {
			t.Fatalf("filter and limit: %+v, calls %v", one, calls)
		}
		next := poll("ada", one.Cursor, 1, nil)
		if len(next.Events) != 1 || next.Cursor != "1003" {
			t.Fatalf("skipped next match: %+v", next)
		}
		if len(poll("bob", "2000", 1, nil).Events) != 0 || calls["ticket"] != 1 {
			t.Fatal("missing caller check")
		}
		allowed = false
		denied := poll("ada", "2000", 1, nil)
		if len(denied.Events) != 0 || denied.Cursor != "2001" || calls["ticket"] != 1 {
			t.Fatalf("stale decision: %+v, calls %v", denied, calls)
		}
	})
}
