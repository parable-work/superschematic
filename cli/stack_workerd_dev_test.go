package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

func TestDevEnvironmentSelectsWorkerd(t *testing.T) {
	dir := t.TempDir()
	outRoot := filepath.Join(dir, "dist")

	writeEnv := func(env *ir.ResolvedEnvironment) {
		p := filepath.Join(outRoot, "stack", env.Stack, env.Environment, "environment.json")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeEnv(&ir.ResolvedEnvironment{
		Version:     1,
		Stack:       "demo",
		Environment: "SelfHosted",
		Target:      workerdTargetName,
		Provisioner: "pulumi",
	})

	p := &stackProject{
		stack:      buildplan.Service{Name: "demo"},
		outputRoot: outRoot,
	}

	// Explicit selection by name returns the workerd environment.
	got, err := p.devEnvironment("SelfHosted")
	if err != nil {
		t.Fatalf("devEnvironment(SelfHosted): %v", err)
	}
	if got.Target != workerdTargetName || got.Environment != "SelfHosted" {
		t.Fatalf("got %s/%s, want workerd/SelfHosted", got.Target, got.Environment)
	}

	// Implicit selection falls back to the single workerd environment when no
	// local or binary environment exists.
	got, err = p.devEnvironment("")
	if err != nil {
		t.Fatalf("devEnvironment(\"\"): %v", err)
	}
	if got.Target != workerdTargetName || got.Environment != "SelfHosted" {
		t.Fatalf("implicit got %s/%s, want workerd/SelfHosted", got.Target, got.Environment)
	}
}

// TestStackDevWorkerdWithoutABundle: stack dev of a workerd environment that
// places every server elsewhere, which the build writes no bundle for, names
// where they are instead of asking for another build.
func TestStackDevWorkerdWithoutABundle(t *testing.T) {
	dir := t.TempDir()
	p := &stackProject{schemasRoot: dir, outputRoot: filepath.Join(dir, "dist")}
	env := &ir.ResolvedEnvironment{
		Stack: "door-stack", Environment: "Hosts", Target: workerdTargetName,
		Guests: []*ir.GuestProvider{{Provider: "kubernetes", Deployables: []string{"lock-api"}}},
		Deployables: []*ir.ResolvedDeployable{
			{Name: "door-api", Kind: ir.DeployableServer, Platform: "tailscale.host", Artifact: ir.ArtifactHost},
			{Name: "lock-api", Kind: ir.DeployableServer, Platform: "kubernetes.deployment"},
		},
	}
	err := runStackDevWorkerd(&cobra.Command{}, p, nil, env, &stackDevFlags{})
	want := "stack dev has nothing to run: environment Hosts runs nothing on the workerd target, so the build writes no bundle for it. Not on the target: door-api (tailscale.host), lock-api (kubernetes.deployment)"
	if err == nil || err.Error() != want {
		t.Errorf("stack dev = %v, want %s", err, want)
	}
}

func TestApplyWorkerdDevD1MigrationDiffAndIdempotency(t *testing.T) {
	var batches [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != workerdAdminD1Path {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer dev-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Binding    string   `json:"binding"`
			Statements []string `json:"statements"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Binding != "NOTES_DB_DATABASE" {
			http.Error(w, "bad binding", http.StatusBadRequest)
			return
		}
		batches = append(batches, req.Statements)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	modelsDir := filepath.Join(t.TempDir(), "workerd-models")
	v1 := &sqlmigrate.Model{
		Version: 1,
		Dialect: sqlmigrate.SQLite,
		Service: "notes-db",
		Tables: []*sqlmigrate.Table{{
			Name: "notes",
			Columns: []*sqlmigrate.Column{
				{Name: "id", Type: "TEXT", Nullable: false},
				{Name: "title", Type: "TEXT", Nullable: false},
			},
			PrimaryKey: &sqlmigrate.Constraint{Name: "notes_pkey", Columns: []string{"id"}},
		}},
	}

	var logBuf bytes.Buffer
	// 1. Fresh DB applies CREATE TABLE.
	if err := applyWorkerdDevD1Migration(context.Background(), srv.Client(), &logBuf, modelsDir, srv.URL, "dev-secret", "notes-db", "NOTES_DB_DATABASE", v1); err != nil {
		t.Fatalf("first migration: %v", err)
	}
	if len(batches) != 1 || len(batches[0]) == 0 {
		t.Fatalf("expected 1 migration batch, got %+v", batches)
	}

	// 2. Re-running with identical schema is a no-op (persisted model matches).
	if err := applyWorkerdDevD1Migration(context.Background(), srv.Client(), &logBuf, modelsDir, srv.URL, "dev-secret", "notes-db", "NOTES_DB_DATABASE", v1); err != nil {
		t.Fatalf("idempotent re-run: %v", err)
	}
	if len(batches) != 1 {
		t.Fatalf("expected second run to be a no-op, got %d batches", len(batches))
	}

	// 3. Adding a column applies only the incremental ALTER TABLE.
	v2 := &sqlmigrate.Model{
		Version: 1,
		Dialect: sqlmigrate.SQLite,
		Service: "notes-db",
		Tables: []*sqlmigrate.Table{{
			Name: "notes",
			Columns: []*sqlmigrate.Column{
				{Name: "id", Type: "TEXT", Nullable: false},
				{Name: "title", Type: "TEXT", Nullable: false},
				{Name: "body", Type: "TEXT", Nullable: true},
			},
			PrimaryKey: &sqlmigrate.Constraint{Name: "notes_pkey", Columns: []string{"id"}},
		}},
	}
	if err := applyWorkerdDevD1Migration(context.Background(), srv.Client(), &logBuf, modelsDir, srv.URL, "dev-secret", "notes-db", "NOTES_DB_DATABASE", v2); err != nil {
		t.Fatalf("v2 migration: %v", err)
	}
	if len(batches) != 2 || len(batches[1]) == 0 {
		t.Fatalf("expected incremental v2 batch, got %+v", batches)
	}
}

// TestWorkerdDiskArgs points each disk service a composed workerd.capnp
// names, and no other, at its directory under the data directory, which it
// makes: workerd refuses a config whose disk has none, and an override of a
// service the config lacks.
func TestWorkerdDiskArgs(t *testing.T) {
	config, data := filepath.Join(t.TempDir(), "workerd.capnp"), filepath.Join(t.TempDir(), "data")
	if err := os.WriteFile(config, []byte(`services = [
    (name = "d1-storage", disk = (path = "data/d1", writable = true)),
    (name = "do-storage", disk = (path = "data", writable = true)),
    (name = "app", worker = (bindings = [(name = "X", service = "r2-storage")])),
]`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := workerdDiskArgs(config, data, workerdconfig.ComposedDisks(false))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--directory-path", "d1-storage=" + filepath.Join(data, "d1"), "--directory-path", "do-storage=" + data}
	if !slices.Equal(got, want) {
		t.Errorf("workerdDiskArgs = %q, want %q", got, want)
	}
	if entries, err := os.ReadDir(data); err != nil || len(entries) != 1 || entries[0].Name() != "d1" {
		t.Errorf("the data directory holds %v (%v), want d1 alone", entries, err)
	}
}

// TestWorkerdDiskArgsOfIsolates points every disk service the generator
// gives a multi-isolate workerd.capnp at its directory under the data
// directory: one left out would stay in the bundle, which a build deletes.
func TestWorkerdDiskArgsOfIsolates(t *testing.T) {
	bundle, data := t.TempDir(), filepath.Join(t.TempDir(), "data")
	d1 := []servergen.WorkerdD1Input{{Binding: "NOTES_DB_DATABASE", DatabaseName: "notes-db"}}
	r2 := []servergen.WorkerdR2Input{{Binding: "FILES", BucketName: "files"}}
	stores := []servergen.WorkerdMemoryStoreInput{{Binding: "CACHE"}}
	plan, err := servergen.PlanWorkerd(servergen.WorkerdInput{
		Stack: "notes-stack", Environment: "Edge", Dir: bundle, Mode: "single", IsolateMode: "multi-isolate",
		CompatibilityDate: "2026-12-01", D1Databases: d1, R2Buckets: r2, MemoryStores: stores,
		Servers: []servergen.WorkerdServerInput{{
			Deployable: "notes-api", ModuleRel: "./fetch.ts", Exposed: true, Services: []string{"notes-api"},
			D1Databases: d1, R2Buckets: r2, MemoryStores: stores,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.WriteWorkerd(plan, bundle); err != nil {
		t.Fatal(err)
	}
	got, err := workerdDiskArgs(filepath.Join(bundle, "workerd.capnp"), data, workerdconfig.IsolateDisks())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"--directory-path", "d1-storage=" + filepath.Join(data, "d1"),
		"--directory-path", "do-storage=" + filepath.Join(data, "do"),
		"--directory-path", "r2-storage=" + data,
	}
	if !slices.Equal(got, want) {
		t.Errorf("workerdDiskArgs = %q, want %q", got, want)
	}
	if n := strings.Count(string(plan.Files["workerd.capnp"]), ", disk = ("); n != len(want)/2 {
		t.Errorf("workerd.capnp has %d disk services, want %d", n, len(want)/2)
	}
}

// TestCheckWorkerdPostgresURLs names the variable of each Postgres database
// whose connection string is not set, and no value.
func TestCheckWorkerdPostgresURLs(t *testing.T) {
	env := &ir.ResolvedEnvironment{Environment: "Edge", Resources: &ir.ResourceGraph{Resources: []*ir.Resource{
		{ID: "notes-db.d1.notes-db", Properties: map[string]any{"service": "notes-db"}},
		{ID: "ledger-db.postgres.ledger-db", Properties: map[string]any{"service": "ledger-db", "urlSecret": "Database.LEDGER_DB_URL"}},
		{ID: "books-db.postgres.books-db", Properties: map[string]any{"service": "books-db", "urlSecret": "Books.DSN"}},
	}}}
	set := map[string]string{"WORKERD_SECRET_BOOKS_DSN": "postgres://books"}
	getenv := func(name string) string { return set[name] }
	err := checkWorkerdPostgresURLs(env, getenv)
	if err == nil || !strings.Contains(err.Error(), "WORKERD_SECRET_DATABASE_LEDGER_DB_URL (the database of ledger-db)") || strings.Contains(err.Error(), "BOOKS") || strings.Contains(err.Error(), "books") {
		t.Errorf("with one connection string unset: %v", err)
	}
	set["WORKERD_SECRET_DATABASE_LEDGER_DB_URL"] = "postgres://ledger"
	if err := checkWorkerdPostgresURLs(env, getenv); err != nil {
		t.Errorf("with both set: %v", err)
	}
}
