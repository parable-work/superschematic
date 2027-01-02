package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Both the record codec and the queue codec see JSON produced by a
// generated type. Only table timestamp columns truncate to milliseconds.
func TestRowAndQueueBinding(t *testing.T) {
	const timestamp = "2026-07-01T17:23:45.987654321+05:30"
	const precise = "2026-07-01T11:53:45.987654321Z"
	for _, tt := range []struct {
		name   string
		column Column
		raw    string
		want   any
	}{
		{"uuid", Column{UUID: true}, `"1"`, "00000000-0000-0000-0000-000000000001"},
		{"timestamp", Column{Timestamp: true}, `"` + timestamp + `"`, "2026-07-01T11:53:45.987Z"},
		{"timestamps", Column{Timestamp: true, List: true}, `["` + timestamp + `"]`, `["` + precise + `"]`},
		{"bool", Column{Boolean: true}, "false", int64(0)},
		{"bools", Column{Boolean: true, List: true}, "[true,false]", "[true,false]"},
		{"decimal", Column{Numeric: true}, "1.50", "1.5"},
		{"decimals", Column{Numeric: true, List: true}, `[2.500,"-1.50"]`, `["2.5","-1.5"]`},
		{"int64", Column{}, "9223372036854775807", int64(math.MaxInt64)},
		{"json", Column{JSON: true}, `{ "n" : 9007199254740993 }`, `{"n":9007199254740993}`},
		{"interval", Column{Interval: true}, `"-0.00025s"`, "-250us"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			row, err := CellOf(json.RawMessage(tt.raw), &tt.column)
			if err != nil || !reflect.DeepEqual(row, tt.want) {
				t.Fatalf("row: %v (%T), %v; want %v", row, row, err, tt.want)
			}
			fields, err := queueMembers(json.RawMessage(`{"v":` + tt.raw + "}"))
			if err != nil {
				t.Fatal(err)
			}
			want := tt.want
			if tt.column.Timestamp && !tt.column.List {
				want = precise
			}
			got, err := (&Queue{}).queueValue(fields["v"], tt.column)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("queue: %v (%T), %v; want %v", got, got, err, want)
			}
		})
	}
}

func TestDurationText(t *testing.T) {
	for _, tt := range []struct {
		duration time.Duration
		want     string
	}{
		{0, "0s"},
		{-time.Microsecond, "-1us"},
		{time.Millisecond + 1, "1000001ns"},
		{500 * time.Millisecond, "500ms"},
		{time.Minute + time.Second + 1, "1m1.000000001s"},
		{-90 * time.Minute, "-1h30m0s"},
		{math.MinInt64, "-2562047h47m16.854775808s"},
		{math.MaxInt64, "2562047h47m16.854775807s"},
	} {
		if got := DurationText(tt.duration); got != tt.want {
			t.Errorf("duration %d: %q, want %q", tt.duration, got, tt.want)
		}
	}
}

func TestRowAndQueueDecoding(t *testing.T) {
	list := Column{Member: "rates", Numeric: true, List: true}
	const raw = `[9007199254740993,null,"1.50"]`
	row, err := MemberOf([]byte(raw), &list)
	if err != nil || string(row) != raw {
		t.Fatalf("row list: %s, %v", row, err)
	}
	q := Queue{Fields: []Column{list, {Member: "done", Boolean: true}, {Member: "optional"}}}
	got, err := q.messageOf("id", []any{[]byte(raw), int64(1), nil})
	if err != nil || string(got) != `{"done":true,"rates":["9007199254740993",null,"1.5"]}` {
		t.Fatalf("message: %s, %v", got, err)
	}
	if _, err = q.messageOf("id", []any{`[123,"invalid"]`, nil, nil}); err == nil || !strings.HasPrefix(err.Error(), "message id field rates: element 1: ") {
		t.Fatalf("invalid decimal list: %v", err)
	}
	column := Column{JSON: true, JSONNull: true}
	if got, err := CellOf(nil, &column); err != nil || got != "null" {
		t.Fatalf("JSON null: %v, %v", got, err)
	}
	if got, err := MemberOf(nil, &column); err != nil || got != nil {
		t.Fatalf("SQL NULL: %v, %v", got, err)
	}
	if got, err := MemberOf("null", &column); err != nil || string(got) != "null" {
		t.Fatalf("JSON null: %s, %v", got, err)
	}
	column = Column{Binary: true}
	blob, err := CellOf(json.RawMessage(`"AAEC/w=="`), &column)
	if err != nil || !reflect.DeepEqual(blob, []byte{0, 1, 2, 255}) {
		t.Fatalf("blob: %v, %v", blob, err)
	}
	if got, err := MemberOf(blob, &column); err != nil || string(got) != `"AAEC/w=="` {
		t.Fatalf("blob member: %s, %v", got, err)
	}
}

func TestQueueAndRowErrors(t *testing.T) {
	column := Column{Timestamp: true}
	_, rowErr := CellOf(json.RawMessage(`"bad"`), &column)
	_, queueErr := (&Queue{}).queueValue("bad", column)
	if rowErr == nil || queueErr == nil || rowErr.Error() != `"bad" is no timestamp: `+queueErr.Error() {
		t.Fatalf("timestamp errors: row %v, queue %v", rowErr, queueErr)
	}
	if _, err := (&Queue{}).queueValue("true", Column{Boolean: true}); err == nil || err.Error() != "true is no boolean" {
		t.Fatalf("invalid boolean: %v", err)
	}
	rejected := errors.New("unsupported document")
	column = Column{JSON: true, Document: func(raw []byte) error {
		if string(raw) != `{"kind":"unknown"}` {
			t.Fatalf("document: %s", raw)
		}
		return rejected
	}}
	if _, err := CellOf(json.RawMessage(`{ "kind": "unknown" }`), &column); !errors.Is(err, rejected) {
		t.Fatalf("document refusal: %v", err)
	}
}

type captureQueue struct {
	query  string
	values []any
}

func (c *captureQueue) ExecContext(_ context.Context, query string, values ...any) (sql.Result, error) {
	c.query, c.values = query, values
	return nil, nil
}

func TestQueueScopeAndDefaults(t *testing.T) {
	ctx := context.Background()
	tx := &captureQueue{}
	denied := errors.New("missing tenant")
	q := Queue{
		Name: "events",
		Fields: []Column{
			{Member: "at", Quoted: `"at"`, Timestamp: true, ZeroUnset: true},
			{Member: "status", Quoted: `"status"`, EnumDefault: "pending"},
			{Member: "metadata", Quoted: `"metadata"`, JSON: true, Empty: "{}"},
		},
		Statements: QueueStatements{Insert: "INSERT INTO events", DueIn: "due(?1)", Conflict: "ON CONFLICT DO NOTHING"},
		Tenant:     func(context.Context) (string, error) { return "", denied },
	}
	msg := json.RawMessage(`{"at":"0001-01-01T00:00:00Z","status":""}`)
	if err := q.Insert(ctx, tx, msg, time.Second); !errors.Is(err, denied) || tx.query != "" {
		t.Fatalf("refused queue: query %q, error %v", tx.query, err)
	}
	q.Tenant = func(context.Context) (string, error) { return "tenant", nil }
	q.Traceparent = func(context.Context) string { return "trace" }
	if err := q.Insert(ctx, tx, msg, 1500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	const want = `INSERT INTO events (due_at, "tenant_id", "status", "metadata", traceparent) VALUES (due(?1), ?2, ?3, ?4, ?5) ON CONFLICT DO NOTHING`
	if tx.query != want || !reflect.DeepEqual(tx.values, []any{1.5, "tenant", "pending", "{}", "trace"}) {
		t.Fatalf("queue insert: %q %v", tx.query, tx.values)
	}
}

func TestQueueConfiguredScalars(t *testing.T) {
	q := Queue{
		UUIDText:    func(s string) (string, error) { return "uuid-" + s, nil },
		DecimalText: func(s string) (string, error) { return "decimal-" + s, nil },
		Fields:      []Column{{Member: "values", Numeric: true, List: true}},
	}
	if got, err := q.queueValue("token", Column{UUID: true}); err != nil || got != "uuid-token" {
		t.Fatalf("custom UUID: %v, %v", got, err)
	}
	if got, err := q.queueValue("10", Column{Numeric: true}); err != nil || got != "decimal-10" {
		t.Fatalf("custom decimal: %v, %v", got, err)
	}
	if got, err := q.messageOf("id", []any{`[1,"2"]`}); err != nil || string(got) != `{"values":["decimal-1","decimal-2"]}` {
		t.Fatalf("custom decimal list: %s, %v", got, err)
	}
}
