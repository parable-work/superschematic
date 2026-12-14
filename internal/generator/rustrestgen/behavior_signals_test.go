package rustrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// collaborativeFixture is fixture-collaborative-api over
// fixture-collaborative-db, whose Note composes Collaborative, a behavior
// that declares signals (D77's primitive 2), and whose draft's stream the
// API serves (#697).
var collaborativeFixture = behaviorFixture{api: "fixture-collaborative-api", db: "fixture-collaborative-db"}

// buildCollaborative writes collaborativeFixture's crate as build does,
// with the database's Rust types, whose repositories its table operation
// runs through (D106), and the HTTP runtime they name by its version
// patched to the checkout's.
func buildCollaborative(t *testing.T) behaviorCrate {
	t.Helper()
	names := naming.Default()
	crate := collaborativeFixture.buildWith(t, true, func(root, apiDir string, deps *DepsInfo) {
		deps.DatabaseTypesCrate = names.RustTypesCrate(collaborativeFixture.db)
		var err error
		if deps.DatabaseTypesPath, err = naming.RelPath(apiDir, filepath.Join(root, "types", "rust", collaborativeFixture.db)); err != nil {
			t.Fatal(err)
		}
	})
	manifest, err := os.ReadFile(filepath.Join(crate.dir, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	// The manifest ends in its [patch.crates-io] table.
	manifest = append(manifest, []byte(names.HTTPRuntimeRustCrate+` = { path = "`+filepath.ToSlash(testpaths.Local(t).HTTPRuntimeRust)+"\" }\n")...)
	if err := os.WriteFile(filepath.Join(crate.dir, "Cargo.toml"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	return crate
}

// TestRustBehaviorOperationsPublishSignals (#1169): the crate of an API
// whose behavior operations run on a database a table of which composes a
// behavior that declares signals, and which serves streams, publishes the
// signals each operation's unit sent to the router's hub once the
// operation's transaction commits, as a TypeScript server's repositories
// hand theirs to behaviorSignalHook: Behaviors holds the hub the router
// hands it (publishing_to), and each runner that writes holds the host's
// signals (Sent) and publishes them after its commit. An API over a
// database whose behaviors declare none publishes nothing.
func TestRustBehaviorOperationsPublishSignals(t *testing.T) {
	_, plainDB, _ := workflowFixture.load(t)
	if workflowFixture.generate(t, plainDB).BehaviorSignals() {
		t.Error("fixture-workflow-db's behaviors declare no signals, and its operations publish them")
	}
	_, db, _ := collaborativeFixture.load(t)
	if !collaborativeFixture.generate(t, db).BehaviorSignals() {
		t.Fatal("fixture-collaborative-api's operations publish no signals")
	}
	crate := buildCollaborative(t)
	read := func(file string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(crate.dir, "src", file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for file, wants := range map[string][]string{
		"behaviors.rs": {
			"use superschematic_http_runtime::subscribe::{\n    publish_behavior_signals, BehaviorSignal, SubscriptionHub,\n};",
			"pub fn publishing_to(mut self, hub: SubscriptionHub) -> Self {",
			"let host = sent.held_by(host);",
			"sent.publish(behaviors);",
		},
		"router.rs": {".publishing_to(options.subscriptions.clone());"},
	} {
		source := read(file)
		for _, want := range wants {
			if !strings.Contains(source, want) {
				t.Errorf("src/%s lacks %q", file, want)
			}
		}
		// behaviors.rs is laid out as rustfmt lays it out; router.rs is not.
		if rustfmt, err := exec.LookPath("rustfmt"); err == nil && file == "behaviors.rs" {
			if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", filepath.Join(crate.dir, "src", file)).CombinedOutput(); err != nil {
				t.Errorf("rustfmt lays out src/%s otherwise: %v\n%s", file, err, diff)
			}
		}
	}
}

// TestRustBehaviorOperationsPublishSignalsOnPostgres serves
// collaborativeFixture's crate over a schema of its own in the Postgres at
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, with a listener on the router's
// hub standing in for a stream open on the note, and holds it to the
// TypeScript server's signals (#1169): another editor's send-presence,
// which writes no row, reaches the hub as presence, ephemeral, on the
// note's table and hyphenated key; one the core refuses, whose
// transaction rolls back, reaches it not at all; and an apply-update that
// commits reaches it as draftUpdate then draftCommitted, committed by its
// caller. It lints the crate with clippy, warnings denied. It skips without
// the database, without cargo, and in -short mode.
func TestRustBehaviorOperationsPublishSignalsOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust server's signals against Postgres in -short mode")
	}
	if os.Getenv(rulesTestDatabaseEnv) == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated Rust server's signals against Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust server's signals")
	}
	crate := buildCollaborative(t)
	test := strings.NewReplacer("API_CRATE", strings.ReplaceAll(crate.output.CrateName, "-", "_")).Replace(behaviorSignalsRoundtripTest)
	if err := os.WriteFile(filepath.Join(crate.dir, "tests", "behavior_signals.rs"), []byte(test), 0o644); err != nil {
		t.Fatal(err)
	}
	cargoInBehaviorCrate(t, cargo, crate, "clippy", "--quiet", "--all-targets", "--", "-D", "warnings")
	cargoInBehaviorCrate(t, cargo, crate, "test", "--quiet", "--test", "behavior_signals", "--", "--nocapture")
	// The crate on a SQLite file publishes them as its write commits.
	sqlite := buildCollaborative(t)
	// The database's Rust types, with their repositories on a SQLite file,
	// which its table operation runs through.
	_, db, reg := collaborativeFixture.load(t)
	types, err := rustgen.Generate(db, rustgen.Options{SchemaName: db.Name, Registry: reg, Clock: nestedArraysClock, SQLite: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := rustgen.WriteTypes(types, filepath.Join(filepath.Dir(filepath.Dir(sqlite.dir)), "types", "rust", db.Name)); err != nil {
		t.Fatal(err)
	}
	deps := *sqlite.output.Deps
	deps.SQLite = true
	if err := sqlite.output.SetDeps(deps); err != nil {
		t.Fatalf("set deps: %v", err)
	}
	if err := WriteAPI(sqlite.output, sqlite.dir); err != nil {
		t.Fatalf("write api: %v", err)
	}
	// The rewritten manifest ends in its [dependencies] table again.
	paths, names := testpaths.Local(t), naming.Default()
	manifest, err := os.ReadFile(filepath.Join(sqlite.dir, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	manifest = append(manifest, []byte("\n"+testpaths.RustPatch(paths, names)+names.HTTPRuntimeRustCrate+` = { path = "`+filepath.ToSlash(paths.HTTPRuntimeRust)+"\" }\n")...)
	if err := os.WriteFile(filepath.Join(sqlite.dir, "Cargo.toml"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if source, err := os.ReadFile(filepath.Join(sqlite.dir, "src", "behaviors.rs")); err != nil || !strings.Contains(string(source), "sent.publish(behaviors);") {
		t.Errorf("the SQLite crate's src/behaviors.rs publishes no signals (%v)", err)
	}
	cargoInBehaviorCrate(t, cargo, sqlite, "clippy", "--quiet", "--all-targets", "--", "-D", "warnings")
}

// behaviorSignalsRoundtripTest is tests/behavior_signals.rs of
// fixture-collaborative-api's crate, beside its database's DDL.
const behaviorSignalsRoundtripTest = `//! A committed behavior operation's signals reach the router's hub (#1169).

use std::net::SocketAddr;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use API_CRATE::runtime::postgres::{deadpool_postgres, tokio_postgres, Pool};
use API_CRATE::runtime::subscribe::{SubscriptionHub, SubscriptionNotice};
use API_CRATE::runtime::{bearer_token, ApiError, Authenticator, Principal};
use API_CRATE::{build_router_with, Handlers, Implementations, RouterOptions};
use async_trait::async_trait;
use axum::http::request::Parts;
use serde_json::json;
use tokio::io::{AsyncReadExt, AsyncWriteExt};

/// A Loro update, base64, that inserts "Shared " at the start of the title
/// text of a document with no history: merged into a note's draft, its
/// title stays a string, so it commits.
const UPDATE: &str = "bG9ybwAAAAAAAAAAAAAAAFKCnnkABEQABwAHARABBwAAAAAAAAABAQAAAAAABQEAAAEABgEEAQIAAAYFdGl0bGUADgEEAgEAAgEAAgEFAgEHAAgHU2hhcmVkIA==";

/// Bob, as the subject of a signed-in user.
const BOB: &str = "0b9cd8e4-1f43-4a6e-9a51-2f0f6f0d2a10";

/// Reads Bearer <subject>.
struct Tokens;

#[async_trait]
impl Authenticator for Tokens {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(bearer_token(&request.headers).map(|subject| Principal::new(subject, Vec::<String>::new())))
    }
}

async fn connect(config: &tokio_postgres::Config) -> tokio_postgres::Client {
    let (client, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    client
}

#[tokio::test]
async fn a_committed_operation_publishes_its_signals() {
    let url = std::env::var("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL").unwrap();
    let config: tokio_postgres::Config = url.parse().unwrap();
    let admin = connect(&config).await;
    if let Err(err) = admin.batch_execute("CREATE EXTENSION IF NOT EXISTS pgcrypto SCHEMA public").await {
        assert_eq!(err.code().map(|code| code.code()), Some("23505"), "create pgcrypto: {err}");
    }
    let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
    let schema = format!("behavior_signals_rust_{nanos}");
    admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
    let mut scoped = config;
    scoped.options(format!("-c search_path={schema},public"));
    let client = connect(&scoped).await;
    client.batch_execute(include_str!("behaviors_postgres.sql")).await.unwrap();
    let pool = Pool::builder(deadpool_postgres::Manager::new(scoped, tokio_postgres::NoTls)).max_size(2).build().unwrap();
    let outcome = tokio::spawn(cases(pool, client)).await;
    admin.batch_execute(&format!("DROP SCHEMA {schema} CASCADE")).await.unwrap();
    if let Err(err) = outcome {
        std::panic::resume_unwind(err.into_panic());
    }
}

/// POSTs body to path as subject: the status and the body of the answer.
async fn post(addr: SocketAddr, subject: &str, path: &str, body: &str) -> (u16, String) {
    let mut stream = tokio::net::TcpStream::connect(addr).await.unwrap();
    let request = format!(
        "POST {path} HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer {subject}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
        body.len()
    );
    stream.write_all(request.as_bytes()).await.unwrap();
    let mut answer = String::new();
    stream.read_to_string(&mut answer).await.unwrap();
    let status = answer[9..12].parse().unwrap();
    let body = answer.split_once("\r\n\r\n").map(|(_, body)| body.to_owned()).unwrap_or_default();
    (status, body)
}

async fn cases(pool: Pool, client: tokio_postgres::Client) {
    let hub = SubscriptionHub::with_replica_id("rep-a");
    let heard: Arc<Mutex<Vec<SubscriptionNotice>>> = Arc::default();
    let heard_c = Arc::clone(&heard);
    let _listener = hub.register(
        &["note"],
        "",
        Arc::new(move |notice| {
            if let Some(notice) = notice {
                heard_c.lock().unwrap().push(notice.clone());
            }
        }),
    );
    let take = || std::mem::take(&mut *heard.lock().unwrap());
    let implementations = Implementations::new(Handlers { authenticator: Arc::new(Tokens) }, pool);
    let options = RouterOptions { subscriptions: hub.clone(), ..RouterOptions::default() };
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move { axum::serve(listener, build_router_with(implementations, options)).await.unwrap() });

    // The note, written as its table's first row holds it.
    let created = client
        .query_one("INSERT INTO note (title) VALUES ('first') RETURNING id::text", &[])
        .await
        .unwrap();
    let id: String = created.get(0);
    let row = format!("/api/note/{id}/collaborative");
    take();

    println!("case: a send-presence the core refuses publishes nothing");
    let (status, answer) = post(addr, BOB, &format!("{row}/send-presence"), r#"{"clientId": "", "state": {"cursor": 1}}"#).await;
    assert!(!(200..300).contains(&status), "an empty clientId = {status}: {answer}");
    tokio::time::sleep(Duration::from_millis(50)).await;
    assert!(take().is_empty());

    println!("case: a send-presence publishes presence, ephemeral, on the note's row");
    let (status, answer) = post(addr, BOB, &format!("{row}/send-presence"), r#"{"clientId": "b-1", "state": {"cursor": 9}}"#).await;
    assert_eq!(status, 200, "{answer}");
    let notices = take();
    assert_eq!(notices.len(), 1, "{notices:?}");
    let notice = &notices[0];
    assert_eq!(notice.table, "note");
    assert_eq!(notice.key.len(), 36, "the key {} is not hyphenated", notice.key);
    assert_eq!(notice.origin.as_deref(), Some("rep-a"));
    let signal = notice.signal.as_ref().expect("a signal");
    assert_eq!((signal.use_id.as_str(), signal.name.as_str(), signal.ephemeral), ("Collaborative", "presence", true));
    assert_eq!(signal.data["clientId"], json!("b-1"));
    assert_eq!(signal.data["state"], json!({"cursor": 9}));

    println!("case: an apply-update that commits publishes draftUpdate and draftCommitted");
    let (status, answer) = post(addr, BOB, &format!("{row}/apply-update"), &format!(r#"{{"update": "{UPDATE}", "clientId": "b-1"}}"#)).await;
    assert_eq!(status, 200, "{answer}");
    assert!(answer.contains(r#""committed":true"#), "{answer}");
    let names: Vec<_> = take()
        .into_iter()
        .map(|notice| {
            let signal = notice.signal.expect("a signal");
            assert!(!signal.ephemeral, "{signal:?}");
            assert_eq!(notice.key.len(), 36);
            if signal.name == "draftCommitted" {
                assert_eq!(signal.data["committedBy"], json!(BOB), "{signal:?}");
            }
            signal.name
        })
        .collect();
    assert_eq!(names, ["draftUpdate", "draftCommitted"]);
}
`
