package sqlgen

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

func loadWakeFixture(t *testing.T, service string) *ir.Schema {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	return schema
}

// TestBehaviorWakeIsOptIn: a service that names no coordination schema
// gets no wake table, function or trigger, so its DDL is what it was
// (#1095); TestWriteDDLGolden holds the bytes.
func TestBehaviorWakeIsOptIn(t *testing.T) {
	out, err := Generate(loadWakeFixture(t, "fixture-timers-db"), Options{SchemaName: "fixture-timers-db"})
	if err != nil {
		t.Fatal(err)
	}
	if out.BehaviorWake != nil {
		t.Fatalf("BehaviorWake = %+v, want none without outputs.sql.behaviorWake", out.BehaviorWake)
	}
	// A schema with no behavior queue has nothing to wake.
	out, err = Generate(loadWakeFixture(t, "fixture-queue-db"), Options{SchemaName: "fixture-queue-db", BehaviorWakeSchema: "coordination"})
	if err != nil {
		t.Fatal(err)
	}
	if out.BehaviorWake != nil {
		t.Fatalf("BehaviorWake = %+v, want none for a schema whose queues are no behavior's", out.BehaviorWake)
	}
}

// TestBehaviorWakeDDL: with a coordination schema, each behavior queue's
// table, a table's deadlines' and its changes', gets a constraint trigger
// deferred to the commit that runs one function, which names the wake row
// by the trigger's own table schema and never by the search_path; the
// statement that creates the settle function creates the table when it is
// missing; and the settle reads past a claim's expiry (#1095).
func TestBehaviorWakeDDL(t *testing.T) {
	out, err := Generate(loadWakeFixture(t, "fixture-timers-db"), Options{SchemaName: "fixture-timers-db", BehaviorWakeSchema: "coordination"})
	if err != nil {
		t.Fatal(err)
	}
	wake := out.BehaviorWake
	if wake == nil {
		t.Fatal("no BehaviorWake")
	}
	var queues []string
	for _, q := range wake.Queues {
		queues = append(queues, q.Table+":"+q.Kind+":"+q.Row)
	}
	if got, want := strings.Join(queues, " "), "invoice_change_queue:changes:Invoice invoice_deadline_queue:deadlines:Invoice ticket_change_queue:changes:Ticket ticket_deadline_queue:deadlines:Ticket"; got != want {
		t.Fatalf("queues = %s\nwant     %s", got, want)
	}
	if wake.QuotedTable != `"coordination"."behavior_wake"` {
		t.Fatalf("QuotedTable = %s", wake.QuotedTable)
	}

	arm := wake.ArmFunctionSQL()
	for _, want := range []string{
		`CREATE OR REPLACE FUNCTION "behavior_wake_arm"() RETURNS trigger AS $$`,
		`w.schema_name = TG_TABLE_SCHEMA::pg_catalog.text AND w.queue_name = TG_TABLE_NAME::pg_catalog.text`,
		`AND w.next_due_at <= NEW."due_at"` + "\n    FOR KEY SHARE;",
		`pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext('behavior_wake'), pg_catalog.hashtext(TG_TABLE_SCHEMA::pg_catalog.text))`,
		`ON CONFLICT (schema_name, queue_name) DO UPDATE`,
		`WHERE w.next_due_at > EXCLUDED.next_due_at;`,
	} {
		if !strings.Contains(arm, want) {
			t.Errorf("the arm function lacks %q:\n%s", want, arm)
		}
	}
	for _, never := range []string{"current_schema", "public", "SECURITY DEFINER"} {
		if strings.Contains(arm, never) {
			t.Errorf("the arm function holds %q:\n%s", never, arm)
		}
	}

	trigger := wake.Queues[3].TriggerSQL()
	if want := `CREATE CONSTRAINT TRIGGER "trg_ticket_deadline_queue_wake"
  AFTER INSERT OR UPDATE ON "ticket_deadline_queue"
  DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW WHEN (NEW."state" = 'ready') EXECUTE FUNCTION "behavior_wake_arm"()`; trigger != want {
		t.Errorf("trigger =\n%s\nwant\n%s", trigger, want)
	}

	ensure := wake.EnsureSQL()
	for _, want := range []string{
		`IF pg_catalog.to_regnamespace('"coordination"') IS NULL THEN` + "\n    CREATE SCHEMA \"coordination\";",
		`IF pg_catalog.to_regclass('"coordination"."behavior_wake"') IS NULL THEN`,
		"PRIMARY KEY (schema_name, queue_name)",
		`CREATE OR REPLACE FUNCTION "behavior_wake_settle"(queue pg_catalog.text) RETURNS pg_catalog.timestamptz AS $$`,
		`queue IS NULL OR NOT (queue OPERATOR(pg_catalog.=) 'invoice_change_queue' OR queue OPERATOR(pg_catalog.=) 'invoice_deadline_queue' OR queue OPERATOR(pg_catalog.=) 'ticket_change_queue' OR queue OPERATOR(pg_catalog.=) 'ticket_deadline_queue')`,
		"FOR UPDATE SKIP LOCKED;",
		`SELECT pg_catalog.min("claim_expires_at") FROM %1$I WHERE "state" OPERATOR(pg_catalog.=) ''claimed''`,
		`SET search_path = $fn$ || path || ', pg_temp';`,
	} {
		if !strings.Contains(ensure, want) {
			t.Errorf("the settle statement lacks %q:\n%s", want, ensure)
		}
	}
	if strings.Contains(ensure, "SECURITY DEFINER") || strings.Contains(ensure, "app.tenant_bypass") {
		t.Errorf("the settle function is a definer's, or asks a bypass of a schema with no tenant:\n%s", ensure)
	}
}

// TestBehaviorWakeSettleOfATenantsQueue: a settle of a queue whose table
// row-level security holds to a tenant would read one tenant's messages
// and move the row past the others', so it is refused unless the session
// reads every tenant's, and a queue of no tenant asks nothing.
func TestBehaviorWakeSettleOfATenantsQueue(t *testing.T) {
	wake := &BehaviorWake{Schema: "coordination", QuotedTable: `"coordination"."behavior_wake"`, Queues: []BehaviorWakeQueue{
		{Table: "audit_change_queue"},
		{Table: "ticket_deadline_queue", TenantScoped: true},
	}}
	want := "IF (queue OPERATOR(pg_catalog.=) 'ticket_deadline_queue') AND pg_catalog.current_setting('app.tenant_bypass', true) IS DISTINCT FROM 'on' THEN"
	if ensure := wake.EnsureSQL(); !strings.Contains(ensure, want) {
		t.Errorf("the settle function lacks %q:\n%s", want, ensure)
	}
}

// TestBehaviorWakeSchemaName holds the coordination schema's name to the
// shared rule, and fails with its typed error before any DDL is built.
func TestBehaviorWakeSchemaName(t *testing.T) {
	schema := loadWakeFixture(t, "fixture-timers-db")
	for _, name := range []string{"Coordination", "co-ord", "1st", "pg_wake", "information_schema", strings.Repeat("a", 64), `a"; DROP TABLE x; --`} {
		_, err := Generate(schema, Options{SchemaName: "fixture-timers-db", BehaviorWakeSchema: name})
		var bad *sqlutil.SchemaIdentifierError
		if !errors.As(err, &bad) || bad.Name != name {
			t.Errorf("%q: err = %v, want a *sqlutil.SchemaIdentifierError that names it", name, err)
		}
	}
	for _, name := range []string{"coordination", "_wake", "public", strings.Repeat("a", 63)} {
		if _, err := Generate(schema, Options{SchemaName: "fixture-timers-db", BehaviorWakeSchema: name}); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
}

// TestWriteBehaviorWakeGolden generates fixture-reactions-db, whose tables
// keep change queues and one a deadline queue, with a coordination schema,
// and compares create.sql and drop.sql against their golden copies.
// Regenerate with:
// go test ./internal/generator/sqlgen -run TestWriteBehaviorWakeGolden -update
func TestWriteBehaviorWakeGolden(t *testing.T) {
	out, err := Generate(loadWakeFixture(t, "fixture-reactions-db"), Options{
		SchemaName:         "fixture-reactions-db",
		Clock:              codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		BehaviorWakeSchema: "coordination",
	})
	if err != nil {
		t.Fatal(err)
	}
	compareDDLGolden(t, out, filepath.Join("testdata", "golden", "fixture-reactions-db-wake"))
}

// compareDDLGolden writes output's create.sql and drop.sql and compares
// them with goldenDir's, or writes them there with -update.
func compareDDLGolden(t *testing.T, output *DDLOutput, goldenDir string) {
	t.Helper()
	outDir := t.TempDir()
	if err := WriteDDL(output, outDir); err != nil {
		t.Fatalf("write ddl: %v", err)
	}
	for _, name := range []string{"create.sql", "drop.sql"} {
		got, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatal(err)
		}
		goldenPath := filepath.Join(goldenDir, name)
		if goldentest.Updating() {
			if err := os.MkdirAll(goldenDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(goldenPath)
		if err != nil {
			t.Fatalf("read golden %s: %v", name, err)
		}
		if string(got) != string(want) {
			t.Errorf("%s differs from golden (run with -update to accept):\n--- got ---\n%s", name, got)
		}
	}
}

// TestBehaviorWakeCreateSQLOnPostgres applies the create.sql and drop.sql
// generated for fixture-reactions-db with outputs.sql.behaviorWake to a
// real Postgres, in two schemas of one database; testdata/pgcheck's
// TestBehaviorWakeOnPostgres holds the checks (#1095). Set
// SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL as for
// TestProjectionMigrationsOnPostgres.
func TestBehaviorWakeCreateSQLOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to apply the behavior wake DDL against Postgres")
	}
	out, err := Generate(loadWakeFixture(t, "fixture-reactions-db"), Options{SchemaName: "fixture-reactions-db", BehaviorWakeSchema: "coordination"})
	if err != nil {
		t.Fatal(err)
	}
	sqlDir := t.TempDir()
	if err := WriteDDL(out, sqlDir); err != nil {
		t.Fatal(err)
	}
	runPGCheck(t, "TestBehaviorWakeOnPostgres",
		"PGCHECK_DATABASE_URL="+dsn,
		"PGCHECK_SQL_DIR="+sqlDir,
	)
}
