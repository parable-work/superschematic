package generator

import (
	_ "embed"
	"os"
	"os/exec"
	"testing"
)

//go:embed testdata/comments_inbox_rust.rs
var commentsInboxRustTest string

// TestRustCommentsInboxEndToEnd builds fixture-comments-inbox-db's Rust
// types (#713) and runs testdata/comments_inbox_rust.rs over its generated
// repositories and the runtime's orm::notify on a SQLite file with the
// build's SQLite DDL applied and, with
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, on Postgres in a schema of its
// own with create.sql applied: a ticket's Comments emits its mentions and
// replies, which the test hands from the table's event queue to the
// notifier, whose routes reach the subjects the events name who may read
// the ticket; markRead, follow and view run on the table; and a message
// posted as an agent for a party over SMS records its for and its via.
// Every case of commentsInboxGoCases must run on each, and their answers
// must be the same.
//
// The test needs cargo, which it skips without, and runs outside -short.
func TestRustCommentsInboxEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping a table's conversation in the Rust notifier in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping a table's conversation in the Rust notifier")
	}
	onSQLite, onPostgres := rustRuntimeCrate(t, cargo, "fixture-comments-inbox-db", "comments_inbox", commentsInboxRustManifest, commentsInboxRustTest, os.Getenv(behaviorServerDatabaseEnv))
	checkRustRuns(t, "comments_inbox", commentsInboxGoCases, onSQLite, onPostgres)
}

// commentsInboxRustManifest is the test crate's Cargo.toml, given the
// types crate's name and directory and the HTTP runtime's directory.
const commentsInboxRustManifest = `# fixture-comments-inbox-db's Rust repositories and notifier end to end
# (#713).
[package]
name = "comments-inbox-rust"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread", "time"] }
types = { package = %q, path = %q, features = ["postgres", "sqlite"] }
runtime = { package = "superschematic-http-runtime", path = %q, features = ["postgres", "sqlite"] }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`
