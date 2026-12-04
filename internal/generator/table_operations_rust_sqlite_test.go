package generator

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed testdata/table_operations_sqlite.rs
var tableOperationsSQLiteTest string

// TestTableOperationsRustServerOnSQLite builds fixture-tracker-db with the
// sqlite dialect listed first and fixture-tracker-api as a Rust server
// over it (D116): the API's Deps.db is then the database's SQLite file,
// and its table operations are served from the Rust repositories on
// SQLite. It runs the generated router, with no socket under it, over a
// file the build's SQLite DDL creates: each kind of operation, the path's
// parents, a list's page across a column's nulls, its search and its
// negated filter, an update's absent member and its null, the soft
// delete, the refusals and a row rule.
//
// The test needs cargo, which it skips without, and runs outside -short.
func TestTableOperationsRustServerOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Rust server's table operations on SQLite in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's table operations on SQLite")
	}
	paths := testpaths.Local(t)
	outputRoot := testpaths.TempDir(t)
	configure := func(service string, cfg *schemaconfig.SchemaConfig) {
		types, _ := cfg.Outputs["types"].(map[string]any)
		if types == nil {
			types = map[string]any{}
			cfg.Outputs["types"] = types
		}
		types["rust"] = map[string]any{"enabled": true}
		switch service {
		case "fixture-tracker-db":
			sql, _ := cfg.Outputs["sql"].(map[string]any)
			if sql == nil {
				sql = map[string]any{"enabled": true}
				cfg.Outputs["sql"] = sql
			}
			sql["dialects"] = []any{"sqlite", "postgres"}
		case "fixture-tracker-api":
			cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageRust}
		}
	}
	for _, service := range []string{"fixture-tracker-db", "fixture-tracker-api"} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		configure(service, cfg)
		if _, err := Run(schema, cfg, Options{
			OutputRoot: outputRoot,
			Paths:      paths,
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) {
				return loader.LoadService(filepath.Join(tsFixtures, name))
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				_, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
				if err != nil {
					return nil, false
				}
				configure(name, cfg)
				return cfg, true
			},
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}

	apiDir := APIDir(outputRoot, "fixture-tracker-api")
	ddl := filepath.Join(SQLDir(outputRoot, "fixture-tracker-db"), SQLiteSubdir, "create.sql")
	if _, err := os.Stat(ddl); err != nil {
		t.Fatalf("the build wrote no SQLite DDL for fixture-tracker-db: %v", err)
	}
	crateDir := filepath.Join(outputRoot, "server", "tracker-sqlite")
	for _, dir := range []string{"src", "tests"} {
		if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	create, err := os.ReadFile(ddl)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"Cargo.toml":            fmt.Sprintf(tableOperationsSQLiteManifest, naming.Default().RustAPICrate("fixture-tracker-api"), filepath.ToSlash(apiDir)),
		"Cargo.lock":            string(lock),
		"create.sql":            string(create),
		"src/lib.rs":            "//! The generated Rust server of fixture-tracker-api on SQLite: see tests/.\n",
		"tests/tracker.rs":      tableOperationsSQLiteTest,
		"tests/member_lists.rs": tableOperationsSQLiteMemberListsTest,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	for _, args := range [][]string{
		{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
		{"test", "--quiet"},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crateDir
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", args[0], crateDir, err, out)
		}
		t.Logf("cargo %s:\n%s", args[0], out)
	}
}

// tableOperationsSQLiteManifest is the test crate's Cargo.toml, given the
// API crate's name and its directory.
const tableOperationsSQLiteManifest = `# The generated Rust server of fixture-tracker-api on a SQLite file (D116).
[package]
name = "tracker-sqlite"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
http-body-util = "0.1.3"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread"] }
tower = { version = "0.5", features = ["util"] }
api = { package = %q, path = %q }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`

// tableOperationsSQLiteMemberListsTest is tests/member_lists.rs in the
// generated SQLite test crate, exercising watchIssue/unwatchIssue,
// addIssueWatcher/removeIssueWatcher, row rules, idempotent no-op preservation
// of updatedAt, 422 at max: 5, concurrent adds where both stay, and the typed
// ORM IssueUpdate delta fields (#814).
const tableOperationsSQLiteMemberListsTest = `//! Member-list table operations and typed ORM list deltas on SQLite (#814).

use std::sync::Arc;
use std::time::Duration;

use api::database_types::orm::sqlite::Repositories;
use api::database_types::orm::{IssueUpdate, WriteOptions};
use api::database_types::IdentityUUID;
use api::runtime::orm::sqlite::{rusqlite, Database};
use api::runtime::{ApiError, Authenticator, Principal, RequestContext};
use api::{
    build_router, Handlers, Implementations, LabelsImplementation, LabelsMergeLabelArgs,
    TeamsImplementation, TeamsSummarizeTeamArgs,
};
use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Method, Request, StatusCode};
use http_body_util::BodyExt;
use serde_json::{json, Value};
use tower::ServiceExt;

const U1: &str = "11111111-1111-4111-8111-111111111111";
const U2: &str = "22222222-2222-4222-8222-222222222222";
const U3: &str = "33333333-3333-4333-8333-333333333333";
const U4: &str = "44444444-4444-4444-8444-444444444444";
const U5: &str = "55555555-5555-4555-8555-555555555555";
const U6: &str = "66666666-6666-4666-8666-666666666666";
const EVERY: &str = ":teams.read,teams.write,issues.read,issues.write,members.read,members.write,notes.read,notes.write";

struct Bearer;

#[async_trait]
impl Authenticator for Bearer {
    async fn authenticate(
        &self,
        request: &http::request::Parts,
    ) -> Result<Option<Principal>, ApiError> {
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

struct Teams;

#[async_trait]
impl TeamsImplementation for Teams {
    async fn summarize_team(
        &self,
        _ctx: RequestContext,
        args: TeamsSummarizeTeamArgs,
    ) -> Result<api::types::TeamSummary, ApiError> {
        Ok(api::types::TeamSummary {
            team_id: args.id,
            open_issues: 0.0,
        })
    }
}

fn server(name: &str) -> (Router, Arc<Database>, std::path::PathBuf) {
    let dir = std::env::temp_dir().join(format!(
        "tracker-sqlite-members-{name}-{}-{:?}",
        std::process::id(),
        std::thread::current().id()
    ));
    let _ = std::fs::remove_dir_all(&dir);
    std::fs::create_dir_all(&dir).expect("create temp dir");
    let path = dir.join("tracker.sqlite");
    rusqlite::Connection::open(&path)
        .and_then(|conn| conn.execute_batch(include_str!("../create.sql")))
        .expect("apply DDL");
    let db = Arc::new(Database::open(&path).expect("open sqlite"));
    let handlers = Handlers {
        labels: Arc::new(Labels),
        teams: Arc::new(Teams),
        authenticator: Arc::new(Bearer),
    };
    (build_router(Implementations::new(handlers, Arc::clone(&db))), db, dir)
}

async fn call(
    router: &Router,
    token: &str,
    method: Method,
    path: &str,
    body: Option<Value>,
) -> (StatusCode, Value) {
    let mut request = Request::builder().method(method).uri(format!("/api{path}"));
    if !token.is_empty() {
        request = request.header(http::header::AUTHORIZATION, format!("Bearer {token}"));
    }
    let body = match body {
        Some(body) => {
            request = request.header(http::header::CONTENT_TYPE, "application/json");
            Body::from(body.to_string())
        }
        None => Body::empty(),
    };
    let response = router
        .clone()
        .oneshot(request.body(body).expect("request"))
        .await
        .expect("router response");
    let status = response.status();
    let bytes = response.into_body().collect().await.expect("body").to_bytes();
    let body = if bytes.is_empty() {
        Value::Null
    } else {
        serde_json::from_slice(&bytes).expect("json body")
    };
    (status, body)
}

fn watchers(body: &Value) -> Vec<String> {
    body["data"]["watchers"]
        .as_array()
        .map(|arr| {
            arr.iter()
                .map(|v| v.as_str().expect("watcher uuid").to_owned())
                .collect()
        })
        .unwrap_or_default()
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn member_list_routes_idempotency_max_and_concurrency() {
    let (router, db, dir) = server("routes");
    let admin = format!("{U1}{EVERY}");

    let (status, team) = call(
        &router,
        &admin,
        Method::POST,
        "/teams",
        Some(json!({"key": "watchers", "name": "Watchers"})),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "{team}");
    let team_id = team["data"]["id"].as_str().unwrap().to_owned();

    let (status, issue) = call(
        &router,
        &admin,
        Method::POST,
        &format!("/teams/{team_id}/issues"),
        Some(json!({"title": "Concurrent watch"})),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "{issue}");
    let issue_id = issue["data"]["id"].as_str().unwrap().to_owned();

    // 1. watchIssue adds caller (U1) and sets updatedAt.
    let (status, watched) = call(&router, U1, Method::PUT, &format!("/issues/{issue_id}/watch"), None).await;
    assert_eq!(status, StatusCode::OK, "{watched}");
    let u1_wire = watchers(&watched);
    assert_eq!(u1_wire.len(), 1);
    let (_, full_after_first) = call(&router, &admin, Method::GET, &format!("/issues/{issue_id}"), None).await;
    let updated_at_first = full_after_first["data"]["updatedAt"].clone();
    assert!(updated_at_first.is_string(), "expected updatedAt set on first watch");

    // 2. Idempotent repeat watchIssue does NOT change updatedAt!
    tokio::time::sleep(Duration::from_millis(15)).await;
    let (status, watched_again) = call(&router, U1, Method::PUT, &format!("/issues/{issue_id}/watch"), None).await;
    assert_eq!(status, StatusCode::OK, "{watched_again}");
    assert_eq!(watchers(&watched_again), u1_wire);
    let (_, full_after_noop) = call(&router, &admin, Method::GET, &format!("/issues/{issue_id}"), None).await;
    assert_eq!(
        full_after_noop["data"]["updatedAt"], updated_at_first,
        "idempotent watchIssue must preserve updatedAt"
    );

    // 3. Row rule on addIssueWatcher: U2 (not watching, no issues.write) gets 404.
    let (status, denied) = call(
        &router,
        U2,
        Method::PUT,
        &format!("/issues/{issue_id}/watchers/{U3}"),
        None,
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND, "{denied}");

    // 4. Concurrent watchIssue / addIssueWatcher: U2 and U3 added concurrently -> BOTH stay!
    let watch_path = format!("/issues/{issue_id}/watch");
    let add_u3_path = format!("/issues/{issue_id}/watchers/{U3}");
    let (r2, r3) = tokio::join!(
        call(&router, U2, Method::PUT, &watch_path, None),
        call(&router, U1, Method::PUT, &add_u3_path, None),
    );
    assert_eq!(r2.0, StatusCode::OK, "{}", r2.1);
    assert_eq!(r3.0, StatusCode::OK, "{}", r3.1);

    // Add U4 and U5 to hit max: 5 on addIssueWatcher.
    let (s4, b4) = call(&router, U1, Method::PUT, &format!("/issues/{issue_id}/watchers/{U4}"), None).await;
    assert_eq!(s4, StatusCode::OK, "{b4}");
    let (s5, b5) = call(&router, &admin, Method::PUT, &format!("/issues/{issue_id}/watchers/{U5}"), None).await;
    assert_eq!(s5, StatusCode::OK, "{b5}");
    assert_eq!(watchers(&b5).len(), 5, "expected all 5 watchers present: {b5}");

    // 5. Adding 6th watcher hits max: 5 -> 422 Unprocessable Entity.
    let (s6, b6) = call(&router, &admin, Method::PUT, &format!("/issues/{issue_id}/watchers/{U6}"), None).await;
    assert_eq!(s6, StatusCode::UNPROCESSABLE_ENTITY, "{b6}");
    assert_eq!(b6["detail"], "watchers holds at most 5 entries", "{b6}");

    // 6. Idempotent add of existing watcher when at max: 5 succeeds without bumping updatedAt.
    let (_, full_at_five) = call(&router, &admin, Method::GET, &format!("/issues/{issue_id}"), None).await;
    let updated_at_five = full_at_five["data"]["updatedAt"].clone();
    tokio::time::sleep(Duration::from_millis(15)).await;
    let (s_dup, b_dup) = call(&router, &admin, Method::PUT, &format!("/issues/{issue_id}/watchers/{U5}"), None).await;
    assert_eq!(s_dup, StatusCode::OK, "{b_dup}");
    let (_, full_after_dup) = call(&router, &admin, Method::GET, &format!("/issues/{issue_id}"), None).await;
    assert_eq!(full_after_dup["data"]["updatedAt"], updated_at_five);

    // 7. removeIssueWatcher removes U5, then unwatchIssue removes caller U1.
    let (sr, br) = call(&router, U1, Method::DELETE, &format!("/issues/{issue_id}/watchers/{U5}"), None).await;
    assert_eq!(sr, StatusCode::OK, "{br}");
    assert_eq!(watchers(&br).len(), 4);

    let (su, bu) = call(&router, U1, Method::DELETE, &format!("/issues/{issue_id}/watch"), None).await;
    assert_eq!(su, StatusCode::OK, "{bu}");
    assert_eq!(watchers(&bu).len(), 3);

    // 8. Idempotent unwatchIssue preserves updatedAt.
    let (_, full_after_unwatch) = call(&router, &admin, Method::GET, &format!("/issues/{issue_id}"), None).await;
    let updated_at_unwatch = full_after_unwatch["data"]["updatedAt"].clone();
    tokio::time::sleep(Duration::from_millis(15)).await;
    let (su2, _) = call(&router, U1, Method::DELETE, &format!("/issues/{issue_id}/watch"), None).await;
    assert_eq!(su2, StatusCode::OK);
    let (_, full_after_unwatch2) = call(&router, &admin, Method::GET, &format!("/issues/{issue_id}"), None).await;
    assert_eq!(full_after_unwatch2["data"]["updatedAt"], updated_at_unwatch);

    // 9. Typed ORM IssueUpdate delta fields + conflict refusal on serialization.
    let issue_uuid: IdentityUUID = issue_id.parse().expect("issue uuid");
    let u6_uuid: IdentityUUID = U6.parse().expect("u6 uuid");
    let u2_uuid: IdentityUUID = U2.parse().expect("u2 uuid");
    let conflict = IssueUpdate {
        watchers: Some(Some(vec![u6_uuid.clone()])),
        watchers_add: Some(vec![u6_uuid.clone()]),
        ..Default::default()
    };
    assert!(
        serde_json::to_value(&conflict).is_err(),
        "setting both watchers and watchers_add must error on serialize"
    );
    let updated_row = db
        .write_async(move |conn| {
            Repositories::new(conn)?
                .acting(Some(U1.to_owned()))
                .issue()?
                .update_one(
                    &issue_uuid,
                    &IssueUpdate {
                        watchers_add: Some(vec![u6_uuid]),
                        watchers_remove: Some(vec![u2_uuid]),
                        watchers_max: Some(5),
                        ..Default::default()
                    },
                    &WriteOptions::default(),
                )
        })
        .await
        .expect("typed IssueUpdate list delta");
    assert_eq!(updated_row.watchers.as_ref().map(Vec::len), Some(3));

    let _ = std::fs::remove_dir_all(&dir);
}
`
