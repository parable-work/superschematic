package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/internal/testdb"
)

// contactsPlan writes 01-create with a last step whose table names
// citext's type, pgcrypto's function and pg_trgm's operator class
// unqualified, sealed again, and returns its path and the plan.
func contactsPlan(t *testing.T) (string, *migrate.Plan) {
	t.Helper()
	doc, err := os.ReadFile(fixturePath(migrate.Postgres, "01-create"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var p map[string]any
	if err := dec.Decode(&p); err != nil {
		t.Fatal(err)
	}
	steps := p["steps"].([]any)
	p["steps"] = append(steps, map[string]any{
		"index": len(steps) + 1, "phase": "expand", "op": "createTable", "subject": "table/contact", "transactional": true,
		"statements": []any{
			`CREATE TABLE contact (id BIGINT PRIMARY KEY, email CITEXT NOT NULL, token TEXT NOT NULL DEFAULT encode(gen_random_bytes(8), 'hex'))`,
			`CREATE INDEX contact_email_trgm ON contact USING gin ((email::text) gin_trgm_ops)`,
		},
	})
	delete(p, "hash")
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if p["hash"], err = migrate.PlanHash(raw); err != nil {
		t.Fatal(err)
	}
	if raw, err = json.Marshal(p); err != nil {
		t.Fatal(err)
	}
	plan, err := migrate.ReadPlan(raw)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "contacts.plan.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, plan
}

// TestExtensionSchemaFlagUsage: --extension-schema with a name the rule
// refuses, without --schema, naming the target schema or given twice is a
// usage error of every command that takes --schema, before any database
// is opened.
func TestExtensionSchemaFlagUsage(t *testing.T) {
	plan := fixturePath(migrate.SQLite, "01-create")
	db := filepath.Join(t.TempDir(), "app.db")
	model := filepath.Join(t.TempDir(), "model.json")
	if err := os.WriteFile(model, readFixture(t, migrate.SQLite, "01-create").ToModel, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{
		{"apply", "--plan", plan}, {"status", "--service", "shop"}, {"adopt", "--model", model}, {"inspect"}, {"record"},
	} {
		for _, c := range []struct {
			args []string
			say  []string
		}{
			{[]string{"--extension-schema", "Ext"}, []string{"for flag -extension-schema", "lowercase letters"}},
			{[]string{"--extension-schema="}, []string{"for flag -extension-schema", "is empty"}},
			{[]string{"--extension-schema", "ext"}, []string{`--extension-schema: extension schema "ext" needs a target schema`}},
			{[]string{"--schema", "app", "--extension-schema", "app"}, []string{`extension schema "app" is the target schema`}},
			{[]string{"--schema", "app", "--extension-schema", "ext", "--extension-schema", "ext"}, []string{`extension schema "ext" is listed twice`}},
		} {
			args := append(append(slices.Clone(command), "--database-url", db), c.args...)
			invoke(t, nil, args...).expect(t, exitUsage, c.say...)
		}
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("a refused --extension-schema opened the database: %v", err)
	}
}

// TestExtensionSchemaCommands runs apply, status and record with
// --extension-schema on Postgres: a plan that names citext, pgcrypto and
// pg_trgm unqualified runs in the target schema when the schema that
// holds them is listed, and fails on CITEXT when it is not. An extension
// schema the database does not hold, or one that holds a table of its
// own, fails before anything runs, naming the schema and the table.
func TestExtensionSchemaCommands(t *testing.T) {
	url := testdb.NewPostgres(t)
	testdb.Exec(t, url,
		`CREATE SCHEMA app`, `CREATE SCHEMA app_two`, `CREATE SCHEMA extensions`,
		`CREATE EXTENSION citext SCHEMA extensions`, `CREATE EXTENSION pg_trgm SCHEMA extensions`, `CREATE EXTENSION pgcrypto SCHEMA extensions`,
		`CREATE SCHEMA junk`, `CREATE TABLE junk.customer (id BIGINT)`,
	)
	env := map[string]string{"DATABASE_URL": url}
	path, plan := contactsPlan(t)

	invoke(t, env, "apply", "--plan", path, "--schema", "app", "--extension-schema", "absent").
		expect(t, exitFailed, `extension schema "absent" does not exist in the database`)
	invoke(t, env, "apply", "--plan", path, "--schema", "app", "--extension-schema", "extensions", "--extension-schema", "junk").
		expect(t, exitFailed, `extension schema "junk" holds 1 relation(s) no extension owns: "junk"."customer"`)
	invoke(t, env, "status", "--service", "shop", "--schema", "app", "--extension-schema", "junk").
		expect(t, exitFailed, `extension schema "junk" holds 1 relation(s) no extension owns`)
	if got := tablesOf(t, url); !slices.Equal(got, []string{"junk.customer"}) {
		t.Fatalf("a refused extension schema left tables %v", got)
	}

	invoke(t, env, "apply", "--plan", path, "--schema", "app_two").expect(t, exitFailed, `type "citext" does not exist`)
	invoke(t, env, "apply", "--plan", path, "--schema", "app", "--extension-schema", "extensions").
		expect(t, exitOK, "plan "+plan.Hash+" applied")
	invoke(t, env, "status", "--service", "shop", "--schema", "app", "--extension-schema", "extensions").
		expect(t, exitOK, "applied model:    "+plan.To)
	invoke(t, env, "status", "--service", "shop", "--schema", "app").expect(t, exitOK, "applied model:    "+plan.To)
	invoke(t, env, "record", "--schema", "app", "--extension-schema", "extensions").expect(t, exitFailed, "holds no record of runtime mode")
	if got := testdb.Strings(t, url, `SELECT format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid = 'app.contact'::regclass AND attname = 'email'`); !slices.Equal(got, []string{"extensions.citext"}) {
		t.Fatalf("contact.email is %v", got)
	}
	want := []string{
		"app.contact", "app.customer", "app.order", "app.superschematic_migrations", "app.superschematic_schema_state",
		"app_two.customer", "app_two.order", "app_two.superschematic_migrations", "app_two.superschematic_schema_state",
		"junk.customer",
	}
	if got := tablesOf(t, url); !slices.Equal(got, want) {
		t.Fatalf("the database's tables are %v, want %v", got, want)
	}
}

// TestJobWithExtensionSchemas runs a job whose database names a target
// schema and an extension schema: the plan runs with the extensions on the
// path, and the privileges are the target schema's as without one: the
// role reads and writes the schema's tables, reads the runner's state
// there, and gains nothing in the extension schema.
func TestJobWithExtensionSchemas(t *testing.T) {
	role := roles(t, "app-api")[0]
	dbURL := testdb.NewPostgres(t)
	testdb.Exec(t, dbURL,
		`CREATE SCHEMA app`, `CREATE SCHEMA extensions`,
		`CREATE EXTENSION citext SCHEMA extensions`, `CREATE EXTENSION pg_trgm SCHEMA extensions`, `CREATE EXTENSION pgcrypto SCHEMA extensions`,
	)
	path, _ := contactsPlan(t)
	app := "app"
	job := &migrate.Job{Version: migrate.JobVersion, Phase: migrate.All, Databases: []*migrate.JobDatabase{{
		Service: "shop", DatabaseURL: dbURL, Schema: &app, ExtensionSchemas: []string{"extensions"}, WidenOnly: true, Plan: path,
		Privileges: &migrate.Privileges{ReadWrite: []string{role}, ReadState: true},
	}}}
	ran := invoke(t, nil, "job", "--job", writeJob(t, job)).
		expect(t, exitOK, "service shop: read and write privileges on 4 object(s) in 1 schema(s) for "+role)
	t.Log(ran.stdout)
	for _, c := range []struct {
		table, privilege string
		want             bool
	}{
		{"app.contact", "UPDATE", true}, {`app."order"`, "INSERT", true},
		{"app.superschematic_schema_state", "SELECT", true}, {"app.superschematic_schema_state", "UPDATE", false},
		{"app.superschematic_migrations", "SELECT", false},
	} {
		if got := can(t, dbURL, role, c.table, c.privilege); got != c.want {
			t.Errorf("%s may %s %s: %t, want %t", role, c.privilege, c.table, got, c.want)
		}
	}
	if got := testdb.Strings(t, dbURL, `SELECT has_schema_privilege($1, 'extensions', 'USAGE')::text`, role); !slices.Equal(got, []string{"false"}) {
		t.Fatalf("the job gave %s USAGE on the extension schema: %v", role, got)
	}
}
