package sqlutil

import (
	"fmt"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// QueueStatements are the statements of a queue's table on Postgres
// (docs/stack-model.md, section 8.8, D53), written here once for every
// language that claims: the Go ORM's queues.go and the TypeScript types'
// queues.ts carry them as they are, so a message one language enqueues
// another claims, completes, fails, extends and releases alike. Each takes
// positional parameters from $1, which pgx and node-postgres both bind.
//
// A claim takes the messages that are ready and due, or claimed past their
// claim's expiry, with FOR UPDATE SKIP LOCKED, so workers that claim at
// once take different messages, and gives each a new claim token and one
// more attempt. A message whose last attempt's claim expired is dead
// first, so a message that kills its worker every time stops coming back.
// Complete, Fail, Extend and Release change a message only while the token
// still claims it: no row is a lost claim. Times are the database's clock.
//
// A failure waits longer each time (D68): the attempt that failed, n, waits
// the backoff × 2^(n−1), up to the maximum backoff, before it is due again.
// A done message is never changed again, so its updated_at is when it was
// done: Prune removes the done messages older than the queue's retention,
// a batch at a time, and never a dead one, which waits for an operator. A
// queue that keeps no done message, a retention of zero, deletes a message
// as it completes it.
type QueueStatements struct {
	// Insert begins an enqueue. The caller adds the columns its message
	// sets with their placeholders, ` (a, b) VALUES ($1, $2)`, or
	// ` DEFAULT VALUES` when it sets none, then Conflict, and runs it in
	// its own transaction.
	Insert string

	// DueIn is the value an enqueue gives due_at for a message that is due
	// later (D80, amended): the database's clock plus the seconds of its
	// one parameter, $1 (?1 on SQLite), which may hold a fraction. The
	// clock is the statement's, not its transaction's: on Postgres
	// clock_timestamp(), since now() is when the transaction began, and an
	// enqueue late in a long transaction would be due early; SQLite's
	// 'now' is the statement's already. An
	// enqueue with a delay writes due_at first, with this value, and
	// numbers the columns its message sets from $2; one with none leaves
	// due_at to its column's default, the database's clock, so the message
	// is due at once. A queue that replaces the ready message of a key
	// takes the new message's due_at with its other columns (Conflict), so
	// a delayed enqueue moves when the ready message is due, and an
	// enqueue with no delay makes it due at once.
	DueIn string

	// Conflict ends an enqueue on a queue that keeps one ready message
	// per key (D80), after a space: what the enqueue does when a ready
	// message holds its key. Under replace it overwrites that message's
	// columns with the new message's, an unset one with its default, and
	// makes it due at once with no attempts and no last error, keeping its
	// ID and when it was first enqueued; under skip it leaves it. Empty for
	// every other queue. A dedupe queue's key is a required field, so its
	// enqueue always sets a column and never writes DEFAULT VALUES.
	Conflict string

	// Expire marks dead each message whose last attempt's claim expired:
	// $1 is the queue's retries.
	Expire string

	// Claim claims up to $1 due messages for $2 seconds, and returns, per
	// message, its ID and the claim's token as text, the attempt, from 1,
	// then the message's columns in field order, then traceparent (index
	// 3+len(Columns)). On a @tenantScoped queue (#923), it restricts each
	// claimed batch to a single tenant_id (the earliest eligible message's
	// tenant_id) and returns tenant_id right after traceparent (index
	// 4+len(Columns)), preserving all non-tenant column offsets. On a queue
	// that serializes its keys (D80) it takes, of each key, only the message at
	// the head of its line: one whose claim expired, else the first due
	// ready one, or, on a queue that keeps its lines in order (a table's
	// change queue, D103), the first written ready one when it is due, and
	// none while another claim holds the key.
	Claim string

	// Complete marks message $1 done while token $2 claims it, or, for a
	// queue that keeps no done message, deletes it.
	Complete string

	// Fail records the cause $5 on message $1 while token $2 claims it,
	// and makes it due again after $4 seconds, the backoff, doubled for
	// each attempt before this one and capped at $6 seconds, the maximum
	// backoff; or dead once its attempts pass the retries, $3. It returns
	// the message's state. On a queue that keeps one ready message per key
	// (D80), a message whose key a ready message holds gives way to it: it
	// is done, and the ready one, newer, runs in its place.
	Fail string

	// Extend holds message $1 for $3 seconds from now while token $2
	// claims it.
	Extend string

	// Release gives message $1 back while token $2 claims it, ready and
	// due at once, without counting the attempt: its handler did not
	// finish, and did not fail. On a queue that keeps one ready message
	// per key (D80), a message whose key a ready message holds gives way to
	// it, as a failed one does.
	Release string

	// Prune deletes up to $2 done messages that were done $1 seconds ago
	// or more, the queue's retention, the oldest first, skipping any row
	// another prune holds, so workers that prune at once delete different
	// rows. Each run is one short transaction; a worker runs it again
	// while it deletes a whole batch.
	Prune string

	// Slot, on Postgres alone, takes slot $1 of the queue's drain locks
	// (D145), a session advisory lock named for the queue's table, and
	// returns whether it took it. A worker in drain mode takes one of as
	// many slots as may run at once as it starts, on a connection it keeps
	// while it runs, and exits when none is free; closing the connection
	// gives the slot back. SQLite has none: a worker there takes no slot.
	Slot string

	// NextDue reads how many seconds remain, by the database's clock (or ?1
	// for SQLiteQueueStatementsAt), until the first ready message that is
	// not due yet falls due, or NULL when no ready message waits for a later
	// time (D145). A worker in drain mode that found its queue idle reads it
	// before it exits, and waits for a message due within its horizon
	// instead: a delayed message (D80) or a retry after its backoff, which
	// would otherwise wait for the next tick.
	NextDue string

	// Due, on SQLite alone, reads whether a message is due or claimed past
	// its claim's expiry, a row or none, with no parameter: a claim runs it
	// first and takes the write lock only when it finds one, so an idle
	// worker's polls only read. Postgres has none: its claim locks no row
	// it does not take.
	Due string
}

// queueBackoffDoublings bounds the exponent of a failure's backoff, so the
// doubling cannot overflow however many retries a queue allows: 2^40
// seconds is longer than any duration a queue can write, so the maximum
// backoff caps the wait first.
const queueBackoffDoublings = 40

// QueueSpec is what a queue's statements are written from: its table and
// its message's columns, in field order, each quoted for SQL as
// QuoteIdentifier quotes it; whether it keeps a done message for a
// retention, as every queue does unless its retention is zero, where one
// that does not deletes a message as it completes it; and its key, the
// quoted columns of the fields that key a message, one or several
// (QueueKeyColumns), with what an enqueue does on a key a ready message
// holds and whether claims hold one message per key at a time (D80).
//
// InOrder, on a queue that serializes its keys, keeps each key's line in
// the order its messages were written, by when each was created and then
// its ID, rather than by due time: a message that waits a failure's
// backoff holds its key's later messages until it runs or is dead. A
// table's change queue keeps it (D103), so one row's writes are heard in
// the order they were made, and so does its event queue (D104), so one
// row's events reach the app in the order the core wrote them.
type QueueSpec struct {
	Table        string
	Columns      []string
	KeepDone     bool
	Keys         []string
	OnDuplicate  string
	Serialize    bool
	InOrder      bool
	TenantScoped bool
}

// QueueSpecOf is the spec of the queue td declares, whose table and
// columns are given quoted. A table's change queue (D103) and its event
// queue (D104) keep their lines in the order written.
func QueueSpecOf(td *ir.TypeDef, table string, columns []string, keepDone bool) QueueSpec {
	spec := QueueSpec{Table: table, Columns: columns, KeepDone: keepDone}
	if td != nil && td.Queue != nil {
		spec.Keys = QueueKeyColumns(td)
		spec.OnDuplicate = td.Queue.OnDuplicate
		spec.Serialize = td.Queue.Serialize
		spec.InOrder = td.BehaviorQueue != nil && (td.BehaviorQueue.Kind == ir.BehaviorQueueChanges || td.BehaviorQueue.Kind == ir.BehaviorQueueEvents)
		spec.TenantScoped = td.TenantScoped
	}
	return spec
}

// QueueKeyColumns are the quoted columns of the key of the queue td
// declares, in the order the key names its fields, or none for a queue
// without one.
func QueueKeyColumns(td *ir.TypeDef) []string {
	names := QueueKeyColumnNames(td)
	if len(names) == 0 {
		return nil
	}
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = QuoteIdentifier(name)
	}
	return quoted
}

// QueueKeyColumnNames are the columns of the key of the queue td declares,
// unquoted: the column of each field of the message the key names, as
// ColumnName names every column (D79), or none for a queue without a key.
func QueueKeyColumnNames(td *ir.TypeDef) []string {
	if td == nil || td.Queue == nil {
		return nil
	}
	var names []string
	for _, key := range td.Queue.KeyFields() {
		// A key that names no field, which verification refuses, is the
		// column a field of that name would have.
		name := ColumnName(&ir.FieldDef{Name: key})
		for _, f := range td.Fields {
			if f != nil && f.Name == key {
				name = ColumnName(f)
			}
		}
		names = append(names, name)
	}
	return names
}

// Dedupes reports whether the queue keeps one ready message per key.
func (s QueueSpec) Dedupes() bool {
	return len(s.Keys) > 0 && (s.OnDuplicate == ir.QueueOnDuplicateReplace || s.OnDuplicate == ir.QueueOnDuplicateSkip)
}

// Serializes reports whether the queue's claims hold one message per key.
func (s QueueSpec) Serializes() bool {
	return len(s.Keys) > 0 && s.Serialize
}

// QueueKeyEquals is the condition that the rows a and b, two aliases or
// tables, hold one key: each of the key's quoted columns, keys, is equal
// in both, joined with AND. A key is of required fields, so no column of
// it is NULL and equality compares every key.
func QueueKeyEquals(a, b string, keys []string) string {
	conds := make([]string, len(keys))
	for i, key := range keys {
		conds[i] = a + "." + key + " = " + b + "." + key
	}
	return strings.Join(conds, " AND ")
}

// queueEffectiveKeys returns the key columns for dedupe and serialization,
// prepending tenant_id on a @tenantScoped queue (#923).
func queueEffectiveKeys(s QueueSpec) []string {
	if !s.TenantScoped {
		return s.Keys
	}
	tc := QuoteIdentifier(ir.TenantIDColumn)
	if len(s.Keys) > 0 && (s.Keys[0] == tc || s.Keys[0] == `"`+ir.TenantIDColumn+`"`) {
		return s.Keys
	}
	out := make([]string, 0, len(s.Keys)+1)
	out = append(out, tc)
	out = append(out, s.Keys...)
	return out
}

// queueConflict is a dedupe queue's Conflict, with now the dialect's clock.
// The conflict target names the partial unique index of the queue's ready
// messages by key, which sqlgen writes.
func queueConflict(s QueueSpec, now string) string {
	return queueConflictWith(s, now, "=")
}

// queueConflictWith is queueConflict with eq the equality its target's
// predicate applies.
func queueConflictWith(s QueueSpec, now, eq string) string {
	keys := queueEffectiveKeys(s)
	target := fmt.Sprintf("ON CONFLICT (%s) WHERE state %s '%s'", strings.Join(keys, ", "), eq, ir.QueueStateReady)
	if s.OnDuplicate == ir.QueueOnDuplicateSkip {
		return target + " DO NOTHING"
	}
	var set []string
	for _, c := range s.Columns {
		if !slices.Contains(keys, c) {
			set = append(set, c+" = excluded."+c)
		}
	}
	set = append(set, "due_at = excluded.due_at", "attempts = 0", "last_error = NULL", "traceparent = excluded.traceparent", "updated_at = "+now)
	return target + " DO UPDATE SET " + strings.Join(set, ", ")
}

// PostgresQueueTriggerConflict is a dedupe queue's Conflict as a Postgres
// trigger function that writes the queue holds it, its clock
// pg_catalog.now(), and its target's equality pg_catalog's, so the
// function names no built-in or operator its search_path could shadow
// (D103, #587); empty for a queue that does not dedupe.
func PostgresQueueTriggerConflict(s QueueSpec) string {
	if !s.Dedupes() {
		return ""
	}
	return queueConflictWith(s, "pg_catalog.now()", "OPERATOR(pg_catalog.=)")
}

// queuePending is true of a message of the table whose key a ready message
// holds: in a statement that changes it, the ready message is another one.
func queuePending(s QueueSpec) string {
	return fmt.Sprintf("EXISTS (SELECT 1 FROM %s AS p WHERE %s AND p.state = '%s')", s.Table, QueueKeyEquals("p", s.Table, queueEffectiveKeys(s)), ir.QueueStateReady)
}

// queueDue is the condition on a message m of the table that a claim
// takes it, with now the dialect's clock and tie the tie-breaking column:
// ready and due, or claimed past its claim's expiry. On a queue that
// serializes its keys, it is also the head of its key's line: no other
// claim holds the key, and, for a ready message, no ready one of the key
// comes before it: by due time and tie (id), the order a claim takes them
// in, so the first due; or, on a queue that keeps its lines in order, by
// when each was created and tie (id on Postgres, rowid on SQLite so
// multiple messages written in the same millisecond keep insertion order),
// due or not, so the first written.
func queueDue(s QueueSpec, m, now, tie string) string {
	due := fmt.Sprintf("(%[1]sstate = '%[2]s' AND %[1]sdue_at <= %[3]s) OR (%[1]sstate = '%[4]s' AND %[1]sclaim_expires_at <= %[3]s)", m, ir.QueueStateReady, now, ir.QueueStateClaimed)
	if !s.Serializes() {
		return due
	}
	alias := strings.TrimSuffix(m, ".")
	if alias == "" {
		alias = "m"
	}
	order := "due_at"
	if s.InOrder {
		order = "created_at"
	}
	return lines(
		"("+due+")",
		fmt.Sprintf("    AND NOT EXISTS (SELECT 1 FROM %s AS o WHERE %s AND o.id <> %s.id", s.Table, QueueKeyEquals("o", alias, queueEffectiveKeys(s)), alias),
		fmt.Sprintf("      AND (o.state = '%[1]s' OR (%[5]s.state = '%[2]s' AND o.state = '%[2]s' AND (o.%[3]s, o.%[4]s) < (%[5]s.%[3]s, %[5]s.%[4]s))))", ir.QueueStateClaimed, ir.QueueStateReady, order, tie, alias),
	)
}

// PostgresQueueStatements are the statements of the queue spec describes,
// on Postgres.
func PostgresQueueStatements(spec QueueSpec) QueueStatements {
	table, columns := spec.Table, spec.Columns
	returned := "q.id::text, q.claim_token::text, q.attempts"
	for _, c := range columns {
		returned += ", q." + c
	}
	returned += ", q.traceparent"
	if spec.TenantScoped {
		returned += ", q." + ir.TenantIDColumn + "::text"
	}
	claimed := fmt.Sprintf("WHERE id = $1::uuid AND claim_token = $2::uuid AND state = '%s'", ir.QueueStateClaimed)
	unclaim := "claim_token = NULL, claim_expires_at = NULL"
	complete := lines("DELETE FROM "+table, claimed)
	if spec.KeepDone {
		complete = lines(
			fmt.Sprintf("UPDATE %s SET state = '%s', %s, updated_at = now()", table, ir.QueueStateDone, unclaim),
			claimed,
		)
	}
	dueCond := fmt.Sprintf("(state = '%s' AND due_at <= now()) OR (state = '%s' AND claim_expires_at <= now())", ir.QueueStateReady, ir.QueueStateClaimed)
	claim := lines(
		"WITH due AS (",
		"  SELECT id FROM "+table,
		"  WHERE "+dueCond,
		"  ORDER BY due_at, id",
		"  LIMIT $1",
		"  FOR UPDATE SKIP LOCKED",
		")",
	)
	if spec.TenantScoped {
		claim = lines(
			"WITH due AS (",
			"  SELECT id FROM "+table,
			"  WHERE ("+dueCond+")",
			"    AND "+ir.TenantIDColumn+" IS NOT DISTINCT FROM (",
			"      SELECT "+ir.TenantIDColumn+" FROM "+table,
			"      WHERE "+dueCond,
			"      ORDER BY due_at, id",
			"      LIMIT 1",
			"    )",
			"  ORDER BY due_at, id",
			"  LIMIT $1",
			"  FOR UPDATE SKIP LOCKED",
			")",
		)
	}
	if spec.Serializes() {
		if spec.TenantScoped {
			claim = lines(
				"WITH due AS (",
				"  SELECT m.id FROM "+table+" AS m",
				"  WHERE "+queueDue(spec, "m.", "now()", "id"),
				"    AND m."+ir.TenantIDColumn+" IS NOT DISTINCT FROM (",
				"      SELECT m2."+ir.TenantIDColumn+" FROM "+table+" AS m2",
				"      WHERE "+queueDue(spec, "m2.", "now()", "id"),
				"      ORDER BY m2.due_at, m2.id",
				"      LIMIT 1",
				"    )",
				"  ORDER BY m.due_at, m.id",
				"  LIMIT $1",
				"  FOR UPDATE OF m SKIP LOCKED",
				")",
			)
		} else {
			claim = lines(
				"WITH due AS (",
				"  SELECT m.id FROM "+table+" AS m",
				"  WHERE "+queueDue(spec, "m.", "now()", "id"),
				"  ORDER BY m.due_at, m.id",
				"  LIMIT $1",
				"  FOR UPDATE OF m SKIP LOCKED",
				")",
			)
		}
	}
	s := QueueStatements{
		Insert: "INSERT INTO " + table,
		DueIn:  "clock_timestamp() + make_interval(secs => $1)",
		Slot:   fmt.Sprintf("SELECT pg_try_advisory_lock(hashtext(%s), $1::int)", QuoteLiteral(QueueDrainLock(spec.Table))),
		NextDue: fmt.Sprintf("SELECT EXTRACT(EPOCH FROM min(due_at) - clock_timestamp())::float8 FROM %s WHERE state = '%s' AND due_at > clock_timestamp()",
			table, ir.QueueStateReady),
		Expire: lines(
			fmt.Sprintf("UPDATE %s SET state = '%s', %s,", table, ir.QueueStateDead, unclaim),
			"  last_error = 'the claim of its last attempt expired before its handler finished', updated_at = now()",
			fmt.Sprintf("WHERE state = '%s' AND claim_expires_at <= now() AND attempts > $1", ir.QueueStateClaimed),
		),
		Claim: lines(
			claim,
			fmt.Sprintf("UPDATE %s AS q SET state = '%s', attempts = q.attempts + 1, claim_token = gen_random_uuid(),", table, ir.QueueStateClaimed),
			"  claim_expires_at = now() + make_interval(secs => $2), updated_at = now()",
			"FROM due WHERE q.id = due.id",
			"RETURNING "+returned,
		),
		Complete: complete,
		Fail: lines(
			"UPDATE "+table+" SET",
			fmt.Sprintf("  state = CASE WHEN attempts > $3 THEN '%s' ELSE '%s' END,", ir.QueueStateDead, ir.QueueStateReady),
			fmt.Sprintf("  due_at = CASE WHEN attempts > $3 THEN due_at ELSE now() + make_interval(secs => LEAST($4 * power(2, LEAST(attempts - 1, %d)), $6)) END,", queueBackoffDoublings),
			"  last_error = $5, "+unclaim+", updated_at = now()",
			claimed,
			"RETURNING state",
		),
		Extend: lines(
			"UPDATE "+table+" SET claim_expires_at = now() + make_interval(secs => $3), updated_at = now()",
			claimed,
		),
		Release: lines(
			fmt.Sprintf("UPDATE %s SET state = '%s', attempts = GREATEST(attempts - 1, 0), %s, updated_at = now()", table, ir.QueueStateReady, unclaim),
			claimed,
		),
		Prune: lines(
			"DELETE FROM "+table+" WHERE id IN (",
			"  SELECT id FROM "+table,
			fmt.Sprintf("  WHERE state = '%s' AND updated_at <= now() - make_interval(secs => $1)", ir.QueueStateDone),
			"  ORDER BY updated_at",
			"  LIMIT $2",
			"  FOR UPDATE SKIP LOCKED",
			")",
		),
	}
	if spec.Dedupes() {
		pending := queuePending(spec)
		s.Conflict = queueConflict(spec, "now()")
		s.Fail = lines(
			"UPDATE "+table+" SET",
			fmt.Sprintf("  state = CASE WHEN attempts > $3 THEN '%s' WHEN %s THEN '%s' ELSE '%s' END,", ir.QueueStateDead, pending, ir.QueueStateDone, ir.QueueStateReady),
			fmt.Sprintf("  due_at = CASE WHEN attempts > $3 OR %s THEN due_at ELSE now() + make_interval(secs => LEAST($4 * power(2, LEAST(attempts - 1, %d)), $6)) END,", pending, queueBackoffDoublings),
			"  last_error = $5, "+unclaim+", updated_at = now()",
			claimed,
			"RETURNING state",
		)
		s.Release = lines(
			fmt.Sprintf("UPDATE %s SET state = CASE WHEN %s THEN '%s' ELSE '%s' END,", table, pending, ir.QueueStateDone, ir.QueueStateReady),
			"  attempts = GREATEST(attempts - 1, 0), "+unclaim+", updated_at = now()",
			claimed,
		)
	}
	return s
}

// sqliteNow is the database's clock on SQLite as a queue's times hold it:
// RFC 3339 in UTC to the millisecond, the form sqlgen's SQLite default of
// CURRENT_TIMESTAMP writes (D27), so a queue's times compare as text.
const sqliteNow = "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')"

// SQLiteNow is the database's clock on SQLite as a queue's times hold it,
// for the statements of a plan that change a queue's messages (D80).
const SQLiteNow = sqliteNow

// sqliteIn is the database's clock on SQLite plus the seconds expression
// seconds, which may hold a fraction, in sqliteNow's form.
func sqliteIn(seconds string) string {
	return "strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (" + seconds + ") || ' seconds')"
}

// sqliteAgo is the database's clock on SQLite minus the seconds expression
// seconds, in sqliteNow's form.
func sqliteAgo(seconds string) string {
	return "strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-' || (" + seconds + ") || ' seconds')"
}

// sqliteUUID is a new version 4 UUID in its lowercase text, a claim's
// token: the expression sqlgen's SQLite model writes for
// gen_random_uuid(), evaluated once per row.
const sqliteUUID = "lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || " +
	"substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || " +
	"substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))"

// SQLiteQueueStatements are the statements of the queue spec describes, on
// SQLite (D53, amended):
// the claims of PostgresQueueStatements, with the same parameters by
// number (?1, ?2, ...), the same states, attempts, lease, backoff and
// retention, written for SQLite's one writer. SQLite has no FOR UPDATE
// SKIP LOCKED and needs none: each statement is one UPDATE or DELETE,
// which takes the database's write lock before it reads a row, so two
// workers that claim at once run one after the other, and the second sees
// what the first claimed. A claim is one UPDATE ... WHERE id IN (the due
// messages, oldest first, up to ?1) ... RETURNING, so no message is claimed
// twice and no transaction spans a round trip. The times are text in
// sqliteNow's form, which every statement writes and compares; the backoff
// doubles with a shift, since SQLite's power() is an optional extension,
// and its product turns to a REAL, not an overflow, past 2^63; and its cap
// ignores a NULL maximum, as Postgres's LEAST does, where SQLite's MIN would
// be NULL. A claim reads whether any message is due first (Due), so an idle
// poll takes no write lock. A claim's
// ID and token are the columns' text, lowercase, which the changes compare
// as text. A key's statements need no lock SQLite lacks (D80): one writer
// at a time reads every claim of the key and every ready message of it.
func SQLiteQueueStatements(spec QueueSpec) QueueStatements {
	return sqliteQueueStatements(spec, sqliteClock{})
}

// SQLiteQueueStatementsAt are SQLiteQueueStatements going by a time each
// takes, not the database's clock (D116): what a worker's drain runs, at
// the time its host gave it. Each statement but Insert and Conflict, which
// an enqueue runs, takes the time as its last parameter, numbered after
// its own (NextDue's and Due's ?1, Expire's ?2, Claim's, Complete's,
// Release's and Prune's ?3, Extend's ?4, Fail's ?7), as RFC 3339 text in UTC.
func SQLiteQueueStatementsAt(spec QueueSpec) QueueStatements {
	return sqliteQueueStatements(spec, sqliteClock{given: true})
}

// sqliteClock is the time a queue's statement on SQLite goes by: the
// database's clock, or one given as the statement's parameter numbered n.
type sqliteClock struct{ given bool }

// now is the time, in sqliteNow's form.
func (c sqliteClock) now(n int) string {
	if !c.given {
		return sqliteNow
	}
	return fmt.Sprintf("strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', ?%d)", n)
}

// in is the time plus the seconds expression seconds.
func (c sqliteClock) in(n int, seconds string) string {
	if !c.given {
		return sqliteIn(seconds)
	}
	return fmt.Sprintf("strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', ?%d, '+' || (%s) || ' seconds')", n, seconds)
}

// ago is the time less the seconds expression seconds.
func (c sqliteClock) ago(n int, seconds string) string {
	if !c.given {
		return sqliteAgo(seconds)
	}
	return fmt.Sprintf("strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', ?%d, '-' || (%s) || ' seconds')", n, seconds)
}

// sqliteQueueStatements are SQLiteQueueStatements by the clock c.
func sqliteQueueStatements(spec QueueSpec, c sqliteClock) QueueStatements {
	table, columns, keepDone := spec.Table, spec.Columns, spec.KeepDone
	returned := "id, claim_token, attempts"
	for _, c := range columns {
		returned += ", " + c
	}
	returned += ", traceparent"
	if spec.TenantScoped {
		returned += ", " + ir.TenantIDColumn
	}
	claimed := fmt.Sprintf("WHERE id = ?1 AND claim_token = ?2 AND state = '%s'", ir.QueueStateClaimed)
	unclaim := "claim_token = NULL, claim_expires_at = NULL"
	complete := lines("DELETE FROM "+table, claimed)
	if keepDone {
		complete = lines(
			fmt.Sprintf("UPDATE %s SET state = '%s', %s, updated_at = %s", table, ir.QueueStateDone, unclaim, c.now(3)),
			claimed,
		)
	}
	dueCond := fmt.Sprintf("(state = '%s' AND due_at <= %s) OR (state = '%s' AND claim_expires_at <= %s)", ir.QueueStateReady, c.now(3), ir.QueueStateClaimed, c.now(3))
	claimSQL := lines(
		fmt.Sprintf("UPDATE %s SET state = '%s', attempts = attempts + 1, claim_token = %s,", table, ir.QueueStateClaimed, sqliteUUID),
		"  claim_expires_at = "+c.in(3, "?2")+", updated_at = "+c.now(3),
		"WHERE id IN (",
		"  SELECT id FROM "+table,
		"  WHERE "+dueCond,
		"  ORDER BY due_at, id",
		"  LIMIT ?1",
		")",
		"RETURNING "+returned,
	)
	if spec.TenantScoped {
		claimSQL = lines(
			fmt.Sprintf("UPDATE %s SET state = '%s', attempts = attempts + 1, claim_token = %s,", table, ir.QueueStateClaimed, sqliteUUID),
			"  claim_expires_at = "+c.in(3, "?2")+", updated_at = "+c.now(3),
			"WHERE id IN (",
			"  SELECT id FROM "+table,
			"  WHERE ("+dueCond+")",
			"    AND "+ir.TenantIDColumn+" IS (",
			"      SELECT "+ir.TenantIDColumn+" FROM "+table,
			"      WHERE "+dueCond,
			"      ORDER BY due_at, id",
			"      LIMIT 1",
			"    )",
			"  ORDER BY due_at, id",
			"  LIMIT ?1",
			")",
			"RETURNING "+returned,
		)
	}
	s := QueueStatements{
		Insert: "INSERT INTO " + table,
		// An enqueue goes by the database's clock, whatever a drain's
		// statements go by.
		DueIn: sqliteIn("?1"),
		Expire: lines(
			fmt.Sprintf("UPDATE %s SET state = '%s', %s,", table, ir.QueueStateDead, unclaim),
			"  last_error = 'the claim of its last attempt expired before its handler finished', updated_at = "+c.now(2),
			fmt.Sprintf("WHERE state = '%s' AND claim_expires_at <= %s AND attempts > ?1", ir.QueueStateClaimed, c.now(2)),
		),
		Claim:    claimSQL,
		Complete: complete,
		Fail: lines(
			"UPDATE "+table+" SET",
			fmt.Sprintf("  state = CASE WHEN attempts > ?3 THEN '%s' ELSE '%s' END,", ir.QueueStateDead, ir.QueueStateReady),
			fmt.Sprintf("  due_at = CASE WHEN attempts > ?3 THEN due_at ELSE %s END,", c.in(7, fmt.Sprintf("COALESCE(MIN(%[1]s, ?6), %[1]s)", fmt.Sprintf("?4 * (1 << MIN(attempts - 1, %d))", queueBackoffDoublings)))),
			"  last_error = ?5, "+unclaim+", updated_at = "+c.now(7),
			claimed,
			"RETURNING state",
		),
		Extend: lines(
			"UPDATE "+table+" SET claim_expires_at = "+c.in(4, "?3")+", updated_at = "+c.now(4),
			claimed,
		),
		Release: lines(
			fmt.Sprintf("UPDATE %s SET state = '%s', attempts = MAX(attempts - 1, 0), %s, updated_at = %s", table, ir.QueueStateReady, unclaim, c.now(3)),
			claimed,
		),
		Prune: lines(
			"DELETE FROM "+table+" WHERE id IN (",
			"  SELECT id FROM "+table,
			fmt.Sprintf("  WHERE state = '%s' AND updated_at <= %s", ir.QueueStateDone, c.ago(3, "?1")),
			"  ORDER BY updated_at",
			"  LIMIT ?2",
			")",
		),
		NextDue: fmt.Sprintf("SELECT (julianday(min(due_at)) - julianday(%s)) * 86400.0 FROM %s WHERE state = '%s' AND due_at > %s",
			c.now(1), table, ir.QueueStateReady, c.now(1)),
		Due: lines(
			"SELECT 1 FROM "+table,
			fmt.Sprintf("WHERE (state = '%s' AND due_at <= %s) OR (state = '%s' AND claim_expires_at <= %s)", ir.QueueStateReady, c.now(1), ir.QueueStateClaimed, c.now(1)),
			"LIMIT 1",
		),
	}
	if spec.Serializes() {
		tie := "id"
		if spec.InOrder {
			tie = "rowid"
		}
		if spec.TenantScoped {
			s.Claim = lines(
				fmt.Sprintf("UPDATE %s SET state = '%s', attempts = attempts + 1, claim_token = %s,", table, ir.QueueStateClaimed, sqliteUUID),
				"  claim_expires_at = "+c.in(3, "?2")+", updated_at = "+c.now(3),
				"WHERE id IN (",
				"  SELECT m.id FROM "+table+" AS m",
				"  WHERE "+queueDue(spec, "m.", c.now(3), tie),
				"    AND m."+ir.TenantIDColumn+" IS (",
				"      SELECT m2."+ir.TenantIDColumn+" FROM "+table+" AS m2",
				"      WHERE "+queueDue(spec, "m2.", c.now(3), tie),
				"      ORDER BY m2.due_at, m2."+tie,
				"      LIMIT 1",
				"    )",
				"  ORDER BY m.due_at, m."+tie,
				"  LIMIT ?1",
				")",
				"RETURNING "+returned,
			)
		} else {
			s.Claim = lines(
				fmt.Sprintf("UPDATE %s SET state = '%s', attempts = attempts + 1, claim_token = %s,", table, ir.QueueStateClaimed, sqliteUUID),
				"  claim_expires_at = "+c.in(3, "?2")+", updated_at = "+c.now(3),
				"WHERE id IN (",
				"  SELECT m.id FROM "+table+" AS m",
				"  WHERE "+queueDue(spec, "m.", c.now(3), tie),
				"  ORDER BY m.due_at, m."+tie,
				"  LIMIT ?1",
				")",
				"RETURNING "+returned,
			)
		}
		s.Due = lines(
			"SELECT 1 FROM "+table+" AS m",
			"WHERE "+queueDue(spec, "m.", c.now(1), tie),
			"LIMIT 1",
		)
	}
	if spec.Dedupes() {
		pending := queuePending(spec)
		s.Conflict = queueConflict(spec, sqliteNow)
		s.Fail = lines(
			"UPDATE "+table+" SET",
			fmt.Sprintf("  state = CASE WHEN attempts > ?3 THEN '%s' WHEN %s THEN '%s' ELSE '%s' END,", ir.QueueStateDead, pending, ir.QueueStateDone, ir.QueueStateReady),
			fmt.Sprintf("  due_at = CASE WHEN attempts > ?3 OR %s THEN due_at ELSE %s END,", pending, c.in(7, fmt.Sprintf("COALESCE(MIN(%[1]s, ?6), %[1]s)", fmt.Sprintf("?4 * (1 << MIN(attempts - 1, %d))", queueBackoffDoublings)))),
			"  last_error = ?5, "+unclaim+", updated_at = "+c.now(7),
			claimed,
			"RETURNING state",
		)
		s.Release = lines(
			fmt.Sprintf("UPDATE %s SET state = CASE WHEN %s THEN '%s' ELSE '%s' END,", table, pending, ir.QueueStateDone, ir.QueueStateReady),
			fmt.Sprintf("  attempts = MAX(attempts - 1, 0), %s, updated_at = %s", unclaim, c.now(3)),
			claimed,
		)
	}
	return s
}

// All are the statements by name, in the order the struct declares them,
// for the generators that write each and the tests that compare them;
// Conflict only for a queue that has one, and Due only where the dialect
// has one.
func (s QueueStatements) All() []NamedStatement {
	all := []NamedStatement{{"insert", s.Insert}, {"dueIn", s.DueIn}}
	if s.Conflict != "" {
		all = append(all, NamedStatement{"conflict", s.Conflict})
	}
	all = append(all,
		NamedStatement{"expire", s.Expire}, NamedStatement{"claim", s.Claim}, NamedStatement{"complete", s.Complete},
		NamedStatement{"fail", s.Fail}, NamedStatement{"extend", s.Extend}, NamedStatement{"release", s.Release}, NamedStatement{"prune", s.Prune},
	)
	if s.Slot != "" {
		all = append(all, NamedStatement{"slot", s.Slot})
	}
	if s.NextDue != "" {
		all = append(all, NamedStatement{"nextDue", s.NextDue})
	}
	if s.Due != "" {
		all = append(all, NamedStatement{"due", s.Due})
	}
	return all
}

// QueueDrainLock is the name of the advisory locks the workers that drain
// the queue of a table take (QueueStatements.Slot, D145): the first key of
// each lock is its hash, and the second the slot.
func QueueDrainLock(table string) string {
	return "superschematic.drain." + table
}

// NamedStatement is one of a queue's statements with its name, lower case.
type NamedStatement struct {
	Name string
	SQL  string
}

// lines joins a statement's lines.
func lines(l ...string) string { return strings.Join(l, "\n") }

// The kinds of JSON value a queue's JSON column holds for its field's type,
// which the TypeScript client holds a claimed row to, as Go's and Rust's
// types do: an object for a @jsonField type, a struct or a map, a list for
// a list of them or a list of lists.
const (
	QueueJSONObject = "object"
	QueueJSONList   = "list"
)

// QueueJSONShape is the kind of JSON value the JSON column of a field of
// type ref holds, one of the QueueJSON constants, or "" for a JSON scalar,
// which holds any value. structType says whether ref names a type of the
// schema, a struct, rather than a scalar or an enum.
func QueueJSONShape(ref ir.TypeRef, structType bool) string {
	switch {
	case ref.IsMap:
		return QueueJSONObject
	case ref.IsArray:
		return QueueJSONList
	case structType:
		return QueueJSONObject
	}
	return ""
}

// The kinds of value a queue's column, or each element of a list column,
// holds that a client converts on SQLite (D53, amended), where the column
// is TEXT or INTEGER: a UUID, written in its lowercase hyphenated text; a
// timestamp, written in RFC 3339 in UTC; and a boolean, written as 1 or 0
// in a column and as true or false in a list's JSON. The generators mark a
// field of each kind in a queue's definition, so the Go, TypeScript and
// Rust clients convert alike.
const (
	QueueKindUUID      = "uuid"
	QueueKindTimestamp = "timestamp"
	QueueKindBoolean   = "boolean"
)

// QueueKindOf is the kind of value a column of SQL type sqlType holds, or
// of each element of a list of it, as a client converts it on SQLite: one
// of the QueueKind constants, or "" for a value that crosses as it is
// (text, a number, a date's text, a wall date-time's text, a duration's
// text). A TIMESTAMP, which has no zone, is a wall date-time and no
// timestamp here: RFC 3339 in UTC would give it one.
func QueueKindOf(sqlType string) string {
	switch queueBaseType(sqlType) {
	case "UUID":
		return QueueKindUUID
	case "TIMESTAMPTZ", "TIMESTAMP WITH TIME ZONE":
		return QueueKindTimestamp
	case "BOOLEAN", "BOOL":
		return QueueKindBoolean
	}
	return ""
}

// SQLiteQueueRefusal says why a queue's SQLite clients cannot hold a field
// whose column, or each element of whose list, is of SQL type sqlType, or
// is "" when they can: SQLite has no storage for a POINT or the PostGIS
// types, and bytes, a BLOB, have no one form the three clients' messages
// share. A vector, or a list of them, is the JSON text of its numbers on
// SQLite (#662), which the clients hold as JSON (IsVectorType and
// IsVectorArrayType).
func SQLiteQueueRefusal(sqlType string) string {
	switch base := queueBaseType(sqlType); base {
	case "POINT", "GEOGRAPHY", "GEOMETRY", "LTREE":
		return fmt.Sprintf("is a %s column, which SQLite has no storage for", base)
	case "BYTEA":
		return "is a BYTEA column, a BLOB on SQLite, which the SQLite queue clients do not hold yet"
	}
	return ""
}

// IsBinaryType reports whether a column of SQL type sqlType holds bytes, a
// BYTEA (a BLOB on SQLite), or a list of them.
func IsBinaryType(sqlType string) bool {
	return queueBaseType(sqlType) == "BYTEA"
}

// HasEquality reports whether Postgres compares two values of a column of
// SQL type sqlType with =, and so with IS DISTINCT FROM: a POINT and the
// PostGIS types, GEOGRAPHY and GEOMETRY, with or without their modifiers,
// and lists of them, have no equality operator.
func HasEquality(sqlType string) bool {
	switch queueBaseType(sqlType) {
	case "POINT", "GEOGRAPHY", "GEOMETRY":
		return false
	}
	return true
}

// queueBaseType is a SQL type without its length or precision and its
// array brackets, in upper case: VARCHAR(255)[] is VARCHAR.
func queueBaseType(sqlType string) string {
	t := strings.ToUpper(strings.TrimSpace(sqlType))
	t = strings.TrimSuffix(t, "[]")
	if i := strings.IndexByte(t, '('); i >= 0 {
		t = strings.TrimSpace(t[:i])
	}
	return t
}
