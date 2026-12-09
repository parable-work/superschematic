package pgcheck

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// wakeTable is the wake table of the create.sql the test applies, whose
// outputs.sql.behaviorWake names the schema coordination.
const wakeTable = `"coordination"."behavior_wake"`

// wakeHarness is a scratch database with fixture-reactions-db applied in
// two schemas, a role that writes them and a role that drains them.
type wakeHarness struct {
	t      *testing.T
	ctx    context.Context
	admin  *pgx.Conn
	writer string
	poller string
}

// connect opens a connection to the harness's database whose search_path
// is path, as role when it names one.
func (h *wakeHarness) connect(path, role string) *pgx.Conn {
	h.t.Helper()
	config := h.admin.Config().Copy()
	config.RuntimeParams["search_path"] = path
	conn, err := pgx.ConnectConfig(h.ctx, config)
	if err != nil {
		h.t.Fatalf("connect: %v", err)
	}
	h.t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if role != "" {
		mustExec(h.t, h.ctx, conn, "SET ROLE "+pgx.Identifier{role}.Sanitize())
	}
	return conn
}

// due reads a queue's wake row through conn, and whether there is one.
func (h *wakeHarness) due(q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, schema, queue string) (time.Time, bool) {
	h.t.Helper()
	var at time.Time
	err := q.QueryRow(h.ctx, `SELECT next_due_at FROM `+wakeTable+` WHERE schema_name = $1 AND queue_name = $2`, schema, queue).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false
	}
	if err != nil {
		h.t.Fatalf("read the wake row of %s.%s: %v", schema, queue, err)
	}
	return at, true
}

// arm writes a deadline of a cycle due at at, as the behaviors' store arms
// one: a ready message of the cycle's deadline queue.
func arm(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, table string, at time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO `+table+` (row_key, use_id, "name", at, due_at) VALUES (gen_random_uuid(), 'Timers', 'due', $1, $2)`, at.UnixMilli(), at)
	return err
}

func newWakeHarness(t *testing.T, ctx context.Context) *wakeHarness {
	t.Helper()
	admin := scratchDatabase(t, ctx, "superschematic_behavior_wake")
	suffix := fmt.Sprint(time.Now().UnixNano())
	h := &wakeHarness{t: t, ctx: ctx, admin: admin, writer: "wake_writer_" + suffix, poller: "wake_poller_" + suffix}
	for _, role := range []string{h.writer, h.poller} {
		mustExec(t, ctx, admin, "CREATE ROLE "+pgx.Identifier{role}.Sanitize()+" NOLOGIN")
		t.Cleanup(func() {
			if _, err := admin.Exec(context.Background(), "DROP OWNED BY "+pgx.Identifier{role}.Sanitize()+"; DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize()); err != nil {
				t.Errorf("drop role %s: %v", role, err)
			}
		})
	}
	create := readSQL(t, "create.sql")
	for _, schema := range []string{"app_one", "app_two"} {
		mustExec(t, ctx, admin, "CREATE SCHEMA "+schema)
		// The DDL is applied with the one schema on the search_path.
		execScript(t, ctx, h.connect(schema, ""), "create.sql in "+schema, create)
		mustExec(t, ctx, admin, fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s, %s", schema, h.writer, h.poller))
		mustExec(t, ctx, admin, fmt.Sprintf("GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %s TO %s, %s", schema, h.writer, h.poller))
	}
	return h
}

// grantWake gives the roles what the docs say each needs on the wake
// table: the writer USAGE on the schema and SELECT, INSERT and UPDATE, the
// poller USAGE and SELECT and UPDATE.
func (h *wakeHarness) grantWake() {
	h.t.Helper()
	mustExec(h.t, h.ctx, h.admin, fmt.Sprintf("GRANT USAGE ON SCHEMA coordination TO %s, %s", h.writer, h.poller))
	mustExec(h.t, h.ctx, h.admin, fmt.Sprintf("GRANT SELECT, INSERT, UPDATE ON %s TO %s", wakeTable, h.writer))
	mustExec(h.t, h.ctx, h.admin, fmt.Sprintf("GRANT SELECT, UPDATE ON %s TO %s", wakeTable, h.poller))
}

// TestBehaviorWakeOnPostgres applies fixture-reactions-db's create.sql,
// built with outputs.sql.behaviorWake, in two schemas of one database, each
// with that schema alone on the search_path, and checks the wake table
// (#1095):
//
//   - a write that enqueues a change, a project's insert, which the
//     project's change trigger writes, and one that arms a deadline, a
//     ready message of the cycle's deadline queue, each lower their queue's
//     row in the writer's own transaction: the row is the transaction's
//     once its deferred trigger fires, no other session sees it before the
//     commit, and it is there after it;
//   - a rollback leaves no row;
//   - the row is the queue's own schema's, the trigger's table's, with the
//     writer's search_path naming no application schema at all, and two
//     schemas each have their own;
//   - the row holds the earliest due time of the writes, in any order;
//   - a writer that has not committed holds no lock another waits for, and
//     the earlier of two writers' times is kept whichever commits first;
//   - writers that lower two queues' rows in opposite orders, committing at
//     once, do not deadlock;
//   - a settle moves a drained queue's row to the next time a message is
//     due, a claimed one's claim expiry among them, or to infinity, leaves
//     a row a writer holds, and under writers and settles at once no row is
//     ever later than a ready message's due time;
//   - the writer needs USAGE on the coordination schema and SELECT, INSERT
//     and UPDATE on the table, and without them its commit fails;
//   - drop.sql deletes its schema's rows and leaves the table.
//
// TestBehaviorWakeCreateSQLOnPostgres in the sqlgen package runs it with
// PGCHECK_DATABASE_URL and PGCHECK_SQL_DIR.
func TestBehaviorWakeOnPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	h := newWakeHarness(t, ctx)
	base := time.Now().Add(24 * time.Hour).Truncate(time.Millisecond)

	t.Run("a writer without the rights fails at its commit", func(t *testing.T) {
		conn := h.connect("app_one", h.writer)
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO project ("name", status) VALUES ('No rights', 'planned')`); err != nil {
			t.Fatalf("the write itself fails, before the commit: %v", err)
		}
		err = tx.Commit(ctx)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Fatalf("commit = %v, want insufficient_privilege (42501) on the coordination schema", err)
		}
		if n := count(t, ctx, h.admin, `SELECT count(*) FROM app_one.project`); n != 0 {
			t.Fatalf("the project of the failed commit is there: %d", n)
		}
	})
	h.grantWake()

	t.Run("a change's row commits with its write", func(t *testing.T) {
		conn := h.connect("app_one", h.writer)
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `INSERT INTO project ("name", status) VALUES ('Launch', 'planned')`); err != nil {
			t.Fatal(err)
		}
		var message time.Time
		if err := tx.QueryRow(ctx, `SELECT due_at FROM project_change_queue`).Scan(&message); err != nil {
			t.Fatalf("the change trigger wrote no message: %v", err)
		}
		// The trigger is deferred to the commit; firing it now shows the
		// row is the transaction's own.
		if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
			t.Fatal(err)
		}
		inside, ok := h.due(tx, "app_one", "project_change_queue")
		if !ok || !inside.Equal(message) {
			t.Fatalf("inside the transaction the row is %v (%v), want the message's due time %v", inside, ok, message)
		}
		if at, ok := h.due(h.admin, "app_one", "project_change_queue"); ok {
			t.Fatalf("another session sees the row before the commit: %v", at)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		after, ok := h.due(h.admin, "app_one", "project_change_queue")
		if !ok || !after.Equal(message) {
			t.Fatalf("after the commit the row is %v (%v), want %v", after, ok, message)
		}
	})

	t.Run("a deadline's row commits with its arming, with no statement of the transaction", func(t *testing.T) {
		conn := h.connect("app_one", h.writer)
		if err := arm(ctx, conn, "cycle_deadline_queue", base.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		at, ok := h.due(h.admin, "app_one", "cycle_deadline_queue")
		if !ok || !at.Equal(base.Add(2*time.Hour)) {
			t.Fatalf("the row is %v (%v), want the deadline %v", at, ok, base.Add(2*time.Hour))
		}
		// An earlier deadline lowers it, and a later one leaves it.
		for _, offset := range []time.Duration{time.Hour, 3 * time.Hour} {
			if err := arm(ctx, conn, "cycle_deadline_queue", base.Add(offset)); err != nil {
				t.Fatal(err)
			}
		}
		if at, _ := h.due(h.admin, "app_one", "cycle_deadline_queue"); !at.Equal(base.Add(time.Hour)) {
			t.Fatalf("the row is %v, want the earliest deadline %v", at, base.Add(time.Hour))
		}
	})

	t.Run("a rollback leaves no row", func(t *testing.T) {
		conn := h.connect("app_two", h.writer)
		for _, fire := range []bool{false, true} {
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO project ("name", status) VALUES ('Dropped', 'planned')`); err != nil {
				t.Fatal(err)
			}
			if err := arm(ctx, tx, "cycle_deadline_queue", base); err != nil {
				t.Fatal(err)
			}
			if fire {
				if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
					t.Fatal(err)
				}
				if _, ok := h.due(tx, "app_two", "cycle_deadline_queue"); !ok {
					t.Fatal("the fired trigger wrote no row inside the transaction")
				}
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if n := count(t, ctx, h.admin, `SELECT count(*) FROM `+wakeTable+` WHERE schema_name = 'app_two'`); n != 0 {
				t.Fatalf("a rollback (fired: %v) left %d rows of app_two", fire, n)
			}
		}
	})

	t.Run("the row is the table's schema's, whatever the search_path", func(t *testing.T) {
		before, _ := h.due(h.admin, "app_one", "project_change_queue")
		// No application schema is on the writer's search_path.
		conn := h.connect("pg_catalog", h.writer)
		mustExec(t, ctx, conn, `INSERT INTO app_two.project ("name", status) VALUES ('Second', 'planned')`)
		if err := arm(ctx, conn, "app_two.cycle_deadline_queue", base.Add(5*time.Hour)); err != nil {
			t.Fatal(err)
		}
		var rows []string
		found, err := h.admin.Query(ctx, `SELECT schema_name || '.' || queue_name FROM `+wakeTable+` ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		if rows, err = pgx.CollectRows(found, pgx.RowTo[string]); err != nil {
			t.Fatal(err)
		}
		if got, want := strings.Join(rows, " "), "app_one.cycle_deadline_queue app_one.project_change_queue app_two.cycle_deadline_queue app_two.project_change_queue"; got != want {
			t.Fatalf("rows = %s\nwant   %s", got, want)
		}
		if at, _ := h.due(h.admin, "app_two", "cycle_deadline_queue"); !at.Equal(base.Add(5 * time.Hour)) {
			t.Fatalf("app_two's deadline row is %v, want %v", at, base.Add(5*time.Hour))
		}
		if at, _ := h.due(h.admin, "app_one", "cycle_deadline_queue"); !at.Equal(base.Add(time.Hour)) {
			t.Fatalf("app_one's deadline row moved to %v with app_two's write", at)
		}
		if at, _ := h.due(h.admin, "app_one", "project_change_queue"); !at.Equal(before) {
			t.Fatalf("app_one's change row moved from %v to %v with app_two's write", before, at)
		}
		for _, never := range []string{"public", "pg_catalog"} {
			if n := count(t, ctx, h.admin, `SELECT count(*) FROM `+wakeTable+` WHERE schema_name = $1`, never); n != 0 {
				t.Fatalf("%d rows name the schema %s", n, never)
			}
		}
	})

	t.Run("a writer that has not committed blocks no other, and the earlier time is kept", func(t *testing.T) {
		long, quick := h.connect("app_one", h.writer), h.connect("app_one", h.writer)
		mustExec(t, ctx, quick, `SET lock_timeout = '3s'`)
		for _, round := range []struct {
			name        string
			long, quick time.Duration
		}{
			{"the long writer's time is the later", -1 * time.Hour, -2 * time.Hour},
			{"the long writer's time is the earlier", -4 * time.Hour, -3 * time.Hour},
		} {
			tx, err := long.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := arm(ctx, tx, "cycle_deadline_queue", base.Add(round.long)); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO project ("name", status) VALUES ('Long', 'planned')`); err != nil {
				t.Fatal(err)
			}
			// The other writer arms the same queue and commits while the
			// first is open.
			if err := arm(ctx, quick, "cycle_deadline_queue", base.Add(round.quick)); err != nil {
				t.Fatalf("%s: the second writer waited for the first: %v", round.name, err)
			}
			mustExec(t, ctx, quick, `INSERT INTO project ("name", status) VALUES ('Quick', 'planned')`)
			if at, _ := h.due(h.admin, "app_one", "cycle_deadline_queue"); !at.Equal(base.Add(round.quick)) {
				t.Fatalf("%s: with the long writer open the row is %v, want the quick writer's %v", round.name, at, base.Add(round.quick))
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			want := base.Add(min(round.long, round.quick))
			if at, _ := h.due(h.admin, "app_one", "cycle_deadline_queue"); !at.Equal(want) {
				t.Fatalf("%s: the row is %v, want the earlier time %v", round.name, at, want)
			}
		}
	})

	settle := func(conn *pgx.Conn, queue string) (time.Time, bool) {
		t.Helper()
		// It answers the row's new time, infinity for an idle queue, or
		// NULL for a row it left.
		var at *time.Time
		var settled bool
		if err := conn.QueryRow(ctx, `SELECT CASE WHEN s.at = 'infinity' THEN NULL ELSE s.at END, s.at IS NOT NULL FROM (SELECT behavior_wake_settle($1) AS at) AS s`, queue).Scan(&at, &settled); err != nil {
			t.Fatalf("settle %s: %v", queue, err)
		}
		if at == nil {
			return time.Time{}, settled
		}
		return *at, settled
	}
	infinite := func(schema, queue string) bool {
		t.Helper()
		return count(t, ctx, h.admin, `SELECT count(*) FROM `+wakeTable+` WHERE schema_name = $1 AND queue_name = $2 AND next_due_at = 'infinity'`, schema, queue) == 1
	}

	t.Run("a settle moves a drained queue's row", func(t *testing.T) {
		poller := h.connect("pg_catalog", h.poller)
		mustExec(t, ctx, poller, `SET search_path = app_two`)
		// A message that is still ready keeps the row at its due time.
		if at, ok := settle(poller, "cycle_deadline_queue"); !ok || !at.Equal(base.Add(5*time.Hour)) {
			t.Fatalf("a settle with a ready message = %v (%v), want its due time %v", at, ok, base.Add(5*time.Hour))
		}
		// A claimed one is due again when its claim expires.
		expires := base.Add(7 * time.Hour)
		mustExec(t, ctx, h.admin, `UPDATE app_two.cycle_deadline_queue SET state = 'claimed', claim_expires_at = $1, claim_token = gen_random_uuid()`, expires)
		if at, ok := settle(poller, "cycle_deadline_queue"); !ok || !at.Equal(expires) {
			t.Fatalf("a settle with a claimed message = %v (%v), want its claim's expiry %v", at, ok, expires)
		}
		// A queue with neither is idle: its row is infinity, and no
		// longer due.
		mustExec(t, ctx, h.admin, `UPDATE app_two.cycle_deadline_queue SET state = 'done'`)
		if _, ok := settle(poller, "cycle_deadline_queue"); !ok || !infinite("app_two", "cycle_deadline_queue") {
			t.Fatal("a settle of a drained queue did not move its row to infinity")
		}
		if n := count(t, ctx, h.admin, `SELECT count(*) FROM `+wakeTable+` WHERE schema_name = 'app_two' AND queue_name = 'cycle_deadline_queue' AND next_due_at <= now() + interval '10 years'`); n != 0 {
			t.Fatal("the drained queue's row still reads as due")
		}
		// The next message lowers it again.
		if err := arm(ctx, h.connect("app_two", h.writer), "cycle_deadline_queue", base.Add(6*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if at, _ := h.due(h.admin, "app_two", "cycle_deadline_queue"); !at.Equal(base.Add(6 * time.Hour)) {
			t.Fatalf("after an idle queue's next message the row is %v, want %v", at, base.Add(6*time.Hour))
		}
		// A queue of another name, and a transaction that is not read
		// committed, are refused.
		if _, err := poller.Exec(ctx, `SELECT behavior_wake_settle('project')`); err == nil {
			t.Error("a settle of a table that is no behavior queue was not refused")
		}
		tx, err := poller.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT behavior_wake_settle('cycle_deadline_queue')`); err == nil {
			t.Error("a settle in a repeatable read transaction was not refused")
		}
		_ = tx.Rollback(ctx)
	})

	t.Run("a settle leaves a row a writer holds", func(t *testing.T) {
		writer, poller := h.connect("app_two", h.writer), h.connect("app_two", h.poller)
		mustExec(t, ctx, poller, `SET lock_timeout = '3s'`)
		tx, err := writer.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		// The writer's message is later than the row, which it leaves and
		// holds FOR KEY SHARE from where its trigger fires to its commit.
		if err := arm(ctx, tx, "cycle_deadline_queue", base.Add(9*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
			t.Fatal(err)
		}
		// The queue is drained of what the settle sees: without the
		// writer's lock it would move the row to infinity, past the
		// writer's message.
		mustExec(t, ctx, h.admin, `UPDATE app_two.cycle_deadline_queue SET state = 'done'`)
		if at, ok := settle(poller, "cycle_deadline_queue"); ok {
			t.Fatalf("a settle moved a row a writer holds to %v", at)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if at, ok := settle(poller, "cycle_deadline_queue"); !ok || !at.Equal(base.Add(9*time.Hour)) {
			t.Fatalf("after the writer's commit a settle = %v (%v), want its message's due time %v", at, ok, base.Add(9*time.Hour))
		}
	})

	t.Run("writers of two queues in opposite orders do not deadlock, and no row is late", func(t *testing.T) {
		const writers, rounds = 6, 30
		var wg sync.WaitGroup
		errs := make(chan error, writers+1)
		stop := make(chan struct{})
		for w := range writers {
			conn := h.connect("app_one", h.writer)
			wg.Go(func() {
				for round := range rounds {
					tx, err := conn.Begin(ctx)
					if err != nil {
						errs <- err
						return
					}
					at := base.Add(-time.Duration(rand.IntN(1000)) * time.Minute)
					steps := []func() error{
						func() error { return arm(ctx, tx, "cycle_deadline_queue", at) },
						func() error {
							_, err := tx.Exec(ctx, `INSERT INTO project ("name", status) VALUES ('Burst', 'planned')`)
							return err
						},
					}
					if (w+round)%2 == 1 {
						steps[0], steps[1] = steps[1], steps[0]
					}
					for _, step := range steps {
						if err := step(); err != nil {
							_ = tx.Rollback(ctx)
							errs <- fmt.Errorf("writer %d, round %d: %w", w, round, err)
							return
						}
					}
					if err := tx.Commit(ctx); err != nil {
						errs <- fmt.Errorf("writer %d, round %d: commit: %w", w, round, err)
						return
					}
				}
			})
		}
		// A worker drains and settles both queues while they write, which
		// sends writers down the path that lowers a row again and again.
		poller := h.connect("app_one", h.poller)
		settled := make(chan struct{})
		go func() {
			defer close(settled)
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, queue := range []string{"cycle_deadline_queue", "project_change_queue"} {
					if _, err := poller.Exec(ctx, `UPDATE `+queue+` SET state = 'done' WHERE state = 'ready' AND id IN (SELECT id FROM `+queue+` WHERE state = 'ready' ORDER BY due_at LIMIT 5)`); err != nil {
						errs <- fmt.Errorf("drain %s: %w", queue, err)
						return
					}
					if _, err := poller.Exec(ctx, `SELECT behavior_wake_settle($1)`, queue); err != nil {
						errs <- fmt.Errorf("settle %s: %w", queue, err)
						return
					}
				}
			}
		}()
		wg.Wait()
		close(stop)
		<-settled
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		// Every ready message is due no earlier than its queue's row.
		for _, queue := range []string{"cycle_deadline_queue", "project_change_queue"} {
			var late int
			if err := h.admin.QueryRow(ctx, `SELECT count(*) FROM app_one.`+queue+` AS m WHERE m.state = 'ready' AND NOT EXISTS (SELECT 1 FROM `+wakeTable+` AS w WHERE w.schema_name = 'app_one' AND w.queue_name = $1 AND w.next_due_at <= m.due_at)`, queue).Scan(&late); err != nil {
				t.Fatal(err)
			}
			if late != 0 {
				t.Errorf("%d ready messages of %s are due before their queue's row: a wake is lost", late, queue)
			}
			if n := count(t, ctx, h.admin, `SELECT count(*) FROM app_one.`+queue+` WHERE state = 'ready'`); n == 0 {
				t.Logf("%s was drained to nothing: its invariant was checked on no message", queue)
			}
		}
	})

	t.Run("a role that may create nothing applies the statement to a database that has the table", func(t *testing.T) {
		create := readSQL(t, "create.sql")
		from := strings.Index(create, "DO $wake$")
		to := strings.Index(create, "$wake$;")
		if from < 0 || to < from {
			t.Fatal("create.sql holds no statement that creates the wake table")
		}
		mustExec(t, ctx, h.admin, "CREATE SCHEMA app_three")
		mustExec(t, ctx, h.admin, fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA app_three TO %s", h.writer))
		// The writer may create a function in its schema, and neither a
		// schema in the database nor a table in the coordination schema.
		if n := count(t, ctx, h.admin, `SELECT count(*) WHERE has_database_privilege($1, current_database(), 'CREATE') OR has_schema_privilege($1, 'coordination', 'CREATE')`, h.writer); n != 0 {
			t.Fatal("the writer may create a schema or a table of the coordination schema")
		}
		conn := h.connect("app_three", h.writer)
		execScript(t, ctx, conn, "the wake statement", create[from:to+len("$wake$;")])
		if n := count(t, ctx, h.admin, `SELECT count(*) FROM pg_proc AS p JOIN pg_namespace AS n ON n.oid = p.pronamespace WHERE n.nspname = 'app_three' AND p.proname = 'behavior_wake_settle'`); n != 1 {
			t.Fatalf("app_three has %d settle functions, want 1", n)
		}
	})

	t.Run("drop.sql deletes its schema's rows and leaves the table", func(t *testing.T) {
		execScript(t, ctx, h.connect("app_two", ""), "drop.sql in app_two", readSQL(t, "drop.sql"))
		if n := count(t, ctx, h.admin, `SELECT count(*) FROM `+wakeTable+` WHERE schema_name = 'app_two'`); n != 0 {
			t.Fatalf("drop.sql left %d rows of app_two", n)
		}
		if n := count(t, ctx, h.admin, `SELECT count(*) FROM `+wakeTable+` WHERE schema_name = 'app_one'`); n != 2 {
			t.Fatalf("drop.sql in app_two left %d rows of app_one, want its 2", n)
		}
		// It applies again, to a schema that is already dropped.
		execScript(t, ctx, h.connect("app_two", ""), "drop.sql in app_two again", readSQL(t, "drop.sql"))
	})
}

// count reads one count.
func count(t *testing.T, ctx context.Context, conn *pgx.Conn, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}
