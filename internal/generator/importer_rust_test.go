package generator

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/importtest"
	"github.com/parable-work/superschematic/internal/testpaths"
)

var (
	//go:embed testdata/importer_server_rust.rs
	importerServerRust string
	//go:embed testdata/importer_postgres_rust.rs
	importerPostgresRust string
	//go:embed testdata/importer_sqlite_rust.rs
	importerSQLiteRust string
)

// TestRustImporters runs importtest's cases against the generated Rust
// server of importerAPI on Postgres. It skips without cargo or the
// database, and in -short mode.
func TestRustImporters(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the importers against Postgres")
	}
	runRustImporters(t, "postgres", importerPostgresRust, "DATABASE_URL="+dsn, "FIXTURE_IMPORTER_DB_DATABASE_URL="+dsn)
}

// TestRustImportersOnSQLite is TestRustImporters over a SQLite file (D116).
func TestRustImportersOnSQLite(t *testing.T) {
	file := filepath.Join(t.TempDir(), "importers.sqlite")
	runRustImporters(t, "sqlite", importerSQLiteRust, "SQLITE_FILE="+file, "FIXTURE_IMPORTER_DB_DATABASE_URL=sqlite:"+file)
}

// runRustImporters builds the generated API of dialect, with a server of it
// whose database opens as database does, and runs importtest's cases
// against it. The FIXTURE_ variables are what the API's configuration
// reads.
func runRustImporters(t *testing.T, dialect, database string, env ...string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated Rust server's importers in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's importers")
	}
	root := t.TempDir()
	createSQL := filepath.Join(root, "create.sql")
	importerBuild(t, root, dialect, APILanguageRust, createSQL)
	apiDir, crateDir := APIDir(root, importerAPI), filepath.Join(root, "server", "importers")
	lock, err := os.ReadFile(filepath.Join(testpaths.Local(t).HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	for name, content := range map[string]string{
		"Cargo.toml":      fmt.Sprintf(importerRustManifest, "importers-"+dialect, naming.Default().RustAPICrate(importerAPI), filepath.ToSlash(apiDir), filepath.ToSlash(testpaths.Local(t).HTTPRuntimeRust)),
		"Cargo.lock":      string(lock),
		"src/main.rs":     importerServerRust,
		"src/database.rs": database,
	} {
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
		target = filepath.Join(root, "target")
	}
	for _, args := range [][]string{
		{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
		{"clippy", "--quiet", "--", "-D", "warnings"},
		{"build", "--quiet"},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crateDir
		cmd.Env = append(cmd.Environ(), "CARGO_TARGET_DIR="+target)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", args[0], crateDir, err, out)
		}
	}
	run := exec.Command(filepath.Join(target, "debug", "importers-"+dialect))
	run.Env = importtest.Require(append(env, "CREATE_SQL="+createSQL, "FILES_DIR="+filepath.Join(root, "files"), "FIXTURE_IMPORTER_FILES_BUCKET_NAME=files")...)
	importtest.Run(t, importtest.Start(t, run))
}

// importerRustManifest is the server crate's Cargo.toml, given its
// name, the API crate's name and directory, and the HTTP runtime's.
const importerRustManifest = `# The generated Rust server of fixture-importer-api (#820).
[package]
name = %q
version = "0.0.0"
edition = "2021"
publish = false

[dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread", "signal"] }
tracing = "0.1"
api = { package = %q, path = %q }
superschematic-http-runtime = { path = %q, default-features = false, features = ["bucket-local"] }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`
