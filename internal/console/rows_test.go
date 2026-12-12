package console_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// The read documents the console writes for shop-db's tables and queue,
// in each dialect, checked in as goldens beside the create.sql of the
// shop's model they run on: the migration runner's tests run them
// (runtime/migrate/go/cmd/superschematic-migrate, TestReadConsoleDocuments),
// as they run internal/queueops's.

// shopTable is the table of shop-db named name, described with the model
// of dialect.
func shopTable(t *testing.T, dialect sqlmigrate.Dialect, name string) console.Table {
	t.Helper()
	env, err := console.Describe(shopEnvironment(t), shopServices(t, dialect))
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range env.Databases[0].Services[0].Tables {
		if table.Name == name {
			return table
		}
	}
	t.Fatalf("shop-db has no table %s", name)
	return console.Table{}
}

// readPages are the reads whose documents the goldens hold, by file.
var readPages = map[string]struct {
	table string
	page  url.Values
}{
	// The orders over 10 with a note, the largest first, the second page
	// of one.
	"order-rows": {"order", url.Values{"filter": {"total:gt:10", "note:isNull:false"}, "order": {"total"}, "desc": {"true"}, "limit": {"1"}, "offset": {"1"}}},
	// The orders whose status is one of two and that are paid.
	"order-in": {"order", url.Values{"filter": {"status:in:placed,shipped", "paid:eq:true", "status:ilike:%p%"}}},
	// The history of the orders, whose row image leaves the masked keys out.
	"order-history": {"order_history", url.Values{}},
}

// TestReadDocuments writes the read documents of the goldens and the
// create.sql of the shop's model they run on, in each dialect.
func TestReadDocuments(t *testing.T) {
	for _, dialect := range []sqlmigrate.Dialect{sqlmigrate.Postgres, sqlmigrate.SQLite} {
		dir := filepath.Join("testdata", "golden", string(dialect))
		create, err := sqlmigrate.CreateSQL(shopServices(t, dialect)["shop-db"].Model)
		if err != nil {
			t.Fatal(err)
		}
		goldentest.File(t, filepath.Join(dir, "create.sql"), []byte(create))
		for name, read := range readPages {
			page, err := console.ParsePage(read.page)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := console.TableReadDocument("shop-db", string(dialect), shopTable(t, dialect, read.table), page)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			goldentest.File(t, filepath.Join(dir, name+".json"), doc)
		}
		counts, err := console.QueueCountsDocument("shop-db", string(dialect), "order_placed_queue")
		if err != nil {
			t.Fatal(err)
		}
		goldentest.File(t, filepath.Join(dir, "queue-counts.json"), counts)
		queue := console.Queue{Service: "shop-db", Queue: "OrderPlaced", Database: "shop-db", Table: "order_placed_queue"}
		dead, err := console.MessagesDocument(queue, string(dialect), shopTable(t, dialect, "order_placed_queue"), "dead", console.Page{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		goldentest.File(t, filepath.Join(dir, "queue-dead.json"), dead)
	}
}

// TestReadDocumentMasks reads no masked column's value: the statement
// reads whether it holds one, and a history's row image without its key.
func TestReadDocumentMasks(t *testing.T) {
	for _, dialect := range []sqlmigrate.Dialect{sqlmigrate.Postgres, sqlmigrate.SQLite} {
		doc, err := console.TableReadDocument("shop-db", string(dialect), shopTable(t, dialect, "order"), console.Page{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`(t.\"card_number\" IS NOT NULL)`, `(t.\"note\" IS NOT NULL)`} {
			if !strings.Contains(string(doc), want) {
				t.Errorf("%s: the read does not mask with %s:\n%s", dialect, want, doc)
			}
		}
		history, err := console.TableReadDocument("shop-db", string(dialect), shopTable(t, dialect, "order_history"), console.Page{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		want := `(t.\"data\"::jsonb - 'card_number' - 'note')`
		if dialect == sqlmigrate.SQLite {
			want = `json_remove(t.\"data\", '$.\"card_number\"', '$.\"note\"')`
		}
		if !strings.Contains(string(history), want) {
			t.Errorf("%s: the history's read does not leave out the masked keys with %s:\n%s", dialect, want, history)
		}
	}
}

// TestReadRefuses refuses a read the table's description does not offer:
// a column it lacks, a filter the column does not take, a masked column's
// value, an order by a column that is not sortable, and a page out of
// range.
func TestReadRefuses(t *testing.T) {
	order := shopTable(t, sqlmigrate.Postgres, "order")
	for query, want := range map[string]string{
		"filter=colour:eq:red":           "table order has no column colour",
		"filter=card_number:eq:4111":     "column order.card_number is not filtered by eq (its filters: none)",
		"filter=note:eq:hello":           "column order.note is not filtered by eq (its filters: isNull)",
		"filter=status:gt:a":             "column order.status is not filtered by gt",
		"filter=note:isNull:maybe":       `filter note:isNull takes true or false; got "maybe"`,
		"order=card_number":              "table order is not ordered by card_number",
		"filter=total":                   `filter "total": want <column>:<op>:<value>`,
		"limit=0":                        `limit "0": want 1 to 500`,
		"limit=501":                      `limit "501": want 1 to 500`,
		"offset=-1":                      `offset "-1": want 0 or more`,
		"desc=yes":                       `desc "yes": want true or false`,
		"filter=status:in:" + manyValues: "filter status:in takes up to 100 values; got 101",
	} {
		values, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		page, err := console.ParsePage(values)
		if err == nil {
			_, err = console.TableReadDocument("shop-db", "postgres", order, page)
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v; want %q", query, err, want)
		}
	}
	if _, err := console.TableReadDocument("shop-db", "mysql", order, console.Page{Limit: 1}); err == nil || !strings.Contains(err.Error(), "not on mysql") {
		t.Errorf("another dialect: %v", err)
	}
	if _, err := console.MessagesDocument(console.Queue{Service: "shop-db"}, "postgres", order, "lost", console.Page{Limit: 1}); err == nil || !strings.Contains(err.Error(), `state "lost": want one of ready, claimed, done, dead`) {
		t.Errorf("another state: %v", err)
	}
}

// compact is a JSON value without white space.
func compact(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

var manyValues = strings.TrimSuffix(strings.Repeat("a,", 101), ",")

// fakeReader is a Live whose reads answer out, or fail with err, and
// record each document.
type fakeReader struct {
	fakeLive
	out  string
	err  error
	docs []string
}

func (f *fakeReader) Read(_ context.Context, service string, document []byte) ([]byte, error) {
	f.docs = append(f.docs, service+" "+string(document))
	return []byte(f.out), f.err
}

// TestRowsHandler answers a page of a table's rows as the runner read
// them, each a row of values in the table's columns' order, a masked
// column's marked masked when it holds a value and null when not; it
// refuses a read the table does not offer before the runner runs, and says
// when the runner fails or prints what the console does not read.
func TestRowsHandler(t *testing.T) {
	env := describeShop(t)
	path := "/api/databases/shop-db/services/shop-db/tables/order/rows?filter=total:gt:10&order=total"
	// id, total, status, paid, card_number, note, _version.
	live := &fakeReader{out: `{"version":1,"service":"shop-db","rows":[` +
		`[["0b8f7d3c-1d2e-4f50-8a61-7b2c3d4e5f60",12.5,"placed",true,true,false,"1"]],` +
		`[["1b8f7d3c-1d2e-4f50-8a61-7b2c3d4e5f60",40,"shipped",null,true,true,"3"]]],"total":7}`}
	code, body := get(t, console.Handler(env, live), http.MethodGet, "127.0.0.1", path)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var rows console.Rows
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		t.Fatal(err)
	}
	if rows.Table != "order" || rows.Total != 7 || rows.Limit != console.DefaultLimit || rows.Order != "total" ||
		strings.Join(rows.Columns, ",") != "id,total,status,paid,card_number,note,_version" || len(rows.Rows) != 2 ||
		len(rows.Filter) != 1 || rows.Filter[0] != (console.Filter{Column: "total", Op: "gt", Value: "10"}) {
		t.Fatalf("%s", body)
	}
	if got := compact(t, rows.Rows[0][4]) + " " + compact(t, rows.Rows[0][5]); got != `{"masked":true} null` {
		t.Errorf("the first row's masked columns are %s", got)
	}
	if got := compact(t, rows.Rows[1][4]) + " " + compact(t, rows.Rows[1][5]); got != `{"masked":true} {"masked":true}` {
		t.Errorf("the second row's masked columns are %s", got)
	}
	if len(live.docs) != 1 || !strings.HasPrefix(live.docs[0], `shop-db {"version":1,"service":"shop-db","rows":"SELECT `) || !strings.Contains(live.docs[0], `"args":["10"]`) {
		t.Errorf("the reader read %q", live.docs)
	}

	for _, c := range []struct {
		name string
		live console.Live
		path string
		code int
		want string
	}{
		{"a filter the column lacks", live, "/api/databases/shop-db/services/shop-db/tables/order/rows?filter=card_number:eq:4111", http.StatusBadRequest, "is not filtered by eq"},
		{"no reader", &fakeLive{}, path, http.StatusServiceUnavailable, "this console reads no running database's rows"},
		{"the runner fails", &fakeReader{err: fmt.Errorf("local: the database of shop-db does not answer")}, path, http.StatusBadGateway, "does not answer"},
		{"an older runner", &fakeReader{out: `{"version":2,"service":"shop-db","rows":[],"total":0}`}, path, http.StatusBadGateway, "is version 2; this console reads version 1"},
		{"another service", &fakeReader{out: `{"version":1,"service":"other-db","rows":[],"total":0}`}, path, http.StatusBadGateway, "is of other-db, not of shop-db"},
		{"no count", &fakeReader{out: `{"version":1,"service":"shop-db","rows":[]}`}, path, http.StatusBadGateway, "did not count the rows"},
		{"a short row", &fakeReader{out: `{"version":1,"service":"shop-db","rows":[[[1]]],"total":1}`}, path, http.StatusBadGateway, "row 1 of order has 1 values; the table has 7 columns"},
	} {
		code, body := get(t, console.Handler(env, c.live), http.MethodGet, "127.0.0.1", c.path)
		if code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s; want %d %q", c.name, code, body, c.code, c.want)
		}
	}
	if len(live.docs) != 1 {
		t.Errorf("a refused read ran: %q", live.docs[1:])
	}
}

// TestQueueReads answers how many messages of a queue are in each state,
// and a page of its messages in one, the oldest enqueued first.
func TestQueueReads(t *testing.T) {
	env := describeShop(t)
	live := &fakeReader{out: `{"version":1,"service":"shop-db","rows":[[[3,1,10,2]]]}`}
	h := console.Handler(env, live)
	code, body := get(t, h, http.MethodGet, "127.0.0.1", "/api/queues/shop-db/OrderPlaced")
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var counts console.QueueCounts
	if err := json.Unmarshal([]byte(body), &counts); err != nil {
		t.Fatal(err)
	}
	if counts.Table != "order_placed_queue" || counts.Workers[0] != "shop-orders-fulfil-orders" ||
		fmt.Sprint(counts.Counts) != "map[claimed:1 dead:2 done:10 ready:3]" {
		t.Errorf("%s", body)
	}

	live.out = `{"version":1,"service":"shop-db","rows":[],"total":0}`
	code, body = get(t, h, http.MethodGet, "127.0.0.1", "/api/queues/shop-db/OrderPlaced/messages?state=dead")
	if code != http.StatusOK || !strings.Contains(body, `"order": "created_at"`) {
		t.Fatalf("%d %s", code, body)
	}
	if doc := live.docs[len(live.docs)-1]; !strings.Contains(doc, `t.\"state\" = 'dead'`) || !strings.Contains(doc, `ORDER BY t.\"created_at\" ASC, t.\"id\" ASC`) {
		t.Errorf("the dead messages' read: %s", doc)
	}
	if code, body := get(t, h, http.MethodGet, "127.0.0.1", "/api/queues/shop-db/OrderPlaced/messages?state=lost"); code != http.StatusBadRequest {
		t.Errorf("another state: %d %s", code, body)
	}
	live.out = `{"version":1,"service":"shop-db","rows":[[[1,2]]]}`
	if code, body := get(t, h, http.MethodGet, "127.0.0.1", "/api/queues/shop-db/OrderPlaced"); code != http.StatusBadGateway || !strings.Contains(body, "the counts [[1,2]]") {
		t.Errorf("counts the console does not read: %d %s", code, body)
	}
}

// post sends a write to h with the console's header, unless headers says
// otherwise, and returns the answer's code and body.
func post(t *testing.T, h http.Handler, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Host = "127.0.0.1:7400"
	req.Header.Set(console.WriteHeader, console.WriteHeaderValue)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}
