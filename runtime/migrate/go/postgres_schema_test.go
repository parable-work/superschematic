package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/internal/testdb"
	"github.com/parable-work/superschematic/runtime/migrate/go/postgres"
)

// inSchema opens a driver on url whose target schema is schema, and closes
// it when the test ends. poll is how often its Lock tries a held lock;
// zero is the driver's default.
func inSchema(t testing.TB, url, schema string, poll time.Duration) *postgres.Driver {
	t.Helper()
	ctx := context.Background()
	d, err := postgres.Open(ctx, url, postgres.Options{Schema: schema, LockPoll: poll})
	if err != nil {
		t.Fatalf("open schema %s: %v", schema, err)
	}
	t.Cleanup(func() { _ = d.Close(ctx) })
	return d
}

// schemaRunner returns a runner on its own connection to url whose target
// schema is schema.
func schemaRunner(t testing.TB, url, schema string) *migrate.Runner {
	t.Helper()
	return &migrate.Runner{
		Driver: inSchema(t, url, schema, 0),
		Log:    &testLog{t: t},
		Waits:  []time.Duration{10 * time.Millisecond, 10 * time.Millisecond},
	}
}

// outsideSchema lists what a database holds outside schema $1 and the
// system's schemas: its schemas, its extensions, and every relation,
// column, index, constraint, function, trigger and type by schema, name
// and definition. An empty $1 leaves no schema out.
const outsideSchema = `WITH ns AS (
  SELECT oid, nspname FROM pg_namespace
  WHERE nspname <> 'information_schema' AND nspname NOT LIKE 'pg\_%' AND nspname <> $1
)
SELECT 'schema ' || nspname FROM pg_namespace WHERE nspname <> 'information_schema' AND nspname NOT LIKE 'pg\_%'
UNION ALL
SELECT 'extension ' || e.extname || ' in ' || n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
UNION ALL
SELECT 'relation ' || ns.nspname || '.' || c.relname || ' kind ' || c.relkind::text || ' owner ' || pg_get_userbyid(c.relowner)
  || ' acl ' || COALESCE(c.relacl::text, '')
FROM pg_class c JOIN ns ON ns.oid = c.relnamespace
UNION ALL
SELECT 'column ' || ns.nspname || '.' || c.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod)
  || CASE WHEN a.attnotnull THEN ' not null' ELSE '' END
FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN ns ON ns.oid = c.relnamespace
WHERE a.attnum > 0 AND NOT a.attisdropped
UNION ALL
SELECT 'constraint ' || ns.nspname || '.' || con.conname || ' ' || pg_get_constraintdef(con.oid)
FROM pg_constraint con JOIN ns ON ns.oid = con.connamespace
UNION ALL
SELECT 'function ' || ns.nspname || '.' || p.proname || ' ' || md5(p.prosrc)
FROM pg_proc p JOIN ns ON ns.oid = p.pronamespace
WHERE NOT EXISTS (SELECT 1 FROM pg_depend dep WHERE dep.objid = p.oid AND dep.deptype = 'e')
UNION ALL
SELECT 'trigger ' || ns.nspname || '.' || c.relname || ' ' || pg_get_triggerdef(tg.oid)
FROM pg_trigger tg JOIN pg_class c ON c.oid = tg.tgrelid JOIN ns ON ns.oid = c.relnamespace WHERE NOT tg.tgisinternal
UNION ALL
SELECT 'type ' || ns.nspname || '.' || ty.typname FROM pg_type ty JOIN ns ON ns.oid = ty.typnamespace
WHERE NOT EXISTS (SELECT 1 FROM pg_depend dep WHERE dep.objid = ty.oid AND dep.deptype = 'e')`

// outside returns what the database at url holds outside schema, sorted:
// what a run in the schema must leave as it found it.
func outside(t testing.TB, url, schema string) []string {
	t.Helper()
	lines := testdb.Strings(t, url, outsideSchema, schema)
	slices.Sort(lines)
	return lines
}

// untouched fails the test unless the database outside schema is as
// before lists it.
func untouched(t testing.TB, url, schema string, before []string) {
	t.Helper()
	after := outside(t, url, schema)
	if slices.Equal(before, after) {
		return
	}
	for _, line := range after {
		if !slices.Contains(before, line) {
			t.Errorf("outside schema %q the run made: %s", schema, line)
		}
	}
	for _, line := range before {
		if !slices.Contains(after, line) {
			t.Errorf("outside schema %q the run took away: %s", schema, line)
		}
	}
}

// relations lists the tables, by schema and name, that match like.
func relations(t testing.TB, url, like string) []string {
	t.Helper()
	return testdb.Strings(t, url, `SELECT n.nspname || '.' || c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p') AND n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg\_%' AND n.nspname || '.' || c.relname LIKE $1
ORDER BY 1`, like)
}

// TestPostgresTargetSchema: with a target schema, an initial apply and the
// plan after it put the state tables, the user tables and every index,
// function and trigger of the plans in that schema, and leave public and a
// sibling schema, which holds a table of the same name, as they were. The
// state is the schema's: status, adopt and the drift check read and write
// it there, and a runner without the schema sees none.
func TestPostgresTargetSchema(t *testing.T) {
	ctx := context.Background()
	url := testdb.NewPostgres(t)
	testdb.Exec(t, url,
		`CREATE SCHEMA app_one`,
		`CREATE SCHEMA app_two`,
		`CREATE TABLE app_two.customer (id BIGINT PRIMARY KEY, name TEXT NOT NULL)`,
		`INSERT INTO app_two.customer (id, name) VALUES (7, 'Sibling')`,
	)
	before := outside(t, url, "app_one")
	if got := relations(t, url, `public.%`); len(got) != 0 {
		t.Fatalf("a new database's public schema holds %v", got)
	}

	r := schemaRunner(t, url, "app_one")
	create, evolve := plan(t, migrate.Postgres, "01-create"), plan(t, migrate.Postgres, "02-evolve")
	if st := status(t, r, "shop"); st.Recorded {
		t.Fatalf("status before the first plan: %+v", st)
	}
	if result := apply(t, r, create, migrate.All); !result.Finished || !equalInts(result.Ran, ints(1, len(create.Steps))) {
		t.Fatalf("the initial apply: %+v", result)
	}
	testdb.Exec(t, url,
		`INSERT INTO app_one.customer (id, name) VALUES (1, 'Ada')`,
		`INSERT INTO app_one."order" (id, customer_id, total) VALUES (1, 1, 100)`,
	)
	// 02 has steps outside a transaction, which set the session themselves.
	if result := apply(t, r, evolve, migrate.All); !result.Finished || !equalInts(result.Ran, ints(1, len(evolve.Steps))) {
		t.Fatalf("the second plan: %+v", result)
	}

	want := []string{"app_one.customer", "app_one.order", "app_one.superschematic_migrations", "app_one.superschematic_schema_state", "app_two.customer"}
	if got := relations(t, url, `%`); !slices.Equal(got, want) {
		t.Fatalf("the database's tables are %v, want %v", got, want)
	}
	for what, query := range map[string]string{
		"the function":             `SELECT n.nspname FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE p.proname = 'order_total_check'`,
		"the trigger":              `SELECT n.nspname FROM pg_trigger tg JOIN pg_class c ON c.oid = tg.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE tg.tgname = 'order_total_check'`,
		"the index built online":   `SELECT schemaname FROM pg_indexes WHERE indexname = 'order_total_idx'`,
		"the primary key's index":  `SELECT schemaname FROM pg_indexes WHERE indexname = 'order_pkey'`,
		"the state table's index":  `SELECT schemaname FROM pg_indexes WHERE indexname = 'superschematic_schema_state_pkey'`,
		"the column the plan adds": `SELECT table_schema FROM information_schema.columns WHERE table_name = 'customer' AND column_name = 'email'`,
	} {
		if got := testdb.Strings(t, url, query); !slices.Equal(got, []string{"app_one"}) {
			t.Errorf("%s is in %v, want app_one alone", what, got)
		}
	}
	untouched(t, url, "app_one", before)
	if got := relations(t, url, `public.%`); len(got) != 0 {
		t.Fatalf("the run put %v in public", got)
	}
	if got := testdb.Strings(t, url, `SELECT id::text || ' ' || name FROM app_two.customer`); !slices.Equal(got, []string{"7 Sibling"}) {
		t.Fatalf("the sibling schema's customer holds %v", got)
	}

	// The state is the schema's.
	if got := testdb.Strings(t, url, `SELECT service || ' ' || model_hash FROM app_one.superschematic_schema_state`); !slices.Equal(got, []string{"shop " + evolve.To}) {
		t.Fatalf("the schema's state holds %v", got)
	}
	if got := testdb.Strings(t, url, `SELECT count(*) FROM app_one.superschematic_migrations WHERE finished_at IS NOT NULL`); got[0] != strconv.Itoa(len(create.Steps)+len(evolve.Steps)) {
		t.Fatalf("the schema's log holds %v finished steps", got)
	}
	if st := status(t, r, "shop"); st.ModelHash != evolve.To || st.PlanHash != "" {
		t.Fatalf("status in the schema: %+v", st)
	}
	if st := status(t, newRunner(t, url), "shop"); st.Recorded {
		t.Fatalf("a runner without the schema reads its state: %+v", st)
	}
	lines, err := r.Drift(ctx, evolve.Model())
	if err != nil || len(lines) != 0 {
		t.Fatalf("the schema against the model it holds: %v, %v", lines, err)
	}
	replaced, err := r.Adopt(ctx, create.Model())
	if err != nil || replaced != evolve.To {
		t.Fatalf("adopt in the schema = %q, %v", replaced, err)
	}
	if got := testdb.Strings(t, url, `SELECT model_hash FROM app_one.superschematic_schema_state`); !slices.Equal(got, []string{create.To}) {
		t.Fatalf("the schema's state after adopt holds %v", got)
	}
	untouched(t, url, "app_one", before)
}

// TestPostgresPublicIsNoFallback: a database whose public schema already
// holds the same service at a model, with its state tables, is not what a
// run in a target schema reads. The run starts from an empty schema, makes
// its own state tables and leaves public's tables and state as they were.
// public is a target schema like another when it is named.
func TestPostgresPublicIsNoFallback(t *testing.T) {
	url := testdb.NewPostgres(t)
	create, evolve := plan(t, migrate.Postgres, "01-create"), plan(t, migrate.Postgres, "02-evolve")
	apply(t, newRunner(t, url), create, migrate.All)
	testdb.Exec(t, url, `CREATE SCHEMA app_one`)
	before := outside(t, url, "app_one")

	r := schemaRunner(t, url, "app_one")
	if st := status(t, r, "shop"); st.Recorded {
		t.Fatalf("the schema's status reads public's state: %+v", st)
	}
	if result := apply(t, r, create, migrate.All); result.AlreadyApplied || !equalInts(result.Ran, ints(1, len(create.Steps))) {
		t.Fatalf("the schema's initial apply: %+v", result)
	}
	apply(t, r, evolve, migrate.All)
	untouched(t, url, "app_one", before)
	if st := status(t, newRunner(t, url), "shop"); st.ModelHash != create.To || st.PlanHash != "" {
		t.Fatalf("public's state after the schema's plans: %+v", st)
	}
	if got := testdb.Strings(t, url, `SELECT count(*) FROM public.superschematic_migrations`); got[0] != strconv.Itoa(len(create.Steps)) {
		t.Fatalf("public's log holds %v rows", got)
	}

	// Named, public is the target: the run goes on from the model it holds.
	public := schemaRunner(t, url, "public")
	if st := status(t, public, "shop"); st.ModelHash != create.To {
		t.Fatalf("public as the target schema: %+v", st)
	}
	apply(t, public, evolve, migrate.Expand)
	if got := testdb.Strings(t, url, `SELECT table_schema FROM information_schema.columns WHERE table_name = 'order' AND column_name = 'note' ORDER BY 1`); !slices.Equal(got, []string{"app_one", "public"}) {
		t.Fatalf("order.note is in %v", got)
	}
}

// TestPostgresTargetSchemaIsSetAgain: a step outside a transaction that
// leaves the session's search_path at public does not move the steps after
// it, or the runner's own writes, out of the target schema: each
// transaction and each step outside one sets it again.
func TestPostgresTargetSchemaIsSetAgain(t *testing.T) {
	url := testdb.NewPostgres(t)
	testdb.Exec(t, url, `CREATE SCHEMA app_one`)
	before := outside(t, url, "app_one")
	moved := edited(t, migrate.Postgres, "01-create", func(p map[string]any) {
		all := []any{map[string]any{
			"index": 1, "phase": "expand", "op": "rawSql", "subject": "rawSql/path",
			"statements": []any{"SET search_path TO public"}, "transactional": false, "recovery": []any{},
		}}
		for _, s := range steps(p) {
			s.(map[string]any)["index"] = len(all) + 1
			all = append(all, s)
		}
		p["steps"] = all
	})
	r := schemaRunner(t, url, "app_one")
	if result := apply(t, r, moved, migrate.All); !result.Finished || !equalInts(result.Ran, ints(1, len(moved.Steps))) {
		t.Fatalf("apply: %+v", result)
	}
	want := []string{"app_one.customer", "app_one.order", "app_one.superschematic_migrations", "app_one.superschematic_schema_state"}
	if got := relations(t, url, `%`); !slices.Equal(got, want) {
		t.Fatalf("the database's tables are %v, want %v", got, want)
	}
	untouched(t, url, "app_one", before)
	if st := status(t, r, "shop"); st.ModelHash != moved.To {
		t.Fatalf("status: %+v", st)
	}
}

// TestPostgresTargetSchemaRefused: a target schema whose name is refused,
// or that the database does not hold, fails the driver before any DDL: it
// is a SchemaError and a refusal from Open, and from the first use of a
// driver bound to a connection, and the database is as it was, with no
// state table and no schema made. The runner creates no schema.
func TestPostgresTargetSchemaRefused(t *testing.T) {
	ctx := context.Background()
	url := testdb.NewPostgres(t)
	before := outside(t, url, "")
	create := plan(t, migrate.Postgres, "01-create")
	names := []string{"absent"}
	for name := range refusedSchemas {
		if name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		missing := name == "absent"
		refusedSchema := func(what string, err error) {
			t.Helper()
			var schemaErr *migrate.SchemaError
			if !errors.As(err, &schemaErr) || !errors.Is(err, migrate.ErrRefused) || schemaErr.Name != name || schemaErr.Missing != missing {
				t.Errorf("schema %q: %s = %v, want a SchemaError (missing: %t)", name, what, err, missing)
			}
		}
		_, err := postgres.Open(ctx, url, postgres.Options{Schema: name})
		refusedSchema("Open", err)

		bound := &migrate.Runner{Driver: postgres.New(testdb.PostgresConn(t, url), postgres.Options{Schema: name}), Log: &testLog{t: t}}
		_, err = bound.Apply(ctx, create, migrate.All)
		refusedSchema("Apply", err)
		_, err = bound.Status(ctx, "shop")
		refusedSchema("Status", err)
		_, err = bound.Adopt(ctx, create.Model())
		refusedSchema("Adopt", err)
		_, err = bound.Drift(ctx, create.Model())
		refusedSchema("Drift", err)
	}
	untouched(t, url, "", before)
	if got := relations(t, url, `%`); len(got) != 0 {
		t.Fatalf("a refused schema left %v", got)
	}

	// The schema made, the same name opens and the plan runs in it.
	testdb.Exec(t, url, `CREATE SCHEMA absent`)
	apply(t, schemaRunner(t, url, "absent"), create, migrate.All)
	if got := relations(t, url, `%.superschematic_schema_state`); !slices.Equal(got, []string{"absent.superschematic_schema_state"}) {
		t.Fatalf("the state table is in %v", got)
	}
}

// advisoryLocks lists the keys of the session advisory locks held in the
// database at url, as Postgres splits a 64-bit key across classid and
// objid.
func advisoryLocks(t testing.TB, url string) []string {
	t.Helper()
	return testdb.Strings(t, url, `SELECT ((classid::bigint << 32) | objid::bigint)::text FROM pg_locks
WHERE locktype = 'advisory' AND granted AND objsubid = 1
  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
ORDER BY 1`)
}

// lockKeys are the keys of the service's runs in each schema, as
// advisoryLocks lists them.
func lockKeys(service string, schemas ...string) []string {
	var keys []string
	for _, schema := range schemas {
		keys = append(keys, strconv.FormatInt(migrate.SchemaLockKey(schema, service), 10))
	}
	slices.Sort(keys)
	return keys
}

// applied is what one Apply returned.
type applied struct {
	result *migrate.Result
	err    error
}

// TestPostgresSchemaLocks: two applies of one service's plan in two
// schemas of one database run at the same time, each holding its own
// advisory lock, and neither waits for the other: both are inside the plan
// at once. Two applies in one schema still take turns: the second waits
// for the first's lock and then finds the plan applied.
func TestPostgresSchemaLocks(t *testing.T) {
	ctx := context.Background()
	url := testdb.NewPostgres(t)
	testdb.Exec(t, url, `CREATE SCHEMA app_one`, `CREATE SCHEMA app_two`)
	create := plan(t, migrate.Postgres, "01-create")
	const patience = 20 * time.Second

	// pausing returns a runner in schema that says it has run the plan's
	// first step by closing reached, and holds its lock there until
	// release closes.
	pausing := func(schema string, reached chan struct{}, release <-chan struct{}) *migrate.Runner {
		return &migrate.Runner{
			Driver: inSchema(t, url, schema, 20*time.Millisecond),
			Log:    &testLog{t: t},
			AfterStep: func(_ context.Context, step *migrate.Step) error {
				if step.Index != 1 {
					return nil
				}
				close(reached)
				select {
				case <-release:
					return nil
				case <-time.After(patience):
					return fmt.Errorf("the run in %s was never released", schema)
				}
			},
		}
	}
	start := func(r *migrate.Runner) <-chan applied {
		done := make(chan applied, 1)
		go func() {
			result, err := r.Apply(ctx, create, migrate.All)
			done <- applied{result, err}
		}()
		return done
	}
	finished := func(what string, done <-chan applied) *migrate.Result {
		t.Helper()
		select {
		case got := <-done:
			if got.err != nil {
				t.Fatalf("%s: %v", what, got.err)
			}
			return got.result
		case <-time.After(patience):
			t.Fatalf("%s never finished", what)
			return nil
		}
	}

	t.Run("two schemas", func(t *testing.T) {
		release := make(chan struct{})
		oneReached, twoReached := make(chan struct{}), make(chan struct{})
		one := start(pausing("app_one", oneReached, release))
		two := start(pausing("app_two", twoReached, release))
		// Each run holds its lock from before its first step until it
		// ends, so once both have run that step both hold a lock at once:
		// had they shared one, the second would still be waiting for it.
		for schema, reached := range map[string]chan struct{}{"app_one": oneReached, "app_two": twoReached} {
			select {
			case <-reached:
			case got := <-one:
				t.Fatalf("the run in app_one ended early: %+v, %v", got.result, got.err)
			case got := <-two:
				t.Fatalf("the run in app_two ended early: %+v, %v", got.result, got.err)
			case <-time.After(patience):
				t.Fatalf("the run in %s waited for the other schema's lock", schema)
			}
		}
		if got, want := advisoryLocks(t, url), lockKeys("shop", "app_one", "app_two"); !slices.Equal(got, want) {
			t.Fatalf("the locks held are %v, want the two schemas' %v", got, want)
		}
		close(release)
		for what, done := range map[string]<-chan applied{"the run in app_one": one, "the run in app_two": two} {
			if result := finished(what, done); !result.Finished || !equalInts(result.Ran, ints(1, len(create.Steps))) {
				t.Fatalf("%s: %+v", what, result)
			}
		}
		if got := advisoryLocks(t, url); len(got) != 0 {
			t.Fatalf("the runs left locks %v", got)
		}
		want := []string{"app_one.superschematic_schema_state", "app_two.superschematic_schema_state"}
		if got := relations(t, url, `%.superschematic_schema_state`); !slices.Equal(got, want) {
			t.Fatalf("the state tables are %v", got)
		}
	})

	t.Run("one schema", func(t *testing.T) {
		testdb.Exec(t, url, `CREATE SCHEMA app_three`)
		release, reached := make(chan struct{}), make(chan struct{})
		first := start(pausing("app_three", reached, release))
		select {
		case <-reached:
		case <-time.After(patience):
			t.Fatal("the first run never reached its first step")
		}
		second := start(&migrate.Runner{Driver: inSchema(t, url, "app_three", 20*time.Millisecond), Log: &testLog{t: t}})
		// The second tries the lock every 20ms. It gets nowhere while the
		// first holds it.
		select {
		case got := <-second:
			t.Fatalf("the second run in the schema did not wait for the first: %+v, %v", got.result, got.err)
		case <-time.After(400 * time.Millisecond):
		}
		if got, want := advisoryLocks(t, url), lockKeys("shop", "app_three"); !slices.Equal(got, want) {
			t.Fatalf("the locks held are %v, want the schema's one %v", got, want)
		}
		if got := testdb.Strings(t, url, `SELECT count(*) FROM app_three.superschematic_migrations`); got[0] != "1" {
			t.Fatalf("the log holds %v rows while the first run holds the lock", got)
		}
		close(release)
		if result := finished("the first run", first); !result.Finished || !equalInts(result.Ran, ints(1, len(create.Steps))) {
			t.Fatalf("the first run: %+v", result)
		}
		if result := finished("the second run", second); !result.AlreadyApplied || len(result.Ran) != 0 {
			t.Fatalf("the second run: %+v", result)
		}
	})
}

// TestPostgresWidenOnlyInATargetSchema: the widen-only guard and the
// target schema together, as a deployment of many schemas uses them. An
// additive plan runs in the schema. A plan with a contract step, a plan
// whose expand step carries a hazard other than blocking and the plan back
// are refused with ErrRefused before any SQL, and the plan back runs as a
// compensating reverse, dropping the schema's table and no other.
func TestPostgresWidenOnlyInATargetSchema(t *testing.T) {
	ctx := context.Background()
	url := testdb.NewPostgres(t)
	testdb.Exec(t, url, `CREATE SCHEMA app_one`, `CREATE TABLE public.audit (id BIGINT PRIMARY KEY)`)
	before := outside(t, url, "app_one")
	create, evolve := plan(t, migrate.Postgres, "01-create"), plan(t, migrate.Postgres, "02-evolve")
	audit, dropAudit, unique := plan(t, migrate.Postgres, "03-audit"), plan(t, migrate.Postgres, "04-drop-audit"), plan(t, migrate.Postgres, "unique-index")

	r, counted := widenOnly(t, inSchema(t, url, "app_one", 0))
	if result := apply(t, r, create, migrate.All); !result.Finished {
		t.Fatalf("the additive initial plan: %+v", result)
	}

	contract := refusedAsNarrowing(t, r, counted, evolve, migrate.All)
	if contract.Index != 4 || contract.Phase != migrate.Contract || contract.Hazard != nil {
		t.Fatalf("02 is refused at %+v, want its first contract step", contract)
	}
	hazard := refusedAsNarrowing(t, r, counted, unique, migrate.All)
	if hazard.Index != 1 || hazard.Phase != migrate.Expand || hazard.Hazard == nil || hazard.Hazard.Class != migrate.HazardDataDependent {
		t.Fatalf("unique-index is refused at %+v, want its data-dependent step", hazard)
	}
	if st := status(t, r, "shop"); st.ModelHash != create.To || st.PlanHash != "" {
		t.Fatalf("the refusals changed the state: %+v", st)
	}
	if got := testdb.Strings(t, url, `SELECT count(*) FROM app_one.superschematic_migrations`); got[0] != strconv.Itoa(len(create.Steps)) {
		t.Fatalf("the refusals logged steps: %v", got)
	}

	// 02's expand steps widen, so its expand phase runs; its contract is
	// the rollout's, which another runner makes.
	if result := apply(t, r, evolve, migrate.Expand); !result.ExpandDone || result.Finished {
		t.Fatalf("02's expand phase: %+v", result)
	}
	rollout := &migrate.Runner{Driver: inSchema(t, url, "app_one", 0), Log: &testLog{t: t}}
	apply(t, rollout, evolve, migrate.Contract)

	if result := apply(t, r, audit, migrate.All); !result.Finished {
		t.Fatalf("the additive plan: %+v", result)
	}
	refusedAsNarrowing(t, r, counted, dropAudit, migrate.All)
	if got := relations(t, url, `%.audit`); !slices.Equal(got, []string{"app_one.audit", "public.audit"}) {
		t.Fatalf("after the refusal audit is in %v", got)
	}

	r.AllowCompensatingReverse = true
	result, err := r.Apply(ctx, dropAudit, migrate.All)
	if err != nil || !result.Finished || !equalInts(result.Ran, []int{1}) {
		t.Fatalf("the compensating reverse = %+v, %v", result, err)
	}
	if got := relations(t, url, `%.audit`); !slices.Equal(got, []string{"public.audit"}) {
		t.Fatalf("after the compensating reverse audit is in %v", got)
	}
	if st := status(t, r, "shop"); st.ModelHash != audit.From || st.PlanHash != "" {
		t.Fatalf("status after the compensating reverse: %+v", st)
	}
	untouched(t, url, "app_one", before)
}
