package local_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/stack/local"
	"github.com/parable-work/superschematic/registry"
)

// TestQueue runs a queue document with the migration runner on the
// database of the DB service that declares the queue, at the URL the
// environment resolved for it: it hands the runner the document and the
// URL, returns what the runner printed and removes the document. A
// refusal comes back as the runner's line, a database that does not
// answer says to run the environment with stack dev, and a service the
// environment hosts no database of, or a runner that is not there, is
// refused before anything runs.
func TestQueue(t *testing.T) {
	t.Setenv(local.MigrateEnv, "")
	f := newFixture(t, "Dev")
	url := local.DatabaseURL(f.pgPort, "shop_db")
	if got, err := local.DatabaseURLOf(f.env, "shop-db"); err != nil || got != url {
		t.Fatalf("DatabaseURLOf: %q, %v; want %q", got, err, url)
	}
	doc := []byte(`{"version": 1}` + "\n")
	ctx := context.Background()

	f.runner.rules = []rule{{prefix: "/bin/superschematic-migrate queue --queue ", times: 1, out: `{"version": 1, "ids": []}`}}
	out, err := f.prov.Queue(ctx, f.req, "shop-db", doc)
	if err != nil || string(out) != `{"version": 1, "ids": []}` {
		t.Fatalf("Queue: %q, %v", out, err)
	}
	cmd := f.runner.commands[len(f.runner.commands)-1]
	if len(cmd.Args) != 5 || cmd.Args[0] != "queue" || cmd.Args[1] != "--queue" || cmd.Args[3] != "--database-url" || cmd.Args[4] != url {
		t.Fatalf("the runner ran %q", cmd.String())
	}
	if _, err := os.Stat(cmd.Args[2]); !os.IsNotExist(err) {
		t.Errorf("the document %s outlived the run: %v", cmd.Args[2], err)
	}

	f.runner.rules = []rule{{prefix: "/bin/superschematic-migrate queue", times: 1,
		stderr: "superschematic-migrate: queue OrderPlaced of shop-db: 1 of the 1 message(s) named are not dead, so none was dropped: x is ready"}}
	if _, err := f.prov.Queue(ctx, f.req, "shop-db", doc); err == nil || err.Error() != "local: queue OrderPlaced of shop-db: 1 of the 1 message(s) named are not dead, so none was dropped: x is ready" {
		t.Fatalf("got %v", err)
	}

	f.runner.rules = []rule{{prefix: "/bin/superschematic-migrate queue", times: 1,
		stderr: fmt.Sprintf("superschematic-migrate: postgres: connect: failed to connect to `user=postgres database=shop_db`: 127.0.0.1:%d: dial error: connection refused", f.pgPort)}}
	if _, err := f.prov.Queue(ctx, f.req, "shop-db", doc); err == nil ||
		!strings.Contains(err.Error(), "local: the database of shop-db at "+url+" does not answer (postgres: connect: failed to connect") ||
		!strings.HasSuffix(err.Error(), "run the environment with superschematic stack dev --environment Dev, then run this from another terminal") {
		t.Fatalf("got %v", err)
	}

	n := len(f.runner.commands)
	if _, err := f.prov.Queue(ctx, f.req, "shop-api", doc); err == nil || err.Error() != "local: environment Dev hosts no database of shop-api" {
		t.Fatalf("got %v", err)
	}
	f.runner.missing = []string{local.MigrateBinary}
	if _, err := f.prov.Queue(ctx, f.req, "shop-db", doc); err == nil || !strings.Contains(err.Error(), "superschematic-migrate is not on PATH") {
		t.Fatalf("got %v", err)
	}
	if len(f.runner.commands) != n {
		t.Errorf("a refused operation ran %q", f.runner.lines("")[n:])
	}
}

// TestQueueOnASQLiteDatabase runs a queue document on the SQLite file of a
// database on SQLite (D68): the file under the environment's state
// directory, at its sqlite: URL, which stack dev created. A file that is
// not there yet is refused before the runner runs, which would create an
// empty database, and so is a request with no state directory.
func TestQueueOnASQLiteDatabase(t *testing.T) {
	t.Setenv(local.MigrateEnv, "")
	f := liteFixture(t)
	file := f.stateFile(t)
	doc := []byte(`{"version": 1}` + "\n")
	ctx := context.Background()

	if _, err := f.prov.Queue(ctx, f.req, "notes-db", doc); err == nil ||
		!strings.Contains(err.Error(), "local: the SQLite database of notes-db, "+file+", is not there") ||
		!strings.HasSuffix(err.Error(), "run the environment with superschematic stack dev --environment Dev, which creates and migrates it, then run this again") {
		t.Fatalf("a missing file: %v", err)
	}
	if len(f.runner.commands) != 0 {
		t.Fatalf("a refused operation ran %q", f.runner.lines(""))
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.runner.rules = []rule{{prefix: "/bin/superschematic-migrate queue --queue ", times: 1, out: `{"version": 1, "ids": []}`}}
	out, err := f.prov.Queue(ctx, f.req, "notes-db", doc)
	if err != nil || string(out) != `{"version": 1, "ids": []}` {
		t.Fatalf("Queue: %q, %v", out, err)
	}
	cmd := f.runner.commands[len(f.runner.commands)-1]
	if len(cmd.Args) != 5 || cmd.Args[3] != "--database-url" || cmd.Args[4] != local.SQLiteURL(file) {
		t.Fatalf("the runner ran %q", cmd.String())
	}

	req := f.req
	req.Backend = registry.StateBackend{}
	if _, err := f.prov.Queue(ctx, req, "notes-db", doc); err == nil || err.Error() != "local: environment Dev hosts no database of notes-db" {
		t.Fatalf("no state directory: %v", err)
	}
}

// TestMigrationStatus reads a DB service's migration status with the
// migration runner's status --json, at the URL the environment resolved
// for its database, as the stack's console does (#700): it hands back
// what the runner printed, the runner's refusal as its own line, and a
// database that does not answer says to run the environment first. A
// database on SQLite is read at its file's sqlite: URL, once the file is
// there.
func TestMigrationStatus(t *testing.T) {
	t.Setenv(local.MigrateEnv, "")
	f := newFixture(t, "Dev")
	url := local.DatabaseURL(f.pgPort, "shop_db")
	ctx := context.Background()
	status := `{"version":1,"service":"shop-db","recorded":false}`

	f.runner.rules = []rule{{prefix: "/bin/superschematic-migrate status --service shop-db --json --database-url " + url, times: 1, out: status}}
	if out, err := f.prov.MigrationStatus(ctx, f.req, "shop-db"); err != nil || string(out) != status {
		t.Fatalf("MigrationStatus: %q, %v", out, err)
	}

	f.runner.rules = []rule{{prefix: "/bin/superschematic-migrate status", times: 1,
		stderr: "superschematic-migrate: flag provided but not defined: -json"}}
	if _, err := f.prov.MigrationStatus(ctx, f.req, "shop-db"); err == nil || err.Error() != "local: flag provided but not defined: -json" {
		t.Fatalf("an older runner: %v", err)
	}
	f.runner.rules = []rule{{prefix: "/bin/superschematic-migrate status", times: 1,
		stderr: fmt.Sprintf("superschematic-migrate: postgres: connect: failed to connect to `user=postgres database=shop_db`: 127.0.0.1:%d: dial error: connection refused", f.pgPort)}}
	if _, err := f.prov.MigrationStatus(ctx, f.req, "shop-db"); err == nil ||
		!strings.Contains(err.Error(), "local: the database of shop-db at "+url+" does not answer") {
		t.Fatalf("a database that does not answer: %v", err)
	}
	n := len(f.runner.commands)
	if _, err := f.prov.MigrationStatus(ctx, f.req, "shop-api"); err == nil || err.Error() != "local: environment Dev hosts no database of shop-api" {
		t.Fatalf("got %v", err)
	}
	if len(f.runner.commands) != n {
		t.Errorf("a refused read ran %q", f.runner.lines("")[n:])
	}

	lite := liteFixture(t)
	file := lite.stateFile(t)
	if _, err := lite.prov.MigrationStatus(ctx, lite.req, "notes-db"); err == nil || !strings.Contains(err.Error(), "local: the SQLite database of notes-db, "+file+", is not there") {
		t.Fatalf("a missing file: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	lite.runner.rules = []rule{{prefix: "/bin/superschematic-migrate status --service notes-db --json --database-url " + local.SQLiteURL(file), times: 1, out: status}}
	if out, err := lite.prov.MigrationStatus(ctx, lite.req, "notes-db"); err != nil || string(out) != status {
		t.Fatalf("MigrationStatus on SQLite: %q, %v", out, err)
	}
}

// TestRead runs the console's read document with the migration runner's
// read, from a file of its own, at the URL a queue operation runs at, and
// hands back what the runner printed, or its refusal as its own line.
func TestRead(t *testing.T) {
	t.Setenv(local.MigrateEnv, "")
	f := newFixture(t, "Dev")
	url := local.DatabaseURL(f.pgPort, "shop_db")
	ctx := context.Background()
	result := `{"version":1,"service":"shop-db","rows":[]}`

	f.runner.rules = []rule{{prefix: "/bin/superschematic-migrate read --read ", times: 1, out: result}}
	out, err := f.prov.Read(ctx, f.req, "shop-db", []byte(`{"version":1}`))
	if err != nil || string(out) != result {
		t.Fatalf("Read: %q, %v", out, err)
	}
	last := f.runner.commands[len(f.runner.commands)-1]
	if line := strings.Join(last.Args, " "); !strings.HasSuffix(line, " --database-url "+url) || !strings.Contains(line, "superschematic-read-") {
		t.Errorf("Read ran %q", line)
	}

	f.runner.rules = []rule{{prefix: "/bin/superschematic-migrate read", times: 1,
		stderr: `superschematic-migrate: unknown command "read"`}}
	if _, err := f.prov.Read(ctx, f.req, "shop-db", []byte(`{}`)); err == nil || err.Error() != `local: unknown command "read"` {
		t.Fatalf("an older runner: %v", err)
	}
	if _, err := f.prov.Read(ctx, f.req, "shop-api", []byte(`{}`)); err == nil || err.Error() != "local: environment Dev hosts no database of shop-api" {
		t.Fatalf("got %v", err)
	}
}

// TestSQLiteFiles reads the migration status and the rows of the SQLite
// files of an environment that builds as one binary, and runs a queue
// document on them, for the console under stack dev (#700): the
// provisioner's runner commands, at each DB service's file the binary
// holds, in place of the one a local environment resolves. A file that is
// not there and a service with no file are refused before the runner
// runs, and the runner's refusal comes back as its own line.
func TestSQLiteFiles(t *testing.T) {
	t.Setenv(local.MigrateEnv, "")
	f := liteFixture(t)
	file := filepath.Join(t.TempDir(), "databases", "notes_db.sqlite")
	files := local.SQLiteFiles{Provisioner: f.prov, Environment: f.env, Files: map[string]string{"notes-db": file}}
	ctx := context.Background()
	doc := []byte(`{"version": 1}` + "\n")

	if _, err := files.Read(ctx, "notes-db", doc); err == nil ||
		!strings.Contains(err.Error(), "local: the SQLite database of notes-db, "+file+", is not there") {
		t.Fatalf("a missing file: %v", err)
	}
	if _, err := files.MigrationStatus(ctx, "notes-api"); err == nil || err.Error() != "local: environment Dev hosts no database of notes-api" {
		t.Fatalf("a service with no file: %v", err)
	}
	if len(f.runner.commands) != 0 {
		t.Fatalf("a refused read ran %q", f.runner.lines(""))
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	url := local.SQLiteURL(file)
	status := `{"version":1,"service":"notes-db","recorded":true}`
	f.runner.rules = []rule{
		{prefix: "/bin/superschematic-migrate status --service notes-db --json --database-url " + url, times: 1, out: status},
		{prefix: "/bin/superschematic-migrate read --read ", times: 1, out: `{"version":1,"service":"notes-db","rows":[]}`},
		{prefix: "/bin/superschematic-migrate queue --queue ", times: 1, out: `{"version": 1, "ids": []}`},
	}
	if out, err := files.MigrationStatus(ctx, "notes-db"); err != nil || string(out) != status {
		t.Fatalf("MigrationStatus: %q, %v", out, err)
	}
	if out, err := files.Read(ctx, "notes-db", doc); err != nil || !strings.Contains(string(out), `"rows":[]`) {
		t.Fatalf("Read: %q, %v", out, err)
	}
	if out, err := files.Queue(ctx, "notes-db", doc); err != nil || string(out) != `{"version": 1, "ids": []}` {
		t.Fatalf("Queue: %q, %v", out, err)
	}
	for _, cmd := range f.runner.commands {
		if line := strings.Join(cmd.Args, " "); !strings.HasSuffix(line, " --database-url "+url) {
			t.Errorf("the runner ran %q, not at the binary's file", line)
		}
	}
	f.runner.rules = []rule{{prefix: "/bin/superschematic-migrate queue", times: 1,
		stderr: "superschematic-migrate: queue PinNote of notes-db: 1 of the 1 message(s) named are not dead, so none was dropped: x is ready"}}
	if _, err := files.Queue(ctx, "notes-db", doc); err == nil || err.Error() != "local: queue PinNote of notes-db: 1 of the 1 message(s) named are not dead, so none was dropped: x is ready" {
		t.Fatalf("a refusal: %v", err)
	}
}
