package generator

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTableOperationsRustServerServesItsTables holds the generated Rust
// server's table operations (D106, D116) to the scenario the Go and the
// TypeScript servers' are held to, case for case: it builds
// fixture-tracker-db and fixture-tracker-api as a Rust server, with a
// binary over the generated router that implements the one operation the
// project writes and authenticates as the scenario's test authenticator
// does, and runs tableOperationsTest in the Go module of the same API with
// that binary in the Go server's place, on the Postgres
// behaviorServerDatabaseEnv names. Every route's rows are read and written
// through the Rust repositories of fixture-tracker-db.
//
// The test skips without the database, without cargo and in -short mode.
func TestTableOperationsRustServerServesItsTables(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Rust server's table operations in -short mode")
	}
	if os.Getenv(behaviorServerDatabaseEnv) == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Rust server's table operations against Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's table operations")
	}
	paths := testpaths.Local(t)
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	loadDependency := func(name string) (*ir.Schema, error) {
		return loader.LoadService(filepath.Join(tsFixtures, name))
	}
	rustTypes := func(cfg *schemaconfig.SchemaConfig) {
		types, _ := cfg.Outputs["types"].(map[string]any)
		if types == nil {
			types = map[string]any{}
			cfg.Outputs["types"] = types
		}
		types["rust"] = map[string]any{"enabled": true}
	}
	build := func(outputRoot, language string) {
		for _, service := range []string{"fixture-tracker-db", "fixture-tracker-api"} {
			schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
			if err != nil {
				t.Fatalf("load %s: %v", service, err)
			}
			if language == APILanguageRust {
				rustTypes(cfg)
				if service == "fixture-tracker-api" {
					cfg.Outputs["api"] = map[string]any{"enabled": true, "language": language}
				}
			}
			if _, err := Run(schema, cfg, Options{
				OutputRoot:     outputRoot,
				Paths:          paths,
				Naming:         naming.Default(),
				Clock:          clock,
				LoadDependency: loadDependency,
			}); err != nil {
				t.Fatalf("run %s as %s: %v", service, language, err)
			}
		}
	}

	// The Rust server, and a binary that serves its router.
	rustRoot := testpaths.TempDir(t)
	build(rustRoot, APILanguageRust)
	crateDir := filepath.Join(rustRoot, "server", "tracker")
	if err := os.MkdirAll(filepath.Join(crateDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	names := naming.Default()
	for name, content := range map[string]string{
		"Cargo.toml":  fmt.Sprintf(tableOperationsRustManifest, names.RustAPICrate("fixture-tracker-api"), filepath.ToSlash(APIDir(rustRoot, "fixture-tracker-api"))),
		"Cargo.lock":  string(lock),
		"src/main.rs": tableOperationsRustServer,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(rustRoot, "target")
	}
	compile := exec.Command(cargo, "build", "--quiet")
	compile.Dir = crateDir
	compile.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	if out, err := compile.CombinedOutput(); err != nil {
		t.Fatalf("cargo build in %s: %v\n%s", crateDir, err, out)
	}
	// A copy of the test's own, which a build of another run into a shared
	// target directory cannot replace while the scenario runs it.
	built, err := os.ReadFile(filepath.Join(target, "debug", "tracker-server"))
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(rustRoot, "bin", "tracker-server")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, built, 0o755); err != nil {
		t.Fatal(err)
	}

	// The scenario, in the Go module of the same API, with the Rust
	// binary in the Go server's place.
	goRoot := t.TempDir()
	build(goRoot, APILanguageGo)
	apiDir := APIDir(goRoot, "fixture-tracker-api")
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(goRoot, "fixture-tracker-db"), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
	if err := os.WriteFile(filepath.Join(apiDir, "table_operations_test.go"), []byte(tableOperationsTest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "member_lists_rust_test.go"), []byte(tableOperationsRustMemberListsTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t), "TABLE_OPERATIONS_SERVER=" + binary}
	var out []byte
	for _, args := range [][]string{
		{"mod", "tidy"},
		{"test", "-count=1", "-v", "-run", "^(TestTableOperations|TestMemberListOperations)$", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), env...)
		var err error
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in the generated API module, against the Rust server: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	t.Logf("the scenario against the Rust server:\n%s", out)
	for _, name := range tableOperationCases {
		if want := "--- PASS: TestTableOperations/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(string(out), want) {
			t.Errorf("the Rust server did not pass %q", name)
		}
	}
	if !strings.Contains(string(out), "--- PASS: TestMemberListOperations ") {
		t.Errorf("the Rust server did not pass TestMemberListOperations")
	}
}

// tableOperationsRustManifest is the Rust server's Cargo.toml, given the
// API crate's name and its directory.
const tableOperationsRustManifest = `# The generated Rust server of fixture-tracker-api, as the table
# operations' scenario calls it (D106, D116).
[package]
name = "tracker-server"
version = "0.0.0"
edition = "2021"
publish = false

[dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
tokio = { version = "1.52.2", features = ["macros", "net", "rt-multi-thread"] }
api = { package = %q, path = %q }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`

// tableOperationsRustServer is the Rust server's src/main.rs: the
// generated router of fixture-tracker-api over a pool of the scenario's
// schema, with the scenario's test authenticator and the project's
// implementation of summarizeTeam, the one operation no generated handler
// serves, counted through the Rust repositories.
const tableOperationsRustServer = `//! The generated Rust server of fixture-tracker-api, for the table
//! operations' scenario.

use std::sync::Arc;

use api::database_types::orm::postgres::Repositories;
use api::database_types::orm::{Equals, FindOptions, IssueFilter, Text};
use api::runtime::postgres::{self, Pool};
use api::runtime::stackconfig::Database;
use api::runtime::{ApiError, Authenticator, Principal, RequestContext};
use api::{
    build_router, Handlers, Implementations, LabelsImplementation, LabelsMergeLabelArgs,
    TeamsImplementation, TeamsSummarizeTeamArgs,
};
use async_trait::async_trait;

/// The scenario's authenticator: Authorization: Bearer
/// <subject>[:<permission>[,...]] is that subject, holding those
/// permissions; no header, no caller.
struct Bearer;

#[async_trait]
impl Authenticator for Bearer {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        let token = request
            .headers
            .get(http::header::AUTHORIZATION)
            .and_then(|value| value.to_str().ok())
            .and_then(|value| value.strip_prefix("Bearer "))
            .filter(|token| !token.is_empty());
        Ok(token.map(|token| {
            let (subject, held) = token.split_once(':').unwrap_or((token, ""));
            let permissions: Vec<&str> = held.split(',').filter(|p| !p.is_empty()).collect();
            Principal::new(subject, permissions)
        }))
    }
}

/// Stub for mergeLabel, which Rust leaves to the implementation (D147).
struct Labels;

#[async_trait]
impl LabelsImplementation for Labels {
    async fn merge_label(
        &self,
        _ctx: RequestContext,
        _args: LabelsMergeLabelArgs,
    ) -> Result<api::types::LabelView, ApiError> {
        Err(ApiError::not_implemented("labels.merge_label is not implemented"))
    }
}

/// The project's implementation of summarizeTeam: the team's open issues,
/// counted through the repositories.
struct Teams {
    pool: Pool,
}

#[async_trait]
impl TeamsImplementation for Teams {
    async fn summarize_team(
        &self,
        _ctx: RequestContext,
        args: TeamsSummarizeTeamArgs,
    ) -> Result<api::types::TeamSummary, ApiError> {
        let client = self
            .pool
            .get()
            .await
            .map_err(|err| ApiError::service_unavailable(err.to_string()))?;
        let found = Repositories::new(&client)?
            .issue()?
            .find_many(
                Some(&IssueFilter {
                    team_id: Some(Equals::eq(args.id.clone())),
                    status: Some(Text::eq(api::database_types::IssueStatus::Open)),
                    ..Default::default()
                }),
                &FindOptions::default(),
            )
            .await?;
        Ok(api::types::TeamSummary {
            team_id: args.id,
            open_issues: found.total.unwrap_or(0) as f64,
        })
    }
}

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let url = std::env::var("TABLE_OPERATIONS_DATABASE_URL")?;
    let pool = postgres::connect(&Database::Url(url))?;
    let handlers = Handlers {
        labels: Arc::new(Labels),
        teams: Arc::new(Teams { pool: pool.clone() }),
        authenticator: Arc::new(Bearer),
    };
    let router = build_router(Implementations::new(handlers, pool));
    let listener = tokio::net::TcpListener::bind(("127.0.0.1", 0)).await?;
    println!("listening on http://{}", listener.local_addr()?);
    axum::serve(listener, router).await?;
    Ok(())
}
`

// tableOperationsRustMemberListsTest runs against the Rust tracker-server
// binary on Postgres, verifying watchIssue/unwatchIssue,
// addIssueWatcher/removeIssueWatcher, idempotent no-op preserving updated_at,
// 422 at max: 5, and concurrent adds where both watchers stay (#814).
const tableOperationsRustMemberListsTest = `package fixturetrackerapi_test

import (
	"context"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

func TestMemberListOperations(t *testing.T) {
	binary := os.Getenv(externalServerEnv)
	if binary == "" {
		t.Skip("set " + externalServerEnv + " to run member list operations against the Rust server")
	}
	reads, _, schema := openDatabase(t)
	base := startExternalServer(t, binary, schema)

	const (
		u1 = "11111111-1111-4111-8111-111111111111"
		u2 = "22222222-2222-4222-8222-222222222222"
		u3 = "33333333-3333-4333-8333-333333333333"
		u4 = "44444444-4444-4444-8444-444444444444"
		u5 = "55555555-5555-4555-8555-555555555555"
		u6 = "66666666-6666-4666-8666-666666666666"
	)
	const perms = ":teams.read,teams.write,issues.read,issues.write,members.read,members.write,notes.read,notes.write"
	admin := client{t: t, base: base, token: u1 + perms}
	c1 := client{t: t, base: base, token: u1}
	c2 := client{t: t, base: base, token: u2}

	team := admin.post("/teams", map[string]any{"key": "pgwatch", "name": "PG Watch"}).data(t)
	teamID := team["id"].(string)
	issue := admin.post("/teams/"+teamID+"/issues", map[string]any{"title": "Postgres watchers"}).data(t)
	issueID := issue["id"].(string)
	issueUUID := uuid(t, issueID)

	watcherList := func(data map[string]any) []any {
		list, _ := data["watchers"].([]any)
		return list
	}

	// 1. watchIssue adds caller u1 and stamps updated_at.
	w1 := c1.do(http.MethodPut, "/issues/"+issueID+"/watch", nil).data(t)
	if got := len(watcherList(w1)); got != 1 {
		t.Fatalf("after watchIssue: got %d watchers, want 1", got)
	}
	updatedAt1, err := reads.text(context.Background(), "issue", "updated_at", issueUUID)
	if err != nil || updatedAt1 == nil {
		t.Fatalf("read updated_at after watchIssue: val=%v err=%v", updatedAt1, err)
	}

	// 2. Idempotent watchIssue leaves updated_at untouched.
	time.Sleep(15 * time.Millisecond)
	w1Again := c1.do(http.MethodPut, "/issues/"+issueID+"/watch", nil).data(t)
	if got := len(watcherList(w1Again)); got != 1 {
		t.Fatalf("after idempotent watchIssue: got %d watchers, want 1", got)
	}
	updatedAt2, err := reads.text(context.Background(), "issue", "updated_at", issueUUID)
	if err != nil || updatedAt2 == nil || *updatedAt2 != *updatedAt1 {
		t.Fatalf("idempotent watchIssue changed updated_at from %v to %v (err=%v)", updatedAt1, updatedAt2, err)
	}

	// 3. Row rule on addIssueWatcher: non-watcher without issues.write gets 404.
	refused(t, "non-watcher addIssueWatcher", c2.do(http.MethodPut, "/issues/"+issueID+"/watchers/"+u3, nil), http.StatusNotFound, "not_found", "Issue not found")

	// 4. Concurrent adds over Postgres pool: both u2 and u3 stay.
	var wg sync.WaitGroup
	var r2, r3 reply
	wg.Add(2)
	go func() {
		defer wg.Done()
		r2 = c2.do(http.MethodPut, "/issues/"+issueID+"/watch", nil)
	}()
	go func() {
		defer wg.Done()
		r3 = c1.do(http.MethodPut, "/issues/"+issueID+"/watchers/"+u3, nil)
	}()
	wg.Wait()
	r2.data(t)
	r3.data(t)

	// Add u4 and u5 to reach max: 5.
	c1.do(http.MethodPut, "/issues/"+issueID+"/watchers/"+u4, nil).data(t)
	w5 := admin.do(http.MethodPut, "/issues/"+issueID+"/watchers/"+u5, nil).data(t)
	if got := len(watcherList(w5)); got != 5 {
		t.Fatalf("after concurrent + sequential adds: got %d watchers, want 5", got)
	}

	// 5. Adding 6th watcher returns 422 Unprocessable Entity.
	refused(t, "addIssueWatcher past max", admin.do(http.MethodPut, "/issues/"+issueID+"/watchers/"+u6, nil), http.StatusUnprocessableEntity, "unprocessable_entity", "watchers holds at most 5 entries")

	// 6. removeIssueWatcher and unwatchIssue remove members cleanly.
	afterRemove := c1.delete("/issues/" + issueID + "/watchers/" + u5).data(t)
	if got := len(watcherList(afterRemove)); got != 4 {
		t.Fatalf("after removeIssueWatcher: got %d watchers, want 4", got)
	}
	afterUnwatch := c1.delete("/issues/" + issueID + "/watch").data(t)
	if got := len(watcherList(afterUnwatch)); got != 3 {
		t.Fatalf("after unwatchIssue: got %d watchers, want 3", got)
	}
}
`
