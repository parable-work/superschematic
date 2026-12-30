package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// TestWorkerdActorID derives the IDs workerd 1.20261207.1 gave the D1
// databases of a wrangler.jsonc: idFromName of the binding, DB, when the
// database has no database_id, and of its database_id when it has one.
func TestWorkerdActorID(t *testing.T) {
	for name, want := range map[string]string{
		"DB":              "56e576b503af5680f357b37e00257005ceb1f2db5ea7fd6650dacdb27eb11962",
		"shop-dev-orders": "6cd46d5499dbc2a2800d06fc750c6770d76fa9f3fb88ef5820a9a529729c135d",
	} {
		if got := workerdActorID(workerdD1UniqueKey, name); got != want {
			t.Errorf("workerdActorID(%q) = %s; want %s", name, got, want)
		}
	}
}

// workerdNotesEnv is an environment on the workerd target with one server
// and one D1 database, and a Postgres database the console leaves out.
func workerdNotesEnv() *ir.ResolvedEnvironment {
	return &ir.ResolvedEnvironment{
		Version: ir.ResolvedEnvironmentVersion, Stack: "notes-stack", Environment: "Edge", Target: workerdTargetName,
		Deployables: []*ir.ResolvedDeployable{
			{Name: "notes-api", Kind: ir.DeployableServer, Platform: "workerd.server", Services: []ir.ServiceRef{{Name: "notes-api"}}},
			{Name: "notes-db", Kind: ir.DeployableDatabase, Platform: "workerd.d1", Dialect: "sqlite", Services: []ir.ServiceRef{{Name: "notes-db"}}},
			{Name: "ledger-db", Kind: ir.DeployableDatabase, Platform: "workerd.postgres", Dialect: "postgres", Services: []ir.ServiceRef{{Name: "ledger-db"}}},
		},
	}
}

// TestWorkerdD1Files finds each D1 database's file as workerd lays it
// out: under --data-dir by the composed wrangler.jsonc's database_id, or
// its binding, and at the same file by the workerd.capnp a composed bundle
// that reaches Postgres has; and under the bundle's data/d1 by the DB
// service's name in the multi-isolate topology.
func TestWorkerdD1Files(t *testing.T) {
	env := workerdNotesEnv()
	bundle, data := t.TempDir(), t.TempDir()
	cfg := workerdconfig.Config{D1Databases: []workerdconfig.D1Database{
		{Binding: "NOTES_DB_DATABASE", DatabaseName: "notes-db", DatabaseID: "notes-stack-edge-notes-db"},
		{Binding: "TAGS_DB_DATABASE", DatabaseName: "tags-db"},
	}}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "wrangler.jsonc"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := workerdD1Files(env, bundle, data, false)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"notes-db": filepath.Join(data, "d1", "D1Database", workerdActorID("D1Database", "notes-stack-edge-notes-db")+".sqlite"),
		"tags-db":  filepath.Join(data, "d1", "D1Database", workerdActorID("D1Database", "TAGS_DB_DATABASE")+".sqlite"),
	}
	if len(got) != len(want) || got["notes-db"] != want["notes-db"] || got["tags-db"] != want["tags-db"] {
		t.Errorf("composed: %v; want %v", got, want)
	}

	postgres := t.TempDir()
	if err := os.WriteFile(filepath.Join(postgres, "workerd.capnp"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = workerdD1Files(env, postgres, data, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["notes-db"] != want["notes-db"] {
		t.Errorf("composed with Postgres: %v; want notes-db at %s", got, want["notes-db"])
	}

	got, err = workerdD1Files(env, bundle, data, true)
	if err != nil {
		t.Fatal(err)
	}
	if file := filepath.Join(bundle, "data", "d1", "D1Database", workerdActorID("D1Database", "notes-db")+".sqlite"); len(got) != 1 || got["notes-db"] != file {
		t.Errorf("multi-isolate: %v; want notes-db at %s", got, file)
	}

	shown := workerdConsoleEnvironment(env)
	if len(shown.Deployables) != 2 || shown.Deployables[1].Name != "notes-db" || len(env.Deployables) != 3 {
		t.Errorf("the console's environment holds %v", shown.Deployables)
	}
}

// TestServeConsoleOverWorkerd serves the console over a workerd
// environment's D1 files, as stack dev does: it reads rows with the
// migration runner at the file workerd keeps for the database, answers
// the migration status from the model stack dev recorded it applied,
// keeps workerd's lines as one process, and changes nothing.
func TestServeConsoleOverWorkerd(t *testing.T) {
	t.Setenv(local.MigrateEnv, "")
	env := workerdNotesEnv()
	model := &sqlmigrate.Model{Version: 1, Dialect: sqlmigrate.SQLite, Service: "notes-db", Tables: []*sqlmigrate.Table{{
		Name:       "notes",
		Columns:    []*sqlmigrate.Column{{Name: "id", Type: "TEXT"}, {Name: "title", Type: "TEXT"}},
		PrimaryKey: &sqlmigrate.Constraint{Name: "notes_pkey", Columns: []string{"id"}},
	}}}
	hosted := map[string]console.Service{"notes-db": {Schema: &ir.Schema{}, Model: model}}

	state := t.TempDir()
	file := workerdD1File(filepath.Join(state, "workerd-data", "d1"), "notes-stack-edge-notes-db")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	models := filepath.Join(state, workerdModelsDir)
	runner := &fileRunner{out: `{"version":1,"service":"notes-db","rows":[[["n1","tea"]]],"total":1}`}
	live := workerdConsoleLive{
		files:  local.SQLiteFiles{Provisioner: &local.Provisioner{Runner: runner}, Environment: env, Files: map[string]string{"notes-db": file}},
		models: models,
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	output := console.NewOutputLog(0)
	if _, err := output.TeeProcess(&bytes.Buffer{}, console.WorkerdProcess).Write([]byte("workerd/server/server.c++:1: info: serving\n")); err != nil {
		t.Fatal(err)
	}
	stop, err := serveConsole(context.Background(), output.Tee(&out), port, workerdConsoleEnvironment(env), hosted, live, output)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	base := "http://" + listener.Addr().String()
	if !strings.Contains(out.String(), "Console: "+base+"/ (its API under /api/; it changes nothing)") {
		t.Errorf("stack dev printed %q", out.String())
	}

	// Before stack dev records a model, the database has none applied.
	if code, body := httpGet(t, base+"/api/databases/notes-db/migrations"); code != http.StatusOK || !strings.Contains(body, `"recorded": false`) || strings.Contains(body, `"error"`) {
		t.Errorf("GET migrations before a model: %d %s", code, body)
	}
	if err := os.MkdirAll(models, 0o755); err != nil {
		t.Fatal(err)
	}
	recorded, err := json.Marshal(model)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(models, "notes-db.model.json"), recorded, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, body := httpGet(t, base+"/api/databases/notes-db/migrations"); code != http.StatusOK || !strings.Contains(body, `"current": true`) {
		t.Errorf("GET migrations: %d %s", code, body)
	}

	if code, body := httpGet(t, base+"/api/databases/notes-db/services/notes-db/tables/notes/rows"); code != http.StatusOK || !strings.Contains(body, `"tea"`) {
		t.Errorf("GET rows: %d %s", code, body)
	}
	ran := runner.ran()
	if len(ran) != 1 || !strings.HasPrefix(ran[0], "read ") || !strings.HasSuffix(ran[0], "--database-url "+local.SQLiteURL(file)) {
		t.Errorf("the runner ran %q", ran)
	}

	for path, want := range map[string]string{
		"/api/environment":              `"writes": false`,
		"/api/databases":                `"notes-db"`,
		"/api/deployables/notes-api":    `"process": "workerd"`,
		"/api/processes/workerd/output": `info: serving`,
	} {
		if code, body := httpGet(t, base+path); code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("GET %s: %d %s; want %q", path, code, body, want)
		}
	}
	if code, body := httpGet(t, base+"/api/databases"); strings.Contains(body, "ledger-db") {
		t.Errorf("GET /api/databases shows the Postgres database: %d %s", code, body)
	}

	req, err := http.NewRequest(http.MethodPost, base+"/api/jobs/any/run", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(console.WriteHeader, console.WriteHeaderValue)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("POST a job's run: %d; want 403", resp.StatusCode)
	}
}

// TestWorkerdD1FileUnderWorkerd runs a Worker under the workerd the
// runtime's harness pins, which writes a row to its D1 database, and finds
// the database's file where workerdD1Files says it is. With the migration
// runner on hand (SUPERSCHEMATIC_MIGRATE or PATH) it reads the row there
// as the console does. It skips without workerd (bun install
// --frozen-lockfile in runtime/http/typescript/test/workerd).
func TestWorkerdD1FileUnderWorkerd(t *testing.T) {
	if testing.Short() {
		t.Skip("runs workerd")
	}
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	workerd := filepath.Join(repo, "runtime", "http", "typescript", "test", "workerd", "node_modules", ".bin", "workerd")
	if _, err := os.Stat(workerd); err != nil {
		if workerd, err = exec.LookPath("workerd"); err != nil {
			t.Skipf("workerd not available: %v", err)
		}
	}
	bundle, data := t.TempDir(), t.TempDir()
	cfg := `{
  "name": "notes-stack-edge",
  "main": "worker.js",
  "compatibility_date": "2026-09-15",
  "no_bundle": true,
  "d1_databases": [{"binding": "NOTES_DB_DATABASE", "database_name": "notes-db", "database_id": "notes-stack-edge-notes-db"}]
}`
	worker := `export default {
  async test(_controller, env) {
    await env.NOTES_DB_DATABASE.exec("CREATE TABLE notes (id TEXT PRIMARY KEY, title TEXT NOT NULL)");
    await env.NOTES_DB_DATABASE.prepare("INSERT INTO notes (id, title) VALUES (?, ?)").bind("n1", "tea").run();
  },
};
`
	if err := os.WriteFile(filepath.Join(bundle, "wrangler.jsonc"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "worker.js"), []byte(worker), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(workerd, "test", "--experimental", "--data-dir", data, filepath.Join(bundle, "wrangler.jsonc"))
	cmd.Dir = bundle
	if done, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("workerd test: %v\n%s", err, done)
	}
	files, err := workerdD1Files(workerdNotesEnv(), bundle, data, false)
	if err != nil {
		t.Fatal(err)
	}
	file := files["notes-db"]
	if _, err := os.Stat(file); err != nil {
		found, _ := filepath.Glob(filepath.Join(data, "d1", "*", "*.sqlite"))
		t.Fatalf("no D1 file where workerdD1Files says (%v); workerd wrote %v", err, found)
	}

	runner := os.Getenv(local.MigrateEnv)
	if runner == "" {
		if runner, err = exec.LookPath(local.MigrateBinary); err != nil {
			t.Logf("the migration runner is not on hand, so the row is not read: %v", err)
			return
		}
	}
	live := workerdConsoleLive{files: local.SQLiteFiles{Provisioner: &local.Provisioner{Migrate: runner}, Environment: workerdNotesEnv(), Files: files}}
	read := `{"version":1,"service":"notes-db","dialect":"sqlite","rows":"SELECT json_object('id', id, 'title', title) FROM notes","count":"SELECT count(*) FROM notes"}`
	got, err := live.Read(context.Background(), "notes-db", []byte(read))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), `{"id":"n1","title":"tea"}`) || !strings.Contains(string(got), `"total":1`) {
		t.Errorf("read %s", got)
	}
}
