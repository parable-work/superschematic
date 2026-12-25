package generator

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	plRustShareAPI = "fixture-share-api"
	plRustShareDB  = "fixture-share-db"
	// The same pages with no tenants, where a user's own row marks a guest.
	plRustSharePlainDB = "fixture-share-plain-db"
	// Pages written together, which tell the people they mention.
	plRustWrittenAPI = "fixture-pl-rust-written-api"
	plRustWrittenDB  = "fixture-pl-rust-written-db"
)

// plRustShareManifest is batchOpRustManifest with what keeps the server's
// log, which the test searches for tokens, and the runtime with its identity
// stores, which this API does not ask for.
var plRustShareManifest = strings.Replace(batchOpRustManifest, "\n\n# Its own workspace",
	"\ntracing-subscriber = { version = \"0.3.23\", default-features = false, features = [\"fmt\"] }\n"+
		"superschematic-http-runtime = { path = %q, features = [\"identity-postgres\", \"identity-sqlite\"] }\n\n# Its own workspace", 1)

//go:embed testdata/pl_rust_share.rs
var plRustShareTest string

//go:embed testdata/pl_rust_share_signins.rs
var plRustShareSignIns string

//go:embed testdata/pl_rust_written.rs
var plRustWrittenTest string

//go:embed testdata/pl_rust_share_postgres.rs
var plRustSharePostgres string

//go:embed testdata/pl_rust_share_sqlite.rs
var plRustShareSQLite string

// TestPlRustShareEndToEnd serves fixture-share-api as a Rust server over its
// database on Postgres, in a schema of its own (#1360, #1348): every caller
// by every audience, the routes a share link reaches, and the operations on
// links, invitations and mentions. It skips without cargo or the database,
// and in -short mode.
func TestPlRustShareEndToEnd(t *testing.T) {
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Rust server's shares against Postgres")
	}
	plRustRunShare(t, "postgres", plRustSharePostgres, "PL_RUST_DATABASE_URL="+dsn)
}

// TestPlRustShareEndToEndOnSQLite is TestPlRustShareEndToEnd over a SQLite
// file (D116), which needs no database server.
func TestPlRustShareEndToEndOnSQLite(t *testing.T) {
	plRustRunShare(t, "sqlite", plRustShareSQLite)
}

// plRustDescriptor reads the identity descriptor the build wrote.
func plRustDescriptor(t *testing.T, outputRoot, database string) string {
	t.Helper()
	descriptor, err := os.ReadFile(filepath.Join(outputRoot, "types", "go", database, "identity", database+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(descriptor)
}

// plRustCreateSQL reads the DDL the build wrote for a dialect, its
// extensions in the public schema.
func plRustCreateSQL(t *testing.T, outputRoot, database, dialect string) string {
	t.Helper()
	path := filepath.Join(SQLDir(outputRoot, database), SQLiteSubdir, "create.sql")
	if dialect == "postgres" {
		path = filepath.Join(SQLDir(outputRoot, database), "create.sql")
		written := filepath.Join(t.TempDir(), "create.sql")
		pgtest.WriteCreateSQL(t, path, written)
		path = written
	}
	ddl, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(ddl)
}

func plRustRunShare(t *testing.T, dialect, store string, env ...string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated Rust server's shares in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's shares")
	}
	const crate = "server/shares"
	outputRoot := buildServed(t, plRustShareDB, plRustShareAPI, dialect, APILanguageRust, crate+"/create.sql")
	plain := testpaths.TempDir(t)
	buildFixtures(t, plain, []string{plRustSharePlainDB}, func(_ map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig) {
		configs[plRustSharePlainDB].Outputs["sql"] = map[string]any{"dialects": []any{"postgres", "sqlite"}}
	})
	apiDir, crateDir := APIDir(outputRoot, plRustShareAPI), filepath.Join(outputRoot, filepath.FromSlash(crate))
	lock, err := os.ReadFile(filepath.Join(testpaths.Local(t).HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	ptRoutesWrite(t, crateDir, map[string]string{
		"Cargo.toml":         fmt.Sprintf(plRustShareManifest, naming.Default().RustAPICrate(plRustShareAPI), filepath.ToSlash(apiDir), filepath.ToSlash(testpaths.Local(t).HTTPRuntimeRust)),
		"Cargo.lock":         string(lock),
		"src/lib.rs":         "//! The generated Rust server of " + plRustShareAPI + ": see tests/.\n",
		"tests/shares.rs":    plRustShareTest,
		"tests/signins.rs":   plRustShareSignIns,
		"identity.json":      plRustDescriptor(t, outputRoot, plRustShareDB),
		"plain.json":         plRustDescriptor(t, plain, plRustSharePlainDB),
		"plain.sql":          plRustCreateSQL(t, plain, plRustSharePlainDB, dialect),
		"tests/store/mod.rs": store,
	})
	plRustRunCrate(t, cargo, dialect, outputRoot, apiDir, crateDir, env...)
}

// plRustRunCrate lints the generated crate at apiDir and the crate of tests
// at crateDir, both below outputRoot, and runs the tests.
func plRustRunCrate(t *testing.T, cargo, dialect, outputRoot, apiDir, crateDir string, env ...string) {
	t.Helper()
	if kept := os.Getenv("PL_RUST_KEEP"); kept != "" {
		if err := os.CopyFS(filepath.Join(kept, filepath.Base(crateDir)+"-"+dialect), os.DirFS(outputRoot)); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	for _, args := range [][]string{
		{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
		{"clippy", "--quiet", "--all-targets", "--", "-D", "warnings"},
		{"test", "--quiet", "--", "--nocapture"},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crateDir
		cmd.Env = append(append(os.Environ(), "CARGO_TARGET_DIR="+target), env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", args[0], crateDir, err, out)
		}
		if args[0] == "test" && !strings.Contains(string(out), "test result: ok") {
			t.Fatalf("no test ran:\n%s", out)
		}
	}
}

// TestPlRustWrittenEndToEnd edits the documents of
// fixture-pl-rust-written-api's pages as a Rust server serves them, on
// Postgres (#1348): what an edit answers of the people it mentions, and whom
// the generated workers tell. It skips as TestPlRustShareEndToEnd does.
func TestPlRustWrittenEndToEnd(t *testing.T) {
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Rust server's mentions against Postgres")
	}
	plRustRunWritten(t, "postgres", plRustSharePostgres, "PL_RUST_DATABASE_URL="+dsn)
}

// TestPlRustWrittenEndToEndOnSQLite is TestPlRustWrittenEndToEnd over a
// SQLite file.
func TestPlRustWrittenEndToEndOnSQLite(t *testing.T) {
	plRustRunWritten(t, "sqlite", plRustShareSQLite)
}

func plRustRunWritten(t *testing.T, dialect, store string, env ...string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated Rust server's mentions in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's mentions")
	}
	const crate = "server/written"
	outputRoot := buildServed(t, plRustWrittenDB, plRustWrittenAPI, dialect, APILanguageRust, crate+"/create.sql")
	apiDir, crateDir := APIDir(outputRoot, plRustWrittenAPI), filepath.Join(outputRoot, filepath.FromSlash(crate))
	lock, err := os.ReadFile(filepath.Join(testpaths.Local(t).HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	ptRoutesWrite(t, crateDir, map[string]string{
		"Cargo.toml":         fmt.Sprintf(plRustShareManifest, naming.Default().RustAPICrate(plRustWrittenAPI), filepath.ToSlash(apiDir), filepath.ToSlash(testpaths.Local(t).HTTPRuntimeRust)),
		"Cargo.lock":         string(lock),
		"src/lib.rs":         "//! The generated Rust server of " + plRustWrittenAPI + ": see tests/.\n",
		"tests/written.rs":   plRustWrittenTest,
		"tests/store/mod.rs": store,
	})
	plRustRunCrate(t, cargo, dialect, outputRoot, apiDir, crateDir, env...)
}
