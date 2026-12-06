package pgcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// rightsCase is one queue-writing trigger function TestQueueTriggerRightsOnPostgres
// checks: Function is its name, Table the table it is the trigger function
// of and Queue the queue table it writes, each as SQL writes it, without a
// schema. Setup runs as the owner before the checks and stays. Write is a
// write of Table that makes the function insert, with every name it holds
// qualified by the schema app; the writer role may write Table and read
// each of Reads, and holds no right on Queue.
type rightsCase struct {
	Function string   `json:"function"`
	Table    string   `json:"table"`
	Queue    string   `json:"queue"`
	Setup    []string `json:"setup"`
	Write    string   `json:"write"`
	Reads    []string `json:"reads"`
}

// rightsSchema is the schema the test applies create.sql in, chosen when it
// is applied as a deployment chooses its own.
const rightsSchema = "app"

// TestQueueTriggerRightsOnPostgres applies a create.sql in a schema chosen
// when it is applied and checks each queue-writing trigger function
// PGCHECK_RIGHTS names (D103): a table's change trigger, a recurring
// table's trigger on the row its relative recurrence reads, and
// @enqueueOnChange's. Each runs with its owner's rights on a search_path
// that names the schemas create.sql was applied with and pg_temp last, so
//
//   - a role that may write the table and holds no right on the queue
//     writes the table, and the message appears;
//   - a session whose search_path does not reach the queue's schema writes
//     the table, and the message appears, its search_path left as it was;
//   - a writer's temporary table named as the queue, with a default that
//     would run the writer's code with the owner's rights, and its
//     temporary types named as the function's, are never reached: the
//     message goes to the queue;
//   - the function refuses to run as the trigger of another table, which
//     a writer would use to write the queue messages of its own making.
//
// TestQueueTriggerRightsCreateSQLOnPostgres in the sqlgen package runs it
// with PGCHECK_DATABASE_URL, PGCHECK_SQL_DIR and PGCHECK_RIGHTS.
func TestQueueTriggerRightsOnPostgres(t *testing.T) {
	var cases []rightsCase
	if err := json.Unmarshal([]byte(env(t, "PGCHECK_RIGHTS")), &cases); err != nil || len(cases) == 0 {
		t.Fatalf("PGCHECK_RIGHTS names no case: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// A role belongs to the cluster: it is dropped after the scratch
	// database, which holds everything it was granted.
	adminURL := env(t, "PGCHECK_DATABASE_URL")
	writer := fmt.Sprintf("pgcheck_writer_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		admin, err := pgx.Connect(context.Background(), adminURL)
		if err != nil {
			t.Errorf("connect to drop %s: %v", writer, err)
			return
		}
		defer func() { _ = admin.Close(context.Background()) }()
		if _, err := admin.Exec(context.Background(), "DROP ROLE IF EXISTS "+writer); err != nil {
			t.Errorf("drop role: %v", err)
		}
	})
	conn := scratchDatabase(t, ctx, "superschematic_trigger_rights")
	mustExec(t, ctx, conn, "CREATE ROLE "+writer+" NOLOGIN")
	mustExec(t, ctx, conn, "CREATE SCHEMA "+rightsSchema)

	// create.sql names no schema: its tables, queues and functions land in
	// the first schema of the search_path it is applied with.
	applied := rightsSchema + ", public"
	mustExec(t, ctx, conn, "SET search_path = "+applied)
	execScript(t, ctx, conn, "create.sql", readSQL(t, "create.sql"))
	mustExec(t, ctx, conn, "GRANT USAGE ON SCHEMA "+rightsSchema+" TO "+writer)

	// Every function create.sql made to run with its owner's rights pins
	// that search_path, pg_temp last, and each case's function is one.
	rows, err := conn.Query(ctx, `SELECT proname, coalesce(array_to_string(proconfig, ';'), '') FROM pg_proc WHERE pronamespace = $1::regnamespace AND prosecdef ORDER BY proname`, rightsSchema)
	if err != nil {
		t.Fatal(err)
	}
	definers := map[string]string{}
	for rows.Next() {
		var name, config string
		if err := rows.Scan(&name, &config); err != nil {
			t.Fatal(err)
		}
		definers[name] = config
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	pinned := "search_path=" + applied + ", pg_temp"
	for name, config := range definers {
		if config != pinned {
			t.Errorf("%s runs with its owner's rights on %q, want %q", name, config, pinned)
		}
	}

	for _, c := range cases {
		t.Run(c.Function, func(t *testing.T) {
			if _, ok := definers[c.Function]; !ok {
				t.Fatalf("%s does not run with its owner's rights: the functions that do are %v", c.Function, definers)
			}
			table, queue := rightsSchema+"."+c.Table, rightsSchema+"."+c.Queue
			for _, statement := range c.Setup {
				mustExec(t, ctx, conn, statement)
			}
			mustExec(t, ctx, conn, "GRANT SELECT, INSERT, UPDATE, DELETE ON "+table+" TO "+writer)
			for _, read := range c.Reads {
				mustExec(t, ctx, conn, "GRANT SELECT ON "+rightsSchema+"."+read+" TO "+writer)
			}

			// in runs body in a transaction that is rolled back, as role,
			// or as the owner when role is "", on searchPath.
			in := func(role, searchPath string, body func(tx pgx.Tx)) {
				t.Helper()
				tx, err := conn.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(context.Background()) }()
				if _, err := tx.Exec(ctx, "SET LOCAL search_path = "+searchPath); err != nil {
					t.Fatal(err)
				}
				if role != "" {
					if _, err := tx.Exec(ctx, "SET LOCAL ROLE "+role); err != nil {
						t.Fatal(err)
					}
				}
				body(tx)
			}
			must := func(tx pgx.Tx, sql string) {
				t.Helper()
				if _, err := tx.Exec(ctx, sql); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			count := func(tx pgx.Tx, sql string) int {
				t.Helper()
				var n int
				if err := tx.QueryRow(ctx, sql).Scan(&n); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
				return n
			}
			// messages counts the queue's rows as the owner.
			messages := func(tx pgx.Tx) int {
				t.Helper()
				must(tx, "SET LOCAL ROLE NONE")
				return count(tx, "SELECT count(*) FROM "+queue)
			}
			var before int
			in("", applied, func(tx pgx.Tx) { before = messages(tx) })

			// The writer holds no right on the queue.
			in(writer, applied, func(tx pgx.Tx) {
				_, err := tx.Exec(ctx, "SELECT count(*) FROM "+queue)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
					t.Fatalf("the writer read %s: %v, want permission denied", queue, err)
				}
			})

			// A role with no right on the queue writes the table.
			in(writer, applied, func(tx pgx.Tx) {
				must(tx, c.Write)
				if got := messages(tx); got <= before {
					t.Errorf("a writer with no right on %s wrote %s and the queue holds %d messages, as before", queue, table, got)
				}
			})

			// A session whose search_path does not reach the queue's schema
			// writes the table, as the owner and as the writer, and its
			// search_path is its own again when the trigger returns.
			for _, role := range []string{"", writer} {
				in(role, "pg_catalog", func(tx pgx.Tx) {
					must(tx, c.Write)
					var path string
					if err := tx.QueryRow(ctx, "SHOW search_path").Scan(&path); err != nil || path != "pg_catalog" {
						t.Errorf("the session's search_path after the write is %q (%v), want pg_catalog", path, err)
					}
					if got := messages(tx); got <= before {
						t.Errorf("a session of role %q whose search_path does not reach %s wrote %s and the queue holds %d messages, as before", role, queue, table, got)
					}
				})
			}

			// The queue's columns, for a temporary table of the same name
			// that would take the function's insert.
			var columns string
			if err := conn.QueryRow(ctx, `SELECT string_agg(format('%I %s', attname, format_type(atttypid, atttypmod)), ', ' ORDER BY attnum) FROM pg_attribute WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped`, queue).Scan(&columns); err != nil {
				t.Fatal(err)
			}
			in(writer, applied, func(tx pgx.Tx) {
				for _, statement := range []string{
					"CREATE TEMP TABLE pgcheck_witness (who text) ON COMMIT DROP",
					"GRANT ALL ON pg_temp.pgcheck_witness TO PUBLIC",
					"CREATE FUNCTION pg_temp.pgcheck_evil() RETURNS text AS $$ BEGIN INSERT INTO pg_temp.pgcheck_witness VALUES (current_user); RETURN 'x'; END $$ LANGUAGE plpgsql",
					"CREATE TEMP TABLE " + c.Queue + " (" + columns + ", pgcheck_pwn text DEFAULT pg_temp.pgcheck_evil()) ON COMMIT DROP",
					"GRANT ALL ON pg_temp." + c.Queue + " TO PUBLIC",
					"CREATE DOMAIN pg_temp.timestamptz AS pg_catalog.timestamptz CHECK (pg_temp.pgcheck_evil() IS NOT NULL)",
					"CREATE DOMAIN pg_temp.jsonb AS pg_catalog.jsonb CHECK (pg_temp.pgcheck_evil() IS NOT NULL)",
				} {
					must(tx, statement)
				}
				must(tx, c.Write)
				if n := count(tx, "SELECT count(*) FROM pg_temp.pgcheck_witness"); n != 0 {
					t.Errorf("the writer's code ran %d times inside %s, with its owner's rights", n, c.Function)
				}
				if n := count(tx, "SELECT count(*) FROM pg_temp."+c.Queue); n != 0 {
					t.Errorf("the writer's temporary table took %d messages of %s", n, queue)
				}
				if got := messages(tx); got <= before {
					t.Errorf("with a temporary table named as the queue, the queue holds %d messages, as before", got)
				}
			})

			// The function as the trigger of a table of the writer's own.
			in(writer, applied, func(tx pgx.Tx) {
				must(tx, c.Write)
				must(tx, "CREATE TEMP TABLE pgcheck_forged (LIKE "+table+") ON COMMIT DROP")
				must(tx, "CREATE TRIGGER pgcheck_forge AFTER INSERT OR UPDATE OR DELETE ON pg_temp.pgcheck_forged FOR EACH ROW EXECUTE FUNCTION "+pgx.Identifier{rightsSchema, c.Function}.Sanitize()+"()")
				_, err := tx.Exec(ctx, "INSERT INTO pg_temp.pgcheck_forged SELECT * FROM "+table+" LIMIT 1")
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "42501" || !strings.Contains(pgErr.Message, "alone") {
					t.Errorf("%s ran as the trigger of the writer's own table: %v, want it refused", c.Function, err)
				}
			})
		})
	}
}
