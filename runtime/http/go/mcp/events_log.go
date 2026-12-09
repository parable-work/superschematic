package mcp

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/internal/sqldialect"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// The append to the @mcpEvents("log") table, which SQLEventStore.Publish
// and the bridge of database events (EventBridge) both make (#1106): in a
// transaction, on Postgres under a transaction-scoped advisory lock, so
// occurrences commit in seq order, each under the next seq, with a NOTIFY
// on EventsNotifyChannel whose payload is the seq's text. An occurrence
// whose event id the log already holds under its name is not appended
// again, so a write that runs twice makes one occurrence.

// eventLog is the log table and what keeps it short: each event's
// retention, by name, and the cap on the occurrences it keeps.
type eventLog struct {
	table       sqlTable
	order       []string
	retention   map[string]time.Duration
	maxRetained int
}

// logEntry is an occurrence to append.
type logEntry struct {
	name                     string
	eventID                  string
	subjectTable, subjectKey string
	data                     any
	at                       time.Time
}

// logRunner runs the statements of an append, written with ?
// placeholders, in a transaction it holds: a database/sql transaction's,
// or a notifications.Host's.
type logRunner interface {
	dialectOf() Dialect
	exec(ctx context.Context, query string, args ...any) (int64, error)
	// rows are the statement's rows, each by the name its column was
	// read as.
	rows(ctx context.Context, query string, args ...any) ([]map[string]any, error)
}

// value is the column v of the statement's first row; false for no row.
func value(ctx context.Context, r logRunner, query string, args ...any) (any, bool, error) {
	rows, err := r.rows(ctx, query, args...)
	if err != nil || len(rows) == 0 {
		return nil, false, err
	}
	return rows[0]["v"], true, nil
}

// lock takes the log's advisory lock for the transaction, on Postgres;
// SQLite's transaction holds the database.
func (l eventLog) lock(ctx context.Context, r logRunner) error {
	if r.dialectOf() != Postgres {
		return nil
	}
	if _, err := r.exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", EventsNotifyChannel+":"+l.table.name); err != nil {
		return fmt.Errorf("mcp: lock the event log: %w", err)
	}
	return nil
}

// append writes e under the next seq, keeps the log to its retention and
// notifies, under the lock the caller took: the seq, and whether it
// appended, false when the log holds e's event id under its name.
func (l eventLog) append(ctx context.Context, r logRunner, now time.Time, e logEntry) (int64, bool, error) {
	d, t := r.dialectOf(), l.table
	eventID := EventRowID(e.eventID)
	if e.eventID != "" {
		seq, found, err := value(ctx, r, "SELECT "+t.c("seq")+" AS v FROM "+t.name+" WHERE "+t.c("eventId")+" = ? AND "+t.c("name")+" = ?", eventID, e.name)
		if err != nil {
			return 0, false, fmt.Errorf("mcp: read the event log: %w", err)
		}
		if found {
			return int64Of(seq), false, nil
		}
	}
	seq, _, err := value(ctx, r, "INSERT INTO "+t.name+" ("+t.c("id")+", "+t.c("seq")+", "+t.c("eventId")+", "+t.c("name")+", "+t.c("subjectTable")+", "+t.c("subjectKey")+", "+t.c("payloadJson")+", "+t.c("createdAt")+") SELECT "+castIn(d, "?", "UUID")+", COALESCE(MAX("+t.c("seq")+"), 0) + 1, "+castIn(d, "?", "UUID")+", "+castIn(d, "?", "TEXT")+", "+castIn(d, "?", "TEXT")+", "+castIn(d, "?", "TEXT")+", "+castIn(d, "?", "JSONB")+", "+castIn(d, "?", "TIMESTAMPTZ")+" FROM "+t.name+" RETURNING "+t.c("seq")+" AS v",
		newRowID(), eventID, e.name, e.subjectTable, e.subjectKey, jsonArg(e.data), atIn(d, e.at))
	if err != nil {
		return 0, false, fmt.Errorf("mcp: append to the event log: %w", err)
	}
	n := int64Of(seq)
	if err := l.retain(ctx, r, now, n); err != nil {
		return 0, false, err
	}
	if d == Postgres {
		if _, err := r.exec(ctx, "SELECT pg_notify(?, ?)", EventsNotifyChannel, strconv.FormatInt(n, 10)); err != nil {
			return 0, false, err
		}
	}
	return n, true, nil
}

// retain deletes the occurrences past their event's retention and past
// maxRetained, keeping last, the seq just appended, always.
func (l eventLog) retain(ctx context.Context, r logRunner, now time.Time, last int64) error {
	t, d := l.table, r.dialectOf()
	for _, name := range l.order {
		keep := l.retention[name]
		if keep <= 0 {
			keep = DefaultEventRetention
		}
		if _, err := r.exec(ctx, "DELETE FROM "+t.name+" WHERE "+t.c("name")+" = ? AND "+t.c("createdAt")+" < ? AND "+t.c("seq")+" < ?", name, atIn(d, now.Add(-keep)), last); err != nil {
			return fmt.Errorf("mcp: retain the event log: %w", err)
		}
	}
	if l.maxRetained > 0 {
		if _, err := r.exec(ctx, "DELETE FROM "+t.name+" WHERE "+t.c("seq")+" <= ?", last-int64(l.maxRetained)); err != nil {
			return fmt.Errorf("mcp: retain the event log: %w", err)
		}
	}
	return nil
}

// txRunner is a logRunner over a database/sql transaction.
type txRunner struct {
	s  sqlStore
	tx *sql.Tx
}

func (r txRunner) dialectOf() Dialect { return r.s.dialect }

func (r txRunner) exec(ctx context.Context, query string, args ...any) (int64, error) {
	return r.s.exec(ctx, r.tx, query, args...)
}

func (r txRunner) rows(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	rows, err := r.s.query(ctx, r.tx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		cells := make([]any, len(columns))
		ptrs := make([]any, len(columns))
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(columns))
		for i, column := range columns {
			row[column] = cells[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// hostRunner is a logRunner over a notifications.Host, in its
// transaction: the notifier's, which the bridge writes in.
type hostRunner struct {
	h notifications.Host
}

func (r hostRunner) dialectOf() Dialect {
	if notifications.OnSQLite(r.h) {
		return SQLite
	}
	return Postgres
}

func (r hostRunner) bind(query string) string {
	if r.dialectOf() == Postgres {
		return sqldialect.NumberPlaceholders(query)
	}
	return query
}

func (r hostRunner) exec(ctx context.Context, query string, args ...any) (int64, error) {
	return r.h.Exec(ctx, r.bind(query), args...)
}

func (r hostRunner) rows(ctx context.Context, query string, args ...any) ([]map[string]any, error) {
	rows, err := r.h.Query(ctx, r.bind(query), args...)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, len(rows))
	for i, row := range rows {
		out[i] = row
	}
	return out, nil
}

// atIn is t as a statement's parameter in d: a time on Postgres, RFC 3339
// text to the millisecond on SQLite.
func atIn(d Dialect, t time.Time) any {
	t = t.UTC().Truncate(time.Millisecond)
	if d == SQLite {
		return t.Format("2006-01-02T15:04:05.000Z")
	}
	return t
}

// castIn is expr as the Postgres type typ where nothing else types it (a
// SELECT list); itself on SQLite.
func castIn(d Dialect, expr, typ string) string {
	if d == Postgres {
		return "CAST(" + expr + " AS " + typ + ")"
	}
	return expr
}
