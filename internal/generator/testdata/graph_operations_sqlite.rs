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
