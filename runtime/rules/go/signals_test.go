package rules_test

import (
	"context"
	"fmt"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/rules/go/internal/rulestest"
)

// The signals a command's unit sent (D77's primitive 2): once the unit has
// applied, the adapter hands them to the host's Signals, which publishes
// them once its transaction commits (#1169); a unit that does not apply
// hands none.

// sent is a signal of Ticket's Timers use named name.
func sent(name, data string) string {
	return fmt.Sprintf(`{"row":%s,"useId":"Timers","name":%q,"data":%s}`, ticketRef(), name, data)
}

func TestAUnitThatAppliedHandsItsSignalsToTheHost(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		createTickets(t, db)
		insertTicket(t, db, uuidColumn, "Leak")
		layout := &rules.Layout{Types: map[string]*rules.Table{"Ticket": ticketTable(false)}}
		run := func(core rules.Core, wrap func(*rulestest.Tx, rules.Store) rules.Store) ([]rules.Signal, error) {
			var heard []rules.Signal
			host := rules.Host{Core: core, Layout: layout, Signals: func(signals []rules.Signal) { heard = append(heard, signals...) }}
			err := inTx(t, db, host, wrap, func(host rules.Host, _ *rulestest.Tx) error {
				_, err := rules.Execute(context.Background(), host, "Ticket", fire(uuidKey), nil)
				return err
			})
			return heard, err
		}
		heard, err := run(script(t, changed(`{"rows":[`+touched(1)+`],"signals":[`+sent("presence", `{"clientId":"b-1"}`)+`,`+sent("draftUpdate", `{"seq":1}`)+`]}`)), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(heard) != 2 || heard[0].Name != "presence" || string(heard[0].Data) != `{"clientId":"b-1"}` || heard[1].Name != "draftUpdate" || heard[1].UseID != "Timers" {
			t.Fatalf("heard %+v, want presence then draftUpdate", heard)
		}

		// A unit that keeps moving applies nothing and sends nothing.
		heard, err = run(script(t, changed(`{"rows":[`+touched(2)+`],"signals":[`+sent("presence", `{}`)+`]}`)), func(_ *rulestest.Tx, store rules.Store) rules.Store {
			wrapped, _ := record(store)
			wrapped.applies = make([]bool, rules.MaxAttempts)
			return wrapped
		})
		if err == nil || len(heard) != 0 {
			t.Errorf("a unit that never applied: err %v, heard %+v", err, heard)
		}
	})
}

// TestSignalRowNamesTheRowAsANoticeDoes: a signal's row is its table and its
// key as the key column's text, a UUID key hyphenated (#1078).
func TestSignalRowNamesTheRowAsANoticeDoes(t *testing.T) {
	layout := &rules.Layout{Types: map[string]*rules.Table{"Ticket": ticketTable(false)}}
	key := uuidKey
	table, row, ok := layout.SignalRow(rules.Signal{Row: rules.RowRef{Type: "Ticket", Key: &key}})
	if !ok || table != "ticket" || row != uuidColumn {
		t.Fatalf("SignalRow = %q, %q, %v; want ticket, %s", table, row, ok, uuidColumn)
	}
	text := "not-a-uuid"
	if _, row, ok := layout.SignalRow(rules.Signal{Row: rules.RowRef{Type: "Ticket", Key: &text}}); !ok || row != text {
		t.Errorf("a key that is no UUID = %q, %v; want it as it is", row, ok)
	}
	if _, _, ok := layout.SignalRow(rules.Signal{Row: rules.RowRef{Type: "Ticket"}}); ok {
		t.Error("a signal about no row named one")
	}
	if _, _, ok := layout.SignalRow(rules.Signal{Row: rules.RowRef{Type: "Absent", Key: &key}}); ok {
		t.Error("a type the layout lacks named a row")
	}
}
