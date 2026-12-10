//! The generated Rust server of fixture-workflow-named-api (#817, D116): its
//! router, with no socket under it, serving the routes of an Issue whose
//! status is a Workflow bound to its team's named states, each a TeamState
//! in one category, from the Rust repositories of
//! fixture-workflow-named-db, whose Issue is written through the behaviors'
//! core (D103). createIssue hands the named state its body names to the
//! core as it is, and the server answers the core's refusals. The cases are
//! the ones the TypeScript repositories are held to (tsgen's
//! workflow-named.test.ts) for a create and a transition that names a
//! state, on a SQLite file with the crate's `sqlite` feature and on
//! Postgres without it. Each prints its name as `case: <name>` and what it
//! found as `answer: <words>`, which TestWorkflowNamedRustServer holds
//! equal on the two.

use std::sync::Arc;

use api::database_types::orm::{Error, FindOptions, Values};
use api::runtime::{ApiError, Authenticator, Principal};
use api::{build_router, Handlers, Implementations};
use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Method, Request, StatusCode};
use http_body_util::BodyExt;
use serde_json::{json, Value};
use tower::ServiceExt;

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
            Principal::new(subject, held.split(',').filter(|permission| !permission.is_empty()))
        }))
    }
}

/// An authenticator whose permission rule is the project's own (D103): a
/// holder of root holds every permission, and any other permission holds
/// itself alone, so issues does not cover issues.start, as the dotted rule
/// would have it. Its callers are Bearer's.
struct RootWins;

#[async_trait]
impl Authenticator for RootWins {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        Bearer.authenticate(request).await
    }

    fn permits(&self, held: &[String], required: &[String]) -> bool {
        held.iter().any(|permission| permission == "root") || required.iter().any(|permission| held.contains(permission))
    }

    fn has_own_matcher(&self) -> bool {
        true
    }
}

/// sam holds no permission; kim holds issues.start, the one a move from
/// todo to in_progress needs.
const SAM: &str = "sam";
const KIM: &str = "kim:issues.start";

fn titled_filter(title: &str) -> Values {
    match json!({"title": {"eq": title}}) {
        Value::Object(filter) => filter,
        _ => unreachable!(),
    }
}

/// The issues `filter` finds, as their table holds them.
fn found(rows: Result<api::database_types::orm::Found<Values>, Error>) -> Vec<Value> {
    rows.expect("read the issues")
        .rows
        .into_iter()
        .map(Value::Object)
        .collect()
}

/// The database on a SQLite file of the test's own, holding the build's
/// SQLite DDL.
#[cfg(feature = "sqlite")]
mod store {
    use super::*;
    use api::database_types::orm::sqlite::Repositories;
    use api::runtime::orm::sqlite::{rusqlite, Database};

    pub type Db = Arc<Database>;

    pub async fn open(name: &str) -> Db {
        let dir = std::env::temp_dir().join(format!("workflow-named-sqlite-{name}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).expect("create the directory");
        let path = dir.join("issues.sqlite");
        rusqlite::Connection::open(&path)
            .and_then(|connection| connection.execute_batch(include_str!("../create.sql")))
            .expect("create the tables");
        Arc::new(Database::open(&path).expect("open the file"))
    }

    pub async fn close(db: Db) {
        let dir = db.path().parent().map(std::path::Path::to_path_buf);
        drop(db);
        if let Some(dir) = dir {
            let _ = std::fs::remove_dir_all(dir);
        }
    }

    pub async fn titled(db: &Db, title: &str) -> Vec<Value> {
        let filter = titled_filter(title);
        db.read_async(move |connection| {
            let orm = Repositories::new(connection)?;
            Ok::<_, Error>(found(orm.issue()?.untyped().find_many(Some(&filter), &FindOptions::default())))
        })
        .await
        .expect("read the issues")
    }
}

/// The database in a schema of the test's own on the Postgres
/// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL names, holding the build's
/// Postgres DDL.
#[cfg(not(feature = "sqlite"))]
mod store {
    use super::*;
    use api::database_types::orm::postgres::Repositories;
    use api::runtime::postgres::{self, Pool};
    use api::runtime::stackconfig::Database;

    pub struct Db {
        pub pool: Pool,
        admin: Pool,
        schema: String,
    }

    pub async fn open(name: &str) -> Db {
        let url = std::env::var("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL").expect("the database's URL");
        let schema = format!("workflow_named_rust_{name}_{}", std::process::id());
        let admin = postgres::connect(&Database::Url(url.clone())).expect("the admin pool");
        let client = admin.get().await.expect("connect");
        client
            .batch_execute(&format!("CREATE SCHEMA {schema}"))
            .await
            .expect("create the schema");
        let separator = if url.contains('?') { '&' } else { '?' };
        let scoped = format!("{url}{separator}options=-c%20search_path%3D{schema}%2Cpublic");
        let pool = postgres::connect(&Database::Url(scoped)).expect("the pool");
        pool.get()
            .await
            .expect("connect")
            .batch_execute(include_str!("../create.sql"))
            .await
            .expect("create the tables");
        Db { pool, admin, schema }
    }

    pub async fn close(db: Db) {
        let client = db.admin.get().await.expect("connect");
        drop(db.pool);
        client
            .batch_execute(&format!("DROP SCHEMA {} CASCADE", db.schema))
            .await
            .expect("drop the schema");
    }

    pub async fn titled(db: &Db, title: &str) -> Vec<Value> {
        let client = db.pool.get().await.expect("connect");
        let orm = Repositories::new(&client).expect("the repositories");
        let issues = orm.issue().expect("the issues");
        found(
            issues
                .untyped()
                .find_many(Some(&titled_filter(title)), &FindOptions::default())
                .await,
        )
    }
}

struct Reply {
    status: StatusCode,
    body: Value,
}

/// Calls the router as the caller `token` names.
async fn call(router: &Router, method: Method, path: &str, body: Option<Value>, token: &str) -> Reply {
    let mut request = Request::builder()
        .method(method)
        .uri(format!("/api{path}"))
        .header(http::header::AUTHORIZATION, format!("Bearer {token}"));
    let body = match body {
        Some(body) => {
            request = request.header(http::header::CONTENT_TYPE, "application/json");
            Body::from(body.to_string())
        }
        None => Body::empty(),
    };
    let response = router
        .clone()
        .oneshot(request.body(body).expect("a request"))
        .await
        .expect("the router answers");
    let status = response.status();
    let bytes = response.into_body().collect().await.expect("a body").to_bytes();
    let body = if bytes.is_empty() {
        Value::Null
    } else {
        serde_json::from_slice(&bytes).expect("a JSON body")
    };
    Reply { status, body }
}

/// The key a create answered, in its wire form.
async fn created(router: &Router, path: &str, body: Value) -> String {
    let answer = call(router, Method::POST, path, Some(body), SAM).await;
    assert_eq!(answer.status, StatusCode::OK, "{}", answer.body);
    answer.body["data"]["id"].as_str().expect("the row's key").to_owned()
}

/// The teams' and the named states' keys, by name.
struct Keys(Vec<(String, String)>);

impl Keys {
    fn of(&self, name: &str) -> &str {
        let (_, key) = self.0.iter().find(|(known, _)| known == name).expect("a known name");
        key
    }

    /// `value` with each key the world holds replaced by its name, so the
    /// answers on SQLite and Postgres compare equal.
    fn label(&self, value: &Value) -> String {
        let mut text = value.to_string();
        for (name, key) in &self.0 {
            text = text.replace(key.as_str(), name);
        }
        text
    }

    /// `value` with each key replaced by its name, as a value, which
    /// compares whatever order its members are in.
    fn labeled(&self, value: &Value) -> Value {
        serde_json::from_str(&self.label(value)).expect("a JSON value")
    }
}

/// An issue as the API answers it or as its table holds it: its status and
/// its named state.
fn shown(keys: &Keys, data: &Value) -> String {
    keys.label(&json!([data["status"], data["stateId"]]))
}

/// What a refused call answered: its HTTP status, its code, and the
/// veto's code and details.
fn refusal(keys: &Keys, answer: &Reply) -> String {
    keys.label(&json!([
        answer.status.as_u16(),
        answer.body["code"],
        answer.body["details"]["vetoCode"],
        answer.body["details"]["vetoDetails"],
    ]))
}

#[tokio::test(flavor = "multi_thread")]
async fn a_server_answers_a_workflows_named_states() {
    let db = Arc::new(store::open("states").await);
    let handlers = Handlers {
        authenticator: Arc::new(Bearer),
    };
    #[cfg(feature = "sqlite")]
    let router = build_router(Implementations::new(handlers, Arc::clone(&*db)));
    #[cfg(not(feature = "sqlite"))]
    let router = build_router(Implementations::new(handlers, db.pool.clone()));

    // Two teams and their named states, each through its create route.
    let mut keys = Keys(Vec::new());
    for name in ["core", "ops"] {
        let key = created(&router, "/teams", json!({"name": name})).await;
        keys.0.push((name.to_owned(), key));
    }
    for (name, team, category, position) in [
        ("triage", "core", "backlog", 1),
        ("todoLater", "core", "todo", 2),
        ("todoFirst", "core", "todo", 1),
        ("doing", "core", "in_progress", 1),
        ("review", "core", "in_progress", 2),
        ("opsTriage", "ops", "backlog", 1),
    ] {
        let path = format!("/teams/{}/states", keys.of(team));
        let key = created(&router, &path, json!({"name": name, "category": category, "position": position})).await;
        keys.0.push((name.to_owned(), key));
    }
    let issues = format!("/teams/{}/issues", keys.of("core"));

    println!("case: a create that names no state starts in the initial state with no named state");
    let answer = call(&router, Method::POST, &issues, Some(json!({"title": "Plain"})), SAM).await;
    assert_eq!(answer.status, StatusCode::OK, "{}", answer.body);
    let data = &answer.body["data"];
    assert_eq!(data["title"], "Plain");
    assert_eq!(data["teamId"], keys.of("core"));
    assert_eq!(data["status"], "backlog");
    assert!(data["stateId"].is_null(), "{data}");
    let id = data["id"].as_str().expect("the issue's key");
    let read = call(&router, Method::GET, &format!("/issues/{id}"), None, SAM).await;
    assert_eq!(read.status, StatusCode::OK, "{}", read.body);
    assert_eq!(read.body["data"]["status"], "backlog");
    assert!(read.body["data"]["stateId"].is_null(), "{}", read.body);
    // A create and nothing more: the first version of its row.
    let plain = store::titled(&db, "Plain").await;
    assert_eq!(plain.len(), 1);
    assert_eq!(plain[0]["status"], "backlog");
    assert!(plain[0]["stateId"].is_null(), "{}", plain[0]);
    assert_eq!(plain[0]["_version"], 1);
    println!(
        "answer: plain {} {} {}",
        shown(&keys, data),
        shown(&keys, &read.body["data"]),
        shown(&keys, &plain[0])
    );

    println!("case: a create that names a named state of the initial category starts in it");
    let body = json!({"title": "Sort it", "stateId": keys.of("triage")});
    let answer = call(&router, Method::POST, &issues, Some(body), SAM).await;
    assert_eq!(answer.status, StatusCode::OK, "{}", answer.body);
    let data = &answer.body["data"];
    assert_eq!(data["status"], "backlog");
    assert_eq!(data["stateId"], keys.of("triage"));
    let id = data["id"].as_str().expect("the issue's key");
    let read = call(&router, Method::GET, &format!("/issues/{id}"), None, SAM).await;
    assert_eq!(read.status, StatusCode::OK, "{}", read.body);
    assert_eq!(read.body["data"]["status"], "backlog");
    assert_eq!(read.body["data"]["stateId"], keys.of("triage"));
    // The create set the relation itself: no transition followed it.
    let sorted = store::titled(&db, "Sort it").await;
    assert_eq!(sorted.len(), 1);
    assert_eq!(sorted[0]["status"], "backlog");
    assert_eq!(sorted[0]["stateId"], keys.of("triage"));
    assert_eq!(sorted[0]["_version"], 1);
    println!(
        "answer: initial {} {} {}",
        shown(&keys, data),
        shown(&keys, &read.body["data"]),
        shown(&keys, &sorted[0])
    );

    println!("case: a create that names another team's named state is refused as named_state_foreign");
    // opsTriage is of backlog, the initial state's category, so its team
    // alone refuses it.
    let body = json!({"title": "Borrow it", "stateId": keys.of("opsTriage")});
    let answer = call(&router, Method::POST, &issues, Some(body), SAM).await;
    assert_eq!(answer.status, StatusCode::CONFLICT, "{}", answer.body);
    assert_eq!(answer.body["status"], 409);
    assert_eq!(answer.body["code"], "vetoed");
    assert_eq!(answer.body["details"]["vetoCode"], "named_state_foreign");
    assert_eq!(
        keys.labeled(&answer.body["details"]["vetoDetails"]),
        json!({"state": "opsTriage", "team": "core"}),
        "{}",
        answer.body
    );
    let detail = keys.label(&answer.body["detail"]);
    assert!(
        detail.contains("TeamState opsTriage is a named state of team ops, not of Issue"),
        "{}",
        answer.body
    );
    assert!(store::titled(&db, "Borrow it").await.is_empty());
    println!("answer: foreign {}", refusal(&keys, &answer));

    println!("case: a create that names a named state of another category is refused as named_state_not_initial");
    // Another category is refused whether a transition from the initial
    // state leads to it (todo) or none does (in_progress), and whatever
    // the caller holds.
    for (name, category) in [("todoLater", "todo"), ("review", "in_progress")] {
        let body = json!({"title": "Rush it", "stateId": keys.of(name)});
        let answer = call(&router, Method::POST, &issues, Some(body), KIM).await;
        assert_eq!(answer.status, StatusCode::CONFLICT, "{}", answer.body);
        assert_eq!(answer.body["status"], 409);
        assert_eq!(answer.body["code"], "vetoed");
        assert_eq!(answer.body["details"]["vetoCode"], "named_state_not_initial");
        assert_eq!(
            keys.labeled(&answer.body["details"]["vetoDetails"]),
            json!({"state": name, "category": category, "initial": "backlog"}),
            "{}",
            answer.body
        );
        let detail = keys.label(&answer.body["detail"]);
        assert!(
            detail.contains(&format!("TeamState {name} is a named state of {category}, and Issue"))
                && detail.contains("status starts in backlog: create it in a named state of backlog, then make the transition"),
            "{}",
            answer.body
        );
        println!("answer: not_initial {}", refusal(&keys, &answer));
    }
    assert!(store::titled(&db, "Rush it").await.is_empty());

    println!("case: a transition that names a state moves the status to its category and sets the relation");
    let answer = call(&router, Method::POST, &issues, Some(json!({"title": "Fix it"})), SAM).await;
    assert_eq!(answer.status, StatusCode::OK, "{}", answer.body);
    let id = answer.body["data"]["id"].as_str().expect("the issue's key").to_owned();
    let transition = format!("/issue/{id}/status/transition");
    let moved = call(&router, Method::POST, &transition, Some(json!({"state": keys.of("todoLater")})), SAM).await;
    assert_eq!(moved.status, StatusCode::OK, "{}", moved.body);
    assert_eq!(moved.body["data"]["from"], "backlog");
    assert_eq!(moved.body["data"]["to"], "todo");
    assert_eq!(moved.body["data"]["state"], keys.of("todoLater"));
    let read = call(&router, Method::GET, &format!("/issues/{id}"), None, SAM).await;
    assert_eq!(read.status, StatusCode::OK, "{}", read.body);
    assert_eq!(read.body["data"]["status"], "todo");
    assert_eq!(read.body["data"]["stateId"], keys.of("todoLater"));
    // The move meets the transition's permission: todo to in_progress
    // needs issues.start, which sam does not hold and kim does.
    let start = json!({"state": keys.of("doing")});
    let forbidden = call(&router, Method::POST, &transition, Some(start.clone()), SAM).await;
    assert_eq!(forbidden.status, StatusCode::FORBIDDEN, "{}", forbidden.body);
    assert_eq!(forbidden.body["code"], "forbidden");
    let started = call(&router, Method::POST, &transition, Some(start), KIM).await;
    assert_eq!(started.status, StatusCode::OK, "{}", started.body);
    assert_eq!(started.body["data"]["from"], "todo");
    assert_eq!(started.body["data"]["to"], "in_progress");
    assert_eq!(started.body["data"]["state"], keys.of("doing"));
    let fixed = store::titled(&db, "Fix it").await;
    assert_eq!(fixed.len(), 1);
    assert_eq!(fixed[0]["status"], "in_progress");
    assert_eq!(fixed[0]["stateId"], keys.of("doing"));
    println!(
        "answer: transition {} {} {} {} {}",
        keys.label(&moved.body["data"]),
        shown(&keys, &read.body["data"]),
        keys.label(&json!([forbidden.status.as_u16(), forbidden.body["code"]])),
        keys.label(&started.body["data"]),
        shown(&keys, &fixed[0])
    );

    drop(router);
    if let Ok(db) = Arc::try_unwrap(db) {
        store::close(db).await;
    }
}

/// Under an authenticator whose permission rule is the project's own, the
/// behaviors' core holds a caller to the permissions the API names that the
/// rule grants it, by name (D103): root moves an issue to in_progress,
/// which needs issues.start, and issues, which covers issues.start by the
/// core's dotted rule, does not.
#[tokio::test(flavor = "multi_thread")]
async fn the_core_holds_a_caller_to_the_authenticators_own_rule() {
    let db = Arc::new(store::open("matcher").await);
    let handlers = Handlers {
        authenticator: Arc::new(RootWins),
    };
    #[cfg(feature = "sqlite")]
    let router = build_router(Implementations::new(handlers, Arc::clone(&*db)));
    #[cfg(not(feature = "sqlite"))]
    let router = build_router(Implementations::new(handlers, db.pool.clone()));

    let team = created(&router, "/teams", json!({"name": "core"})).await;
    let states = format!("/teams/{team}/states");
    let todo = created(&router, &states, json!({"name": "todo", "category": "todo", "position": 1})).await;
    let doing = created(&router, &states, json!({"name": "doing", "category": "in_progress", "position": 1})).await;
    let id = created(&router, &format!("/teams/{team}/issues"), json!({"title": "Match it"})).await;
    let transition = format!("/issue/{id}/status/transition");
    let moved = call(&router, Method::POST, &transition, Some(json!({"state": todo})), SAM).await;
    assert_eq!(moved.status, StatusCode::OK, "{}", moved.body);

    let start = json!({"state": doing});
    let dotted = call(&router, Method::POST, &transition, Some(start.clone()), "lee:issues").await;
    assert_eq!(dotted.status, StatusCode::FORBIDDEN, "{}", dotted.body);
    assert_eq!(dotted.body["code"], "forbidden");
    let root = call(&router, Method::POST, &transition, Some(start), "ray:root").await;
    assert_eq!(root.status, StatusCode::OK, "{}", root.body);
    assert_eq!(root.body["data"]["to"], "in_progress");

    drop(router);
    if let Ok(db) = Arc::try_unwrap(db) {
        store::close(db).await;
    }
}
