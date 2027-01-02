package local_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stack/local"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// Reload with the migration runner's own binary over a SQLite file, or a
// database of its own on a Postgres server: what a migration the rows refuse
// leaves, and how the environment goes on from it (#1256). The rest of the
// machine is fake.

// runs answers a command of the migration runner with bin, its binary, on
// the database at url where it is set, for the one the environment names.
func (w *watched) runs(bin, url string) {
	w.migrate = func(cmd local.Command) ([]byte, error) {
		args := slices.Clone(cmd.Args)
		if i := slices.Index(args, "--database-url"); url != "" && i >= 0 {
			args[i+1] = url
		}
		run := exec.Command(bin, args...)
		var stderr strings.Builder
		run.Stderr = &stderr
		out, err := run.Output()
		if cmd.Stdout != nil {
			_, _ = cmd.Stdout.Write(out)
		}
		if err != nil {
			return out, &local.RunError{Command: cmd.String(), Err: err, Stderr: stderr.String()}
		}
		return out, nil
	}
}

// liteModel is notes-db's model, a table of accounts, as edits change it.
func liteModel(t *testing.T, edits ...func(*sqlmigrate.Model)) *sqlmigrate.Model {
	t.Helper()
	model := vectorModel(t, filepath.Join("..", "sqlite-columns", "01-create.plan.json"), "notes-db")
	for _, edit := range edits {
		edit(model)
	}
	return model
}

func withColumn(name string, nullable bool) func(*sqlmigrate.Model) {
	return func(m *sqlmigrate.Model) {
		m.Tables[0].Columns = append(m.Tables[0].Columns, &sqlmigrate.Column{Name: name, Type: "TEXT", Nullable: nullable})
	}
}

func withoutColumn(name string) func(*sqlmigrate.Model) {
	return func(m *sqlmigrate.Model) {
		m.Tables[0].Columns = slices.DeleteFunc(m.Tables[0].Columns, func(c *sqlmigrate.Column) bool { return c.Name == name })
	}
}

// withPiece declares raw SQL that runs up last, and down where it goes.
func withPiece(id, after, up, down string) func(*sqlmigrate.Model) {
	return func(m *sqlmigrate.Model) {
		statements := []string{up}
		m.RawSQL = append(m.RawSQL, &sqlmigrate.RawSQL{
			ID: id, Position: "indexes", After: after, Statements: statements, Down: []string{down}, Checksum: sqlutil.StatementsChecksum(statements),
		})
	}
}

// watchLite runs the lite stack with Watch over the runner's own binary,
// notes-db at liteModel.
func watchLite(t *testing.T) *watched {
	t.Helper()
	s, services := liteStack()
	bin := buildMigrateRunner(t)
	return watchStack(t, s, services, "Dev", func(w *watched) {
		w.runs(bin, "")
		w.writeModel(t, "notes-db", liteModel(t))
	})
}

// sql runs statements on notes-db's file, as the plan of a service of their
// own.
func (w *watched) sql(t *testing.T, statements ...string) {
	t.Helper()
	w.scripts++
	model := &sqlmigrate.Model{Version: sqlmigrate.ModelVersion, Dialect: sqlmigrate.SQLite, Service: fmt.Sprintf("script-%d", w.scripts)}
	hash, err := model.Hash()
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := model.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	plan := &sqlmigrate.Plan{Version: sqlmigrate.PlanVersion, Dialect: model.Dialect, Service: model.Service, To: hash, ToModel: canonical, Steps: []*sqlmigrate.Step{{
		Index: 1, Phase: sqlmigrate.Expand, Op: "runRawSQL", Subject: "rawSql/script", Statements: statements, Transactional: true,
	}}}
	if err := plan.Seal(); err != nil {
		t.Fatal(err)
	}
	data, err := plan.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "script.plan.json")
	writeSource(t, path, string(data))
	if _, err := w.migrate(local.Command{Args: []string{"apply", "--plan", path, "--database-url", "sqlite:" + filepath.ToSlash(w.stateFile(t))}}); err != nil {
		t.Fatal(err)
	}
}

// status is what the runner says of notes-db.
func (w *watched) status(t *testing.T) string {
	t.Helper()
	out, err := w.migrate(local.Command{Args: []string{"status", "--service", "notes-db", "--database-url", "sqlite:" + filepath.ToSlash(w.stateFile(t))}})
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// idle checks that no plan is in progress.
func (w *watched) idle(t *testing.T) {
	t.Helper()
	if status := w.status(t); !strings.Contains(status, "plan in progress: none\n") {
		t.Errorf("the runner says:\n%s\nwant no plan in progress", status)
	}
}

// stops reloads w, whose migration must stop, and checks what it left of the
// database and that every process runs on.
func (w *watched) stops(t *testing.T, left local.Left, want string) {
	t.Helper()
	before := w.running()
	did, err := w.prov.Reload(context.Background(), w.req)
	var stopped *local.MigrationError
	if !errors.As(err, &stopped) || stopped.Service != "notes-db" || stopped.Left != left || !strings.Contains(err.Error(), want) {
		t.Fatalf("Reload = %#v (%v), want a migration of notes-db that stopped, left %v, and says %q\n%s", stopped, err, left, want, w.out)
	}
	wantReloaded(t, did, local.Reloaded{})
	if after := w.running(); !slices.Equal(after, before) {
		t.Errorf("after the migration that stopped %v run, want %v", after, before)
	}
}

var kept = local.Reloaded{Kept: 2}

func migrated() local.Reloaded { return local.Reloaded{Migrated: []string{"notes-db"}, Kept: 2} }

// TestReloadHoldsAMigrationThatRowsMayRefuse: a required column with no
// default is added to an empty table. Once the table has a row it holds the
// reload, which leaves no plan in progress: the edit undone is nothing to
// do, and another edit migrates.
func TestReloadHoldsAMigrationThatRowsMayRefuse(t *testing.T) {
	w := watchLite(t)
	w.writeModel(t, "notes-db", liteModel(t, withColumn("owner", false)))
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, migrated())

	w.sql(t, `INSERT INTO account (id, name, balance, owner) VALUES ('1', 'Ada', 0, 'ada')`)
	w.writeModel(t, "notes-db", liteModel(t, withColumn("owner", false), withColumn("email", false)))
	w.forget()
	did, err := w.prov.Reload(context.Background(), w.req)
	var held *local.HeldError
	if !errors.As(err, &held) || len(held.Hazards) != 1 {
		t.Fatalf("Reload = %v, want it held for one step", err)
	}
	if h := held.Hazards[0]; h.Service != "notes-db" || h.Table != "account" || h.ID != "data-dependent:table/account/column/email" || h.Reason == "" {
		t.Errorf("held for %+v", h)
	}
	wantReloaded(t, did, local.Reloaded{})
	for _, line := range w.runner.lines(w.req.Dir) {
		if strings.Contains(line, "superschematic-migrate apply") {
			t.Errorf("a held reload ran %s", line)
		}
	}
	w.idle(t)

	w.writeModel(t, "notes-db", liteModel(t, withColumn("owner", false)))
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, kept)
	w.writeModel(t, "notes-db", liteModel(t, withColumn("owner", false), withColumn("email", true)))
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, migrated())
	w.idle(t)
}

// TestReloadUndoesAMigrationThatNeverBegan: the first step of an edit's
// migration fails. The edit undone ends the plan in progress, and so does
// another edit in its place.
func TestReloadUndoesAMigrationThatNeverBegan(t *testing.T) {
	broken := withPiece("broken", "", "INSERT INTO missing VALUES (1)", "SELECT 1")
	w := watchLite(t)
	w.writeModel(t, "notes-db", liteModel(t, broken))
	w.stops(t, local.LeftNothing, "no such table: missing")

	w.writeModel(t, "notes-db", liteModel(t))
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, kept)
	w.idle(t)
	if _, lines := w.reload(t, w.req); slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "superschematic-migrate") }) {
		t.Errorf("the next reload asks the database again:\n%s", strings.Join(lines, "\n"))
	}

	w.writeModel(t, "notes-db", liteModel(t, broken))
	w.stops(t, local.LeftNothing, "no such table: missing")
	w.writeModel(t, "notes-db", liteModel(t, withColumn("email", true)))
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, migrated())
	w.idle(t)
}

// TestReloadOfAMigrationThatStopsPartWay: a later step of an edit's
// migration fails. No other edit to the schema is applied, or said to be,
// until the migration has finished. With the edit undone the environment runs
// on, as at a start, and takes an edit to its code. The edit brought back,
// with what stopped it put right, finishes the migration.
func TestReloadOfAMigrationThatStopsPartWay(t *testing.T) {
	const unfinished = "an edit's migration began and did not finish"
	edited := liteModel(t, withColumn("email", true), withPiece("copied", "", "INSERT INTO missing VALUES (1)", "SELECT 1"))
	corrected := liteModel(t, withColumn("email", true), withPiece("copied", "", "INSERT INTO account VALUES ('1', 'Ada', 0, '')", "SELECT 1"))
	phone := liteModel(t, withColumn("phone", true))
	w := watchLite(t)
	w.writeModel(t, "notes-db", edited)
	w.stops(t, local.LeftExpanding, "no such table: missing")
	for _, other := range []*sqlmigrate.Model{corrected, phone} {
		w.writeModel(t, "notes-db", other)
		w.stops(t, local.LeftExpanding, unfinished)
	}
	if strings.Contains(w.out.String(), unfinished) {
		t.Errorf("the provisioner prints what it returned:\n%s", w.out)
	}

	w.writeModel(t, "notes-db", liteModel(t))
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, kept)
	if printed := strings.Count(w.out.String(), unfinished); printed != 1 {
		t.Errorf("the undone edit says %d times that the migration is unfinished, want once:\n%s", printed, w.out)
	}
	writeSource(t, filepath.Join(w.req.OutputRoot, local.ModulePath(w.env.Stack, "notes"), "main.ts"), "export const edited = true")
	did, lines := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Restarted: []string{"notes"}, Kept: 1})
	if slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "superschematic-migrate") }) {
		t.Errorf("an edit to the code asks the database again:\n%s", strings.Join(lines, "\n"))
	}
	w.writeModel(t, "notes-db", phone)
	w.stops(t, local.LeftExpanding, unfinished)

	w.sql(t, `CREATE TABLE missing (id INTEGER)`)
	w.writeModel(t, "notes-db", edited)
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, migrated())
	w.idle(t)
}

// TestReloadFinishesWhatAStartBegan: a start applies an edit that Reload
// holds, and its second step fails. The environment starts with the edit
// undone. The edit brought back is not held: it cannot be changed any more,
// and a start was told to apply it.
func TestReloadFinishesWhatAStartBegan(t *testing.T) {
	for _, c := range []struct {
		name         string
		edit         func(*sqlmigrate.Model)
		stops, right string
	}{
		{"one the rows refuse", func(m *sqlmigrate.Model) {
			m.Tables[0].Indexes = append(m.Tables[0].Indexes, &sqlmigrate.Index{Name: "account_name_key", Columns: []string{"name"}, Unique: true})
		}, "UNIQUE constraint failed: account.name", `DELETE FROM account WHERE id = '2'`},
		{"one that deletes data", func(m *sqlmigrate.Model) {
			withPiece("copied", "", "INSERT INTO missing VALUES (1)", "SELECT 1")(m)
			withoutColumn("balance")(m)
		}, "no such table: missing", `CREATE TABLE missing (id INTEGER)`},
	} {
		t.Run(c.name, func(t *testing.T) {
			edited := liteModel(t, withColumn("email", true), c.edit)
			w := watchLite(t)
			w.sql(t, `INSERT INTO account (id, name, balance) VALUES ('1', 'Ada', 0), ('2', 'Ada', 0)`)
			w.writeModel(t, "notes-db", edited)
			var held *local.HeldError
			if _, err := w.prov.Reload(context.Background(), w.req); !errors.As(err, &held) || len(held.Hazards) != 1 {
				t.Fatalf("Reload = %v, want it held for one step", err)
			}
			var stopped *local.MigrationError
			if err := w.applyAll(t); !errors.As(err, &stopped) || stopped.Left != local.LeftExpanding || !strings.Contains(err.Error(), c.stops) {
				t.Fatalf("Apply = %v, want its second step to fail on %s", err, c.stops)
			}
			w.writeModel(t, "notes-db", liteModel(t))
			if err := w.applyAll(t); err != nil {
				t.Fatalf("%v\n%s", err, w.out)
			}

			w.writeModel(t, "notes-db", edited)
			w.stops(t, local.LeftExpanding, c.stops)
			w.sql(t, c.right)
			did, _ := w.reload(t, w.req)
			wantReloaded(t, did, migrated())
			w.idle(t)
		})
	}
}

// TestReloadAfterAContractThatNeverBegan: the first step that removes
// something fails. The database holds all that the edit adds, which is a
// model, and another edit's migration takes the place of the rest.
func TestReloadAfterAContractThatNeverBegan(t *testing.T) {
	piece := withPiece("piece", "", "SELECT 1", "INSERT INTO missing VALUES (1)")
	w := watchLite(t)
	w.writeModel(t, "notes-db", liteModel(t, piece))
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, migrated())

	w.writeModel(t, "notes-db", liteModel(t, withColumn("email", true)))
	w.stops(t, local.LeftExpanded, "no such table: missing")
	w.writeModel(t, "notes-db", liteModel(t, piece, withColumn("email", true), withColumn("phone", true)))
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, migrated())
	w.idle(t)
}

// TestReloadOfAUniqueConstraintThatRowsRefuse, on Postgres: a unique
// constraint over duplicates holds the reload, and a start fails to build
// its index, which is a step outside a transaction. That leaves nothing in
// progress: the edit undone is nothing to do, and another edit migrates.
func TestReloadOfAUniqueConstraintThatRowsRefuse(t *testing.T) {
	admin := os.Getenv("SUPERSCHEMATIC_MIGRATE_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("set SUPERSCHEMATIC_MIGRATE_TEST_DATABASE_URL to a Postgres whose role may create a database")
	}
	sql, url := postgresDatabase(t, admin)
	model := func(edits ...func(*sqlmigrate.Model)) *sqlmigrate.Model {
		model := ledgerModel(t, "shop-db")
		for _, edit := range edits {
			edit(model)
		}
		return model
	}
	unique := func(m *sqlmigrate.Model) {
		m.Tables[0].Uniques = append(m.Tables[0].Uniques, &sqlmigrate.Constraint{Name: "account_name_key", Columns: []string{"name"}})
	}
	bin := buildMigrateRunner(t)
	w := watchStack(t, shop(), stacktest.AcmeShop(), "Dev", func(w *watched) { w.runs(bin, url) })
	sql("INSERT INTO account (name, balance) VALUES ('Ada', 1), ('Ada', 2)")

	refused := func() {
		t.Helper()
		w.writeModel(t, "shop-db", model(unique))
		did, err := w.prov.Reload(context.Background(), w.req)
		var held *local.HeldError
		if !errors.As(err, &held) || len(held.Hazards) != 1 || held.Hazards[0].Table != "account" {
			t.Fatalf("Reload = %v, want it held for the rows of account", err)
		}
		wantReloaded(t, did, local.Reloaded{})
		var stopped *local.MigrationError
		if err := w.applyAll(t); !errors.As(err, &stopped) || stopped.Left != local.LeftNothing || !strings.Contains(err.Error(), "could not create unique index") {
			t.Fatalf("Apply = %#v (%v), want the duplicates to refuse the index, and nothing left of it", stopped, err)
		}
		if got := sql("SELECT count(*) FROM pg_index WHERE indexrelid = to_regclass('account_name_key')"); got != "0" {
			t.Errorf("the failed build left %s indexes", got)
		}
	}
	inProgress := func() string {
		t.Helper()
		return sql("SELECT COALESCE(plan_hash, 'none') FROM superschematic_schema_state")
	}

	refused()
	w.writeModel(t, "shop-db", model())
	did, _ := w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Kept: 4})
	if got := inProgress(); got != "none" {
		t.Errorf("the undone edit leaves plan %s in progress", got)
	}

	refused()
	w.writeModel(t, "shop-db", model(withColumn("colour", true)))
	did, _ = w.reload(t, w.req)
	wantReloaded(t, did, local.Reloaded{Migrated: []string{"shop-db"}, Kept: 4})
	if got := inProgress(); got != "none" {
		t.Errorf("another edit leaves plan %s in progress", got)
	}

	sql("DELETE FROM account WHERE balance = 2")
	w.writeModel(t, "shop-db", model(withColumn("colour", true), unique))
	if err := w.applyAll(t); err != nil {
		t.Fatalf("%v\n%s", err, w.out)
	}
	if got := sql("SELECT count(*) FROM pg_constraint WHERE conname = 'account_name_key'"); got != "1" {
		t.Errorf("the start added %s constraints", got)
	}
}

// postgresDatabase makes a database on the server admin names, for the
// length of the test, and returns what runs a statement in it, with the rows
// it prints, and its URL.
func postgresDatabase(t *testing.T, admin string) (sql func(statement string) string, database string) {
	t.Helper()
	module, bin := t.TempDir(), filepath.Join(t.TempDir(), "queuedb")
	// A module of its own, so the Postgres driver stays out of this one.
	if err := os.CopyFS(module, os.DirFS(filepath.Join("..", "..", "..", "cli", "testdata", "queuedb"))); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = module
	build.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "CGO_ENABLED=0", "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build queuedb: %v\n%s", err, out)
	}
	name := fmt.Sprintf("reload_migrate_%d", os.Getpid())
	run := func(command string, args ...string) string {
		t.Helper()
		out, err := exec.Command(bin, append([]string{command, admin, name}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("queuedb %s: %v\n%s", command, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	empty := filepath.Join(t.TempDir(), "empty.sql")
	writeSource(t, empty, "")
	run("create", empty)
	t.Cleanup(func() { run("drop") })
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return func(statement string) string { t.Helper(); return run("query", statement) }, u.String()
}

// TestApplyAfterAMigrationThatFailed: an environment starts after one whose
// start failed on its migration. Where no step ran, it starts with the edit
// undone; where a contract stopped part way, it goes on from the plan it
// wrote, which is none from the model the database holds by then.
func TestApplyAfterAMigrationThatFailed(t *testing.T) {
	w := watchLite(t)
	w.sql(t, `INSERT INTO account (id, name, balance) VALUES ('1', 'Ada', 0)`)
	w.writeModel(t, "notes-db", liteModel(t, withColumn("email", false)))
	var stopped *local.MigrationError
	if err := w.applyAll(t); !errors.As(err, &stopped) || stopped.Left != local.LeftNothing {
		t.Fatalf("Apply = %v, want the rows to refuse the migration, and the database unchanged", err)
	}
	pieces := []func(*sqlmigrate.Model){
		withPiece("first", "", "SELECT 1", "INSERT INTO missing VALUES (1)"),
		withPiece("second", "first", "SELECT 1", "SELECT 1"),
	}
	for _, model := range []*sqlmigrate.Model{liteModel(t), liteModel(t, pieces...)} {
		w.writeModel(t, "notes-db", model)
		if err := w.applyAll(t); err != nil {
			t.Fatalf("%v\n%s", err, w.out)
		}
		w.idle(t)
	}

	// A column comes, in the expand, and the pieces go, the second first.
	w.writeModel(t, "notes-db", liteModel(t, withColumn("email", true)))
	if err := w.applyAll(t); !errors.As(err, &stopped) || stopped.Left != local.LeftPart || !strings.Contains(err.Error(), "no such table: missing") {
		t.Fatalf("Apply = %v, want the contract to stop part way", err)
	}
	w.sql(t, `CREATE TABLE missing (id INTEGER)`)
	if err := w.applyAll(t); err != nil {
		t.Fatalf("%v\n%s\n%s", err, w.out, w.status(t))
	}
	w.idle(t)
}
