package rules_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/rules/go/internal/rulestest"
)

// A command without a row and a read across a table (D104), with cores a
// test scripts over a real database of each dialect: a page of a table's
// live rows, each own field a request names held to its value (a string, a
// UUID in either form, a null), in key order with more past the page, a
// soft-deleted row left out, each row with its rows of the sub-tables the
// request names, an empty list for a row that has none; a value no UUID
// column can hold matching no row; a field, a use or a sub-table the layout
// lacks refused as the adapter's own failure, and so is the read under a
// lock on SQLite; and an operation of the table as a whole, which names no
// key, its result returned, a read-only one applying an empty unit and a
// writing one's rows fenced on their versions, run again when one moved.

const (
	account1 = "00000000-0000-4000-8000-000000000001"
	account2 = "00000000-0000-4000-8000-000000000002"
	account3 = "00000000-0000-4000-8000-000000000003"
	account4 = "00000000-0000-4000-8000-000000000004"
	account5 = "00000000-0000-4000-8000-000000000005"
	ownerA   = "00000000-0000-4000-8000-0000000000aa"
	ownerB   = "00000000-0000-4000-8000-0000000000bb"
)

// accountLayout is Account's layout: its owner, vendor and rank, a Pool
// whose pick is an operation of the table, and a Budget whose meters are a
// sub-table; soft-deletable.
func accountLayout() *rules.Layout {
	return &rules.Layout{Types: map[string]*rules.Table{"Account": {
		Type:    "Account",
		Table:   "account",
		Key:     rules.Column{Field: "id", Column: "id", Type: "Identity.UUID"},
		Version: "_version",
		Live:    &rules.Live{Column: "deleted_at"},
		Own: []rules.Column{
			{Field: "owner", Column: "owner", Type: "Identity.UUID"},
			{Field: "vendor", Column: "vendor", Type: "string"},
			{Field: "rank", Column: "rank", Type: "Generic.Int64"},
		},
		Uses: []rules.Use{
			{
				ID: "Pool", Behavior: "Pool", Member: "pool",
				Fields:     []rules.OwnedField{{Name: "availability", Column: rules.Column{Field: "poolAvailability", Column: "pool_availability", Type: "string"}}},
				Operations: []rules.Operation{{Name: "markOut", Writes: true}, {Name: "pick", Table: true}},
			},
			{
				ID: "Budget", Behavior: "Budget", Member: "budget", Fields: []rules.OwnedField{}, Operations: []rules.Operation{},
				Tables: []rules.SubTable{{
					Name: "meters", Table: "account_budget_meters", Row: "account_id",
					Key: rules.OwnedField{Name: "name", Column: rules.Column{Field: "name", Column: "name", Type: "string"}},
					Fields: []rules.OwnedField{
						{Name: "used", Column: rules.Column{Field: "used", Column: "used", Type: "Generic.Int64"}},
						{Name: "resetAt", Column: rules.Column{Field: "resetAt", Column: "reset_at", Type: "Temporal.DateTime", Convert: rules.ConvertEpochMillis}},
					},
				}},
			},
		},
		Spec: rules.TypeSpec{Name: "Account"},
	}}}
}

// createAccounts writes Account's table and its meters' sub-table as sqlgen
// writes them, with @optimistic's trigger, and its five rows: a1 and a2 of
// owner A at anthropic, a3 of owner A at openai with no rank, a4 of owner B,
// and a5 of owner A soft-deleted; a1's meters questions and tokens.
func createAccounts(t *testing.T, db *rulestest.DB) {
	t.Helper()
	types := db.ColumnTypes()
	key := "TEXT"
	if db.Dialect == rules.DialectPostgres {
		key = "UUID"
	}
	db.Exec(t, fmt.Sprintf(`CREATE TABLE "account" (id %s PRIMARY KEY, owner %s, vendor %s, rank %s, pool_availability %s, deleted_at %s, _version %s)`,
		key, key, types.Text, types.Integer, types.Text, types.Timestamp, types.Version))
	for _, ddl := range db.BumpVersion("account") {
		db.Exec(t, ddl)
	}
	db.Exec(t, fmt.Sprintf(`CREATE TABLE "account_budget_meters" (account_id %s NOT NULL REFERENCES "account" (id) ON DELETE CASCADE, name %s NOT NULL, used %s, reset_at %s, PRIMARY KEY (account_id, name))`,
		key, types.Text, types.Integer, types.Timestamp))
	insert := func(id, owner, vendor string, rank any, availability any, deleted bool) {
		var deletedAt any
		if deleted {
			deletedAt = db.Timestamp(time.UnixMilli(5000))
		}
		db.Exec(t, fmt.Sprintf(`INSERT INTO "account" (id, owner, vendor, rank, pool_availability, deleted_at) VALUES (%s, %s, %s, %s, %s, %s)`, db.P(1), db.P(2), db.P(3), db.P(4), db.P(5), db.P(6)),
			id, owner, vendor, rank, availability, deletedAt)
	}
	insert(account4, ownerB, "anthropic", 4, nil, false)
	insert(account2, ownerA, "anthropic", 2, nil, false)
	insert(account5, ownerA, "anthropic", 5, nil, true)
	insert(account1, ownerA, "anthropic", 1, "open", false)
	insert(account3, ownerA, "openai", nil, nil, false)
	meter := func(account, name string, used int64, resetAt any) {
		db.Exec(t, fmt.Sprintf(`INSERT INTO "account_budget_meters" (account_id, name, used, reset_at) VALUES (%s, %s, %s, %s)`, db.P(1), db.P(2), db.P(3), db.P(4)), account, name, used, resetAt)
	}
	meter(account1, "tokens", 100, db.Timestamp(time.UnixMilli(3600000)))
	meter(account1, "questions", 2, nil)
	meter(account5, "tokens", 7, nil)
}

// pick is the command a test runs Account's reads under: Pool's pick, an
// operation of the table as a whole.
func pick() rules.Command {
	return rules.Command{Caller: alice, Now: 7000, Request: "p1", Action: rules.Action{Kind: rules.ActionTableOperation, UseID: "Pool", Operation: "pick"}}
}

func TestTheCoreReadsATablesRows(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		createAccounts(t, db)
		layout := accountLayout()
		read := func(requests ...string) (*scripted, error) {
			core := script(t, `{"read":[`+strings.Join(requests, ",")+`]}`, changed(""))
			err := inTx(t, db, changeHost(core, layout), nil, func(host rules.Host, _ *rulestest.Tx) error {
				_, err := rules.Execute(context.Background(), host, "Account", pick(), nil)
				return err
			})
			return core, err
		}
		row := func(id, owner, vendor, rank, availability string) string {
			own := fmt.Sprintf(`"owner":%q,"vendor":%q`, wire(t, owner), vendor)
			if rank != "" {
				own += `,"rank":` + rank
			}
			owned := ""
			if availability != "" {
				owned = fmt.Sprintf(`,"owned":{"Pool":{"availability":%q}}`, availability)
			}
			return fmt.Sprintf(`{"key":%q,"row":{"own":{%s}%s,"version":1}`, wire(t, id), own, owned)
		}
		meters := func(rows string) string {
			return `,"tables":{"Budget":{"meters":[` + rows + `]}}}`
		}
		a1Meters := `{"key":"questions","values":{"used":2}},{"key":"tokens","values":{"used":100,"resetAt":3600000}}`

		// The first page of owner A's rows holds two, in key order, with
		// their meters, a row with none an empty list, and more follow; the
		// next, after the last key, holds the rest, a soft-deleted row left
		// out.
		first := fmt.Sprintf(`{"kind":"rows","type":"Account","equal":{"owner":%q},"tables":[{"useId":"Budget","table":"meters"}],"limit":2}`, wire(t, ownerA))
		next := fmt.Sprintf(`{"kind":"rows","type":"Account","equal":{"owner":%q},"tables":[{"useId":"Budget","table":"meters"}],"after":%q,"limit":2}`, wire(t, ownerA), wire(t, account2))
		// A UUID in its column's form matches as its wire form does, beside
		// a string field.
		vendor := fmt.Sprintf(`{"kind":"rows","type":"Account","equal":{"owner":%q,"vendor":"anthropic"},"limit":500}`, ownerA)
		// A null matches a field that holds no value.
		unranked := `{"kind":"rows","type":"Account","equal":{"rank":null},"limit":500}`
		// No equal reads every live row; a type the layout lacks has none,
		// and a value no UUID column can hold matches none.
		every := `{"kind":"rows","type":"Account","limit":500}`
		other := `{"kind":"rows","type":"Note","limit":500}`
		nobody := `{"kind":"rows","type":"Account","equal":{"owner":"nobody"},"limit":500}`
		core, err := read(first, next, vendor, unranked, every, other, nobody)
		if err != nil {
			t.Fatal(err)
		}
		wantJSON(t, "the answers", core.answers[1], `{"reads":[
			{"request":`+first+`,"answer":{"linked":{"rows":[`+row(account1, ownerA, "anthropic", "1", "open")+meters(a1Meters)+`,`+row(account2, ownerA, "anthropic", "2", "")+meters("")+`],"more":true}},"held":0},
			{"request":`+next+`,"answer":{"linked":{"rows":[`+row(account3, ownerA, "openai", "", "")+meters("")+`],"more":false}},"held":0},
			{"request":`+vendor+`,"answer":{"linked":{"rows":[`+row(account1, ownerA, "anthropic", "1", "open")+`},`+row(account2, ownerA, "anthropic", "2", "")+`}],"more":false}},"held":0},
			{"request":`+unranked+`,"answer":{"linked":{"rows":[`+row(account3, ownerA, "openai", "", "")+`}],"more":false}},"held":0},
			{"request":`+every+`,"answer":{"linked":{"rows":[`+row(account1, ownerA, "anthropic", "1", "open")+`},`+row(account2, ownerA, "anthropic", "2", "")+`},`+row(account3, ownerA, "openai", "", "")+`},`+row(account4, ownerB, "anthropic", "4", "")+`}],"more":false}},"held":0},
			{"request":`+other+`,"answer":{"linked":{"rows":[],"more":false}},"held":0},
			{"request":`+nobody+`,"answer":{"linked":{"rows":[],"more":false}},"held":0}]}`)

		// A field that is no own column of the type, and a use or a
		// sub-table the layout does not give it, are the adapter's own
		// failures.
		_, err = read(`{"kind":"rows","type":"Account","equal":{"score":1},"limit":500}`)
		wantRefusal(t, err, rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: "rules: Account has no own field score in the behaviors' layout"})
		_, err = read(`{"kind":"rows","type":"Account","tables":[{"useId":"Budget","table":"holds"}],"limit":500}`)
		wantRefusal(t, err, rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: "rules: Account's use Budget (Budget) has no sub-table holds in the behaviors' layout"})
		_, err = read(`{"kind":"rows","type":"Account","tables":[{"useId":"Lease","table":"holds"}],"limit":500}`)
		wantRefusal(t, err, rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: "rules: Account has no use Lease in the behaviors' layout"})

		// Under a lock, SQLite checks the page in the unit and retries when a
		// concurrent write inserts a new matching row before the apply.
		core = script(t, `{"lock":["Account/pool"]}`, `{"read":[`+every+`]}`, changed(""))
		err = inTx(t, db, changeHost(core, layout), nil, func(host rules.Host, _ *rulestest.Tx) error {
			_, err := rules.Execute(context.Background(), host, "Account", pick(), nil)
			return err
		})
		if err != nil {
			t.Errorf("a read of a table's rows under a lock: %v", err)
		}
		if db.Dialect == rules.DialectSQLite {
			const account5 = "00000000-0000-0000-0000-000000000005"
			retryCore := script(t,
				`{"lock":["Account/pool"]}`, `{"read":[`+every+`]}`, changed(""),
				`{"lock":["Account/pool"]}`, `{"read":[`+every+`]}`, changed(""),
			)
			var res *rules.Result
			err = inTx(t, db, changeHost(retryCore, layout), func(tx *rulestest.Tx, store rules.Store) rules.Store {
				wrapped, _ := record(store)
				wrapped.before = func(ctx context.Context, n int) error {
					if n > 0 {
						return nil
					}
					_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO "account" (id, owner, vendor, rank) VALUES (%s, %s, 'anthropic', 5)`, db.P(1), db.P(2)), account5, ownerA)
					return err
				}
				return wrapped
			}, func(host rules.Host, _ *rulestest.Tx) error {
				var err error
				res, err = rules.Execute(context.Background(), host, "Account", pick(), nil)
				return err
			})
			if err != nil {
				t.Fatalf("a read of a table's rows under a lock retrying on SQLite: %v", err)
			}
			if res.Attempts != 2 {
				t.Errorf("attempts = %d, want 2", res.Attempts)
			}

			// Each write another makes between the read and the apply runs
			// the command again: a row of the page written, on a column
			// the read does not filter by, which moves its version alone;
			// a row of the page deleted; and one that leaves the filter as
			// another enters it, the count as it was.
			owned := fmt.Sprintf(`{"kind":"rows","type":"Account","equal":{"owner":%q},"limit":500}`, wire(t, ownerA))
			for _, moved := range []struct {
				what, read string
				writes     []string
			}{
				{"a write of a row of the page", every, []string{`UPDATE "account" SET vendor = 'mistral' WHERE id = '` + account1 + `'`}},
				{"a delete of a row of the page", every, []string{`DELETE FROM "account" WHERE id = '` + account2 + `'`}},
				{"a row leaving the filter as another enters it", owned, []string{
					`UPDATE "account" SET owner = '` + ownerB + `' WHERE id = '` + account1 + `'`,
					`UPDATE "account" SET owner = '` + ownerA + `' WHERE id = '` + account4 + `'`,
				}},
			} {
				retryCore := script(t,
					`{"lock":["Account/pool"]}`, `{"read":[`+moved.read+`]}`, changed(""),
					`{"lock":["Account/pool"]}`, `{"read":[`+moved.read+`]}`, changed(""),
				)
				var res *rules.Result
				err = inTx(t, db, changeHost(retryCore, layout), func(tx *rulestest.Tx, store rules.Store) rules.Store {
					wrapped, _ := record(store)
					wrapped.before = func(ctx context.Context, n int) error {
						if n > 0 {
							return nil
						}
						for _, write := range moved.writes {
							if _, err := tx.Exec(ctx, write); err != nil {
								return err
							}
						}
						return nil
					}
					return wrapped
				}, func(host rules.Host, _ *rulestest.Tx) error {
					var err error
					res, err = rules.Execute(context.Background(), host, "Account", pick(), nil)
					return err
				})
				if err != nil {
					t.Fatalf("%s between the read and the apply: %v", moved.what, err)
				}
				if res.Attempts != 2 {
					t.Errorf("%s between the read and the apply: attempts = %d, want the command run again", moved.what, res.Attempts)
				}
			}

			// A table the layout holds read-only (D152) has no version
			// column: nothing in a row says it moved, so a page of its rows
			// read under a lock is refused, not checked by key alone. A
			// page of none is held whole by what matches.
			unversioned := *layout.Types["Account"]
			unversioned.Version, unversioned.Uses = "", nil
			readOnly := &rules.Layout{Types: map[string]*rules.Table{"Account": &unversioned}}
			run := func(read string) error {
				return inTx(t, db, changeHost(script(t, `{"lock":["Account/pool"]}`, `{"read":[`+read+`]}`, changed("")), readOnly), nil, func(host rules.Host, _ *rulestest.Tx) error {
					_, err := rules.Execute(context.Background(), host, "Account", pick(), nil)
					return err
				})
			}
			wantRefusal(t, run(every), rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: "rules: a read under a lock of rows of account, which has no version column, cannot be checked when the command writes: nothing in a row says it moved since (D103)"})
			if err := run(fmt.Sprintf(`{"kind":"rows","type":"Account","equal":{"owner":%q},"limit":500}`, "00000000-0000-0000-0000-0000000000ff")); err != nil {
				t.Errorf("a page of no rows of a table with no version column, read under a lock: %v", err)
			}
		}
	})
}

// A read across a table as the caller (ReadKindRowsAsCaller, #1260) answers
// the rows Host.ReadFilter keeps for the context's caller alone, kept before
// the page is cut, each with its sub-table rows, or the rows Host.RowsFilter
// keeps on a host that has one; a plain read on the same host answers every
// row, and so does either on a host with no filter, a job's. Under a lock on
// SQLite the page is checked among the caller's rows.
func TestAReadAcrossATableAsTheCallerReadsTheRowsTheReadFilterKeeps(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		createAccounts(t, db)
		layout := accountLayout()
		// The caller reads the accounts of rank 2 and up: a2 and a4.
		filter := func(_ context.Context, typeName string, args *[]any, offset int) ([]string, error) {
			if typeName != "Account" {
				t.Errorf("the filter of %s", typeName)
			}
			*args = append(*args, int64(2))
			return []string{`"account"."rank" >= ` + db.P(offset+1)}, nil
		}
		// A ReadFilter that keeps no row, which a read across the table does
		// not go by beside a RowsFilter.
		nobody := func(context.Context, string, *[]any, int) ([]string, error) {
			return []string{"1 = 0"}, nil
		}
		byRead := rules.Host{ReadFilter: filter}
		byRows := rules.Host{ReadFilter: nobody, RowsFilter: filter}
		execute := func(core *scripted, filters rules.Host, use func(tx *rulestest.Tx, store rules.Store) rules.Store) (*rules.Result, error) {
			var res *rules.Result
			host := changeHost(core, layout)
			host.ReadFilter, host.RowsFilter = filters.ReadFilter, filters.RowsFilter
			err := inTx(t, db, host, use, func(host rules.Host, _ *rulestest.Tx) error {
				var err error
				res, err = rules.Execute(context.Background(), host, "Account", pick(), nil)
				return err
			})
			return res, err
		}
		keys := func(filters rules.Host, request string) string {
			core := script(t, `{"read":[`+request+`]}`, changed(""))
			if _, err := execute(core, filters, nil); err != nil {
				t.Fatalf("%s: %v", request, err)
			}
			return pageKeys(t, core.answers[1])
		}
		a := func(accounts ...string) string {
			out := make([]string, 0, len(accounts))
			for _, account := range accounts {
				out = append(out, wire(t, account))
			}
			return strings.Join(out, " ")
		}
		for _, c := range []struct{ members, seen, every string }{
			{`"limit":500`, a(account2, account4), a(account1, account2, account3, account4)},
			// The page is cut among the caller's rows: a full one of two
			// holds both, and a page of one says another follows.
			{`"limit":2`, a(account2, account4), a(account1, account2) + " ..."},
			{`"limit":1`, a(account2) + " ...", a(account1) + " ..."},
			{fmt.Sprintf(`"equal":{"owner":%q},"limit":500`, wire(t, ownerA)), a(account2), a(account1, account2, account3)},
			{fmt.Sprintf(`"equal":{"vendor":"anthropic"},"tables":[{"useId":"Budget","table":"meters"}],"after":%q,"limit":500`, wire(t, account2)), a(account4), a(account4)},
			{`"equal":{"vendor":"openai"},"limit":500`, "", a(account3)},
		} {
			asCaller := `{"kind":"rowsAsCaller","type":"Account",` + c.members + `}`
			plain := `{"kind":"rows","type":"Account",` + c.members + `}`
			for _, got := range []struct{ what, keys, want string }{
				{"as the caller", keys(byRead, asCaller), c.seen},
				{"a plain read on the same host", keys(byRead, plain), c.every},
				{"as the caller on a host with a RowsFilter", keys(byRows, asCaller), c.seen},
				{"a plain read on a host with a RowsFilter", keys(byRows, plain), c.every},
				{"as the caller on a host with no filter", keys(rules.Host{}, asCaller), c.every},
			} {
				if got.keys != got.want {
					t.Errorf("%s of %s answers %q, want %q", got.what, c.members, got.keys, got.want)
				}
			}
		}
		if got := keys(byRead, `{"kind":"rowsAsCaller","type":"Note","limit":500}`); got != "" {
			t.Errorf("a type the layout lacks answers %q", got)
		}

		// A linked read and a row read as the caller go by the ReadFilter.
		linked := fmt.Sprintf(`{"kind":"linked","type":"Account","field":"owner","key":%q,"limit":500,"asCaller":true}`, wire(t, ownerA))
		if got, want := keys(byRead, linked), a(account2); got != want {
			t.Errorf("a linked read as the caller answers %q, want %q", got, want)
		}
		if got := keys(byRows, linked); got != "" {
			t.Errorf("a linked read as the caller on a host with a RowsFilter answers %q, want the ReadFilter's none", got)
		}

		if db.Dialect != rules.DialectSQLite {
			return
		}
		// A row inserted between the read and the apply that the caller
		// does not see leaves the command as it ran; one it sees runs it
		// again.
		read := `{"read":[{"kind":"rowsAsCaller","type":"Account","limit":500}]}`
		for _, c := range []struct {
			what           string
			filters        rules.Host
			rank, attempts int
		}{
			{"a ReadFilter", byRead, 1, 1},
			{"a ReadFilter", byRead, 9, 2},
			{"a RowsFilter", byRows, 1, 1},
			{"a RowsFilter", byRows, 9, 2},
		} {
			steps := []string{`{"lock":["Account/pool"]}`, read, changed("")}
			core := script(t, append(steps, steps...)...)
			res, err := execute(core, c.filters, func(tx *rulestest.Tx, store rules.Store) rules.Store {
				wrapped, _ := record(store)
				wrapped.before = func(ctx context.Context, n int) error {
					if n > 0 {
						return nil
					}
					_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO "account" (id, owner, vendor, rank) VALUES (%s, %s, 'anthropic', %s)`, db.P(1), db.P(2), db.P(3)), fmt.Sprintf("00000000-0000-4000-8000-0000000000f%d", c.rank), ownerA, c.rank)
					return err
				}
				return wrapped
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.Attempts != c.attempts {
				t.Errorf("with %s, a row of rank %d inserted under the read: attempts = %d, want %d", c.what, c.rank, res.Attempts, c.attempts)
			}
			if err := inTx(t, db, changeHost(core, layout), nil, func(_ rules.Host, tx *rulestest.Tx) error {
				_, err := tx.Exec(context.Background(), `DELETE FROM "account" WHERE id LIKE '%-0000000000f_'`)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// pageKeys are the keys of the one page a command's answers hold, in their
// order, with an ellipsis when more rows follow.
func pageKeys(t *testing.T, answers rules.Answers) string {
	t.Helper()
	if len(answers.Reads) != 1 || answers.Reads[0].Answer.Linked == nil {
		t.Fatalf("the answers hold no page: %+v", answers)
	}
	page := answers.Reads[0].Answer.Linked
	var keys []string
	for _, row := range page.Rows {
		keys = append(keys, row.Key)
	}
	if page.More {
		keys = append(keys, "...")
	}
	return strings.Join(keys, " ")
}

func TestATableOperationRunsWithNoRow(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		createAccounts(t, db)
		layout := accountLayout()
		ctx := context.Background()
		availability := func(id string) (string, int64) {
			rows := db.Rows(t, fmt.Sprintf(`SELECT pool_availability, _version FROM "account" WHERE id = %s`, db.P(1)), id)
			var version int64
			switch v := rows[0][1].(type) {
			case int64:
				version = v
			case int32:
				version = int64(v)
			}
			text, _ := rows[0][0].(string)
			return text, version
		}

		// A read-only one: the command names no key and presents no
		// preconditions, its params {} for none, and its unit is empty.
		core := script(t, changed(`{"result":{"member":null,"until":9000}}`))
		var rec *recorded
		var result json.RawMessage
		err := inTx(t, db, changeHost(core, layout), func(_ *rulestest.Tx, store rules.Store) rules.Store {
			wrapped, r := record(store)
			rec = r
			return wrapped
		}, func(host rules.Host, _ *rulestest.Tx) error {
			var err error
			result, err = rules.RunTableOperation(ctx, host, "Account", "Pool", "pick", nil, alice, nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		wantJSON(t, "pick's result", result, `{"member":null,"until":9000}`)
		wantJSON(t, "the command", core.commands[0], `{"caller":{"subject":"alice"},"now":7000,"action":{"kind":"tableOperation","useId":"Pool","operation":"pick","params":{}},"request":"c1"}`)
		if len(rec.applied) != 1 || len(rec.applied[0]) != 0 {
			t.Errorf("a read-only table operation applied %v, want one empty unit", rec.applied)
		}

		// A writing one: each row its calls wrote is held to its version,
		// and the result is the command's, with no key of its own.
		write := changed(fmt.Sprintf(`{"rows":[{"kind":"update","type":"Account","key":%q,"expectedVersion":1,"owned":{"Pool":{"availability":"out"}}}],"result":{"expired":1}}`, wire(t, account2)))
		core = script(t, write)
		var applied *rules.Result
		err = inTx(t, db, changeHost(core, layout), nil, func(host rules.Host, _ *rulestest.Tx) error {
			var err error
			applied, err = rules.Execute(ctx, host, "Account", rules.Command{Caller: alice, Now: 7000, Action: rules.Action{Kind: rules.ActionTableOperation, UseID: "Pool", Operation: "sweep", Params: json.RawMessage(`{"holder":"w"}`)}}, nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		wantJSON(t, "the result", applied.Result, `{"expired":1}`)
		if applied.Key != "" || applied.Attempts != 1 {
			t.Errorf("the table operation's key is %q after %d attempts, want none after one", applied.Key, applied.Attempts)
		}
		if got, version := availability(account2); got != "out" || version != 2 {
			t.Errorf("a2 is %q at version %d, want out at 2", got, version)
		}

		// The same write now finds a2 moved past the version it holds: the
		// command runs again from fresh state until it is refused as busy,
		// nothing of it written.
		core = script(t, write)
		err = inTx(t, db, changeHost(core, layout), nil, func(host rules.Host, _ *rulestest.Tx) error {
			_, err := rules.RunTableOperation(ctx, host, "Account", "Pool", "sweep", map[string]any{"holder": "w"}, alice, nil)
			return err
		})
		wantRefusal(t, err, rules.Refusal{Code: rules.CodeBusy, Status: 503, Class: "EngineError", Message: "sweep of Account: the row kept moving while the command ran; it ran 8 times and nothing was written, so it may be tried again"})
		if got, version := availability(account2); got != "out" || version != 2 {
			t.Errorf("a2 is %q at version %d after the busy command, want out at 2", got, version)
		}
		if len(core.commands) != rules.MaxAttempts {
			t.Errorf("the core ran %d times, want %d", len(core.commands), rules.MaxAttempts)
		}
	})
}
