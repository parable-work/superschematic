//! The generated Rust server of fixture-graph-api over a SQLite file
//! (D138): its router, with no socket under it, serving all 16 version
//! graph operations through the SQLite fixed-layout adapter and the MCP
//! endpoint over `POST /api/mcp`.

use std::sync::Arc;

use api::database_types::orm::sqlite::Repositories;
use api::database_types::orm::RecipeCreate;
use api::runtime::orm::sqlite::Database;
use api::runtime::{ApiError, Authenticator, Principal, RequestContext};
use api::{build_router, Handlers, Implementations, RecipeGetRecipeArgs, RecipeImplementation};
use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Method, Request, StatusCode};
use http_body_util::BodyExt;
use serde_json::{json, Value};
use tower::ServiceExt;

const ANN_UUID: &str = "11111111-1111-4111-8111-111111111111";
const LEE_UUID: &str = "55555555-5555-4555-8555-555555555555";
const NOWHERE_UUID: &str = "99999999-9999-4999-8999-999999999999";

const ANN: &str = "11111111-1111-4111-8111-111111111111:recipes.write";
const BOB: &str = "22222222-2222-4222-8222-222222222222:recipes.write";
const ADA: &str = "33333333-3333-4333-8333-333333333333:recipes.write,recipes.admin";
const PAT: &str = "44444444-4444-4444-8444-444444444444:recipes.write,recipes.release";
const LEE: &str = LEE_UUID;
const SAM: &str = "sam@kitchen:recipes.write";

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

struct Recipes;

#[async_trait]
impl RecipeImplementation for Recipes {
    async fn get_recipe(
        &self,
        _ctx: RequestContext,
        _args: RecipeGetRecipeArgs,
    ) -> Result<api::types::Recipe, ApiError> {
        Err(ApiError::not_implemented("the scenario reads no recipe"))
    }
}

fn open_db() -> (Arc<Database>, std::path::PathBuf) {
    let nanos = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .expect("clock")
        .as_nanos();
    let path = std::env::temp_dir().join(format!(
        "superschematic_graph_ops_sqlite_{}_{}.db",
        std::process::id(),
        nanos
    ));
    let conn = api::runtime::orm::sqlite::rusqlite::Connection::open(&path).expect("open sqlite");
    conn.execute_batch(include_str!("../create.sql"))
        .expect("apply create.sql");
    drop(conn);
    let db = Arc::new(Database::open(&path).expect("open Database"));
    (db, path)
}

fn new_recipe(db: &Arc<Database>, title: &str) -> String {
    let input = RecipeCreate {
        id: None,
        title: title.to_owned(),
    };
    let created = db
        .write(|conn| {
            Repositories::new(conn)?
                .acting(Some(ANN_UUID.to_owned()))
                .recipe()?
                .create_one(&input)
        })
        .expect("create recipe");
    serde_json::to_value(created.id)
        .expect("id json")
        .as_str()
        .expect("id str")
        .to_owned()
}

fn ref_version(db: &Arc<Database>, ref_id: &str) -> i64 {
    let id = ref_id.to_owned();
    db.read(|conn| -> Result<i64, api::runtime::orm::Error> {
        conn.query_row(
            "SELECT _version FROM graph_ref WHERE graph = 'recipe' AND id = ?1",
            [id],
            |row| row.get::<_, i64>(0),
        )
        .map_err(|e| api::runtime::orm::Error::Database(e.to_string()))
    })
    .expect("read ref version")
}

fn primary_of(db: &Arc<Database>, root_id: &str) -> (String, String) {
    let root = root_id.to_owned();
    db.read(|conn| -> Result<(String, String), api::runtime::orm::Error> {
        conn.query_row(
            "SELECT id, name FROM graph_ref WHERE graph = 'recipe' AND root_id = ?1 AND parent_ref_id IS NULL AND deleted_at IS NULL",
            [root],
            |row| Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?)),
        )
        .map_err(|e| api::runtime::orm::Error::Database(e.to_string()))
    })
    .expect("read primary ref")
}

async fn send(
    router: &Router,
    method: Method,
    path: &str,
    token: &str,
    body: Option<Value>,
) -> (StatusCode, Value) {
    let mut builder = Request::builder().method(method).uri(format!("/api{path}"));
    if !token.is_empty() {
        builder = builder.header(http::header::AUTHORIZATION, format!("Bearer {token}"));
    }
    let req = match body {
        Some(value) => builder
            .header(http::header::CONTENT_TYPE, "application/json")
            .body(Body::from(serde_json::to_vec(&value).expect("encode body")))
            .expect("request"),
        None => builder.body(Body::empty()).expect("request"),
    };
    let resp = router.clone().oneshot(req).await.expect("oneshot");
    let status = resp.status();
    let bytes = resp.into_body().collect().await.expect("body").to_bytes();
    let json = if bytes.is_empty() {
        Value::Null
    } else {
        serde_json::from_slice(&bytes).unwrap_or_else(|e| {
            panic!(
                "invalid json ({status}): {e}: {}",
                String::from_utf8_lossy(&bytes)
            )
        })
    };
    (status, json)
}

async fn mcp(router: &Router, token: &str, method: &str, params: Option<Value>) -> Value {
    let mut payload = json!({ "jsonrpc": "2.0", "id": 1, "method": method });
    if let Some(p) = params {
        payload["params"] = p;
    }
    let req = Request::builder()
        .method(Method::POST)
        .uri("/api/mcp")
        .header(http::header::AUTHORIZATION, format!("Bearer {token}"))
        .header(http::header::CONTENT_TYPE, "application/json")
        .header(http::header::ACCEPT, "application/json, text/event-stream")
        .body(Body::from(serde_json::to_vec(&payload).expect("encode")))
        .expect("mcp request");
    let resp = router.clone().oneshot(req).await.expect("mcp oneshot");
    assert_eq!(resp.status(), StatusCode::OK, "mcp {method} status");
    let text = String::from_utf8(
        resp.into_body()
            .collect()
            .await
            .expect("mcp body")
            .to_bytes()
            .to_vec(),
    )
    .expect("utf8");
    let frame = text
        .strip_prefix("event: message\ndata: ")
        .unwrap_or_else(|| panic!("expected SSE frame, got {text:?}"))
        .trim_end();
    serde_json::from_str(frame).expect("mcp json")
}

fn headings(tree: &Value) -> Vec<String> {
    tree["part"]
        .as_array()
        .expect("parts")
        .iter()
        .map(|p| p["heading"].as_str().expect("heading").to_owned())
        .collect()
}

#[tokio::test]
async fn graph_operations_and_mcp_run_on_sqlite() {
    let (db, path) = open_db();
    let handlers = Handlers {
        recipe: Arc::new(Recipes),
        authenticator: Arc::new(Bearer),
    };
    let router = build_router(Implementations::new(handlers, Arc::clone(&db)));

    let recipe = new_recipe(&db, "Soup");

    // 1. Branch auto-creates primary line and creates a change set.
    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs"),
        ANN,
        Some(json!({ "name": "draft" })),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "branch: {body}");
    let created = &body["data"];
    assert_eq!(created["name"], "draft");
    assert_eq!(created["root"], recipe);
    let (main, main_name) = primary_of(&db, &recipe);
    assert_eq!(main_name, "main");
    assert_eq!(created["parent"], main);
    let draft_id = created["id"].as_str().expect("draft id").to_owned();
    let mut draft_version = created["version"].as_i64().expect("draft version");

    // Duplicate ref name conflicts.
    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs"),
        ANN,
        Some(json!({ "name": "draft" })),
    )
    .await;
    assert_eq!(status, StatusCode::CONFLICT, "duplicate name: {body}");
    assert_eq!(body["code"], "name_taken");

    // 2. Save writes rows with order keys and compose reads them back.
    let (status, body) = send(
        &router,
        Method::PUT,
        &format!("/recipes/{recipe}/refs/{draft_id}/edits"),
        ANN,
        Some(json!({
            "version": draft_version,
            "edits": {
                "part": {
                    "upsert": [
                        { "rank": "a0", "heading": "Intro" },
                        { "rank": "a1", "heading": "Method" },
                        { "rank": "a2", "heading": "Notes" }
                    ]
                },
                "step": {
                    "upsert": [
                        { "position": 1, "instruction": "Boil the stock", "timings": { "boil": 10 } }
                    ]
                }
            }
        })),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "save: {body}");
    draft_version = body["data"]["ref"]["version"].as_i64().expect("version");
    let parts: Vec<String> = body["data"]["saved"]["part"]
        .as_array()
        .expect("saved parts")
        .iter()
        .map(|p| p["entityKey"].as_str().expect("entityKey").to_owned())
        .collect();
    assert_eq!(parts.len(), 3);

    let (status, body) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/refs/{draft_id}/tree"),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK, "compose: {body}");
    assert_eq!(headings(&body["data"]), vec!["Intro", "Method", "Notes"]);

    // 3. Arrange reorders parts.
    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{draft_id}/arrange"),
        ANN,
        Some(json!({ "version": draft_version, "kind": "part", "keys": [&parts[2], &parts[0], &parts[1]] })),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "arrange: {body}");
    draft_version = body["data"]["ref"]["version"].as_i64().expect("version");

    let (status, body) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/refs/{draft_id}/tree"),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(headings(&body["data"]), vec!["Notes", "Intro", "Method"]);

    // 4. Commit and stale version conflict.
    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{draft_id}/commit"),
        ANN,
        Some(json!({ "version": draft_version - 1, "message": "stale" })),
    )
    .await;
    assert_eq!(status, StatusCode::CONFLICT);
    assert_eq!(body["code"], "version_conflict");

    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{draft_id}/commit"),
        ANN,
        Some(json!({ "version": draft_version, "message": "three parts" })),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "commit: {body}");
    draft_version = body["data"]["ref"]["version"].as_i64().expect("version");
    let first_commit = body["data"]["commit"]["id"]
        .as_str()
        .expect("commit id")
        .to_owned();

    // 5. Row rule: bob is 404 on write, 200 on read; ada overrides with recipes.admin.
    let cover_edits = json!({ "cover": { "upsert": [{ "photoUrl": "https://example.com/soup.jpg" }] } });
    let (status, body) = send(
        &router,
        Method::PUT,
        &format!("/recipes/{recipe}/refs/{draft_id}/edits"),
        BOB,
        Some(json!({ "version": draft_version, "edits": cover_edits })),
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND, "bob save: {body}");
    assert_eq!(body["detail"], "ref not found");

    let (status, _) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/refs/{draft_id}/tree"),
        BOB,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK);

    let (status, body) = send(
        &router,
        Method::PUT,
        &format!("/recipes/{recipe}/refs/{draft_id}/edits"),
        ADA,
        Some(json!({ "version": draft_version, "edits": cover_edits })),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "ada override save: {body}");
    let v = body["data"]["ref"]["version"].as_i64().expect("version");
    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{draft_id}/commit"),
        ADA,
        Some(json!({ "version": v, "message": "a cover" })),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "ada commit: {body}");
    draft_version = body["data"]["ref"]["version"].as_i64().expect("version");

    // The ref route reads a change set and the primary line it names as
    // its parent, with the version a merge into it takes (#1034).
    let (status, body) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/refs/{draft_id}"),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK, "ref: {body}");
    assert_eq!(body["data"]["id"], json!(draft_id));
    assert_eq!(body["data"]["name"], json!("draft"));
    assert_eq!(body["data"]["sealed"], json!(false));
    assert_eq!(body["data"]["discarded"], json!(false));
    assert_eq!(body["data"]["version"].as_i64(), Some(draft_version));
    assert!(body["data"]["head"].is_string(), "the change set's head: {body}");
    let parent = body["data"]["parent"].as_str().expect("parent").to_owned();
    let (status, body) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/refs/{parent}"),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK, "the primary line: {body}");
    assert_eq!(body["data"]["name"], json!("main"));
    assert!(body["data"]["parent"].is_null(), "the primary line's parent: {body}");
    assert_eq!(body["data"]["version"].as_i64(), Some(ref_version(&db, &main)));
    let (status, _) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/refs/00000000-0000-4000-8000-00000000dead"),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    // 6. Merge with tag, history, materialize, diff.
    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{draft_id}/merge"),
        ANN,
        Some(json!({ "version": ref_version(&db, &main), "tag": true, "message": "first edition" })),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "merge: {body}");
    assert_eq!(body["data"]["conflicts"], json!([]));
    let tagged = body["data"]["commit"]["id"]
        .as_str()
        .expect("tagged id")
        .to_owned();

    let (status, body) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/refs/{main}/history"),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(body["data"].as_array().expect("history").len(), 1);

    let (status, body) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/commits/{tagged}"),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(body["data"]["cover"].as_array().expect("cover").len(), 1);

    let (status, body) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/diff?from={first_commit}&to={tagged}"),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    let diff = body["data"].as_array().expect("diff");
    assert_eq!(diff.len(), 1);
    assert_eq!(diff[0]["kind"], "cover");
    assert_eq!(diff[0]["operation"], "ADD");

    // 7. Release permission, conflict, released tree, and graph_released rows.
    let (status, _) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/release"),
        ANN,
        Some(json!({ "commit": tagged, "version": 0 })),
    )
    .await;
    assert_eq!(status, StatusCode::FORBIDDEN);

    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/release"),
        PAT,
        Some(json!({ "commit": tagged, "version": 0 })),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "release: {body}");
    assert_eq!(body["data"]["commit"], tagged);

    let (status, body) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/released"),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(body["data"]["tree"]["part"].as_array().expect("parts").len(), 3);

    let released_count: i64 = db
        .read(|conn| -> Result<i64, api::runtime::orm::Error> {
            conn.query_row(
                "SELECT COUNT(*) FROM graph_released WHERE graph = 'recipe' AND root_id = ?1 AND kind = 'part'",
                [&recipe],
                |row| row.get(0),
            )
            .map_err(|e| api::runtime::orm::Error::Database(e.to_string()))
        })
        .expect("count graph_released");
    assert_eq!(released_count, 3);

    // 8. Entity history.
    let (status, body) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/entities/part/{}/history", parts[0]),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(body["data"][0]["operation"], "ADD");

    // 9. Seal, discard, and primary discard refusal.
    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{draft_id}/seal"),
        ANN,
        Some(json!({ "version": draft_version })),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(body["data"]["ref"]["sealed"], true);

    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{main}/discard"),
        ANN,
        Some(json!({ "version": ref_version(&db, &main) })),
    )
    .await;
    assert_eq!(status, StatusCode::CONFLICT);
    assert_eq!(body["code"], "primary_merge_only");

    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs"),
        ANN,
        Some(json!({ "name": "scratch" })),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    let scratch_id = body["data"]["id"].as_str().expect("scratch").to_owned();
    let scratch_v = body["data"]["version"].as_i64().expect("v");
    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{scratch_id}/discard"),
        ANN,
        Some(json!({ "version": scratch_v })),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(body["data"], true);

    // 10. Auth and not-found checks.
    let (status, _) = send(
        &router,
        Method::GET,
        &format!("/recipes/{NOWHERE_UUID}/released"),
        ANN,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    let (status, _) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/refs/{draft_id}/tree"),
        LEE,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::FORBIDDEN);

    let (status, _) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/refs/{draft_id}/tree"),
        "",
        None,
    )
    .await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);

    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs"),
        SAM,
        Some(json!({ "name": "mine" })),
    )
    .await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    assert_eq!(body["code"], "no_actor");

    let (status, _) = send(
        &router,
        Method::GET,
        &format!("/recipes/{recipe}/refs/{draft_id}/tree"),
        SAM,
        None,
    )
    .await;
    assert_eq!(status, StatusCode::OK);

    // 11. MCP endpoint: tools/list permission filtering and tools/call execution.
    let pat_list = mcp(&router, PAT, "tools/list", None).await;
    let pat_tools = pat_list["result"]["tools"].as_array().expect("pat tools");
    let ann_list = mcp(&router, ANN, "tools/list", None).await;
    let ann_names: Vec<&str> = ann_list["result"]["tools"]
        .as_array()
        .expect("ann tools")
        .iter()
        .filter_map(|t| t["name"].as_str())
        .collect();
    assert!(ann_names.contains(&"recipe_save"), "ann tools: {ann_names:?}");
    assert!(
        !ann_names.contains(&"recipe_release"),
        "ann tools should not contain recipe_release: {ann_names:?}"
    );
    let mut names: Vec<&str> = pat_tools
        .iter()
        .filter_map(|t| t["name"].as_str())
        .filter(|n| n.starts_with("recipe_"))
        .collect();
    names.sort();
    assert_eq!(
        names,
        vec![
            "recipe_arrange",
            "recipe_branch",
            "recipe_commit",
            "recipe_compose",
            "recipe_diff",
            "recipe_discard",
            "recipe_entity_history",
            "recipe_history",
            "recipe_materialize",
            "recipe_merge",
            "recipe_rebase",
            "recipe_ref",
            "recipe_release",
            "recipe_released",
            "recipe_revert",
            "recipe_save",
            "recipe_seal",
        ]
    );
    let save_tool = pat_tools
        .iter()
        .find(|t| t["name"] == "recipe_save")
        .expect("recipe_save tool");
    let mut props: Vec<&str> = save_tool["inputSchema"]["properties"]
        .as_object()
        .expect("properties")
        .keys()
        .map(String::as_str)
        .collect();
    props.sort();
    assert_eq!(props, vec!["edits", "id", "ref", "version"]);

    let bread = new_recipe(&db, "Bread");
    let branched = mcp(
        &router,
        ANN,
        "tools/call",
        Some(json!({ "name": "recipe_branch", "arguments": { "id": bread, "name": "draft" } })),
    )
    .await;
    assert_ne!(branched["result"]["isError"], true, "branch mcp: {branched}");
    let branch_sc = &branched["result"]["structuredContent"];
    assert_eq!(branch_sc["root"], bread);
    assert_eq!(branch_sc["name"], "draft");

    let composed = mcp(
        &router,
        ANN,
        "tools/call",
        Some(json!({
            "name": "recipe_compose",
            "arguments": { "id": bread, "ref": branch_sc["id"] }
        })),
    )
    .await;
    assert_ne!(composed["result"]["isError"], true, "compose mcp: {composed}");
    assert_eq!(composed["result"]["structuredContent"]["part"], json!([]));
    assert_eq!(composed["result"]["structuredContent"]["findings"], json!([]));

    let _ = std::fs::remove_file(&path);
}

/// A request the server answers 200, and its data.
async fn ok(router: &Router, method: Method, path: &str, body: Option<Value>) -> Value {
    let (status, mut answer) = send(router, method.clone(), path, ANN, body).await;
    assert_eq!(status, StatusCode::OK, "{method} {path}: {answer}");
    answer["data"].take()
}

/// A change set of the recipe's primary line, named `name`, which starts at
/// `base` when it is a commit, with `edits` saved and committed: its id.
async fn change_set(router: &Router, recipe: &str, name: &str, base: Option<&str>, edits: Value) -> String {
    let mut body = json!({ "name": name });
    if let Some(base) = base {
        body["base"] = json!(base);
    }
    let made = ok(router, Method::POST, &format!("/recipes/{recipe}/refs"), Some(body)).await;
    let id = made["id"].as_str().expect("a ref id").to_owned();
    let saved = ok(
        router,
        Method::PUT,
        &format!("/recipes/{recipe}/refs/{id}/edits"),
        Some(json!({ "version": made["version"], "edits": edits })),
    )
    .await;
    ok(
        router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{id}/commit"),
        Some(json!({ "version": saved["ref"]["version"] })),
    )
    .await;
    id
}

/// Merges a change set into the recipe's primary line with `resolutions`,
/// and returns the merge's result.
async fn merge(router: &Router, db: &Arc<Database>, recipe: &str, id: &str, resolutions: Value) -> Value {
    let (main, _) = primary_of(db, recipe);
    ok(
        router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{id}/merge"),
        Some(json!({ "version": ref_version(db, &main), "resolutions": resolutions })),
    )
    .await
}

/// A merge that leaves no conflict: its commit's id.
async fn land(router: &Router, db: &Arc<Database>, recipe: &str, id: &str) -> String {
    let merged = merge(router, db, recipe, id, json!([])).await;
    assert_eq!(merged["conflicts"], json!([]), "the merge of {id}: {merged}");
    merged["commit"]["id"].as_str().expect("a commit id").to_owned()
}

/// A tasting's row of a taster (an id as the API holds one, base62), a
/// score and a verdict, with every other member the same.
fn tasting(taster: &str, key: Option<&str>, score: f64, verdict: &str) -> Value {
    let mut row = json!({
        "taster": taster,
        "salty": true,
        "score": score,
        "servings": 4,
        "tastedOn": "2026-09-01",
        "tastedAt": "2026-09-01T10:00:00Z",
        "servedAt": "18:30:00",
        "rested": "1h30m",
        "verdict": verdict,
        "remarks": {},
        "tags": [],
        "helpers": [],
        "bites": [],
    });
    if let Some(key) = key {
        row["entityKey"] = json!(key);
    }
    row
}

/// A side of a conflict, read from its JSON text.
fn side(conflict: &Value, name: &str) -> Value {
    let text = conflict[name]
        .as_str()
        .unwrap_or_else(|| panic!("the conflict has no {name}: {conflict}"));
    serde_json::from_str(text).unwrap_or_else(|e| panic!("the conflict's {name}: {e}: {text}"))
}

/// A conflict names its unit as the row's member that holds it (a member
/// whose column has another name, a group of members, and a kind that is
/// one unit) and a resolution keyed by that name settles it; a branch
/// starts at the commit its base names; and an entity's history holds the
/// entity's row as of each commit, as the commit's tree lists it.
#[tokio::test]
async fn conflict_units_a_branch_at_a_base_and_an_entitys_rows_run_on_sqlite() {
    let (db, path) = open_db();
    let handlers = Handlers {
        recipe: Arc::new(Recipes),
        authenticator: Arc::new(Bearer),
    };
    let router = build_router(Implementations::new(handlers, Arc::clone(&db)));
    let recipe = new_recipe(&db, "Loaf");

    let seed = change_set(
        &router,
        &recipe,
        "seed",
        None,
        json!({
            "part": { "upsert": [
                { "rank": "F", "heading": "Dough" },
                { "rank": "V", "heading": "Crust" },
                { "rank": "k", "heading": "Knead" }
            ] },
            "note": { "upsert": [{ "body": "More salt" }] },
            "tasting": { "upsert": [tasting(&recipe, None, 4.5, "again")] }
        }),
    )
    .await;
    let seeded = land(&router, &db, &recipe, &seed).await;
    let (main, _) = primary_of(&db, &recipe);
    let tree = ok(&router, Method::GET, &format!("/recipes/{recipe}/commits/{seeded}"), None).await;
    let key = |kind: &str, i: usize| tree[kind][i]["entityKey"].as_str().expect("an entity key").to_owned();
    let (dough, crust, knead) = (key("part", 0), key("part", 1), key("part", 2));
    let (note_key, tasting_key) = (key("note", 0), key("tasting", 0));
    assert_eq!(tree["part"][2]["heading"], "Knead");

    // Two change sets of one base, which change the same three units.
    let mut sides = Vec::new();
    for (name, parent, body, score, verdict) in [
        ("ours", &dough, "Less salt", 5.0, "again"),
        ("theirs", &crust, "No salt", 4.5, "tweak"),
    ] {
        let edits = json!({
            "part": { "upsert": [{ "entityKey": knead, "parentKey": parent, "rank": "k", "heading": "Knead" }] },
            "note": { "upsert": [{ "entityKey": note_key, "body": body }] },
            "tasting": { "upsert": [tasting(&recipe, Some(&tasting_key), score, verdict)] }
        });
        sides.push(change_set(&router, &recipe, name, None, edits).await);
    }
    let first = land(&router, &db, &recipe, &sides[0]).await;
    let version = ref_version(&db, &main);

    let conflicted = merge(&router, &db, &recipe, &sides[1], json!([])).await;
    assert!(conflicted["commit"].is_null(), "{conflicted}");
    let conflicts = conflicted["conflicts"].as_array().expect("conflicts");
    let named: Vec<(&Value, &Value, &Value, &Value)> = conflicts
        .iter()
        .map(|conflict| (&conflict["kind"], &conflict["entityKey"], &conflict["path"], &conflict["fields"]))
        .collect();
    assert_eq!(
        named,
        [
            (&json!("note"), &json!(note_key), &json!(""), &json!(["body"])),
            (&json!("part"), &json!(knead), &json!("/parentKey"), &Value::Null),
            (&json!("tasting"), &json!(tasting_key), &json!("/rating"), &json!(["score", "verdict"])),
        ],
        "{conflicted}"
    );
    let (of_note, of_part, of_rating) = (&conflicts[0], &conflicts[1], &conflicts[2]);
    // The whole entity's sides are its row, as a tree lists it.
    for (name, body) in [("base", "More salt"), ("ours", "Less salt"), ("theirs", "No salt")] {
        assert_eq!(
            side(of_note, name),
            json!({ "entityKey": note_key, "replyTo": null, "body": body }),
            "the note's {name}"
        );
    }
    // A member's sides are its values, and a group's the object of its
    // members.
    assert_eq!(
        [side(of_part, "base"), side(of_part, "ours"), side(of_part, "theirs")],
        [Value::Null, json!(dough), json!(crust)]
    );
    for (name, score, verdict) in [("base", 4.5, "again"), ("ours", 5.0, "again"), ("theirs", 4.5, "tweak")] {
        let rating = side(of_rating, name);
        assert_eq!(rating.as_object().map(serde_json::Map::len), Some(2), "the rating's {name}: {rating}");
        assert_eq!((rating["score"].as_f64(), &rating["verdict"]), (Some(score), &json!(verdict)), "the rating's {name}");
    }
    assert_eq!(ref_version(&db, &main), version, "the conflicted merge moved the primary line");

    // A resolution names a conflict's unit, not a member inside it.
    let (status, body) = send(
        &router,
        Method::POST,
        &format!("/recipes/{recipe}/refs/{}/merge", sides[1]),
        ANN,
        Some(json!({
            "version": version,
            "resolutions": [{ "kind": "tasting", "entityKey": tasting_key, "path": "/score", "take": "ours" }]
        })),
    )
    .await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "a resolution inside a group: {body}");
    assert_eq!(body["code"], "unmatched_resolution");
    // Each resolution is keyed as its conflict was reported.
    let merged = merge(
        &router,
        &db,
        &recipe,
        &sides[1],
        json!([
            { "kind": "note", "entityKey": note_key, "path": of_note["path"], "take": "theirs" },
            { "kind": "part", "entityKey": knead, "path": of_part["path"], "take": "theirs" },
            { "kind": "tasting", "entityKey": tasting_key, "path": of_rating["path"], "value": "{\"score\": 5, \"verdict\": \"tweak\"}" }
        ]),
    )
    .await;
    assert_eq!(merged["conflicts"], json!([]), "{merged}");
    let settled = merged["commit"]["id"].as_str().expect("a commit id").to_owned();
    let tree = ok(&router, Method::GET, &format!("/recipes/{recipe}/commits/{settled}"), None).await;
    assert_eq!(tree["note"][0]["body"], "No salt");
    assert_eq!((tree["tasting"][0]["score"].as_f64(), &tree["tasting"][0]["verdict"]), (Some(5.0), &json!("tweak")));
    let part_of = |tree: &Value, key: &str| -> Value {
        tree["part"]
            .as_array()
            .expect("parts")
            .iter()
            .find(|part| part["entityKey"] == key)
            .cloned()
            .unwrap_or_else(|| panic!("the tree holds no part {key}: {tree}"))
    };
    assert_eq!(part_of(&tree, &knead)["parentKey"], json!(crust));

    // A branch at a base commit starts the change set at that commit, and
    // its merge is three-way against it.
    let old = change_set(
        &router,
        &recipe,
        "older copy",
        Some(&seeded),
        json!({ "part": { "upsert": [{ "entityKey": dough, "rank": "F", "heading": "Dough ball" }] } }),
    )
    .await;
    let history = ok(&router, Method::GET, &format!("/recipes/{recipe}/refs/{old}/history"), None).await;
    assert_eq!(history[0]["parent"], json!(seeded), "the change set's commit follows its base: {history}");
    let composed = ok(&router, Method::GET, &format!("/recipes/{recipe}/refs/{old}/tree"), None).await;
    assert_eq!(composed["note"][0]["body"], "More salt");
    assert!(part_of(&composed, &knead)["parentKey"].is_null(), "{composed}");
    let after = land(&router, &db, &recipe, &old).await;
    let tree = ok(&router, Method::GET, &format!("/recipes/{recipe}/commits/{after}"), None).await;
    assert_eq!(part_of(&tree, &dough)["heading"], "Dough ball");
    assert_eq!((&tree["note"][0]["body"], &part_of(&tree, &knead)["parentKey"]), (&json!("No salt"), &json!(crust)));
    // Without a base, and with a null one, it starts at the head branched.
    for body in [json!({ "name": "at head" }), json!({ "name": "a null base", "from": main, "base": null })] {
        let made = ok(&router, Method::POST, &format!("/recipes/{recipe}/refs"), Some(body)).await;
        assert_eq!(made["base"], json!(after), "{made}");
    }
    let made = ok(&router, Method::POST, &format!("/recipes/{recipe}/refs"), Some(json!({ "name": "older", "base": seeded }))).await;
    assert_eq!((&made["base"], &made["parent"], &made["head"]), (&json!(seeded), &json!(main), &Value::Null));
    // A commit that does not exist, and another root's, is not found.
    let other = new_recipe(&db, "Rolls");
    let stock = change_set(&router, &other, "stock", None, json!({ "note": { "upsert": [{ "body": "Rise" }] } })).await;
    let elsewhere = land(&router, &db, &other, &stock).await;
    let nowhere = "99999999-9999-4999-8999-999999999990";
    for base in [nowhere, elsewhere.as_str()] {
        let (status, body) = send(
            &router,
            Method::POST,
            &format!("/recipes/{recipe}/refs"),
            ANN,
            Some(json!({ "name": "lost", "base": base })),
        )
        .await;
        assert_eq!(status, StatusCode::NOT_FOUND, "a branch at {base}: {body}");
        assert_eq!((&body["code"], &body["detail"]), (&json!("not_found"), &json!("commit not found")));
    }

    // An entity's history holds its row as of each commit, as the commit's
    // tree lists it, and none for the commit that deleted it.
    let drop = change_set(&router, &recipe, "drop", None, json!({ "part": { "delete": [knead] } })).await;
    let dropped = land(&router, &db, &recipe, &drop).await;
    let history = ok(&router, Method::GET, &format!("/recipes/{recipe}/entities/part/{knead}/history"), None).await;
    let entries = history.as_array().expect("an entity's history");
    let listed: Vec<(&Value, &Value)> = entries.iter().map(|entry| (&entry["commit"]["id"], &entry["operation"])).collect();
    assert_eq!(
        listed,
        [
            (&json!(dropped), &json!("DELETE")),
            (&json!(settled), &json!("UPDATE")),
            (&json!(first), &json!("UPDATE")),
            (&json!(seeded), &json!("ADD")),
        ],
        "{history}"
    );
    assert!(entries[0].get("row").is_none_or(Value::is_null), "the entry of the delete: {}", entries[0]);
    // A part's row: its members, a member it leaves out as null.
    const MEMBERS: [&str; 4] = ["entityKey", "parentKey", "rank", "heading"];
    let members = |row: &Value| MEMBERS.map(|name| row[name].clone());
    for (entry, (commit, parent)) in entries[1..].iter().zip([(&settled, json!(crust)), (&first, json!(dough)), (&seeded, Value::Null)]) {
        let row = &entry["row"];
        assert_eq!(members(row), [json!(knead), parent, json!("k"), json!("Knead")], "the row as of {commit}");
        let named = row.as_object().expect("a row");
        assert!(named.keys().all(|name| MEMBERS.contains(&name.as_str())), "the row as of {commit} holds other members: {row}");
        let at = ok(&router, Method::GET, &format!("/recipes/{recipe}/commits/{commit}"), None).await;
        assert_eq!(members(row), members(&part_of(&at, &knead)), "the row as of {commit} and its commit's tree");
    }

    let _ = std::fs::remove_file(&path);
}
