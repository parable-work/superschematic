package migrate_test

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/internal/testdb"
	"github.com/parable-work/superschematic/runtime/migrate/go/postgres"
)

// withExtensions opens a driver on url whose target schema is schema and
// whose extension schemas are extensions, and closes it when the test
// ends.
func withExtensions(t testing.TB, url, schema string, extensions ...string) *postgres.Driver {
	t.Helper()
	ctx := context.Background()
	d, err := postgres.Open(ctx, url, postgres.Options{Schema: schema, ExtensionSchemas: extensions})
	if err != nil {
		t.Fatalf("open schema %s with %v: %v", schema, extensions, err)
	}
	t.Cleanup(func() { _ = d.Close(ctx) })
	return d
}

// installExtensions creates the schema ext in the test's own database and
// citext, pg_trgm and pgcrypto in it. The database is the test's, so
// public, which every test's database shares nothing with, holds none.
func installExtensions(t testing.TB, url, ext string) {
	t.Helper()
	testdb.Exec(t, url,
		`CREATE SCHEMA `+ext,
		`CREATE EXTENSION citext SCHEMA `+ext,
		`CREATE EXTENSION pg_trgm SCHEMA `+ext,
		`CREATE EXTENSION pgcrypto SCHEMA `+ext,
	)
}

// withContacts is 01-create with a last step that makes a table whose
// column is CITEXT, with a pgcrypto default and a pg_trgm index, each
// named unqualified, as a compiled plan names them.
func withContacts(t testing.TB) *migrate.Plan {
	t.Helper()
	return edited(t, migrate.Postgres, "01-create", func(p map[string]any) {
		p["steps"] = append(steps(p), map[string]any{
			"index": len(steps(p)) + 1, "phase": "expand", "op": "createTable", "subject": "table/contact", "transactional": true,
			"statements": []any{
				`CREATE TABLE contact (id BIGINT PRIMARY KEY, email CITEXT NOT NULL, token TEXT NOT NULL DEFAULT encode(gen_random_bytes(8), 'hex'))`,
				`CREATE INDEX contact_email_trgm ON contact USING gin ((email::text) gin_trgm_ops)`,
			},
		})
	})
}

// one runs query in a transaction of driver and returns its one text.
func one(t testing.TB, driver migrate.Driver, query string, args ...any) string {
	t.Helper()
	var out string
	err := driver.Transact(context.Background(), migrate.TxOptions{}, func(ctx context.Context, conn migrate.Conn) error {
		return conn.Query(ctx, query, args, func(scan func(dest ...any) error) error { return scan(&out) })
	})
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

// TestPostgresExtensionSchemas: with the schema that holds citext, pg_trgm
// and pgcrypto listed after the target schema, a plan that names their
// type, operator class and function unqualified runs in the target
// schema, a CITEXT equality matches whatever the case and the functions
// resolve, in every transaction and every step outside one. Without it,
// the same column compares as text, case and all, which is the hazard the
// option closes, and the functions are not found. The lock is the target
// schema's, and the extension schemas gain nothing.
func TestPostgresExtensionSchemas(t *testing.T) {
	ctx := context.Background()
	url := testdb.NewPostgres(t)
	installExtensions(t, url, "ext_one")
	testdb.Exec(t, url, `CREATE SCHEMA app`, `CREATE SCHEMA ext_two`, `CREATE SCHEMA app_two`)
	before := outside(t, url, "app")

	driver := withExtensions(t, url, "app", "ext_one", "ext_two")
	var locks []string
	r := &migrate.Runner{Driver: driver, Log: &testLog{t: t}, AfterStep: func(_ context.Context, step *migrate.Step) error {
		if step.Index == 1 {
			locks = advisoryLocks(t, url)
		}
		return nil
	}}
	contacts := withContacts(t)
	if result := apply(t, r, contacts, migrate.All); !result.Finished {
		t.Fatalf("apply: %+v", result)
	}
	if want := lockKeys("shop", "app"); !slices.Equal(locks, want) {
		t.Fatalf("the run held the locks %v, want the target schema's %v alone", locks, want)
	}
	want := []string{"app.contact", "app.customer", "app.order", "app.superschematic_migrations", "app.superschematic_schema_state"}
	if got := relations(t, url, `%`); !slices.Equal(got, want) {
		t.Fatalf("the database's tables are %v, want %v", got, want)
	}
	untouched(t, url, "app", before)

	for _, set := range []func(func(ctx context.Context, conn migrate.Conn) error) error{
		func(fn func(ctx context.Context, conn migrate.Conn) error) error {
			return driver.Transact(ctx, migrate.TxOptions{ReadOnly: true}, fn)
		},
		func(fn func(ctx context.Context, conn migrate.Conn) error) error { return driver.Session(ctx, fn) },
	} {
		var path string
		if err := set(func(ctx context.Context, conn migrate.Conn) error {
			return conn.Query(ctx, `SHOW search_path`, nil, func(scan func(dest ...any) error) error { return scan(&path) })
		}); err != nil {
			t.Fatal(err)
		}
		if path != "app, ext_one, ext_two" {
			t.Fatalf("the search_path is %q, want the target schema, then the extension schemas in order", path)
		}
	}

	if err := driver.Transact(ctx, migrate.TxOptions{}, func(ctx context.Context, conn migrate.Conn) error {
		return conn.Exec(ctx, `INSERT INTO contact (id, email) VALUES (1, 'Ada@Example.com')`)
	}); err != nil {
		t.Fatal(err)
	}
	if got := one(t, driver, `SELECT count(*)::text FROM contact WHERE email = 'ADA@EXAMPLE.COM'`); got != "1" {
		t.Fatalf("a CITEXT equality with the extension schema listed matched %s rows, want 1", got)
	}
	if got := one(t, driver, `SELECT length(token)::text FROM contact`); got != "16" {
		t.Fatalf("pgcrypto's default wrote a token of length %s", got)
	}
	if got := one(t, driver, `SELECT (similarity('postgres', 'postgis') > 0)::text`); got != "true" {
		t.Fatalf("pg_trgm's similarity = %s", got)
	}
	if got := one(t, driver, `SELECT encode(digest('a', 'sha256'), 'hex')`); !strings.HasPrefix(got, "ca978112") {
		t.Fatalf("pgcrypto's digest = %s", got)
	}

	// Without the extension schema the target schema's column is CITEXT
	// still, but its = is not on the path: the comparison is text's.
	alone := inSchema(t, url, "app", 0)
	if got := one(t, alone, `SELECT count(*)::text FROM contact WHERE email = 'ADA@EXAMPLE.COM'`); got != "0" {
		t.Fatalf("a CITEXT equality without the extension schema matched %s rows; the hazard is that it matches none", got)
	}
	if got := one(t, alone, `SELECT count(*)::text FROM contact WHERE email = 'Ada@Example.com'`); got != "1" {
		t.Fatalf("a text equality without the extension schema matched %s rows", got)
	}
	for _, query := range []string{`SELECT similarity('a', 'b')::text`, `SELECT encode(digest('a', 'sha256'), 'hex')`} {
		err := alone.Transact(ctx, migrate.TxOptions{ReadOnly: true}, func(ctx context.Context, conn migrate.Conn) error {
			return conn.Query(ctx, query, nil, func(func(dest ...any) error) error { return nil })
		})
		if err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Fatalf("%s without the extension schema = %v, want the function not found", query, err)
		}
	}
	// A plan that names the type is refused by Postgres without the path.
	_, err := (&migrate.Runner{Driver: inSchema(t, url, "app_two", 0), Log: &testLog{t: t}}).Apply(ctx, contacts, migrate.All)
	var stepErr *migrate.StepError
	if !errors.As(err, &stepErr) || stepErr.Index != len(contacts.Steps) || !strings.Contains(err.Error(), `type "citext" does not exist`) {
		t.Fatalf("the plan without the extension schema = %v, want its last step to fail on CITEXT", err)
	}
}

// TestPostgresPublicAsAnExtensionSchema: public is an extension schema like
// another when it is listed and holds extensions' objects alone, and is
// refused once it holds a table of its own.
func TestPostgresPublicAsAnExtensionSchema(t *testing.T) {
	url := testdb.NewPostgres(t)
	testdb.Exec(t, url, `CREATE SCHEMA app`, `CREATE EXTENSION citext SCHEMA public`)
	driver := withExtensions(t, url, "app", "public")
	if got := one(t, driver, `SELECT ('A'::citext = 'a'::citext)::text`); got != "true" {
		t.Fatalf("citext in public, listed: %s", got)
	}
	testdb.Exec(t, url, `CREATE TABLE public.customer (id BIGINT PRIMARY KEY)`)
	_, err := postgres.Open(context.Background(), url, postgres.Options{Schema: "app", ExtensionSchemas: []string{"public"}})
	var schemaErr *migrate.SchemaError
	if !errors.As(err, &schemaErr) || !schemaErr.Extension || schemaErr.Name != "public" || !strings.Contains(err.Error(), `"public"."customer"`) {
		t.Fatalf("public with a table, listed = %v", err)
	}
}

// refusedExtensionSchemas are extension schema lists the runner refuses
// before it connects, with the target schema app, each with a word of its
// reason and the name it names.
var refusedExtensionSchemas = []struct {
	target     string
	extensions []string
	name, why  string
}{
	{"app", []string{"Ext"}, "Ext", "lowercase letters"},
	{"app", []string{""}, "", "is empty"},
	{"app", []string{"pg_catalog"}, "pg_catalog", "starts with pg_"},
	{"app", []string{"ext", "ext"}, "ext", "is listed twice"},
	{"app", []string{"ext", "app"}, "app", "is the target schema"},
	{"", []string{"ext"}, "ext", "needs a target schema"},
}

// TestExtensionSchemasAreCheckedBeforeTheDriverConnects: a name the rule
// refuses, a name listed twice, the target schema and extension schemas
// without a target schema are refused by CheckExtensionSchemas, and by
// Open before it dials, as SchemaErrors that are refusals and name the
// extension schema.
func TestExtensionSchemasAreCheckedBeforeTheDriverConnects(t *testing.T) {
	if err := migrate.CheckExtensionSchemas("app", []string{"ext_one", "public", "ext_two"}); err != nil {
		t.Fatalf("three extension schemas: %v", err)
	}
	if err := migrate.CheckExtensionSchemas("", nil); err != nil {
		t.Fatalf("none: %v", err)
	}
	for _, c := range refusedExtensionSchemas {
		check := func(what string, err error) {
			t.Helper()
			var schemaErr *migrate.SchemaError
			if !errors.As(err, &schemaErr) || !errors.Is(err, migrate.ErrRefused) || !schemaErr.Extension || schemaErr.Name != c.name ||
				!strings.Contains(err.Error(), `extension schema "`+c.name+`" `) || !strings.Contains(err.Error(), c.why) {
				t.Errorf("%s of %q after %q = %v, want an extension schema's SchemaError saying %q", what, c.extensions, c.target, err, c.why)
			}
		}
		check("CheckExtensionSchemas", migrate.CheckExtensionSchemas(c.target, c.extensions))
		dialed := false
		_, err := postgres.Open(context.Background(), "postgres://nobody@migrate.invalid/none?sslmode=disable", postgres.Options{
			Schema: c.target, ExtensionSchemas: c.extensions,
			Dial: func(context.Context, string, string) (net.Conn, error) {
				dialed = true
				return nil, errors.New("the test dials nothing")
			},
		})
		check("Open", err)
		if dialed {
			t.Errorf("Open with %q dialed the database", c.extensions)
		}
	}
}

// TestPostgresExtensionSchemasRefused: an extension schema the database
// does not hold, and one that holds a relation no extension owns, are
// refused before any DDL, from Open and from the first use of a driver
// bound to a connection, naming the schema and its first five such
// relations, sorted. The lists CheckExtensionSchemas refuses are refused
// by a bound driver too. The database is as it was.
func TestPostgresExtensionSchemasRefused(t *testing.T) {
	ctx := context.Background()
	url := testdb.NewPostgres(t)
	installExtensions(t, url, "ext_one")
	testdb.Exec(t, url,
		`CREATE SCHEMA app`,
		`CREATE SCHEMA junk`,
		`CREATE TABLE junk.zebra (id BIGINT)`,
		`CREATE TABLE junk.apple (id BIGINT)`,
		`CREATE VIEW junk.mango AS SELECT 1 AS one`,
		`CREATE MATERIALIZED VIEW junk.kiwi AS SELECT 1 AS one`,
		`CREATE SEQUENCE junk.berry_seq`,
		`CREATE TABLE junk.cherry (id BIGINT) PARTITION BY RANGE (id)`,
		`CREATE TABLE junk.date (id BIGINT)`,
		`CREATE SCHEMA lone`,
		`CREATE TABLE lone."Order" (id BIGINT)`,
	)
	before := outside(t, url, "")
	create := plan(t, migrate.Postgres, "01-create")
	for _, c := range []struct {
		extensions []string
		name       string
		missing    bool
		says       string
	}{
		{[]string{"ext_one", "absent"}, "absent", true, `extension schema "absent" does not exist in the database`},
		{[]string{"ext_one", "junk", "lone"}, "junk", false,
			`extension schema "junk" holds 7 relation(s) no extension owns: "junk"."apple", "junk"."berry_seq", "junk"."cherry", "junk"."date", "junk"."kiwi" and 2 more; an extension schema holds extensions' objects alone`},
		{[]string{"lone"}, "lone", false, `extension schema "lone" holds 1 relation(s) no extension owns: "lone"."Order";`},
	} {
		check := func(what string, err error) {
			t.Helper()
			var schemaErr *migrate.SchemaError
			if !errors.As(err, &schemaErr) || !errors.Is(err, migrate.ErrRefused) || !schemaErr.Extension || schemaErr.Name != c.name || schemaErr.Missing != c.missing ||
				!strings.Contains(err.Error(), c.says) {
				t.Errorf("%s with %v = %v, want %q", what, c.extensions, err, c.says)
			}
		}
		_, err := postgres.Open(ctx, url, postgres.Options{Schema: "app", ExtensionSchemas: c.extensions})
		check("Open", err)
		t.Logf("refused: %v", err)
		bound := &migrate.Runner{Driver: postgres.New(testdb.PostgresConn(t, url), postgres.Options{Schema: "app", ExtensionSchemas: c.extensions}), Log: &testLog{t: t}}
		_, err = bound.Apply(ctx, create, migrate.All)
		check("Apply", err)
		_, err = bound.Status(ctx, "shop")
		check("Status", err)
	}
	for _, c := range refusedExtensionSchemas {
		bound := &migrate.Runner{Driver: postgres.New(testdb.PostgresConn(t, url), postgres.Options{Schema: c.target, ExtensionSchemas: c.extensions}), Log: &testLog{t: t}}
		_, err := bound.Apply(ctx, create, migrate.All)
		var schemaErr *migrate.SchemaError
		if !errors.As(err, &schemaErr) || !schemaErr.Extension || !strings.Contains(err.Error(), c.why) {
			t.Errorf("a bound driver with %q after %q = %v", c.extensions, c.target, err)
		}
	}
	untouched(t, url, "", before)
	if got := relations(t, url, `%.superschematic_%`); len(got) != 0 {
		t.Fatalf("a refused extension schema left %v", got)
	}
}

// TestPostgresStateTablesAreNamedInTheTargetSchema: the runner names its
// own tables in the target schema, so a database whose public holds an
// older run's state tables, without a target schema, is not read or
// written as a fresh target schema's state: the target's status is
// nothing applied, and an apply records its rows in the target's tables.
// That holds even when a step of the plan moves the search_path to public
// in the transaction the runner then writes its log row and its state
// in, which a statement that named the tables bare would write to
// public's.
func TestPostgresStateTablesAreNamedInTheTargetSchema(t *testing.T) {
	url := testdb.NewPostgres(t)
	create := plan(t, migrate.Postgres, "01-create")
	apply(t, newRunner(t, url), create, migrate.All)
	testdb.Exec(t, url, `CREATE SCHEMA app_one`)
	publicState := testdb.Strings(t, url, `SELECT service || ' ' || model_hash || ' ' || updated_at::text FROM public.superschematic_schema_state`)
	publicLog := testdb.Strings(t, url, `SELECT plan_hash || ' ' || step::text FROM public.superschematic_migrations ORDER BY 1`)

	moved := edited(t, migrate.Postgres, "01-create", func(p map[string]any) {
		all := []any{map[string]any{
			"index": 1, "phase": "expand", "op": "rawSql", "subject": "rawSql/path",
			"statements": []any{"SET LOCAL search_path TO public"}, "transactional": true,
		}}
		for _, s := range steps(p) {
			s.(map[string]any)["index"] = len(all) + 1
			all = append(all, s)
		}
		p["steps"] = all
	})
	r := schemaRunner(t, url, "app_one")
	if st := status(t, r, "shop"); st.Recorded {
		t.Fatalf("the target schema's status reads public's state: %+v", st)
	}
	if result := apply(t, r, moved, migrate.All); !result.Finished || !equalInts(result.Ran, ints(1, len(moved.Steps))) {
		t.Fatalf("apply: %+v", result)
	}
	if got := testdb.Strings(t, url, `SELECT service || ' ' || model_hash FROM app_one.superschematic_schema_state`); !slices.Equal(got, []string{"shop " + moved.To}) {
		t.Fatalf("the target schema's state holds %v", got)
	}
	if got := testdb.Strings(t, url, `SELECT count(*) FROM app_one.superschematic_migrations WHERE plan_hash = $1 AND finished_at IS NOT NULL`, moved.Hash); got[0] != strconv.Itoa(len(moved.Steps)) {
		t.Fatalf("the target schema's log holds %v finished steps", got)
	}
	if got := testdb.Strings(t, url, `SELECT service || ' ' || model_hash || ' ' || updated_at::text FROM public.superschematic_schema_state`); !slices.Equal(got, publicState) {
		t.Fatalf("public's state became %v, was %v", got, publicState)
	}
	if got := testdb.Strings(t, url, `SELECT plan_hash || ' ' || step::text FROM public.superschematic_migrations ORDER BY 1`); !slices.Equal(got, publicLog) {
		t.Fatalf("public's log became %v, was %v", got, publicLog)
	}
	if st := status(t, r, "shop"); st.ModelHash != moved.To || st.PlanHash != "" {
		t.Fatalf("the target schema's status: %+v", st)
	}
}

// recordingDriver records the statements the runner makes through a
// driver's connections.
type recordingDriver struct {
	migrate.Driver
	statements *[]string
}

type recordingConn struct {
	migrate.TargetSchemaConn
	statements *[]string
}

func (c recordingConn) Exec(ctx context.Context, sql string, args ...any) error {
	*c.statements = append(*c.statements, sql)
	return c.TargetSchemaConn.Exec(ctx, sql, args...)
}

func (c recordingConn) Query(ctx context.Context, sql string, args []any, row func(scan func(dest ...any) error) error) error {
	*c.statements = append(*c.statements, sql)
	return c.TargetSchemaConn.Query(ctx, sql, args, row)
}

func (d recordingDriver) wrap(fn func(ctx context.Context, conn migrate.Conn) error) func(ctx context.Context, conn migrate.Conn) error {
	return func(ctx context.Context, conn migrate.Conn) error {
		return fn(ctx, recordingConn{TargetSchemaConn: conn.(migrate.TargetSchemaConn), statements: d.statements})
	}
}

func (d recordingDriver) Transact(ctx context.Context, opts migrate.TxOptions, fn func(ctx context.Context, conn migrate.Conn) error) error {
	return d.Driver.Transact(ctx, opts, d.wrap(fn))
}

func (d recordingDriver) Session(ctx context.Context, fn func(ctx context.Context, conn migrate.Conn) error) error {
	return d.Driver.Session(ctx, d.wrap(fn))
}

// TestPostgresStateStatementsAreQualified: every statement the runner
// makes on its own tables, with a target schema and an extension schema,
// names them in the target schema: the state tables, the log and the
// record, as they are created, looked for, read and written.
func TestPostgresStateStatementsAreQualified(t *testing.T) {
	ctx := context.Background()
	url := testdb.NewPostgres(t)
	installExtensions(t, url, "ext_one")
	testdb.Exec(t, url, `CREATE SCHEMA app`)
	var statements []string
	driver := recordingDriver{Driver: withExtensions(t, url, "app", "ext_one"), statements: &statements}
	evolve := plan(t, migrate.Postgres, "02-evolve")
	record, err := migrate.ReadRecord([]byte(`{"version": 1, "service": "shop", "modelHash": "` + evolve.To + `", "documents": [], "layout": {}, "versions": {}}`))
	if err != nil {
		t.Fatal(err)
	}
	r := &migrate.Runner{Driver: driver, Log: &testLog{t: t}}
	apply(t, r, plan(t, migrate.Postgres, "01-create"), migrate.All)
	r.Finish = func(ctx context.Context, conn migrate.Conn) error {
		return migrate.WriteRecord(ctx, conn, migrate.Postgres, record)
	}
	apply(t, r, evolve, migrate.All)
	if _, err := r.LoadRecordedModel(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Adopt(ctx, evolve.Model()); err != nil {
		t.Fatal(err)
	}
	status(t, r, "shop")

	named := map[string]bool{}
	for _, statement := range statements {
		for _, table := range []string{"superschematic_schema_state", "superschematic_migrations", migrate.RecordTable} {
			bare := strings.ReplaceAll(statement, `"app".`+table, "")
			if strings.Contains(bare, table) {
				t.Errorf("a statement names %s outside the target schema:\n%s", table, statement)
			}
			if bare != statement {
				named[table] = true
			}
		}
	}
	if len(named) != 3 {
		t.Fatalf("the statements name %v of the runner's three tables", named)
	}
	for _, want := range []string{
		`CREATE TABLE IF NOT EXISTS "app".superschematic_schema_state (`,
		`SELECT count(*) FROM pg_class WHERE oid = to_regclass('"app".superschematic_schema_state')`,
		`INSERT INTO "app".superschematic_migrations (`,
		`CREATE TABLE IF NOT EXISTS "app".superschematic_runtime (`,
	} {
		if !slices.ContainsFunc(statements, func(s string) bool { return strings.HasPrefix(s, want) }) {
			t.Errorf("no statement begins %q", want)
		}
	}
}
