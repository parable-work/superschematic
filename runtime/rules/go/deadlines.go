package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// Deadlines as messages of a table's deadline queue (D103): the layout's
// Table.Deadlines names the queue's table and columns. A change set's arm
// deletes the messages of its row, use and name, ready, claimed or dead,
// and inserts one due at its time; a clear deletes them; a row's delete
// deletes every message of the row but those its own change set arms, the
// deadline that purges a soft-deleted row (#1360). So one message per row, use and name
// is live, a claim on an old arming loses its message to the command that
// moved it, and a dead arming the newer one supersedes goes with it, so an
// operator's retry of the queue's dead messages never meets a live one of
// the same deadline. A deadline command spends the arming it runs in its
// own unit, after its row writes and before its deadline changes: a
// worker's by completing the message it claimed, by its id and claim
// token; any other by deleting the live message armed at the time the
// command names, which it read before the run. Either is held to delete one
// row, so a command that moved the deadline first leaves the run nothing to
// spend, and the unit applies nothing. The arming the fired command makes
// again is inserted after the spend, and survives it.

// Deadline is a due deadline a host runs (D103): its row's key in the
// core's form, the use, the deadline's name, the time it was armed to fall
// due at, in epoch milliseconds, and its payload (nil for null).
type Deadline struct {
	Key, UseID, Name string
	At               int64
	Payload          json.RawMessage
}

// Claim is a worker's claim of a deadline's message: its id and its claim
// token, as the queue client's Claim gives them.
type Claim struct{ ID, Token string }

// DeadlineRun is what running a due deadline came to: run, with its
// Result, or nothing run, Why saying why: "claim lost" (another command
// moved, cleared or ran the deadline, or a lease ran out and another claim
// holds the message), "gone" (the row or the use is gone, its Refusal
// the core's, and the arming spent) or "vetoed" (a guard vetoed the fire,
// its Refusal the core's, and the claimed message released to fall due
// again in VetoedRetrySeconds).
type DeadlineRun struct {
	Ran     bool
	Why     string
	Refusal *Refusal
	Result  *Result
}

// The reasons a DeadlineRun ran nothing.
const (
	WhyClaimLost = "claim lost"
	WhyGone      = "gone"
	// WhyVetoed is why a deadline ran nothing when a guard vetoed its fire
	// and the claimed message was released, due again in
	// VetoedRetrySeconds.
	WhyVetoed = "vetoed"
)

// VetoedRetrySeconds is how long a vetoed fire waits before it falls due
// again (D103): a fire a guard keeps vetoing comes back every minute, as
// the engine's sweep tried it at every run.
const VetoedRetrySeconds = 60

// RunDeadline runs a due deadline of a type through the core in the
// store's transaction, as caller (a behavior worker's subject, D103), at
// the later of the host's time and the deadline's, so a host whose clock
// lags the database's never runs a deadline the database found due before
// it falls due. opts, nil for none, are its row write's stamps, as
// Execute's are. With a claim, its unit completes the claimed message; a
// unit that did not apply because the message is no longer claimed by it
// runs nothing ("claim lost"), and one that did not apply for a row that
// moved runs again, as Execute runs a command again. Without one, it runs
// as Execute runs a deadline command, the arming read before each run: a
// deadline no longer armed at its time is refused not_found, and one not
// due yet invalid_argument, as rules.ts's runDeadline and the Rust
// adapter's refuse them. A refusal of not_found by the core whose row or
// use is gone (the table holds no live row of the key, or the layout no
// such use) spends the arming in a unit of its own and runs nothing
// ("gone"). With a claim, a vetoed refusal (a guard holding the fire)
// releases the claimed message, due again in VetoedRetrySeconds and
// counting no attempt, and runs nothing ("vetoed"), its sub-table row
// still pending, so the deadline stays armed while its row is; without
// one, it is the error. Any other refusal, a not_found of something else a
// rule reached among them, is returned as the error, nothing of it
// applied, as is a failure of the database.
func RunDeadline(ctx context.Context, host Host, typeName string, deadline Deadline, caller Caller, claim *Claim, opts *ExecuteOptions) (*DeadlineRun, error) {
	if err := host.check(); err != nil {
		return nil, err
	}
	command := Command{
		Caller: caller,
		Now:    max(host.now(), deadline.At),
		Action: Action{Kind: ActionDeadline, Key: deadline.Key, UseID: deadline.UseID, Name: deadline.Name, At: deadline.At, Payload: deadline.Payload},
	}
	var spend Statement
	result, runErr := executeWithSpend(ctx, host, typeName, command, opts, claim, &spend)
	switch {
	case runErr == nil:
		return &DeadlineRun{Ran: true, Result: result}, nil
	case errors.Is(runErr, errClaimLost):
		return &DeadlineRun{Why: WhyClaimLost}, nil
	}
	refusal, ok := AsRefusal(runErr)
	if ok && refusal.Code == CodeVetoed && claim != nil {
		return releaseVetoed(ctx, host, typeName, refusal, claim)
	}
	if !ok || refusal.Code != CodeNotFound || spend.Text == "" {
		return nil, runErr
	}
	table, err := host.Layout.table(typeName)
	if err != nil {
		return nil, err
	}
	gone, err := deadlineGone(ctx, host, table, command.Action)
	if err != nil {
		return nil, err
	}
	if !gone {
		return nil, runErr
	}
	applied, err := host.Store.Apply(ctx, []Statement{spend})
	if err != nil {
		return nil, err
	}
	switch {
	case applied:
		return &DeadlineRun{Why: WhyGone, Refusal: refusal}, nil
	case claim == nil:
		// No arming at its time to spend: the arming's read refused the
		// run, or another command spent it since.
		return nil, runErr
	}
	return &DeadlineRun{Why: WhyClaimLost}, nil
}

// releaseVetoed releases the claimed message of a fire a guard vetoed
// (D103): ready again, due in VetoedRetrySeconds by the database's clock,
// its attempt not counted, its claim gone, in the store's transaction, held
// to change one row. A message the claim no longer holds is a claim lost.
func releaseVetoed(ctx context.Context, host Host, typeName string, refusal *Refusal, claim *Claim) (*DeadlineRun, error) {
	table, err := host.Layout.table(typeName)
	if err != nil {
		return nil, err
	}
	if table.Deadlines == nil {
		return nil, Internal("a deadline of %s ran, and the behaviors' layout gives %s no deadline queue", typeName, typeName)
	}
	dialect := host.Store.Dialect()
	var text string
	if dialect == DialectPostgres {
		text = `UPDATE %s SET "state" = 'ready', "attempts" = GREATEST("attempts" - 1, 0), "claim_token" = NULL, "claim_expires_at" = NULL, "due_at" = now() + make_interval(secs => $3), "updated_at" = now() WHERE "id" = $1::uuid AND "claim_token" = $2::uuid AND "state" = 'claimed'`
	} else {
		text = `UPDATE %s SET "state" = 'ready', "attempts" = MAX("attempts" - 1, 0), "claim_token" = NULL, "claim_expires_at" = NULL, "due_at" = strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now', '+' || (?3) || ' seconds'), "updated_at" = strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now') WHERE "id" = ?1 AND "claim_token" = ?2 AND "state" = 'claimed'`
	}
	applied, err := host.Store.Apply(ctx, []Statement{{
		Text:   fmt.Sprintf(text, quote(table.Deadlines.Table)),
		Values: []any{claim.ID, claim.Token, int64(VetoedRetrySeconds)},
		Expect: 1,
	}})
	if err != nil {
		return nil, err
	}
	if !applied {
		return &DeadlineRun{Why: WhyClaimLost}, nil
	}
	return &DeadlineRun{Why: WhyVetoed, Refusal: refusal}, nil
}

// deadlineGone reports whether a deadline command's row or use is gone:
// the layout lists no such use of the table, or the table holds no live
// row of the key, nor, for a deadline that purges (#1360), a soft-deleted
// one. A not_found the core gave while both are there is of something a rule
// reached, which the run refuses rather than spends.
func deadlineGone(ctx context.Context, host Host, table *Table, action Action) (bool, error) {
	if useOf(table, action.UseID) == nil {
		return true, nil
	}
	request := ReadRequest{Kind: ReadKindRow, Type: table.Type, Key: action.Key}
	row, err := readRow(ctx, host, table, request)
	if err != nil || row != nil {
		return false, err
	}
	purges, err := host.Purges(table.Type, action.UseID, action.Name)
	if err != nil || !purges {
		return err == nil, err
	}
	request.Deleted = true
	row, err = readRow(ctx, host, table, request)
	return row == nil, err
}

// Purges reports whether a use's deadline of a name purges a soft-deleted
// row (#1360), as its behavior declares: a repository records who deletes
// for good before it runs one.
func (h Host) Purges(typeName, useID, name string) (bool, error) {
	table, err := h.Layout.table(typeName)
	if err != nil {
		return false, err
	}
	use := useOf(table, useID)
	if use == nil {
		return false, nil
	}
	declarations, err := declarationsOf(h.core())
	if err != nil {
		return false, err
	}
	for _, declaration := range declarations {
		if declaration.Name == use.Behavior {
			return slices.Contains(declaration.Purges, name), nil
		}
	}
	return false, nil
}

// claimSpend is the statement that completes a claimed message of the
// queue table queue by its id and claim token, deleting it, held to delete
// one row: a message the claim no longer holds moves the unit.
func claimSpend(dialect Dialect, queue string, claim *Claim) Statement {
	return Statement{
		Text:   fmt.Sprintf(`DELETE FROM %s WHERE "id" = %s AND "claim_token" = %s AND "state" = 'claimed'`, quote(queue), uuidPlaceholder(dialect, 1), uuidPlaceholder(dialect, 2)),
		Values: []any{claim.ID, claim.Token},
		Expect: 1,
	}
}

// uuidPlaceholder is the nth placeholder of a UUID column's value bound as
// text: cast on Postgres.
func uuidPlaceholder(dialect Dialect, n int) string {
	if dialect == DialectPostgres {
		return placeholder(dialect, n) + "::uuid"
	}
	return placeholder(dialect, n)
}

// claimHeld reports whether the worker still holds its claim of the
// message of the queue table queue: the message is there, claimed, with
// the claim's token.
func claimHeld(ctx context.Context, store Store, queue string, claim *Claim) (bool, error) {
	dialect := store.Dialect()
	rows, err := store.Query(ctx, fmt.Sprintf(`SELECT 1 FROM %s WHERE "id" = %s AND "claim_token" = %s AND "state" = 'claimed'`, quote(queue), uuidPlaceholder(dialect, 1), uuidPlaceholder(dialect, 2)), claim.ID, claim.Token)
	if err != nil {
		return false, err
	}
	return len(rows) > 0, nil
}

// readDeadlineSpend verifies an unclaimed snapshot and returns the spend
// of the message it read. A replacement while running moves the entire unit,
// even when the deadline is armed at exactly the same time.
func readDeadlineSpend(ctx context.Context, store Store, table *Table, command Command) (Statement, error) {
	action := command.Action
	queue := table.Deadlines
	dialect := store.Dialect()
	key, err := keyValue(table, action.Key)
	if err != nil {
		return Statement{}, err
	}
	rows, err := store.Query(ctx, fmt.Sprintf(`SELECT %s, %s, CAST("id" AS TEXT) FROM %s WHERE %s = %s AND %s = %s AND %s = %s AND "state" IN ('ready', 'claimed')`,
		quote(queue.At), quote(queue.Payload), quote(queue.Table), quote(queue.RowKey), placeholder(dialect, 1),
		quote(queue.Use), placeholder(dialect, 2), quote(queue.Name), placeholder(dialect, 3)), key, action.UseID, action.Name)
	if err != nil {
		return Statement{}, err
	}
	for _, row := range rows {
		at, err := int64Of(row[0])
		if err != nil {
			return Statement{}, Internal("%s's deadline %s.%s: %v", table.Type, action.UseID, action.Name, err)
		}
		if at != action.At || !matchesPayload(row[1], action.Payload) {
			continue
		}
		if action.At > command.Now {
			return Statement{}, &Refusal{Code: CodeInvalidArgument, Status: 400, Class: "EngineError", Message: fmt.Sprintf("deadline %s.%s of %s %s falls due at %d, after %d", action.UseID, action.Name, table.Type, action.Key, action.At, command.Now)}
		}
		return Statement{
			Text:   fmt.Sprintf(`DELETE FROM %s WHERE "id" = %s AND "state" IN ('ready', 'claimed')`, quote(queue.Table), uuidPlaceholder(dialect, 1)),
			Values: []any{textOf(row[2])},
			Expect: 1,
		}, nil
	}
	return Statement{}, &Refusal{Code: CodeNotFound, Status: 404, Class: "EngineError", Message: fmt.Sprintf("%s %s has no deadline %s.%s armed at %d", table.Type, action.Key, action.UseID, action.Name, action.At)}
}

// Compare JSON values independent of object key order. Keep numeric text
// intact so distinct large integer tokens cannot round to the same value.
func matchesPayload(stored any, expected json.RawMessage) bool {
	if stored == nil {
		return isNull(expected)
	}
	actual, ok := stored.(json.RawMessage)
	if !ok {
		actual = json.RawMessage(textOf(stored))
	}
	if isNull(expected) {
		return isNull(actual)
	}
	return sameValue(actual, expected)
}

// sameValue reports whether two JSON texts hold one value.
func sameValue(actual, expected json.RawMessage) bool {
	decode := func(raw json.RawMessage, into *any) bool {
		reader := json.NewDecoder(bytes.NewReader(raw))
		reader.UseNumber()
		return json.Valid(raw) && reader.Decode(into) == nil
	}
	var a, b any
	return decode(actual, &a) && decode(expected, &b) && reflect.DeepEqual(a, b)
}

// deadlineStatements are the statements of one deadline change: an arm's
// delete of the messages of its row, use and name, whatever their state,
// and insert of one due at its time with its payload; a clear's delete.
// Neither is held to a count. A change of a type whose layout names no
// deadline queue, or of a kind the adapter does not know, refuses the
// command as internal.
func deadlineStatements(layout *Layout, dialect Dialect, change DeadlineChange) ([]Statement, error) {
	if change.Kind != DeadlineArm && change.Kind != DeadlineClear {
		raw := change.Raw
		if len(raw) == 0 {
			raw = json.RawMessage(jsonText(change))
		}
		return nil, Internal("the adapter takes no deadline change of this kind: %s", compactText(raw))
	}
	if change.Row.Key == nil {
		return nil, Internal("a deadline %s.%s of %s reached the adapter without its row's key", change.UseID, change.Name, change.Row.Type)
	}
	table, err := layout.table(change.Row.Type)
	if err != nil {
		return nil, err
	}
	queue := table.Deadlines
	if queue == nil {
		return nil, Internal("%s's use %s arms the deadline %s, and the behaviors' layout gives %s no deadline queue", change.Row.Type, change.UseID, change.Name, change.Row.Type)
	}
	key, err := keyValue(table, *change.Row.Key)
	if err != nil {
		return nil, err
	}
	clear := Statement{
		Text: fmt.Sprintf(`DELETE FROM %s WHERE %s = %s AND %s = %s AND %s = %s`,
			quote(queue.Table), quote(queue.RowKey), placeholder(dialect, 1), quote(queue.Use), placeholder(dialect, 2), quote(queue.Name), placeholder(dialect, 3)),
		Values: []any{key, change.UseID, change.Name},
		Expect: AnyRows,
	}
	if change.Kind == DeadlineClear {
		return []Statement{clear}, nil
	}
	var payload any
	if !isNull(change.Payload) {
		if !json.Valid(change.Payload) {
			return nil, Internal("the payload of %s's deadline %s.%s is no JSON: %s", change.Row.Type, change.UseID, change.Name, change.Payload)
		}
		payload = compactText(change.Payload)
	}
	columns := strings.Join([]string{quote(queue.RowKey), quote(queue.Use), quote(queue.Name), quote(queue.At), quote(queue.Payload), `"due_at"`}, ", ")
	var values string
	if dialect == DialectPostgres {
		values = "$1, $2, $3, $4, $5::jsonb, to_timestamp($4::bigint / 1000.0)"
	} else {
		values = "?1, ?2, ?3, ?4, ?5, strftime('%Y-%m-%dT%H:%M:%fZ', ?4 / 1000.0, 'unixepoch')"
	}
	arm := Statement{
		Text:   fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", quote(queue.Table), columns, values),
		Values: []any{key, change.UseID, change.Name, change.At, payload},
		Expect: 1,
	}
	return []Statement{clear, arm}, nil
}

// ArmedDeadline is a deadline armed on a row: its use, its name, the time
// it falls due at in epoch milliseconds, and its payload (null for none).
type ArmedDeadline struct {
	UseID   string          `json:"useId"`
	Name    string          `json:"name"`
	At      int64           `json:"at"`
	Payload json.RawMessage `json:"payload"`
}

// ReadDeadlines reads a row's armed deadlines, the live messages of its
// table's deadline queue, by use id and then name in code point order;
// none for a table whose layout names no deadline queue.
func ReadDeadlines(ctx context.Context, host Host, typeName, key string) ([]ArmedDeadline, error) {
	if err := host.check(); err != nil {
		return nil, err
	}
	table, err := host.Layout.table(typeName)
	if err != nil {
		return nil, err
	}
	queue := table.Deadlines
	if queue == nil {
		return []ArmedDeadline{}, nil
	}
	dialect := host.Store.Dialect()
	collate := ""
	if dialect == DialectPostgres {
		collate = ` COLLATE "C"`
	}
	bound, err := keyValue(table, key)
	if err != nil {
		return nil, err
	}
	rows, err := host.Store.Query(ctx, fmt.Sprintf(`SELECT %s, %s, %s, %s FROM %s WHERE %s = %s AND "state" IN ('ready', 'claimed') ORDER BY %s%s, %s%s`,
		quote(queue.Use), quote(queue.Name), quote(queue.At), quote(queue.Payload), quote(queue.Table), quote(queue.RowKey), placeholder(dialect, 1),
		quote(queue.Use), collate, quote(queue.Name), collate), bound)
	if err != nil {
		return nil, err
	}
	payloadColumn := Column{Field: "payload", Column: queue.Payload, Type: "Generic.JSON"}
	out := make([]ArmedDeadline, 0, len(rows))
	for _, row := range rows {
		at, err := int64Of(row[2])
		if err != nil {
			return nil, Internal("%s %s's deadline %v.%v: %v", typeName, key, row[0], row[1], err)
		}
		payload, present, err := fromColumn(row[3], payloadColumn, table)
		if err != nil {
			return nil, err
		}
		if !present {
			payload = json.RawMessage(`null`)
		}
		out = append(out, ArmedDeadline{UseID: textOf(row[0]), Name: textOf(row[1]), At: at, Payload: payload})
	}
	return out, nil
}

// int64Of is an integer column's value as an int64.
func int64Of(value any) (int64, error) {
	return versionOf(value)
}
