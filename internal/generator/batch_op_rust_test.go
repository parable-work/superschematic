package generator

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
)

//go:embed testdata/batch_op_rust.rs
var batchOpRustTest string

//go:embed testdata/batch_op_rust_postgres.rs
var batchOpRustPostgres string

//go:embed testdata/batch_op_rust_sqlite.rs
var batchOpRustSQLite string

// TestRustBatchOpEndToEnd is TestGoBatchOpEndToEnd over batchOpAPI's
// generated Rust server, on Postgres: its batches (#819) and its export
// (#820). It skips without cargo or the database, and in -short mode.
func TestRustBatchOpEndToEnd(t *testing.T) {
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Rust server's batches against Postgres")
	}
	runRustBatchOp(t, "postgres", batchOpRustPostgres, slices.Concat(batchOpCases, batchOpPostgresCases), "BATCH_OP_DATABASE_URL="+dsn)
}

// TestRustBatchOpEndToEndOnSQLite is TestRustBatchOpEndToEnd over a SQLite
// file (D116), which needs no database server.
func TestRustBatchOpEndToEndOnSQLite(t *testing.T) {
	runRustBatchOp(t, "sqlite", batchOpRustSQLite, batchOpCases)
}

// runRustBatchOp builds batchOpAPI as a Rust server on dialect, and runs
// testdata/batch_op_rust.rs with store, the dialect's half of it, in env:
// each of cases must run.
func runRustBatchOp(t *testing.T, dialect, store string, cases []string, env ...string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated Rust server's batches in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's batches")
	}
	const crate = "server/batch"
	outputRoot := batchOpBuild(t, dialect, APILanguageRust, crate+"/create.sql")
	out := runRustServed(t, cargo, outputRoot, batchOpAPI, crate, map[string]string{
		"Cargo.toml":         fmt.Sprintf(batchOpRustManifest, naming.Default().RustAPICrate(batchOpAPI), filepath.ToSlash(APIDir(outputRoot, batchOpAPI))),
		"tests/batch.rs":     batchOpRustTest,
		"tests/store/mod.rs": store,
	}, env...)
	for _, name := range cases {
		if !strings.Contains(out, "case: "+name+"\n") {
			t.Errorf("the case %q did not run:\n%s", name, out)
		}
	}
}

// runRustServed lints the generated crate of api, and lints and runs the
// tests of the crate of files beside it, at crate below outputRoot, with
// the variables env. It returns what the tests print.
func runRustServed(t *testing.T, cargo, outputRoot, api, crate string, files map[string]string, env ...string) string {
	t.Helper()
	apiDir, crateDir := APIDir(outputRoot, api), filepath.Join(outputRoot, filepath.FromSlash(crate))
	lock, err := os.ReadFile(filepath.Join(testpaths.Local(t).HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	files["Cargo.lock"] = string(lock)
	files["src/lib.rs"] = "//! The generated Rust server of " + api + ": see tests/.\n"
	for name, content := range files {
		path := filepath.Join(crateDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	var out []byte
	for _, args := range [][]string{
		{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
		{"clippy", "--quiet", "--all-targets", "--", "-D", "warnings"},
		{"test", "--quiet", "--", "--nocapture"},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crateDir
		cmd.Env = append(append(os.Environ(), "CARGO_TARGET_DIR="+target), env...)
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", args[0], crateDir, err, out)
		}
	}
	return string(out)
}

// batchOpRustManifest is the test crate's Cargo.toml, given the API crate's
// name and its directory.
const batchOpRustManifest = `# The generated Rust server of fixture-batch-op-api, its batches and its
# export end to end (#819, #820).
[package]
name = "batch-rust"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
http-body-util = "0.1.3"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread", "time"] }
tower = { version = "0.5", features = ["util"] }
api = { package = %q, path = %q }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`
