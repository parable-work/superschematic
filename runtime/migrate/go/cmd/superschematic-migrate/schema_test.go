package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/internal/testdb"
)

// refusedSchemaNames are values of --schema the flag refuses, each with a
// word of its reason.
var refusedSchemaNames = map[string]string{
	"":                      "is empty",
	"App":                   "lowercase letters",
	"app-one":               "lowercase letters",
	`"app"`:                 "lowercase letters",
	"app;DROP SCHEMA app":   "lowercase letters",
	"pg_catalog":            "starts with pg_",
	"information_schema":    "Postgres's own",
	strings.Repeat("a", 64): "at most 63",
}

// tablesOf lists the tables of a Postgres database outside the system's
// schemas, by schema and name.
func tablesOf(t *testing.T, dbURL string) []string {
	t.Helper()
	return testdb.Strings(t, dbURL, `SELECT n.nspname || '.' || c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p') AND n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg\_%' ORDER BY 1`)
}

// schemasOf lists the schemas of a Postgres database but the system's.
func schemasOf(t *testing.T, dbURL string) []string {
	t.Helper()
	return testdb.Strings(t, dbURL, `SELECT nspname FROM pg_namespace WHERE nspname <> 'information_schema' AND nspname NOT LIKE 'pg\_%' ORDER BY 1`)
}

// TestSchemaFlagUsage: a --schema the flag refuses, the empty one
// included, is a usage error of every command that takes the flag, before
// any database is opened. A valid name is refused for a SQLite file and a
// D1 database, which have no schemas, and opens neither.
// --allow-compensating-reverse without --widen-only is a usage error.
func TestSchemaFlagUsage(t *testing.T) {
	plan := fixturePath(migrate.SQLite, "01-create")
	db := filepath.Join(t.TempDir(), "app.db")
	model := filepath.Join(t.TempDir(), "model.json")
	if err := os.WriteFile(model, readFixture(t, migrate.SQLite, "01-create").ToModel, 0o644); err != nil {
		t.Fatal(err)
	}
	commands := [][]string{
		{"apply", "--plan", plan},
		{"status", "--service", "shop"},
		{"adopt", "--model", model},
		{"adopt", "--model", model, "--diff"},
		{"inspect"},
		{"record"},
	}
	for _, command := range commands {
		for name, why := range refusedSchemaNames {
			args := append(slices.Clone(command), "--database-url", db, "--schema", name)
			invoke(t, nil, args...).expect(t, exitUsage, "for flag -schema", why)
		}
		// --schema= is the flag passed with an empty value too.
		invoke(t, nil, append(slices.Clone(command), "--database-url", db, "--schema=")...).expect(t, exitUsage, "is empty")

		says := "--schema app_one names a Postgres schema, and the database URL selects SQLite, which has none"
		if command[0] == "inspect" {
			says = "--schema app_one names a Postgres schema, and inspect reads a SQLite file, which has none"
		}
		invoke(t, nil, append(slices.Clone(command), "--database-url", db, "--schema", "app_one")...).expect(t, exitFailed, says)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("a refused --schema opened the database: %v", err)
	}

	d1URL := testdb.NewD1(t)
	invoke(t, nil, "status", "--service", "shop", "--database-url", d1URL, "--schema", "app_one").
		expect(t, exitFailed, "the database URL selects D1, which has none")

	invoke(t, nil, "apply", "--plan", plan, "--database-url", db, "--allow-compensating-reverse").
		expect(t, exitUsage, "--allow-compensating-reverse is the exception to --widen-only")
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("a usage error opened the database: %v", err)
	}
}

// TestSchemaCommands runs apply, status, adopt and record with --schema on
// Postgres. A refused or empty --schema, and a schema the database does
// not hold, fail before any DDL: the database keeps no table and gains no
// schema. With a schema the database holds, every table the commands make
// is in it, and the commands without the flag see none of its state.
func TestSchemaCommands(t *testing.T) {
	url := testdb.NewPostgres(t)
	testdb.Exec(t, url, `CREATE SCHEMA app_one`)
	env := map[string]string{"DATABASE_URL": url}
	create, evolve := readFixture(t, migrate.Postgres, "01-create"), readFixture(t, migrate.Postgres, "02-evolve")
	createPath, evolvePath := fixturePath(migrate.Postgres, "01-create"), fixturePath(migrate.Postgres, "02-evolve")
	model := filepath.Join(t.TempDir(), "model.json")
	if err := os.WriteFile(model, create.ToModel, 0o644); err != nil {
		t.Fatal(err)
	}

	for name, why := range refusedSchemaNames {
		invoke(t, env, "apply", "--plan", createPath, "--schema", name).expect(t, exitUsage, "for flag -schema", why)
		invoke(t, env, "adopt", "--model", model, "--schema", name).expect(t, exitUsage, "for flag -schema", why)
		invoke(t, env, "status", "--service", "shop", "--schema", name).expect(t, exitUsage, "for flag -schema", why)
		invoke(t, env, "record", "--schema", name).expect(t, exitUsage, "for flag -schema", why)
	}
	for _, command := range [][]string{
		{"apply", "--plan", createPath}, {"adopt", "--model", model}, {"adopt", "--model", model, "--diff"},
		{"status", "--service", "shop"}, {"record"},
	} {
		invoke(t, env, append(command, "--schema", "absent")...).
			expect(t, exitFailed, `schema "absent" does not exist in the database`, "the runner creates no schema")
	}
	if got := tablesOf(t, url); len(got) != 0 {
		t.Fatalf("a refused --schema left tables %v", got)
	}
	if got := schemasOf(t, url); !slices.Equal(got, []string{"app_one", "public"}) {
		t.Fatalf("a refused --schema left schemas %v", got)
	}

	invoke(t, env, "status", "--service", "shop", "--schema", "app_one").expect(t, exitOK, "no state recorded")
	invoke(t, env, "apply", "--plan", createPath, "--schema", "app_one").expect(t, exitOK, "plan "+create.Hash+" applied")
	invoke(t, env, "apply", "--plan", createPath, "--schema=app_one").expect(t, exitOK, "already applied")
	invoke(t, env, "status", "--service", "shop", "--schema", "app_one").expect(t, exitOK, "applied model:    "+create.To)
	invoke(t, env, "status", "--service", "shop", "--schema", "app_one", "--json").expect(t, exitOK, `"modelHash":"`+create.To+`"`)
	invoke(t, env, "adopt", "--model", model, "--diff", "--schema", "app_one").
		expect(t, exitOK, "the database holds model "+create.To+" of service shop")

	// Without the flag the commands work in the connection's own schema,
	// which holds none of this.
	invoke(t, env, "status", "--service", "shop").expect(t, exitOK, "no state recorded")
	invoke(t, env, "adopt", "--model", model, "--diff").expect(t, exitFailed, "the database differs from model")

	record := writeRecord(t, t.TempDir(), evolve.Service, evolve.To)
	invoke(t, env, "apply", "--plan", evolvePath, "--record", record, "--schema", "app_one").expect(t, exitOK, "plan "+evolve.Hash+" applied")
	printed := invoke(t, env, "record", "--schema", "app_one").expect(t, exitOK)
	if got, err := migrate.ReadRecord([]byte(printed.stdout)); err != nil || got.ModelHash != evolve.To {
		t.Fatalf("record --schema printed %q: %v", printed.stdout, err)
	}
	invoke(t, env, "record").expect(t, exitFailed, "holds no record of runtime mode")
	invoke(t, env, "adopt", "--model", model, "--schema", "app_one").
		expect(t, exitOK, "adopted model "+create.To+" for service shop; it replaces "+evolve.To)

	want := []string{"app_one.customer", "app_one.order", "app_one.superschematic_migrations", "app_one.superschematic_runtime", "app_one.superschematic_schema_state"}
	if got := tablesOf(t, url); !slices.Equal(got, want) {
		t.Fatalf("the database's tables are %v, want %v", got, want)
	}
}

// TestWidenOnlyFlag: apply --widen-only runs an additive plan and refuses,
// with exit code 1 and before anything runs, a plan with a contract step
// or a hazard other than blocking, naming the step, whatever --phase asks
// for. The plan back from
// 03-audit's model runs with --allow-compensating-reverse.
func TestWidenOnlyFlag(t *testing.T) {
	for _, db := range testdb.Backends {
		t.Run(string(db), func(t *testing.T) {
			dialect, evolveName := db.Dialect(), evolveFixture(db)
			env := map[string]string{"DATABASE_URL": testdb.New(t, db)}
			path := func(name string) string { return fixturePath(dialect, name) }
			create, evolve, dropAudit := readFixture(t, dialect, "01-create"), readFixture(t, dialect, evolveName), readFixture(t, dialect, "04-drop-audit")

			invoke(t, env, "apply", "--plan", path("01-create"), "--widen-only").expect(t, exitOK, "plan "+create.Hash+" applied")
			refused := invoke(t, env, "apply", "--plan", path(evolveName), "--widen-only").
				expect(t, exitFailed, "widen-only refuses plan "+evolve.Hash+": step ", "a widen-only run takes expand steps with no hazard but blocking")
			if strings.Contains(refused.stdout, "step 1/") {
				t.Fatalf("the refused plan ran a step:\n%s", refused.stdout)
			}
			invoke(t, env, "status", "--service", "shop").expect(t, exitOK, "applied model:    "+create.To, "plan in progress: none")
			for _, phase := range []string{"expand", "contract", "all"} {
				again := invoke(t, env, "apply", "--plan", path(evolveName), "--widen-only", "--phase", phase).
					expect(t, exitFailed, "widen-only refuses plan "+evolve.Hash+": step ")
				if again.stderr != refused.stderr || strings.Contains(again.stdout, "step 1/") {
					t.Fatalf("--phase %s is refused with\n%s\nand the plan whole with\n%s", phase, again.stderr, refused.stderr)
				}
			}
			invoke(t, env, "status", "--service", "shop").expect(t, exitOK, "applied model:    "+create.To, "plan in progress: none")
			if db == testdb.Postgres {
				invoke(t, env, "apply", "--plan", path(evolveName), "--widen-only", "--phase", "expand").
					expect(t, exitFailed, "step 4 (table/customer/column/name) is a contract step")
				invoke(t, env, "apply", "--plan", path("unique-index"), "--widen-only").
					expect(t, exitFailed, "step 1 (table/order/index/order_total_key) is an expand step that carries the hazard data-dependent")
			}

			invoke(t, env, "apply", "--plan", path(evolveName)).expect(t, exitOK)
			invoke(t, env, "apply", "--plan", path("03-audit"), "--widen-only").expect(t, exitOK)
			invoke(t, env, "apply", "--plan", path("04-drop-audit"), "--widen-only").
				expect(t, exitFailed, "widen-only refuses plan "+dropAudit.Hash+": step 1 (table/audit) is a contract step")
			invoke(t, env, "apply", "--plan", path("04-drop-audit"), "--widen-only", "--allow-compensating-reverse").
				expect(t, exitOK, "plan "+dropAudit.Hash+" runs as a compensating reverse", "applied: service shop is at model "+dropAudit.To)
		})
	}
}

// TestJobInTargetSchemas runs a job whose two databases are one service in
// two schemas of one Postgres database: each plan and its state land in
// its schema, and each schema's roles get the read and write privileges of
// that schema alone, which the other database's grants do not take back.
// widenOnly holds a database's plan to the guard, and
// allowCompensatingReverse lets the plan back through.
func TestJobInTargetSchemas(t *testing.T) {
	r := roles(t, "one-api", "two-api")
	oneAPI, twoAPI := r[0], r[1]
	dbURL := testdb.NewPostgres(t)
	testdb.Exec(t, dbURL, `CREATE SCHEMA app_one`, `CREATE SCHEMA app_two`)
	abs := func(name string) string {
		path, err := filepath.Abs(fixturePath(migrate.Postgres, name))
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	one, two := "app_one", "app_two"
	job := &migrate.Job{Version: migrate.JobVersion, Phase: migrate.All, Databases: []*migrate.JobDatabase{
		{Service: "shop", DatabaseURL: dbURL, Schema: &one, WidenOnly: true, Plan: abs("01-create"), Privileges: &migrate.Privileges{ReadWrite: []string{oneAPI}}},
		{Service: "shop", DatabaseURL: dbURL, Schema: &two, WidenOnly: true, Plan: abs("01-create"), Privileges: &migrate.Privileges{ReadWrite: []string{twoAPI}}},
	}}
	ran := invoke(t, nil, "job", "--job", writeJob(t, job)).expect(t, exitOK,
		"service shop: read and write privileges on 2 object(s) in 1 schema(s) for "+oneAPI,
		"service shop: read and write privileges on 2 object(s) in 1 schema(s) for "+twoAPI)
	if strings.Contains(ran.stdout, "took the privileges of") {
		t.Fatalf("a schema's grants took back another schema's role:\n%s", ran.stdout)
	}
	want := []string{
		"app_one.customer", "app_one.order", "app_one.superschematic_migrations", "app_one.superschematic_schema_state",
		"app_two.customer", "app_two.order", "app_two.superschematic_migrations", "app_two.superschematic_schema_state",
	}
	if got := tablesOf(t, dbURL); !slices.Equal(got, want) {
		t.Fatalf("the database's tables are %v, want %v", got, want)
	}
	for _, c := range []struct {
		role, table string
		want        bool
	}{
		{oneAPI, `app_one."order"`, true}, {oneAPI, `app_two."order"`, false},
		{twoAPI, `app_two."order"`, true}, {twoAPI, `app_one."order"`, false},
		{oneAPI, "app_one.superschematic_schema_state", false},
	} {
		if got := can(t, dbURL, c.role, c.table, "SELECT"); got != c.want {
			t.Errorf("%s may read %s: %t, want %t", c.role, c.table, got, c.want)
		}
	}

	// app_one alone goes on. 02 has a contract step, which widenOnly
	// refuses; the job's privileges are not reached.
	env := map[string]string{"DATABASE_URL": dbURL}
	job.Databases = job.Databases[:1]
	job.Databases[0].Plan = abs("02-evolve")
	invoke(t, nil, "job", "--job", writeJob(t, job)).
		expect(t, exitFailed, "service shop: widen-only refuses plan ", "step 4 (table/customer/column/name) is a contract step")
	job.Databases[0].WidenOnly = false
	invoke(t, nil, "job", "--job", writeJob(t, job)).expect(t, exitOK)
	job.Databases[0].WidenOnly, job.Databases[0].Plan = true, abs("03-audit")
	invoke(t, nil, "job", "--job", writeJob(t, job)).expect(t, exitOK, "read and write privileges on 3 object(s) in 1 schema(s)")
	job.Databases[0].Plan = abs("04-drop-audit")
	invoke(t, nil, "job", "--job", writeJob(t, job)).expect(t, exitFailed, "step 1 (table/audit) is a contract step")
	job.Databases[0].AllowCompensatingReverse = true
	invoke(t, nil, "job", "--job", writeJob(t, job)).expect(t, exitOK, "runs as a compensating reverse")

	evolve := readFixture(t, migrate.Postgres, "02-evolve")
	invoke(t, env, "status", "--service", "shop", "--schema", "app_one").expect(t, exitOK, "applied model:    "+evolve.To)
	invoke(t, env, "status", "--service", "shop", "--schema", "app_two").
		expect(t, exitOK, "applied model:    "+readFixture(t, migrate.Postgres, "01-create").To)
	// app_two's role kept its privileges through app_one's four jobs.
	if !can(t, dbURL, twoAPI, `app_two."order"`, "SELECT") || !can(t, dbURL, oneAPI, `app_one."order"`, "UPDATE") {
		t.Error("the jobs of app_one took a privilege back in app_two, or lost app_one's")
	}
}

// TestJobRefusesASchemaOrAGuard: a job document whose database names a
// schema the runner refuses, a schema for a database that is not Postgres,
// one service twice in one schema, or a guard it cannot hold, is refused
// before anything is opened.
func TestJobRefusesASchemaOrAGuard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.json")
	db := func(members string) string {
		return `{"service": "shop", "databaseUrl": "postgres://h/db", "plan": "p"` + members + `}`
	}
	for doc, want := range map[string]string{
		db(`, "schema": ""`):                                     "is empty",
		db(`, "schema": "App"`):                                  "lowercase letters",
		db(`, "schema": "pg_toast"`):                             "starts with pg_",
		db(`, "schema": "app"`) + ", " + db(`, "schema": "app"`): "service shop is listed twice in schema app",
		db(``) + ", " + db(``):                                   "service shop is listed twice",
		`{"service": "shop", "databaseUrl": "app.db", "plan": "p", "schema": "app"}`:                                            "schema app is a Postgres schema, and the database URL selects sqlite",
		db(`, "allowCompensatingReverse": true`):                                                                                "allowCompensatingReverse is the exception to widenOnly",
		`{"service": "shop", "databaseUrl": "postgres://h/db", "widenOnly": true, "privileges": {"readWrite": []}}`:             "has widenOnly and no plan",
		db(`, "schema": "engine", "privileges": {"readWrite": [], "engine": {"schema": "engine", "role": "r", "members": []}}`): "schema engine is the engine's",
	} {
		if err := os.WriteFile(path, []byte(`{"version": 1, "phase": "all", "databases": [`+doc+`]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		invoke(t, nil, "job", "--job", path).expect(t, exitFailed, want)
	}
}
