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
)

//go:embed testdata/moderation_rust.rs
var moderationRustTest string

//go:embed testdata/moderation_rust_postgres.rs
var moderationRustPostgres string

//go:embed testdata/moderation_rust_sqlite.rs
var moderationRustSQLite string

// TestRustModerationEndToEnd is TestGoModerationEndToEnd over
// moderationAPI's generated Rust server, on Postgres. It skips without cargo
// or the database, and in -short mode.
func TestRustModerationEndToEnd(t *testing.T) {
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Rust server's moderation against Postgres")
	}
	runRustModeration(t, "postgres", moderationRustPostgres, "MODERATION_DATABASE_URL="+dsn)
}

// TestRustModerationEndToEndOnSQLite is TestRustModerationEndToEnd over a
// SQLite file, which needs no database server.
func TestRustModerationEndToEndOnSQLite(t *testing.T) {
	runRustModeration(t, "sqlite", moderationRustSQLite)
}

// runRustModeration builds moderationAPI as a Rust server on dialect, and
// runs testdata/moderation_rust.rs with store, the dialect's half of it, in
// env: each of moderationCases must run.
func runRustModeration(t *testing.T, dialect, store string, env ...string) {
	t.Helper()
	cargo := moderationCargo(t)
	const crate = "server/moderation"
	outputRoot := buildServed(t, moderationDB, moderationAPI, dialect, APILanguageRust, crate+"/create.sql")
	manifest := fmt.Sprintf(moderationRustManifest, naming.Default().RustAPICrate(moderationAPI), filepath.ToSlash(APIDir(outputRoot, moderationAPI)))
	out := runRustServed(t, cargo, outputRoot, moderationAPI, crate, map[string]string{
		"Cargo.toml":          manifest,
		"tests/moderation.rs": moderationRustTest,
		"tests/store/mod.rs":  store,
	}, env...)
	for _, name := range moderationCases {
		if !strings.Contains(out, "case: "+name+"\n") {
			t.Errorf("the case %q did not run:\n%s", name, out)
		}
	}
}

func moderationCargo(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated Rust server's moderation in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's moderation")
	}
	return cargo
}

// moderationRustManifest is the test crate's Cargo.toml, given the API
// crate's name and its directory.
const moderationRustManifest = `# The generated Rust server of fixture-moderation-api, its moderation
# end to end (#931).
[package]
name = "moderation-rust"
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
