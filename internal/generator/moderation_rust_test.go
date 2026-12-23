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

// TestRustModerationEndToEndOnSQLite is TestGoModerationEndToEndOnSQLite
// over moderationAPI's generated Rust server. It skips without cargo and in
// -short mode.
func TestRustModerationEndToEndOnSQLite(t *testing.T) {
	cargo := moderationCargo(t)
	const crate = "server/moderation"
	outputRoot := buildServed(t, moderationDB, moderationAPI, "sqlite", APILanguageRust, crate+"/create.sql")
	manifest := fmt.Sprintf(moderationRustManifest, naming.Default().RustAPICrate(moderationAPI), filepath.ToSlash(APIDir(outputRoot, moderationAPI)))
	out := runRustServed(t, cargo, outputRoot, moderationAPI, crate, map[string]string{
		"Cargo.toml":          manifest,
		"tests/moderation.rs": moderationRustTest,
	})
	for _, name := range moderationCases {
		if !strings.Contains(out, "case: "+name+"\n") {
			t.Errorf("the case %q did not run:\n%s", name, out)
		}
	}
}

// TestRustModerationCompilesOnPostgres lints moderationAPI's generated Rust
// server over Postgres, whose moderation a host serves itself: the HTTP
// runtime has a service for SQLite alone.
func TestRustModerationCompilesOnPostgres(t *testing.T) {
	cargo := moderationCargo(t)
	outputRoot := buildServed(t, moderationDB, moderationAPI, "postgres", APILanguageRust, "")
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	cmd := exec.Command(cargo, "clippy", "--quiet", "--", "-D", "warnings")
	cmd.Dir = APIDir(outputRoot, moderationAPI)
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo clippy: %v\n%s", err, out)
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
