package rustrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/rustsdkgen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// audienceBehaviorsFixture is fixture-audience-behaviors-api, whose
// TaskActions and RunnerActions are @behaviorOperations(Task) and
// (Runner) for any signed-in caller, over fixture-audience-behaviors-db,
// whose Task is @audience({ owner }), its status a Workflow, and
// implements Comments, and whose Runner, private by default, is a Pool
// (D156, D103, D104).
var audienceBehaviorsFixture = behaviorFixture{api: "fixture-audience-behaviors-api", db: "fixture-audience-behaviors-db"}

// behaviorReachCases are the cases the Rust server's test of the fixture
// runs, by name, each of which it prints as it starts it: the cases
// ormgen's TestBehaviorOperationsKeepToTheCallerOnPostgres and rustgen's
// TestRepositoriesKeepBehaviorOperationsToTheCaller hold the repositories
// to, through the routes.
var behaviorReachCases = []string{
	"a private row's and a named row's behaviors are not found for a user outside their audience, and write nothing",
	"a private row's behaviors answer its owner",
	"a named row's behaviors answer the principals it names",
	"a party whose grant reaches the row runs its behaviors, and one whose grant reaches another row finds it not there",
	"an agent run reads a read-only row's conversation, and its moves and posts are not found",
	"pick answers a user no runner it does not see",
	"pick chooses among the runners its caller sees",
}

// TestTheBehaviorOperationsOfAHeldDatabaseCheckTheCallersReach: the crate
// of an API whose behavior operations run on a database whose rows keep to
// a caller (D156, D181) checks each row's reach through the database's
// Rust types before the core runs, so it depends on their Postgres
// repositories and re-exports them; one over a database with no audience
// and no grants checks nothing, and depends on no repositories for it.
func TestTheBehaviorOperationsOfAHeldDatabaseCheckTheCallersReach(t *testing.T) {
	_, db, reg := audienceBehaviorsFixture.load(t)
	held := audienceBehaviorsFixture.generate(t, db)
	if !held.BehaviorsHeld() {
		t.Fatal("the behavior operations of fixture-audience-behaviors-db's Task are not held to their caller's reach")
	}
	_, plainDB, _ := workflowFixture.load(t)
	if workflowFixture.generate(t, plainDB).BehaviorsHeld() {
		t.Error("the behavior operations of fixture-workflow-db, which has no audience and no grants, are held to their caller's reach")
	}
	// Without the database's Rust types, the reach would go unchecked.
	deps := behaviorDeps(behaviorLayout(t, db, reg))
	deps.Database = audienceBehaviorsFixture.db
	if err := held.checkBehaviorDeps(&deps); err == nil || !strings.Contains(err.Error(), "names no Rust types of fixture-audience-behaviors-db") {
		t.Errorf("a crate whose Deps names no Rust types of the held database: %v", err)
	}
	deps.DatabaseTypesCrate = "schemas-fixture-audience-behaviors-db-types"
	if err := held.checkBehaviorDeps(&deps); err != nil {
		t.Errorf("a crate whose Deps names the held database's Rust types: %v", err)
	}
	deps.SQLite = true
	if err := held.checkBehaviorDeps(&deps); err != nil {
		t.Errorf("a SQLite crate whose Deps names the held database's Rust types: %v", err)
	}
	if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
		for _, hasTenancy := range []bool{false, true} {
			out := audienceBehaviorsFixture.generate(t, db)
			out.HasTenancy = hasTenancy
			sqliteDeps := deps
			sqliteDeps.DatabaseTypesPath = "../../types/rust/" + audienceBehaviorsFixture.db
			if err := out.SetDeps(sqliteDeps); err != nil {
				t.Fatalf("set sqlite deps (tenancy=%v): %v", hasTenancy, err)
			}
			dir := t.TempDir()
			if err := WriteAPI(out, dir); err != nil {
				t.Fatalf("write api (tenancy=%v): %v", hasTenancy, err)
			}
			source := filepath.Join(dir, "src", "behaviors.rs")
			if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", source).CombinedOutput(); err != nil {
				t.Errorf("rustfmt lays out SQLite held src/behaviors.rs otherwise (tenancy=%v): %v\n%s", hasTenancy, err, diff)
			}
		}
	}
}

// TestRustBehaviorOperationsKeepToTheCallerOnPostgres serves
// fixture-audience-behaviors-api's build_router on a local socket, over a
// schema of its own in the Postgres at SUPERSCHEMATIC_RULES_TEST_DATABASE_URL
// that holds fixture-audience-behaviors-db's tables, inserts its tasks with
// SQL, the audience triggers resolving each, and calls the status
// transition and Comments' post, edit, delete and list through the
// generated Rust SDK (D156, D181): a private row answers its owner and a
// named row the principals it names; a party is answered on the row its
// grant names, and an agent run with read-only access on its
// conversation's reads; anyone else's call is the core's 404 of a row no
// live row holds, with nothing written. The route of Pool's pick, a read of
// a Runner table as a whole, chooses among the runners the caller sees, by
// audience, team and grant (#1260). Its authenticator reads Bearer
// <kind>:<subject>[:<target, team or acting for>]. Every case of
// behaviorReachCases must run. It skips without the database, without
// cargo, and in -short mode.
func TestRustBehaviorOperationsKeepToTheCallerOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust server's behavior operations under per-record access against Postgres in -short mode")
	}
	if os.Getenv(rulesTestDatabaseEnv) == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated Rust server's behavior operations under per-record access against Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust server's behavior operations under per-record access")
	}
	crate := audienceBehaviorsFixture.build(t, true)
	test := strings.NewReplacer(
		"API_CRATE", strings.ReplaceAll(crate.output.CrateName, "-", "_"),
		"SDK_CRATE", strings.ReplaceAll(naming.Default().RustSDKCrate(audienceBehaviorsFixture.api), "-", "_"),
	).Replace(behaviorReachRoundtripTest)
	if err := os.WriteFile(filepath.Join(crate.dir, "tests", "behavior_reach.rs"), []byte(test), 0o644); err != nil {
		t.Fatal(err)
	}
	cargoInBehaviorCrate(t, cargo, crate, "clippy", "--quiet", "--all-targets", "--", "-D", "warnings")
	out := cargoInBehaviorCrate(t, cargo, crate, "test", "--quiet", "--test", "behavior_reach", "--", "--nocapture")
	for _, name := range behaviorReachCases {
		if !strings.Contains(out, "case: "+name+"\n") {
			t.Errorf("the case %q did not run:\n%s", name, out)
		}
	}
}

// behaviorReachRoundtripTest is tests/behavior_reach.rs of
// fixture-audience-behaviors-api's API crate, beside
// fixture-audience-behaviors-db's DDL.
const behaviorReachRoundtripTest = `//! The behavior operations of fixture-audience-behaviors-api under per-record
//! access end to end (D156, D181): the crate's router over a schema of its
//! own in the Postgres at SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, which holds
//! fixture-audience-behaviors-db's tables, called through the generated Rust
//! SDK by users, a party and an agent run.

use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use API_CRATE::runtime::postgres::{deadpool_postgres, tokio_postgres, Pool};
use API_CRATE::runtime::{bearer_token, ActingFor, ApiError, Authenticator, GrantReach, Principal, PrincipalKind};
use API_CRATE::{build_router, types, Handlers, Implementations};
use SDK_CRATE::{ClientConfig, FixtureAudienceBehaviorsApiSdk, SDKError};
use async_trait::async_trait;
use axum::http::request::Parts;
use serde::de::DeserializeOwned;
use serde_json::{json, Value};

const ALICE: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const BOB: &str = "6a1d4b63-9b6f-4d2c-8e2f-3a7a2c8d9e02";
const CAROL: &str = "7b2e5c74-ac70-4e3d-9f30-4b8b3d9eaf13";
const PARTY: &str = "8c3f6d85-bd81-4f4e-a041-5c9c4eafb024";
const AGENT: &str = "9d407e96-ce92-4a5f-b152-6dad5fb0c135";
const TEAM: &str = "ae518fa7-dfa3-4b60-8263-7ebe60c1d246";

/// Reads Bearer user:<subject>, member:<subject>:<its team>,
/// party:<subject>:<the row its grant names>:<the row's type, Task unless
/// given> and agent:<subject>:<whom it acts for>; no header, no caller.
struct Tokens;

#[async_trait]
impl Authenticator for Tokens {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let Some(token) = bearer_token(&request.headers) else {
            return Ok(None);
        };
        let parts: Vec<&str> = token.split(':').collect();
        let mut principal = Principal::new(parts[1], Vec::<String>::new());
        if parts[0] == "member" {
            principal.teams = Some(vec![parts[2].to_owned()]);
        }
        Ok(Some(match parts[0] {
            "party" => principal.of_kind(PrincipalKind::Party).with_grants(vec![GrantReach {
                id: "g1".to_owned(),
                target_type: parts.get(3).unwrap_or(&"Task").to_string(),
                target_id: parts[2].to_owned(),
                reaches: Default::default(),
            }]),
            "agent" => principal.of_kind(PrincipalKind::Agent).acting_for(ActingFor {
                kind: None,
                subject: parts[2].to_owned(),
            }),
            _ => principal,
        }))
    }
}

/// A schema of its own holding fixture-audience-behaviors-db's tables, a
/// pool whose connections search it, and the connection that drops it.
struct Database {
    pool: Pool,
    client: tokio_postgres::Client,
    admin: tokio_postgres::Client,
    schema: String,
}

async fn connect(config: &tokio_postgres::Config) -> tokio_postgres::Client {
    let (client, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    client
}

async fn database() -> Database {
    let url = std::env::var("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL").expect("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL names the database");
    let config: tokio_postgres::Config = url.parse().unwrap();
    let admin = connect(&config).await;
    if let Err(err) = admin.batch_execute("CREATE EXTENSION IF NOT EXISTS pgcrypto SCHEMA public").await {
        // Two tests creating the extension at once: the other won.
        assert_eq!(err.code().map(|code| code.code()), Some("23505"), "create pgcrypto: {err}");
    }
    let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
    let schema = format!("behavior_reach_rust_{nanos}");
    admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
    let mut scoped = config;
    scoped.options(format!("-c search_path={schema},public"));
    let client = connect(&scoped).await;
    client.batch_execute(include_str!("behaviors_postgres.sql")).await.unwrap();
    let manager = deadpool_postgres::Manager::new(scoped, tokio_postgres::NoTls);
    let pool = Pool::builder(manager).max_size(4).build().unwrap();
    Database { pool, client, admin, schema }
}

impl Database {
    async fn drop_schema(&self) {
        self.admin.batch_execute(&format!("DROP SCHEMA {} CASCADE", self.schema)).await.unwrap();
    }

    /// Inserts a task of Alice's, open, with the audience and the agent
    /// access given, and the ids a named one names, which the audience
    /// trigger resolves; answers its key, and its key's text.
    async fn task(&self, audience: &str, agents: &str, named: &[&str]) -> (types::IdentityUUID, String) {
        let named: Vec<String> = named.iter().map(|id| (*id).to_owned()).collect();
        let row = self
            .client
            .query_one(
                "INSERT INTO task (title, owner, status, status_entered_at, audience, audience_named, agent_access) VALUES ('t', $1::text::uuid, 'open', now(), $2, (SELECT array_agg(id::uuid) FROM unnest($3::text[]) id), $4) RETURNING id::text",
                &[&ALICE, &audience, &named, &agents],
            )
            .await
            .unwrap();
        let text: String = row.get(0);
        (text.parse().unwrap(), text)
    }

    /// Inserts a runner of Alice's with the rank and the audience given, and
    /// the ids a named one names; answers its key.
    async fn runner(&self, rank: i64, audience: &str, named: &[&str]) -> types::IdentityUUID {
        let named: Vec<String> = named.iter().map(|id| (*id).to_owned()).collect();
        let row = self
            .client
            .query_one(
                "INSERT INTO runner (owner, rank, audience, audience_named) VALUES ($1::text::uuid, $2, $3, (SELECT array_agg(id::uuid) FROM unnest($4::text[]) id)) RETURNING id::text",
                &[&ALICE, &rank, &audience, &named],
            )
            .await
            .unwrap();
        row.get::<_, String>(0).parse().unwrap()
    }

    /// The status of the task whose key's text is id, and the count of its
    /// messages.
    async fn state(&self, id: &str) -> (String, i64) {
        let row = self
            .client
            .query_one(
                "SELECT t.status, (SELECT count(*) FROM task_comments_messages m WHERE m.task_id = t.id) FROM task t WHERE t.id::text = $1",
                &[&id],
            )
            .await
            .unwrap();
        (row.get(0), row.get(1))
    }
}

async fn serve(pool: Pool) -> String {
    let implementations = Implementations::new(Handlers { authenticator: Arc::new(Tokens) }, pool);
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    tokio::spawn(async move { axum::serve(listener, build_router(implementations)).await.unwrap() });
    base_url
}

fn sdk(base_url: &str, token: &str) -> FixtureAudienceBehaviorsApiSdk {
    FixtureAudienceBehaviorsApiSdk::new(ClientConfig::with_base_url(base_url.to_string(), Some(token.to_string()), None)).unwrap()
}

/// An input, from its JSON.
fn input<T: DeserializeOwned>(value: Value) -> T {
    serde_json::from_value(value).unwrap()
}

/// The key's wire form, as the core names a row.
fn wire(id: &types::IdentityUUID) -> String {
    serde_json::to_value(id).unwrap().as_str().unwrap().to_string()
}

/// The status, code and message of a refused call.
fn refusal(err: SDKError) -> (u16, String, String) {
    match err {
        SDKError::Api { status_code, message, code, .. } => (status_code, code.unwrap_or_default(), message),
        other => panic!("not a refusal of the API: {other}"),
    }
}

/// Every behavior call of the task as the SDK's caller, a list of its
/// conversation among them, is the core's 404 of a row no live row holds.
async fn refused(sdk: &FixtureAudienceBehaviorsApiSdk, task: types::IdentityUUID) {
    let gone = (404, "not_found".to_owned(), format!("Task {} does not exist", wire(&task)));
    let err = sdk.task.status.transition(task, input(json!({"to": "done"})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "transition");
    let err = sdk.task.comments.post(task, input(json!({"body": "Can I see this?"})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "post");
    let err = sdk.task.comments.edit(task, input(json!({"message": 1, "body": "Mine now"})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "edit");
    let err = sdk.task.comments.delete_message(task, input(json!({"message": 1})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "delete a message");
    let err = sdk.task.comments.list_messages(task, input(json!({})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "list the messages");
}

/// A transition, a post, an edit and a delete of the message posted, and a
/// list, of the task as the SDK's caller, which the row answers.
async fn answers(sdk: &FixtureAudienceBehaviorsApiSdk, task: types::IdentityUUID) {
    let moved = sdk.task.status.transition(task, input(json!({"to": "done"})), None).await.unwrap();
    assert_eq!(serde_json::to_value(&moved).unwrap(), json!({"from": "open", "to": "done"}));
    let posted = sdk.task.comments.post(task, input(json!({"body": "Done on Tuesday."})), None).await.unwrap();
    let message = serde_json::to_value(&posted).unwrap()["id"].clone();
    sdk.task.comments.edit(task, input(json!({"message": message, "body": "Done on Wednesday."})), None).await.unwrap();
    let page = serde_json::to_value(sdk.task.comments.list_messages(task, input(json!({})), None).await.unwrap()).unwrap();
    let items = page["items"].as_array().unwrap();
    assert_eq!(items.len(), 1, "{page}");
    assert_eq!((&items[0]["id"], &items[0]["body"]), (&message, &json!("Done on Wednesday.")));
    sdk.task.comments.delete_message(task, input(json!({"message": message})), None).await.unwrap();
}

/// The cases run in a task of their own, so the schema is dropped whether
/// they pass or fail.
#[tokio::test]
async fn behavior_operations_keep_to_the_callers_reach() {
    let db = Arc::new(database().await);
    let outcome = tokio::spawn(cases(Arc::clone(&db))).await;
    db.drop_schema().await;
    if let Err(err) = outcome {
        match err.try_into_panic() {
            Ok(panic) => std::panic::resume_unwind(panic),
            Err(err) => panic!("the cases did not finish: {err}"),
        }
    }
}

async fn cases(db: Arc<Database>) {
    let base_url = serve(db.pool.clone()).await;
    println!("case: a private row's and a named row's behaviors are not found for a user outside their audience, and write nothing");
    let (mine, mine_text) = db.task("private", "followRole", &[]).await;
    let (bobs, bobs_text) = db.task("named", "followRole", &[BOB]).await;
    let carol = sdk(&base_url, &format!("user:{CAROL}"));
    for (task, text) in [(mine, &mine_text), (bobs, &bobs_text)] {
        refused(&carol, task).await;
        assert_eq!(db.state(text).await, ("open".to_owned(), 0), "a refused call wrote");
    }

    println!("case: a private row's behaviors answer its owner");
    answers(&sdk(&base_url, &format!("user:{ALICE}")), mine).await;
    assert_eq!(db.state(&mine_text).await.0, "done");

    println!("case: a named row's behaviors answer the principals it names");
    answers(&sdk(&base_url, &format!("user:{BOB}")), bobs).await;
    assert_eq!(db.state(&bobs_text).await.0, "done");

    println!("case: a party whose grant reaches the row runs its behaviors, and one whose grant reaches another row finds it not there");
    let (reached, _) = db.task("everyone", "followRole", &[]).await;
    let (other, other_text) = db.task("everyone", "followRole", &[]).await;
    let party = sdk(&base_url, &format!("party:{PARTY}:{}", wire(&reached)));
    answers(&party, reached).await;
    refused(&party, other).await;
    assert_eq!(db.state(&other_text).await, ("open".to_owned(), 0), "a refused call wrote");

    println!("case: an agent run reads a read-only row's conversation, and its moves and posts are not found");
    let (watered, watered_text) = db.task("everyone", "readOnly", &[]).await;
    sdk(&base_url, &format!("user:{ALICE}")).task.comments.post(watered, input(json!({"body": "First."})), None).await.unwrap();
    let agent = sdk(&base_url, &format!("agent:{AGENT}:{ALICE}"));
    let page = serde_json::to_value(agent.task.comments.list_messages(watered, input(json!({})), None).await.unwrap()).unwrap();
    assert_eq!(page["items"].as_array().map(Vec::len), Some(1), "{page}");
    let gone = (404, "not_found".to_owned(), format!("Task {} does not exist", wire(&watered)));
    let err = agent.task.status.transition(watered, input(json!({"to": "done"})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "transition");
    let err = agent.task.comments.post(watered, input(json!({"body": "On it."})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "post");
    assert_eq!(db.state(&watered_text).await, ("open".to_owned(), 1), "a refused call wrote");

    println!("case: pick answers a user no runner it does not see");
    let runner = db.runner(1, "private", &[]).await;
    let pick = |token: String| {
        let base_url = base_url.clone();
        async move { serde_json::to_value(sdk(&base_url, &token).runner.pool.pick(input(json!({})), None).await.unwrap()).unwrap() }
    };
    assert_eq!(pick(format!("user:{CAROL}")).await["member"], Value::Null, "pick for a user outside the runner's audience");
    assert_eq!(pick(format!("user:{ALICE}")).await["member"]["key"], json!(wire(&runner)), "pick for the runner's owner");

    println!("case: pick chooses among the runners its caller sees");
    // Beside the private runner of rank 1: one a team is named on, then one
    // everyone sees, then another, which a party's grant reaches (#1260).
    let runners = [
        runner,
        db.runner(2, "named", &[TEAM]).await,
        db.runner(3, "everyone", &[]).await,
        db.runner(4, "everyone", &[]).await,
    ];
    let callers = [
        (format!("user:{ALICE}"), 0),
        (format!("member:{CAROL}:{TEAM}"), 1),
        (format!("user:{BOB}"), 2),
        (format!("party:{PARTY}:{}:Runner", wire(&runners[3])), 3),
    ];
    for (token, at) in &callers {
        let picked = pick(token.clone()).await;
        assert_eq!(picked["member"]["key"], json!(wire(&runners[*at])), "pick for {token}: {picked}");
    }
    // With every one out, each caller is told the soonest time of the
    // runners it sees.
    let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_millis() as i64;
    let back = |at: usize| now + 60_000 * (at as i64 + 10);
    for (at, key) in runners.iter().enumerate() {
        let out = input(json!({"reason": "quota", "until": back(at)}));
        sdk(&base_url, &format!("user:{ALICE}")).runner.pool.mark_out(*key, out, None).await.unwrap();
    }
    for (token, at) in &callers {
        let picked = pick(token.clone()).await;
        assert_eq!((&picked["member"], &picked["until"]), (&Value::Null, &json!(back(*at))), "pick for {token}, every runner out");
    }
}
`

// TestRustBehaviorOperationsKeepToTheCallerOnSQLite serves
// fixture-audience-behaviors-api's build_router on a local socket over a
// SQLite file holding fixture-audience-behaviors-db's tables and runs every
// case of behaviorReachCases through the generated Rust SDK (D116, D156,
// D181): row-level read/write reach checks, and Pool's pick among the
// runners the caller sees.
// It skips without cargo and in -short mode.
func TestRustBehaviorOperationsKeepToTheCallerOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust server's behavior operations under per-record access against SQLite in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust server's behavior operations under per-record access on SQLite")
	}
	paths := testpaths.Local(t)
	api, db, reg := audienceBehaviorsFixture.load(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	names := naming.Default()
	typesRoot := filepath.Join(root, "types", "rust")
	for _, service := range []struct {
		schema *ir.Schema
		deps   map[string]*ir.Schema
		sqlite bool
	}{{db, nil, true}, {api, map[string]*ir.Schema{audienceBehaviorsFixture.db: db}, false}} {
		crates := map[string]string{}
		for name := range service.deps {
			crates[name] = names.RustTypesCrate(name)
		}
		types, err := rustgen.Generate(service.schema, rustgen.Options{
			SchemaName:       service.schema.Name,
			Dependencies:     service.deps,
			DependencyCrates: crates,
			Registry:         reg,
			SQLite:           service.sqlite,
			Clock:            nestedArraysClock,
		})
		if err != nil {
			t.Fatalf("rustgen.Generate %s: %v", service.schema.Name, err)
		}
		if err := rustgen.WriteTypes(types, filepath.Join(typesRoot, service.schema.Name)); err != nil {
			t.Fatalf("rustgen.WriteTypes %s: %v", service.schema.Name, err)
		}
	}

	apiDir := filepath.Join(root, "api", audienceBehaviorsFixture.api)
	src := apiSource{upstream: audienceBehaviorsFixture.db, upstreamIR: db}
	output, err := generateFrom(api, src, Options{
		SchemaName: audienceBehaviorsFixture.api,
		TypesCrate: names.RustTypesCrate(audienceBehaviorsFixture.api),
		TypesDir:   filepath.Join(typesRoot, audienceBehaviorsFixture.api),
		OutputDir:  apiDir,
		Clock:      nestedArraysClock,
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	deps := behaviorDeps(behaviorLayout(t, db, reg))
	deps.Database = audienceBehaviorsFixture.db
	deps.SQLite = true
	deps.DatabaseTypesCrate = names.RustTypesCrate(audienceBehaviorsFixture.db)
	if deps.DatabaseTypesPath, err = naming.RelPath(apiDir, filepath.Join(typesRoot, audienceBehaviorsFixture.db)); err != nil {
		t.Fatal(err)
	}
	if deps.Behaviors.AdapterPath, err = naming.RelPath(apiDir, paths.RulesAdapterRust); err != nil {
		t.Fatal(err)
	}
	if deps.Behaviors.BehaviorsPath, err = naming.RelPath(apiDir, paths.RulesBehaviorsRust); err != nil {
		t.Fatal(err)
	}
	if err := output.SetDeps(deps); err != nil {
		t.Fatalf("set deps: %v", err)
	}
	if err := SetReplacePaths(output, paths, apiDir); err != nil {
		t.Fatalf("set replace paths: %v", err)
	}
	if err := WriteAPI(output, apiDir); err != nil {
		t.Fatalf("write api: %v", err)
	}

	apiOutput, err := apiOutputOf(api, src, Options{SchemaName: audienceBehaviorsFixture.api, Clock: nestedArraysClock})
	if err != nil {
		t.Fatal(err)
	}
	sdkDir := filepath.Join(root, "sdk", "rust", audienceBehaviorsFixture.api)
	sdkOutput, err := rustsdkgen.Generate(apiOutput, names.RustSDKCrate(audienceBehaviorsFixture.api), output.TypesCrate, nestedArraysClock)
	if err != nil {
		t.Fatalf("rustsdkgen.Generate: %v", err)
	}
	if err := rustsdkgen.WriteSDKWithTools(sdkOutput, apiOutput, sdkDir, output.TypesDir, nestedArraysClock); err != nil {
		t.Fatalf("write the Rust SDK: %v", err)
	}

	model, err := sqlmigrate.BuildModel(db, sqlgen.Options{SchemaName: audienceBehaviorsFixture.db}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("build SQLite model: %v", err)
	}
	create, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(apiDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "tests", "behaviors_sqlite.sql"), []byte(create), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(filepath.Join(apiDir, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	patch := testpaths.RustPatch(paths, names) +
		names.HTTPRuntimeRustCrate + ` = { path = "` + filepath.ToSlash(paths.HTTPRuntimeRust) + "\" }\n"
	sdkDependency := sdkOutput.CrateName + ` = { path = "../../sdk/rust/` + audienceBehaviorsFixture.api + "\" }\n"
	manifest = append(manifest, []byte(sdkDependency+`
[dev-dependencies]
tokio = { version = "1.52.2", features = ["test-util"] }
tempfile = "3.27.0"

`+patch)...)
	if err := os.WriteFile(filepath.Join(apiDir, "Cargo.toml"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	test := strings.NewReplacer(
		"API_CRATE", strings.ReplaceAll(output.CrateName, "-", "_"),
		"SDK_CRATE", strings.ReplaceAll(sdkOutput.CrateName, "-", "_"),
	).Replace(behaviorReachSQLiteRoundtripTest)
	if err := os.WriteFile(filepath.Join(apiDir, "tests", "behavior_reach_sqlite.rs"), []byte(test), 0o644); err != nil {
		t.Fatal(err)
	}
	crate := behaviorCrate{dir: apiDir, output: output}
	cargoInBehaviorCrate(t, cargo, crate, "clippy", "--quiet", "--all-targets", "--", "-D", "warnings")
	out := cargoInBehaviorCrate(t, cargo, crate, "test", "--quiet", "--test", "behavior_reach_sqlite", "--", "--nocapture")
	for _, name := range behaviorReachCases {
		if !strings.Contains(out, "case: "+name+"\n") {
			t.Errorf("the case %q did not run:\n%s", name, out)
		}
	}
}

const behaviorReachSQLiteRoundtripTest = `//! The behavior operations of fixture-audience-behaviors-api under per-record
//! access on SQLite end to end (D116, D156, D181).

use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use API_CRATE::runtime::orm::sqlite::{rusqlite, Database};
use API_CRATE::runtime::{bearer_token, ActingFor, ApiError, Authenticator, GrantReach, Principal, PrincipalKind};
use API_CRATE::{build_router, types, Handlers, Implementations};
use SDK_CRATE::{ClientConfig, FixtureAudienceBehaviorsApiSdk, SDKError};
use async_trait::async_trait;
use axum::http::request::Parts;
use serde::de::DeserializeOwned;
use serde_json::{json, Value};

const ALICE: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d90";
const BOB: &str = "6a1d4b63-9b6f-4d2c-8e2f-3a7a2c8d9e02";
const CAROL: &str = "7b2e5c74-ac70-4e3d-9f30-4b8b3d9eaf13";
const PARTY: &str = "8c3f6d85-bd81-4f4e-a041-5c9c4eafb024";
const AGENT: &str = "9d407e96-ce92-4a5f-b152-6dad5fb0c135";
const TEAM: &str = "ae518fa7-dfa3-4b60-8263-7ebe60c1d246";

struct Tokens;

#[async_trait]
impl Authenticator for Tokens {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let Some(token) = bearer_token(&request.headers) else {
            return Ok(None);
        };
        let parts: Vec<&str> = token.split(':').collect();
        let mut principal = Principal::new(parts[1], Vec::<String>::new());
        if parts[0] == "member" {
            principal.teams = Some(vec![parts[2].to_owned()]);
        }
        Ok(Some(match parts[0] {
            "party" => principal.of_kind(PrincipalKind::Party).with_grants(vec![GrantReach {
                id: "g1".to_owned(),
                target_type: parts.get(3).unwrap_or(&"Task").to_string(),
                target_id: parts[2].to_owned(),
                reaches: Default::default(),
            }]),
            "agent" => principal.of_kind(PrincipalKind::Agent).acting_for(ActingFor {
                kind: None,
                subject: parts[2].to_owned(),
            }),
            _ => principal,
        }))
    }
}

struct TestDb {
    _dir: tempfile::TempDir,
    db: Arc<Database>,
    next_id: std::sync::atomic::AtomicU32,
}

impl TestDb {
    fn open() -> Self {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("reach.db");
        {
            let conn = rusqlite::Connection::open(&path).unwrap();
            conn.execute_batch(include_str!("behaviors_sqlite.sql")).unwrap();
        }
        let db = Arc::new(Database::open(&path).unwrap());
        Self {
            _dir: dir,
            db,
            next_id: std::sync::atomic::AtomicU32::new(1),
        }
    }

    fn next_uuid(&self) -> (types::IdentityUUID, String) {
        let n = self.next_id.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
        let text = format!("00000000-0000-4000-8000-{n:012x}");
        (text.parse().unwrap(), text)
    }

    fn task(&self, audience: &str, agents: &str, named: &[&str]) -> (types::IdentityUUID, String) {
        let (id, text) = self.next_uuid();
        let named_json = serde_json::to_string(named).unwrap();
        let id_text = text.clone();
        self.db
            .write(|conn| {
                conn.execute(
                    "INSERT INTO task (id, title, owner, status, status_entered_at, audience, audience_named, agent_access) VALUES (?1, 't', ?2, 'open', '2026-01-01T00:00:00.000Z', ?3, ?4, ?5)",
                    [id_text.as_str(), ALICE, audience, named_json.as_str(), agents],
                )
                .unwrap();
                Ok::<_, API_CRATE::runtime::orm::Error>(())
            })
            .unwrap();
        (id, text)
    }

    fn runner(&self, rank: i64, audience: &str, named: &[&str]) -> types::IdentityUUID {
        let (id, text) = self.next_uuid();
        let named = serde_json::to_string(named).unwrap();
        self.db
            .write(|conn| {
                conn.execute(
                    "INSERT INTO runner (id, owner, rank, audience, audience_named) VALUES (?1, ?2, CAST(?3 AS INTEGER), ?4, ?5)",
                    [text.as_str(), ALICE, rank.to_string().as_str(), audience, named.as_str()],
                )
                .unwrap();
                Ok::<_, API_CRATE::runtime::orm::Error>(())
            })
            .unwrap();
        id
    }

    fn state(&self, id: &str) -> (String, i64) {
        self.db
            .read(|conn| {
                let row: (String, i64) = conn
                    .query_row(
                        "SELECT t.status, (SELECT count(*) FROM task_comments_messages m WHERE m.task_id = t.id) FROM task t WHERE t.id = ?1",
                        [id],
                        |r| Ok((r.get(0)?, r.get(1)?)),
                    )
                    .unwrap();
                Ok::<_, API_CRATE::runtime::orm::Error>(row)
            })
            .unwrap()
    }
}

async fn serve(db: Arc<Database>) -> String {
    let implementations = Implementations::new(Handlers { authenticator: Arc::new(Tokens) }, db);
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    tokio::spawn(async move { axum::serve(listener, build_router(implementations)).await.unwrap() });
    base_url
}

fn sdk(base_url: &str, token: &str) -> FixtureAudienceBehaviorsApiSdk {
    FixtureAudienceBehaviorsApiSdk::new(ClientConfig::with_base_url(base_url.to_string(), Some(token.to_string()), None)).unwrap()
}

fn input<T: DeserializeOwned>(value: Value) -> T {
    serde_json::from_value(value).unwrap()
}

fn wire(id: &types::IdentityUUID) -> String {
    serde_json::to_value(id).unwrap().as_str().unwrap().to_string()
}

fn refusal(err: SDKError) -> (u16, String, String) {
    match err {
        SDKError::Api { status_code, message, code, .. } => (status_code, code.unwrap_or_default(), message),
        other => panic!("not a refusal of the API: {other}"),
    }
}

async fn refused(sdk: &FixtureAudienceBehaviorsApiSdk, task: types::IdentityUUID) {
    let gone = (404, "not_found".to_owned(), format!("Task {} does not exist", wire(&task)));
    let err = sdk.task.status.transition(task, input(json!({"to": "done"})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "transition");
    let err = sdk.task.comments.post(task, input(json!({"body": "Can I see this?"})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "post");
    let err = sdk.task.comments.edit(task, input(json!({"message": 1, "body": "Mine now"})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "edit");
    let err = sdk.task.comments.delete_message(task, input(json!({"message": 1})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "delete a message");
    let err = sdk.task.comments.list_messages(task, input(json!({})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "list the messages");
}

async fn answers(sdk: &FixtureAudienceBehaviorsApiSdk, task: types::IdentityUUID) {
    let moved = sdk.task.status.transition(task, input(json!({"to": "done"})), None).await.unwrap();
    assert_eq!(serde_json::to_value(&moved).unwrap(), json!({"from": "open", "to": "done"}));
    let posted = sdk.task.comments.post(task, input(json!({"body": "Done on Tuesday."})), None).await.unwrap();
    let message = serde_json::to_value(&posted).unwrap()["id"].clone();
    sdk.task.comments.edit(task, input(json!({"message": message, "body": "Done on Wednesday."})), None).await.unwrap();
    let page = serde_json::to_value(sdk.task.comments.list_messages(task, input(json!({})), None).await.unwrap()).unwrap();
    let items = page["items"].as_array().unwrap();
    assert_eq!(items.len(), 1, "{page}");
    assert_eq!((&items[0]["id"], &items[0]["body"]), (&message, &json!("Done on Wednesday.")));
    sdk.task.comments.delete_message(task, input(json!({"message": message})), None).await.unwrap();
}

#[tokio::test]
async fn behavior_operations_keep_to_the_callers_reach_on_sqlite() {
    let db = TestDb::open();
    let base_url = serve(Arc::clone(&db.db)).await;

    println!("case: a private row's and a named row's behaviors are not found for a user outside their audience, and write nothing");
    let (mine, mine_text) = db.task("private", "followRole", &[]);
    let (bobs, bobs_text) = db.task("named", "followRole", &[BOB]);
    let carol = sdk(&base_url, &format!("user:{CAROL}"));
    for (task, text) in [(mine, &mine_text), (bobs, &bobs_text)] {
        refused(&carol, task).await;
        assert_eq!(db.state(text), ("open".to_owned(), 0), "a refused call wrote");
    }

    println!("case: a private row's behaviors answer its owner");
    answers(&sdk(&base_url, &format!("user:{ALICE}")), mine).await;
    assert_eq!(db.state(&mine_text).0, "done");

    println!("case: a named row's behaviors answer the principals it names");
    answers(&sdk(&base_url, &format!("user:{BOB}")), bobs).await;
    assert_eq!(db.state(&bobs_text).0, "done");

    println!("case: a party whose grant reaches the row runs its behaviors, and one whose grant reaches another row finds it not there");
    let (reached, _) = db.task("everyone", "followRole", &[]);
    let (other, other_text) = db.task("everyone", "followRole", &[]);
    let party = sdk(&base_url, &format!("party:{PARTY}:{}", wire(&reached)));
    answers(&party, reached).await;
    refused(&party, other).await;
    assert_eq!(db.state(&other_text), ("open".to_owned(), 0), "a refused call wrote");

    println!("case: an agent run reads a read-only row's conversation, and its moves and posts are not found");
    let (watered, watered_text) = db.task("everyone", "readOnly", &[]);
    sdk(&base_url, &format!("user:{ALICE}")).task.comments.post(watered, input(json!({"body": "First."})), None).await.unwrap();
    let agent = sdk(&base_url, &format!("agent:{AGENT}:{ALICE}"));
    let page = serde_json::to_value(agent.task.comments.list_messages(watered, input(json!({})), None).await.unwrap()).unwrap();
    assert_eq!(page["items"].as_array().map(Vec::len), Some(1), "{page}");
    let gone = (404, "not_found".to_owned(), format!("Task {} does not exist", wire(&watered)));
    let err = agent.task.status.transition(watered, input(json!({"to": "done"})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "transition");
    let err = agent.task.comments.post(watered, input(json!({"body": "On it."})), None).await.unwrap_err();
    assert_eq!(refusal(err), gone, "post");
    assert_eq!(db.state(&watered_text), ("open".to_owned(), 1), "a refused call wrote");

    println!("case: pick answers a user no runner it does not see");
    let runner = db.runner(1, "private", &[]);
    let pick = |token: String| {
        let base_url = base_url.clone();
        async move { serde_json::to_value(sdk(&base_url, &token).runner.pool.pick(input(json!({})), None).await.unwrap()).unwrap() }
    };
    assert_eq!(pick(format!("user:{CAROL}")).await["member"], Value::Null, "pick for a user outside the runner's audience");
    assert_eq!(pick(format!("user:{ALICE}")).await["member"]["key"], json!(wire(&runner)), "pick for the runner's owner");

    println!("case: pick chooses among the runners its caller sees");
    // Beside the private runner of rank 1: one a team is named on, then one
    // everyone sees, then another, which a party's grant reaches (#1260).
    let runners = [
        runner,
        db.runner(2, "named", &[TEAM]),
        db.runner(3, "everyone", &[]),
        db.runner(4, "everyone", &[]),
    ];
    let callers = [
        (format!("user:{ALICE}"), 0),
        (format!("member:{CAROL}:{TEAM}"), 1),
        (format!("user:{BOB}"), 2),
        (format!("party:{PARTY}:{}:Runner", wire(&runners[3])), 3),
    ];
    for (token, at) in &callers {
        let picked = pick(token.clone()).await;
        assert_eq!(picked["member"]["key"], json!(wire(&runners[*at])), "pick for {token}: {picked}");
    }
    // With every one out, each caller is told the soonest time of the
    // runners it sees.
    let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_millis() as i64;
    let back = |at: usize| now + 60_000 * (at as i64 + 10);
    for (at, key) in runners.iter().enumerate() {
        let out = input(json!({"reason": "quota", "until": back(at)}));
        sdk(&base_url, &format!("user:{ALICE}")).runner.pool.mark_out(*key, out, None).await.unwrap();
    }
    for (token, at) in &callers {
        let picked = pick(token.clone()).await;
        assert_eq!((&picked["member"], &picked["until"]), (&Value::Null, &json!(back(*at))), "pick for {token}, every runner out");
    }
}
`
