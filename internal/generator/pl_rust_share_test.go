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
	"github.com/parable-work/superschematic/internal/testpaths"
)

const (
	plRustShareAPI = "fixture-share-api"
	plRustShareDB  = "fixture-share-db"
)

// plRustShareManifest is batchOpRustManifest with what keeps the server's
// log, which the test searches for tokens.
var plRustShareManifest = strings.Replace(batchOpRustManifest, "\n\n# Its own workspace",
	"\ntracing-subscriber = { version = \"0.3.23\", default-features = false, features = [\"fmt\"] }\n\n# Its own workspace", 1)

//go:embed testdata/pl_rust_share.rs
var plRustShareTest string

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
	if kept := os.Getenv("PL_RUST_KEEP"); kept != "" {
		if err := os.CopyFS(filepath.Join(kept, dialect), os.DirFS(outputRoot)); err != nil {
			t.Fatal(err)
		}
	}
	apiDir, crateDir := APIDir(outputRoot, plRustShareAPI), filepath.Join(outputRoot, filepath.FromSlash(crate))
	lock, err := os.ReadFile(filepath.Join(testpaths.Local(t).HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	ptRoutesWrite(t, crateDir, map[string]string{
		"Cargo.toml":         fmt.Sprintf(plRustShareManifest, naming.Default().RustAPICrate(plRustShareAPI), filepath.ToSlash(apiDir)),
		"Cargo.lock":         string(lock),
		"src/lib.rs":         "//! The generated Rust server of " + plRustShareAPI + ": see tests/.\n",
		"tests/shares.rs":    plRustShareTest,
		"tests/store/mod.rs": store,
	})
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
