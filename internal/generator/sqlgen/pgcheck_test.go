package sqlgen

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/pgtest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// runPGCheck copies testdata/pgcheck to a temporary module and runs its
// test named test there with env added to the environment. It fails t when
// that test fails or does not run.
func runPGCheck(t *testing.T, test string, env ...string) {
	t.Helper()
	module := t.TempDir()
	if err := os.CopyFS(module, os.DirFS(filepath.Join("testdata", "pgcheck"))); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "^"+test+"$", "./...")
	cmd.Dir = module
	cmd.Env = append(append(os.Environ(), "GOFLAGS=-mod=readonly"), env...)
	out, err := cmd.CombinedOutput()
	t.Logf("pgcheck:\n%s", out)
	if err != nil {
		t.Fatalf("pgcheck failed: %v", err)
	}
	if !strings.Contains(string(out), "--- PASS: "+test) {
		t.Fatalf("pgcheck did not run %s", test)
	}
}

// TestUserTableCreateSQLOnPostgres applies the create.sql and drop.sql
// generated for userTableSchema to a real Postgres; testdata/pgcheck's
// TestUserTableOnPostgres holds the checks. Set
// SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL as for
// TestProjectionMigrationsOnPostgres.
func TestUserTableCreateSQLOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to apply a User table's create.sql against Postgres")
	}
	output, err := Generate(userTableSchema(), Options{SchemaName: "users"})
	if err != nil {
		t.Fatal(err)
	}
	sqlDir := t.TempDir()
	if err := WriteDDL(output, sqlDir); err != nil {
		t.Fatal(err)
	}
	runPGCheck(t, "TestUserTableOnPostgres",
		"PGCHECK_DATABASE_URL="+dsn,
		"PGCHECK_SQL_DIR="+sqlDir,
	)
}

// TestPruneHistoryDropSQLOnPostgres applies the create.sql and drop.sql
// generated for fixture-version-graph-db, whose step and ingredient tables
// declare retentionDays, to a real Postgres; testdata/pgcheck's
// TestPruneHistoryDropOnPostgres holds the checks. drop.sql used to drop
// each prune function by a one-INTEGER signature that matched nothing, so
// the functions outlived it. Set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL as
// for TestProjectionMigrationsOnPostgres.
func TestPruneHistoryDropSQLOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to apply fixture-version-graph-db's create.sql and drop.sql against Postgres")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-version-graph-db"))
	if err != nil {
		t.Fatalf("load fixture-version-graph-db: %v", err)
	}
	output, err := Generate(schema, Options{SchemaName: "fixture-version-graph-db"})
	if err != nil {
		t.Fatal(err)
	}
	sqlDir := t.TempDir()
	if err := WriteDDL(output, sqlDir); err != nil {
		t.Fatal(err)
	}
	runPGCheck(t, "TestPruneHistoryDropOnPostgres",
		"PGCHECK_DATABASE_URL="+dsn,
		"PGCHECK_SQL_DIR="+sqlDir,
	)
}

// TestConcurrentCreateSQLOnPostgres applies fixture-db's create.sql, whose
// extensions are pgcrypto, citext and pg_trgm, from several connections at
// once on one database, as pgtest.CreateSQL prepares it for the tests that
// share a database and as it ships; testdata/pgcheck's
// TestConcurrentCreateOnPostgres holds the checks. Set
// SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL as for
// TestProjectionMigrationsOnPostgres.
func TestConcurrentCreateSQLOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to apply fixture-db's create.sql concurrently against Postgres")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatalf("load fixture-db: %v", err)
	}
	output, err := Generate(schema, Options{SchemaName: "fixture-db"})
	if err != nil {
		t.Fatal(err)
	}
	sqlDir := t.TempDir()
	if err := WriteDDL(output, sqlDir); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(sqlDir, "create.sql"), filepath.Join(sqlDir, "shared_create.sql"))
	runPGCheck(t, "TestConcurrentCreateOnPostgres",
		"PGCHECK_DATABASE_URL="+dsn,
		"PGCHECK_SQL_DIR="+sqlDir,
	)
}

// TestWorkflowFieldsCreateSQLOnPostgres applies the create.sql and drop.sql
// generated for fixture-workflow-db, whose tables' fields are
// behaviors (D103), to a real Postgres; testdata/pgcheck's
// TestWorkflowFieldsOnPostgres holds the checks. Set
// SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL as for
// TestProjectionMigrationsOnPostgres.
func TestWorkflowFieldsCreateSQLOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to apply fixture-workflow-db's create.sql and drop.sql against Postgres")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-workflow-db"))
	if err != nil {
		t.Fatalf("load fixture-workflow-db: %v", err)
	}
	output, err := Generate(schema, Options{SchemaName: "fixture-workflow-db"})
	if err != nil {
		t.Fatal(err)
	}
	sqlDir := t.TempDir()
	if err := WriteDDL(output, sqlDir); err != nil {
		t.Fatal(err)
	}
	runPGCheck(t, "TestWorkflowFieldsOnPostgres",
		"PGCHECK_DATABASE_URL="+dsn,
		"PGCHECK_SQL_DIR="+sqlDir,
	)
}

// TestTimersTablesCreateSQLOnPostgres applies the create.sql and drop.sql
// generated for fixture-timers-db, whose tables implement Timers (D103), to
// a real Postgres; testdata/pgcheck's TestTimersTablesOnPostgres holds the
// checks. Set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL as for
// TestProjectionMigrationsOnPostgres.
func TestTimersTablesCreateSQLOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to apply fixture-timers-db's create.sql and drop.sql against Postgres")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-timers-db"))
	if err != nil {
		t.Fatalf("load fixture-timers-db: %v", err)
	}
	output, err := Generate(schema, Options{SchemaName: "fixture-timers-db"})
	if err != nil {
		t.Fatal(err)
	}
	sqlDir := t.TempDir()
	if err := WriteDDL(output, sqlDir); err != nil {
		t.Fatal(err)
	}
	runPGCheck(t, "TestTimersTablesOnPostgres",
		"PGCHECK_DATABASE_URL="+dsn,
		"PGCHECK_SQL_DIR="+sqlDir,
	)
}

// TestChangeTriggerCreateSQLOnPostgres applies the create.sql and drop.sql
// generated for fixture-reactions-db, whose tables' writes their behaviors
// hear (D103), with Task given an updatedAt audit field, a deletedAt one
// that makes it soft-deletable, a location stored as a POINT and sixty
// more own fields, so its change trigger's image passes one
// jsonb_build_object call, to a real Postgres; testdata/pgcheck's
// TestChangeTriggerOnPostgres holds the checks. Set
// SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL as for
// TestProjectionMigrationsOnPostgres.
func TestChangeTriggerCreateSQLOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to apply fixture-reactions-db's create.sql and drop.sql against Postgres")
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-reactions-db"))
	if err != nil {
		t.Fatalf("load fixture-reactions-db: %v", err)
	}
	withSoftDeleteAndPoint(schema)
	task := schema.Types["Task"]
	task.Fields = append(task.Fields, &ir.FieldDef{Name: "updatedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}})
	for i := 1; i <= 60; i++ {
		task.Fields = append(task.Fields, &ir.FieldDef{Name: fmt.Sprintf("extra%02d", i), SQLName: fmt.Sprintf("extra_%02d", i), TypeRef: ir.TypeRef{Name: "string"}})
	}
	output, err := Generate(schema, Options{SchemaName: "fixture-reactions-db"})
	if err != nil {
		t.Fatal(err)
	}
	sqlDir := t.TempDir()
	if err := WriteDDL(output, sqlDir); err != nil {
		t.Fatal(err)
	}
	runPGCheck(t, "TestChangeTriggerOnPostgres",
		"PGCHECK_DATABASE_URL="+dsn,
		"PGCHECK_SQL_DIR="+sqlDir,
	)
}

// TestQueueTriggerRightsCreateSQLOnPostgres applies the create.sql
// generated for fixture-recurrence-db, whose filing table has a change
// trigger and whose contract table the trigger of a relative recurrence,
// and for fixture-naming-db, whose lineItem table @enqueueOnChange gives
// one under a camel-case name, each to a real Postgres in a schema named
// when it is applied; testdata/pgcheck's TestQueueTriggerRightsOnPostgres
// holds the checks (D103): a role with no right on the queue and a session
// whose search_path does not reach it each write the table, a temporary
// table named as the queue takes nothing, and the function is no other
// table's trigger. Set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL as for
// TestProjectionMigrationsOnPostgres.
func TestQueueTriggerRightsCreateSQLOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to apply the queue-writing triggers' create.sql against Postgres")
	}
	type rightsCase struct {
		Function string   `json:"function"`
		Table    string   `json:"table"`
		Queue    string   `json:"queue"`
		Setup    []string `json:"setup,omitempty"`
		Write    string   `json:"write"`
		Reads    []string `json:"reads,omitempty"`
	}
	for _, fixture := range []struct {
		name  string
		cases []rightsCase
	}{
		{"fixture-recurrence-db", []rightsCase{
			{
				Function: "filing_changes", Table: "filing", Queue: "filing_change_queue",
				Write: `INSERT INTO app.filing (title) VALUES ('Annual report')`,
			},
			{
				Function: "contract_filing_dates", Table: "contract", Queue: "filing_change_queue",
				Setup: []string{
					`INSERT INTO contract (id, title, ends_on) VALUES ('00000000-0000-4000-8000-0000000000c1', 'Lease', DATE '2027-01-31')`,
					`INSERT INTO filing (title, contract_id) VALUES ('Renewal notice', '00000000-0000-4000-8000-0000000000c1')`,
				},
				Write: `UPDATE app.contract SET ends_on = ends_on + 1`,
			},
		}},
		{"fixture-naming-db", []rightsCase{
			{
				Function: "lineItem_enqueue_linePosted", Table: `"lineItem"`, Queue: `"linePosted"`,
				Setup: []string{`INSERT INTO "budgetCategory" ("displayName", kind) VALUES ('Food', 'personal')`},
				Write: `INSERT INTO app."lineItem" ("amountCents", "categoryId", "externalId") SELECT 100, id, 'x1' FROM app."budgetCategory"`,
				Reads: []string{`"budgetCategory"`},
			},
		}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture.name))
			if err != nil {
				t.Fatalf("load %s: %v", fixture.name, err)
			}
			output, err := Generate(schema, Options{SchemaName: fixture.name})
			if err != nil {
				t.Fatal(err)
			}
			sqlDir := t.TempDir()
			if err := WriteDDL(output, sqlDir); err != nil {
				t.Fatal(err)
			}
			cases, err := json.Marshal(fixture.cases)
			if err != nil {
				t.Fatal(err)
			}
			runPGCheck(t, "TestQueueTriggerRightsOnPostgres",
				"PGCHECK_DATABASE_URL="+dsn,
				"PGCHECK_SQL_DIR="+sqlDir,
				"PGCHECK_RIGHTS="+string(cases),
			)
		})
	}
}
