package rules_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/rules/go/internal/rulestest"
)

// A page of a sub-table (#1360) past the core, over a real database of each
// dialect: Ticket's deadlines (deadlines_test.go), whose keys are chosen so
// that a collation's order, UTF-16's and the code points' all differ.

// pvHostsKeys are the sub-table's keys in code point order. Those of
// pvHostsFired have fired.
var (
	pvHostsKeys  = []string{"B", "a", "c", "é", "～", "😀"}
	pvHostsFired = []string{"a", "c", "～"}
)

// pvHostsTickets writes Ticket's tables and one ticket with a deadline of
// each key, its armedFrom the key.
func pvHostsTickets(t *testing.T, db *rulestest.DB) {
	t.Helper()
	createTickets(t, db)
	insertTicket(t, db, uuidColumn, "Printer")
	// Inserted out of order, so no answer is in order by accident.
	for _, key := range []string{"😀", "c", "B", "～", "a", "é"} {
		pvHostsInsert(t, db, key)
	}
}

func pvHostsInsert(t *testing.T, db *rulestest.DB, key string) {
	t.Helper()
	fired := any(slices.Contains(pvHostsFired, key))
	if db.Dialect == rules.DialectSQLite {
		fired = map[any]int64{true: 1, false: 0}[fired]
	}
	db.Exec(t, fmt.Sprintf(`INSERT INTO "ticket_timers_deadlines" (ticket_id, name, armed_from, fired) VALUES (%s, %s, %s, %s)`, db.P(1), db.P(2), db.P(3), db.P(4)), uuidColumn, key, key, fired)
}

// pvHostsRead is a read of the ticket's deadlines with a page's members.
func pvHostsRead(members string) string {
	if members != "" {
		members = "," + members
	}
	return fmt.Sprintf(`{"kind":"subRows","type":"Ticket","key":%q,"useId":"Timers","table":"deadlines"%s}`, uuidKey, members)
}

// pvHostsAnswer runs one read past the core and gives the answer it was
// told, and the statement and values that read it.
func pvHostsAnswer(t *testing.T, db *rulestest.DB, read string) (rules.Answer, rules.Statement, error) {
	t.Helper()
	core := script(t, `{"read":[`+read+`]}`, changed(""))
	var rec *recorded
	err := inTx(t, db, rules.Host{Core: core, Layout: ticketLayout(false)}, func(_ *rulestest.Tx, store rules.Store) rules.Store {
		var wrapped *recording
		wrapped, rec = record(store)
		return wrapped
	}, func(host rules.Host, _ *rulestest.Tx) error {
		_, err := rules.Execute(context.Background(), host, "Ticket", fire(uuidKey), nil)
		return err
	})
	if err != nil {
		return rules.Answer{}, rules.Statement{}, err
	}
	reads := core.answers[1].Reads
	if len(reads) != 1 || len(rec.queries) != 1 {
		t.Fatalf("%s: %d answers by %d queries, want 1 by 1", read, len(reads), len(rec.queries))
	}
	// The core knows an answer by its request, so the request reads back
	// with every member it had.
	wantJSON(t, "the request", reads[0].Request, read)
	return reads[0].Answer, rec.queries[0], nil
}

// TestAPageOfASubTable: each member of a page alone, together and with a
// condition, both ways round, on each dialect.
func TestAPageOfASubTable(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		pvHostsTickets(t, db)
		backward := slices.Clone(pvHostsKeys)
		slices.Reverse(backward)
		for _, c := range []struct {
			members string
			want    []string
			// limited says the statement carries the page's limit.
			limited bool
		}{
			{``, pvHostsKeys, false},
			{`"descending":true`, backward, false},
			{`"limit":2`, []string{"B", "a"}, true},
			{`"limit":6`, pvHostsKeys, true},
			{`"limit":9`, pvHostsKeys, true},
			{`"descending":true,"limit":1`, []string{"😀"}, true},
			{`"after":"c"`, []string{"é", "～", "😀"}, false},
			{`"after":"c","descending":true`, []string{"a", "B"}, false},
			{`"after":"a","limit":2`, []string{"c", "é"}, true},
			{`"after":"～","descending":true,"limit":2`, []string{"é", "c"}, true},
			// A key no row holds is a place in the order all the same.
			{`"after":"b"`, []string{"c", "é", "～", "😀"}, false},
			{`"after":"b","descending":true`, []string{"a", "B"}, false},
			{`"after":"😀"`, []string{}, false},
			{`"where":{"fired":{"eq":true}}`, pvHostsFired, false},
			{`"where":{"fired":{"eq":true}},"descending":true`, []string{"～", "c", "a"}, false},
			{`"where":{"fired":{"eq":true}},"limit":2`, []string{"a", "c"}, true},
			{`"where":{"fired":{"eq":true}},"after":"a"`, []string{"c", "～"}, false},
			{`"where":{"fired":{"eq":true}},"after":"～","descending":true,"limit":1`, []string{"c"}, true},
			{`"where":{"armedFrom":{"in":["B","é","😀"]},"name":{"gt":"B"}},"after":"é","limit":5`, []string{"😀"}, true},
			// A test the adapter cannot map leaves rows for the core to take
			// out, so a limit over them could drop one that meets it.
			{`"where":{"fired":{"gt":true}},"limit":1`, pvHostsKeys, false},
			{`"where":{"fired":{"gt":true}},"after":"c","descending":true,"limit":1`, []string{"a", "B"}, false},
		} {
			answer, query, err := pvHostsAnswer(t, db, pvHostsRead(c.members))
			if err != nil {
				t.Errorf("a page %s: %v", c.members, err)
				continue
			}
			got := []string{}
			for _, row := range answer.SubRows {
				got = append(got, row.Key)
				if from := string(row.Values["armedFrom"]); from != fmt.Sprintf("%q", row.Key) {
					t.Errorf("a page %s: the row %s was armed from %s", c.members, row.Key, from)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("a page %s = %q, want %q", c.members, got, c.want)
			}
			if limited := strings.Contains(query.Text, " LIMIT "); limited != c.limited {
				t.Errorf("a page %s ran %s, with a limit: %v, want %v", c.members, query.Text, limited, c.limited)
			}
		}
	})
}

// TestAPageOfASubTableWithoutAField: a field the page is without is neither
// selected nor answered, alone, with a condition on it and with the rest of
// a page; the key is always answered; and a field the sub-table does not
// hold is the adapter's own failure.
func TestAPageOfASubTableWithoutAField(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		pvHostsTickets(t, db)
		for _, c := range []struct{ members, want string }{
			{`"after":"～","without":["armedFrom"]`, `{"subRows":[{"key":"😀","values":{"fired":false}}]}`},
			{`"after":"～","without":["armedFrom","fired"]`, `{"subRows":[{"key":"😀","values":{}}]}`},
			{`"without":["name","armedFrom"],"limit":1`, `{"subRows":[{"key":"B","values":{"fired":false}}]}`},
			{`"where":{"armedFrom":{"eq":"c"}},"descending":true,"limit":4,"without":["armedFrom"]`, `{"subRows":[{"key":"c","values":{"fired":true}}]}`},
			{`"without":["baseAt","armedFrom","dueAt","fired","firedAt","outcome"],"limit":2`, `{"subRows":[{"key":"B","values":{}},{"key":"a","values":{}}]}`},
		} {
			answer, query, err := pvHostsAnswer(t, db, pvHostsRead(c.members))
			if err != nil {
				t.Errorf("a page %s: %v", c.members, err)
				continue
			}
			wantJSON(t, "a page "+c.members, answer, c.want)
			if list, _, _ := strings.Cut(query.Text, " FROM "); strings.Contains(list, "armed_from") {
				t.Errorf("a page %s selects the column it is without: %s", c.members, query.Text)
			}
		}
		_, _, err := pvHostsAnswer(t, db, pvHostsRead(`"without":["size"]`))
		wantRefusal(t, err, rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: "rules: Ticket's sub-table deadlines has no field size in the behaviors' layout"})
	})
}

// TestTwoPagesOfASubTableAreTwoReads: pages that differ in one member are
// told apart when a core asks for them in one run, and one asked for twice
// is answered once.
func TestTwoPagesOfASubTableAreTwoReads(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		pvHostsTickets(t, db)
		pages := []string{
			pvHostsRead(`"after":"c"`),
			pvHostsRead(`"after":"c","descending":true`),
			pvHostsRead(`"after":"c","limit":1`),
			pvHostsRead(`"after":"c","without":["armedFrom"]`),
			pvHostsRead(`"after":"c","without":["fired"]`),
		}
		core := script(t, `{"read":[`+strings.Join(pages, ",")+`]}`, `{"read":[`+pages[1]+`]}`, changed(""))
		err := inTx(t, db, rules.Host{Core: core, Layout: ticketLayout(false)}, nil, func(host rules.Host, _ *rulestest.Tx) error {
			_, err := rules.Execute(context.Background(), host, "Ticket", fire(uuidKey), nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := len(core.answers[2].Reads); got != len(pages) {
			t.Fatalf("%d pages were told apart as %d reads", len(pages), got)
		}
		for i, read := range core.answers[2].Reads {
			wantJSON(t, "the request", read.Request, pages[i])
		}
	})
}

// TestAPageOfASubTableUnderALock: on a store whose locks are fenced, a page
// a beside-writing use reads under a lock is checked again in the unit: a
// write of a row the page holds, or one that puts a row into it or takes one
// out, runs the command again, and a write past the page, of a row the
// condition leaves out, or of a field the page is without does not.
func TestAPageOfASubTableUnderALock(t *testing.T) {
	const (
		update = `UPDATE "ticket_timers_deadlines" SET armed_from = 'moved' WHERE ticket_id = ?1 AND name = '%s'`
		insert = `INSERT INTO "ticket_timers_deadlines" (ticket_id, name, fired) VALUES (?1, '%s', 1)`
		remove = `DELETE FROM "ticket_timers_deadlines" WHERE ticket_id = ?1 AND name = '%s'`
	)
	for _, c := range []struct {
		what, members, write, key string
		attempts                  int
	}{
		{"a row of the page changed", `"limit":2`, update, "a", 2},
		{"the row past the page changed", `"limit":2`, update, "c", 1},
		{"a row past the page inserted", `"limit":2`, insert, "b", 1},
		{"a row inserted into the page", `"limit":2`, insert, "C", 2},
		{"a row of the page deleted", `"limit":2`, remove, "B", 2},
		{"a row past the page deleted", `"limit":2`, remove, "😀", 1},
		{"a row inserted at the end of a page that is not full", `"after":"～","limit":2`, insert, "😁", 2},
		{"a row inserted into an empty page", `"after":"😀","limit":2`, insert, "😁", 2},
		{"a row before an empty page changed", `"after":"😀","limit":2`, update, "😀", 1},
		{"a row before after changed", `"after":"a","limit":2`, update, "a", 1},
		{"a row before after inserted", `"after":"a","limit":2`, insert, "C", 1},
		{"a row of a page after a key changed", `"after":"a","limit":2`, update, "é", 2},
		{"a row past the end of a page with no limit inserted", `"after":"é"`, insert, "😁", 2},
		{"a row of a descending page changed", `"descending":true,"limit":2`, update, "～", 2},
		{"the row past a descending page changed", `"descending":true,"limit":2`, update, "é", 1},
		{"a row inserted at the front of a descending page", `"descending":true,"limit":2`, insert, "😁", 2},
		{"a row past a descending page inserted", `"descending":true,"limit":2`, insert, "d", 1},
		{"a row of a descending page after a key changed", `"after":"é","descending":true,"limit":2`, update, "a", 2},
		{"a row the condition leaves out changed", `"where":{"fired":{"eq":true}},"limit":2`, update, "B", 1},
		{"a row that meets the condition changed", `"where":{"fired":{"eq":true}},"limit":2`, update, "c", 2},
		{"a row that meets the condition, past the page, changed", `"where":{"fired":{"eq":true}},"limit":2`, update, "～", 1},
		{"a row that meets the condition inserted into the page", `"where":{"fired":{"eq":true}},"limit":2`, insert, "b", 2},
		{"a field the page is without changed", `"limit":2,"without":["armedFrom"]`, update, "a", 1},
		{"a row of a page without a field deleted", `"limit":2,"without":["armedFrom"]`, remove, "a", 2},
		{"a row past the first of a page whose limit the core applies changed", `"where":{"fired":{"gt":true}},"limit":1`, update, "😀", 2},
	} {
		t.Run(c.what, func(t *testing.T) {
			db := rulestest.SQLite(t)
			pvHostsTickets(t, db)
			run := []string{`{"lock":["Ticket/x"]}`, `{"read":[` + pvHostsRead(c.members) + `]}`, changed("")}
			core := script(t, append(slices.Clone(run), run...)...)
			core.declarations = []rules.Declaration{{Name: "Timers", Operations: []rules.DeclaredOperation{{Name: "fireTimer", Beside: true}}}}
			var res *rules.Result
			err := inTx(t, db, rules.Host{Core: core, Layout: ticketLayout(false)}, func(tx *rulestest.Tx, store rules.Store) rules.Store {
				wrapped, _ := record(store)
				wrapped.before = func(ctx context.Context, n int) error {
					if n > 0 {
						return nil
					}
					changed, err := tx.Exec(ctx, fmt.Sprintf(c.write, c.key), uuidColumn)
					if err == nil && changed != 1 {
						return fmt.Errorf("the write between changed %d rows", changed)
					}
					return err
				}
				return wrapped
			}, func(host rules.Host, _ *rulestest.Tx) error {
				var err error
				res, err = rules.Execute(context.Background(), host, "Ticket", fire(uuidKey), nil)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Attempts != c.attempts {
				t.Errorf("attempts = %d, want %d", res.Attempts, c.attempts)
			}
		})
	}
}

// TestAPageOfASubTableIsHeldToItsRowsVersion: a page a use that writes no
// row beside its own reads under a lock is held as the whole table is, to
// the version of its row, which the run reads under the lock too.
func TestAPageOfASubTableIsHeldToItsRowsVersion(t *testing.T) {
	db := rulestest.SQLite(t)
	pvHostsTickets(t, db)
	page := pvHostsRead(`"descending":true,"limit":1`)
	row := fmt.Sprintf(`{"kind":"row","type":"Ticket","key":%q}`, uuidKey)
	run := []string{`{"lock":["Ticket/x"]}`, `{"read":[` + row + `,` + page + `]}`, changed("")}
	core := script(t, append(slices.Clone(run), run...)...)
	var res *rules.Result
	err := inTx(t, db, rules.Host{Core: core, Layout: ticketLayout(false)}, func(tx *rulestest.Tx, store rules.Store) rules.Store {
		wrapped, _ := record(store)
		wrapped.before = func(ctx context.Context, n int) error {
			if n > 0 {
				return nil
			}
			_, err := tx.Exec(ctx, `UPDATE "ticket" SET title = 'Scanner', _version = _version + 1 WHERE id = ?1`, uuidColumn)
			return err
		}
		return wrapped
	}, func(host rules.Host, _ *rulestest.Tx) error {
		var err error
		res, err = rules.Execute(context.Background(), host, "Ticket", fire(uuidKey), nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Attempts != 2 {
		t.Errorf("attempts after a write of the row = %d, want 2", res.Attempts)
	}
	core = script(t, `{"lock":["Ticket/x"]}`, `{"read":[`+page+`]}`, changed(""))
	err = inTx(t, db, rules.Host{Core: core, Layout: ticketLayout(false)}, nil, func(host rules.Host, _ *rulestest.Tx) error {
		_, err := rules.Execute(context.Background(), host, "Ticket", fire(uuidKey), nil)
		return err
	})
	if refusal := refusalOf(t, err); !strings.Contains(refusal.Message, "is held to its row's version, and the run read no row of it under the lock") {
		t.Errorf("a page read under a lock whose row the run did not read = %s", refusal.Message)
	}
}
