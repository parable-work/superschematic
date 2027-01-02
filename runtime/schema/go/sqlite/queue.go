package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Execer is the caller's transaction, database or connection.
type Execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// QueueStatements holds the generated SQL for a queue table.
type QueueStatements struct {
	Insert, DueIn, Conflict, Due, Expire, Claim, Complete, Fail, Extend, Release, Prune, NextDue string
}

// Queue binds a generated message's columns and retry policy to SQLite.
// Tenant is set only on scoped queues. It must refuse a missing tenant.
type Queue struct {
	Name                        string
	Retries                     int
	Backoff, MaxBackoff, Retain time.Duration
	Fields                      []Column
	Statements                  QueueStatements
	// Generated queues supply these from the configured scalar module.
	// Nil selects the same superscalar parsers as table columns.
	UUIDText, DecimalText func(string) (string, error)
	Traceparent           func(context.Context) string
	CheckWrite            func(context.Context, string) error
	Tenant                func(context.Context) (string, error)
	ErrClaimLost          error
	Unreadable            string
}

// Claimed contains a raw JSON message and its lease.
type Claimed struct {
	ID, Token             string
	Attempt               int
	Traceparent, TenantID string
	Message               []byte
}

type unreadableMessage struct {
	id, token string
	err       error
}

// Insert writes msg into the table through tx: each member its JSON sets
// writes its column, and each it leaves unset takes the column's default,
// or an enum's schema default. A message with a delay is due that long
// after the database's clock: it writes due_at first, as the statements'
// dueIn of the delay's seconds.
func (t *Queue) Insert(ctx context.Context, tx Execer, msg any, delay time.Duration) error {
	if t.CheckWrite != nil {
		if err := t.CheckWrite(ctx, "queue "+t.Name); err != nil {
			return err
		}
	}
	if delay < 0 {
		return fmt.Errorf("enqueue on %s: the delay is %s; it is zero or more", t.Name, delay)
	}
	members, err := queueMembers(msg)
	if err != nil {
		return fmt.Errorf("enqueue on %s: %w", t.Name, err)
	}
	var columns, placeholders []string
	var values []any
	if delay > 0 {
		columns, placeholders, values = []string{"due_at"}, []string{t.Statements.DueIn}, []any{delay.Seconds()}
	}
	if t.Tenant != nil {
		tenantID, err := t.Tenant(ctx)
		if err != nil {
			return fmt.Errorf("enqueue on %s: %w", t.Name, err)
		}
		columns = append(columns, `"tenant_id"`)
		values = append(values, tenantID)
		placeholders = append(placeholders, "?"+strconv.Itoa(len(values)))
	}
	for _, f := range t.Fields {
		value, set := members[f.Member]
		if !set || unset(value, f) {
			switch {
			case f.EnumDefault != "":
				value = f.EnumDefault
			case f.Empty != "":
				value = map[string]any{}
			default:
				continue
			}
		}
		column, err := t.queueValue(value, f)
		if err != nil {
			return fmt.Errorf("enqueue on %s: field %s: %w", t.Name, f.Member, err)
		}
		columns = append(columns, f.Quoted)
		values = append(values, column)
		placeholders = append(placeholders, "?"+strconv.Itoa(len(values)))
	}
	if t.Traceparent != nil {
		if tp := t.Traceparent(ctx); tp != "" {
			columns = append(columns, "traceparent")
			values = append(values, tp)
			placeholders = append(placeholders, "?"+strconv.Itoa(len(values)))
		}
	}
	query := t.Statements.Insert + " DEFAULT VALUES"
	if len(columns) > 0 {
		query = t.Statements.Insert + " (" + strings.Join(columns, ", ") + ") VALUES (" + strings.Join(placeholders, ", ") + ")"
	}
	if t.Statements.Conflict != "" {
		query += " " + t.Statements.Conflict
	}
	if _, err := tx.ExecContext(ctx, query, values...); err != nil {
		return fmt.Errorf("enqueue on %s: %w", t.Name, err)
	}
	return nil
}

// Claim reads whether a message is due, so an idle poll takes no write
// lock, and when one is marks dead each message whose last attempt's claim
// expired, then claims up to n due messages for lease, each with its
// message's JSON. A row whose columns do not read it fails alone, recording
// Unreadable and why.
func (t *Queue) Claim(ctx context.Context, db *sql.DB, n int, lease time.Duration) ([]Claimed, error) {
	if n <= 0 {
		return nil, nil
	}
	var one int
	switch err := db.QueryRowContext(ctx, t.Statements.Due).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("claim on %s: %w", t.Name, err)
	}
	if _, err := db.ExecContext(ctx, t.Statements.Expire, t.Retries); err != nil {
		return nil, fmt.Errorf("claim on %s: %w", t.Name, err)
	}
	rows, err := db.QueryContext(ctx, t.Statements.Claim, n, lease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("claim on %s: %w", t.Name, err)
	}
	defer func() { _ = rows.Close() }()
	var claims []Claimed
	var unreadable []*unreadableMessage
	for rows.Next() {
		var c Claimed
		var attempt int64
		var traceparent sql.NullString
		columns := make([]any, len(t.Fields))
		dest := []any{&c.ID, &c.Token, &attempt}
		for i := range columns {
			dest = append(dest, &columns[i])
		}
		dest = append(dest, &traceparent)
		var tenantID sql.NullString
		if t.Tenant != nil {
			dest = append(dest, &tenantID)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("claim on %s: %w", t.Name, err)
		}
		c.Attempt = int(attempt)
		if traceparent.Valid {
			c.Traceparent = traceparent.String
		}
		if tenantID.Valid {
			c.TenantID = tenantID.String
		}
		if c.Message, err = t.messageOf(c.ID, columns); err != nil {
			unreadable = append(unreadable, &unreadableMessage{id: c.ID, token: c.Token, err: err})
			continue
		}
		claims = append(claims, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("claim on %s: %w", t.Name, err)
	}
	_ = rows.Close()
	for _, u := range unreadable {
		t.FailUnreadable(ctx, db, u.id, u.token, u.err)
	}
	return claims, nil
}

// messageOf is a claimed row's columns as its message's JSON.
func (t *Queue) messageOf(id string, columns []any) ([]byte, error) {
	members := map[string]any{}
	for i, f := range t.Fields {
		value, err := member(columns[i], &f, t)
		if err != nil {
			return nil, fmt.Errorf("message %s field %s: %w", id, f.Member, err)
		}
		if value != nil {
			members[f.Member] = value
		}
	}
	data, err := json.Marshal(members)
	if err != nil {
		return nil, fmt.Errorf("message %s: %w", id, err)
	}
	return data, nil
}

// FailUnreadable fails a claimed message that did not read, alone: a failure
// to record that leaves it to its lease.
func (t *Queue) FailUnreadable(ctx context.Context, db *sql.DB, id, token string, err error) {
	_, _ = t.Fail(ctx, db, id, token, t.Unreadable+": "+err.Error())
}

// Fail records cause on a claimed message and makes it due again after the
// backoff, doubled for each attempt before and capped at the maximum
// backoff, or marks it dead when its retries are spent. It reports whether
// the message is dead.
func (t *Queue) Fail(ctx context.Context, db *sql.DB, id, token, cause string) (bool, error) {
	var state string
	err := db.QueryRowContext(ctx, t.Statements.Fail, id, token, t.Retries, int64(t.Backoff/time.Second), cause, int64(t.MaxBackoff/time.Second)).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("fail message %s on %s: %w", id, t.Name, t.ErrClaimLost)
	}
	if err != nil {
		return false, fmt.Errorf("fail message %s on %s: %w", id, t.Name, err)
	}
	return state == "dead", nil
}

// Prune deletes up to limit messages done for the retention or longer, and
// returns how many it deleted. It never deletes a dead message.
func (t *Queue) Prune(ctx context.Context, db *sql.DB, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	result, err := db.ExecContext(ctx, t.Statements.Prune, int64(t.Retain/time.Second), limit)
	if err != nil {
		return 0, fmt.Errorf("prune %s: %w", t.Name, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("prune %s: %w", t.Name, err)
	}
	return int(n), nil
}

// NextDue reads how long until the first ready message that is not due
// yet falls due, by the database's clock, and reports false when none
// waits (D145).
func (t *Queue) NextDue(ctx context.Context, db *sql.DB) (time.Duration, bool, error) {
	if t.Statements.NextDue == "" {
		return 0, false, nil
	}
	var seconds sql.NullFloat64
	if err := db.QueryRowContext(ctx, t.Statements.NextDue).Scan(&seconds); err != nil {
		return 0, false, fmt.Errorf("read when the next message of %s is due: %w", t.Name, err)
	}
	if !seconds.Valid {
		return 0, false, nil
	}
	if seconds.Float64 <= 0 {
		return 0, true, nil
	}
	return time.Duration(seconds.Float64 * float64(time.Second)), true, nil
}

// Update runs statement, which changes the message id while token claims
// it.
func (t *Queue) Update(ctx context.Context, db *sql.DB, what, statement, id, token string, args ...any) error {
	result, err := db.ExecContext(ctx, statement, append([]any{id, token}, args...)...)
	if err != nil {
		return fmt.Errorf("%s message %s on %s: %w", what, id, t.Name, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s message %s on %s: %w", what, id, t.Name, err)
	}
	if n == 0 {
		return fmt.Errorf("%s message %s on %s: %w", what, id, t.Name, t.ErrClaimLost)
	}
	return nil
}

// queueMembers is a message's JSON form as its members, each number kept
// as written.
func queueMembers(msg any) (map[string]any, error) {
	data, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var members map[string]any
	if err := decoder.Decode(&members); err != nil {
		return nil, err
	}
	return members, nil
}

// unset reports whether a member is unset: null, an enum with a
// default set to the empty string, as the Go ORM reads its zero value, or
// a Default<T, "now"> field set to the empty string or Go's zero time.
func unset(value any, f Column) bool {
	if value == nil {
		return true
	}
	text, ok := value.(string)
	if !ok {
		return false
	}
	if f.EnumDefault != "" && text == "" {
		return true
	}
	if f.ZeroUnset {
		if text == "" {
			return true
		}
		if f.Timestamp {
			at, err := time.Parse(time.RFC3339Nano, text)
			return err == nil && at.IsZero()
		}
	}
	return false
}

// queueValue is what a member a message sets writes to its column.
func (t *Queue) queueValue(value any, f Column) (any, error) {
	switch {
	case f.JSON:
		data, err := json.Marshal(value)
		return string(data), err
	case f.List:
		elements, ok := value.([]any)
		if !ok {
			return nil, fmt.Errorf("%v is no list", value)
		}
		out := make([]any, len(elements))
		for i, element := range elements {
			converted, err := (binding{queue: t, element: true}).bind(element, &f)
			if err != nil {
				return nil, fmt.Errorf("element %d: %w", i, err)
			}
			out[i] = converted
		}
		data, err := json.Marshal(out)
		return string(data), err
	}
	return (binding{queue: t}).bind(value, &f)
}
