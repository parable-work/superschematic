package generator

import (
	_ "embed"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/access"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed testdata/pl_rust_guest_runs.rs
var plRustGuestRuns string

// TestPlRustGuestRuns asks the agent dispatcher for a run's caller while
// the person it acts for is a guest and while they are not (#1360): over
// fixture-agent-runs-db, whose accounts here mark a guest and whose tasks
// have an audience, in the world of testdata/agents_rust.rs. It runs on
// SQLite and, with the database, on Postgres, needs cargo, and runs outside
// -short.
func TestPlRustGuestRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust agent dispatcher's guests in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the Rust agent dispatcher's guests")
	}
	// The world of the other cases, which these do not run.
	const ending = "\n#[tokio::test(flavor = \"multi_thread\", worker_threads = 4)]\nasync fn agent_runs_end_to_end() {"
	world, _, found := strings.Cut(agentsRustTest, ending)
	if !found {
		t.Fatal("testdata/agents_rust.rs does not end with its test")
	}
	source := strings.Replace(world, "\nmod backend;", "\n#![allow(dead_code)]\n\nmod backend;", 1) + plRustGuestRuns
	no := "false"
	run := writeRustRuntimeCrate(t, cargo, "fixture-agent-runs-db", "guest_runs", agentsRustManifestOf(t), source, func(schema *ir.Schema) {
		account, task := schema.Types["Account"], schema.Types["Task"]
		account.Fields = append(account.Fields, &ir.FieldDef{Name: "guest", TypeRef: ir.TypeRef{Name: "boolean"}, Required: true, Default: &no})
		account.User.Guest = "guest"
		task.Fields = append(task.Fields, &ir.FieldDef{Name: "owner", TypeRef: ir.TypeRef{Name: "Identity.UUID"}})
		task.Audience = &ir.AudienceDef{Owner: "owner"}
		access.Expand(schema)
	}, "")
	onSQLite := run([]string{"RUST_E2E_STORE=sqlite"}, "test", "--quiet", "--", "--nocapture")
	onPostgres := ""
	if dsn := os.Getenv(behaviorServerDatabaseEnv); dsn != "" {
		onPostgres = run([]string{"RUST_E2E_STORE=postgres", "RUST_E2E_DATABASE_URL=" + dsn}, "test", "--quiet", "--", "--nocapture")
	}
	checkRustRuns(t, "guest_runs", []string{"a run reads as a guest while the person it acts for is one"}, onSQLite, onPostgres)
}
