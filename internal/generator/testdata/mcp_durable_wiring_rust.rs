//! The generated wiring of fixture-mcp-durable-api's Rust crate (#1106): the
//! MCP endpoint's task set that `Wired` builds over the database's
//! `@mcpTasks("tasks")` table, served by the generated router, and
//! `Wired::run_mcp_tasks`, which the server runs in process for the
//! `@mcpTasks("work")` queue. With no `Wire::mcp_task_runner` of the
//! implementation's, each task's call runs through the generated runner:
//! the router's own route of the tool, whose auth and permission checks see
//! the task's caller narrowed to what it holds now. A task the endpoint
//! creates runs to the ticket the table holds, is read through tasks/get
//! from a second `Wired` and router over the same database, as a restarted
//! server reads it; a cancelled task never runs; and a task whose caller's
//! role was revoked since the call is refused by the route. The database is
//! the SQLite file MCP_DURABLE_SQLITE_FILE names, or the Postgres database
//! MCP_DURABLE_DATABASE_URL names, as the crate was built.

use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use api::runtime::mcp::{EndpointOptions, McpTaskPermissions, MCP_TASKS_EXTENSION};
use api::runtime::worker::Options as WorkerOptions;
use api::runtime::{ApiError, Authenticator, BoxError, Principal, RouterOptions, Shutdown};
use api::{Handlers, Implementations, Wire, Wired, WiringDeps};
use async_trait::async_trait;
use axum::body::Body;
use http::request::Parts;
use serde_json::{json, Map, Value};
use tower::ServiceExt;

/// The ticket the database holds, which the test's seed wrote.
const TICKET: &str = "0b9a3c1e-5f6d-4e2a-9b8c-7d6e5f4a3b2c";

/// The implementation's Wire: nothing of its own, so the generated runner
/// runs each task.
struct Wiring;

impl Wire for Wiring {}

/// The callers, by bearer token: alice and bob may each read tickets.
struct Bearer;

#[async_trait]
impl Authenticator for Bearer {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let token = request
            .headers
            .get("authorization")
            .and_then(|value| value.to_str().ok())
            .and_then(|value| value.strip_prefix("Bearer "));
        Ok(match token {
            Some("alice") => Some(Principal::new("user-alice", ["tickets.read"])),
            Some("bob") => Some(Principal::new("user-bob", ["tickets.read"])),
            _ => None,
        })
    }
}

/// What each user holds now, as the identity store's roles would say:
/// a revoked role leaves its user's list.
#[derive(Default)]
struct Held(Mutex<HashMap<String, Vec<String>>>);

#[async_trait]
impl McpTaskPermissions for Held {
    async fn current(&self, subject: &str) -> Result<Option<Vec<String>>, BoxError> {
        Ok(Some(self.0.lock().unwrap().get(subject).cloned().unwrap_or_default()))
    }
}

/// The database's runtime deps, as a generated server builds them.
fn deps() -> WiringDeps {
    __DEPS__
}

/// Drops what the test made in the database.
async fn cleanup() {
    __CLEANUP__
}

/// The router a generated server mounts over `wired`: the API's routes and
/// its MCP endpoint, whose tasks `wired` keeps and runs through those
/// routes.
fn router(wired: &Wired, deps: &WiringDeps) -> axum::Router {
    let implementations = Implementations::new(Handlers { authenticator: Arc::new(Bearer) }, deps.db.clone());
    api::build_router_with(
        implementations,
        RouterOptions {
            mcp: EndpointOptions::default().with_tasks(wired.mcp_tasks()).with_task_runner(wired.mcp_route_runner()),
            ..RouterOptions::default()
        },
    )
}

async fn call(router: &axum::Router, token: &str, method: &str, params: Value) -> Value {
    call_as(router, token, method, params, true).await
}

/// A call from a client that does not take the tasks extension unless
/// `tasks`, whose task-backed tools/call is answered then and there.
async fn call_as(router: &axum::Router, token: &str, method: &str, params: Value, tasks: bool) -> Value {
    let extensions = if tasks { json!({MCP_TASKS_EXTENSION: {}}) } else { json!({}) };
    let mut params: Map<String, Value> = params.as_object().cloned().unwrap_or_default();
    params.insert(
        "_meta".to_owned(),
        json!({
            "io.modelcontextprotocol/protocolVersion": "2026-07-28",
            "io.modelcontextprotocol/clientInfo": {"name": "e2e", "version": "1.0.0"},
            "io.modelcontextprotocol/clientCapabilities": {"extensions": extensions},
        }),
    );
    let body = json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": params});
    let request = http::Request::builder()
        .method("POST")
        .uri("/api/mcp")
        .header("content-type", "application/json")
        .header("accept", "application/json, text/event-stream")
        .header("mcp-protocol-version", "2026-07-28")
        .header("mcp-method", method)
        .header("authorization", format!("Bearer {token}"))
        .body(Body::from(body.to_string()))
        .expect("a request");
    let response = router.clone().oneshot(request).await.expect("an answer");
    let status = response.status();
    let bytes = axum::body::to_bytes(response.into_body(), usize::MAX).await.expect("the body");
    serde_json::from_slice(&bytes).unwrap_or_else(|err| panic!("{status}: {err}: {}", String::from_utf8_lossy(&bytes)))
}

/// The task once it is no longer working.
async fn settled(router: &axum::Router, token: &str, task_id: &str) -> Value {
    let deadline = Instant::now() + Duration::from_secs(30);
    loop {
        let got = call(router, token, "tasks/get", json!({"taskId": task_id})).await;
        let status = got["result"]["status"].as_str().unwrap_or_default().to_owned();
        if status != "working" && status != "submitted" {
            return got;
        }
        assert!(Instant::now() < deadline, "the task did not settle: {got}");
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_task_runs_through_the_generated_runner_and_survives_a_restart() {
    let deps = deps();
    let held = Arc::new(Held::default());
    held.0.lock().unwrap().insert("user-alice".to_owned(), vec!["tickets.read".to_owned()]);
    held.0.lock().unwrap().insert("user-bob".to_owned(), vec!["tickets.read".to_owned()]);
    let wired = Wired::new(&deps, Arc::new(Wiring))
        .expect("the wiring")
        .with_mcp_task_permissions(Arc::clone(&held) as Arc<dyn McpTaskPermissions>);
    let routes = router(&wired, &deps);
    assert!(wired.mcp_route_runner().mounted(), "the router mounts the generated runner");

    // A synchronous call is the route's answer.
    let sync = call_as(&routes, "alice", "tools/call", json!({"name": "get_ticket", "arguments": {"id": TICKET}}), false).await;
    assert_eq!(sync["result"]["structuredContent"]["title"], json!("Printer jam"), "{sync}");

    let created = call(&routes, "alice", "tools/call", json!({"name": "get_ticket", "arguments": {"id": TICKET}})).await;
    let task_id = created["result"]["taskId"].as_str().unwrap_or_else(|| panic!("a task: {created}")).to_owned();
    assert_eq!(created["result"]["pollIntervalMs"], json!(1500), "{created}");

    // Another task, cancelled before the worker takes it.
    let other = call(&routes, "alice", "tools/call", json!({"name": "get_ticket", "arguments": {"id": TICKET}})).await;
    let other_id = other["result"]["taskId"].as_str().expect("a second task").to_owned();
    let cancelled = call(&routes, "alice", "tasks/cancel", json!({"taskId": other_id})).await;
    assert_eq!(cancelled["result"]["status"], json!("cancelled"), "{cancelled}");

    // Bob's task, whose role is revoked once he made it.
    let bobs = call(&routes, "bob", "tools/call", json!({"name": "get_ticket", "arguments": {"id": TICKET}})).await;
    let bobs_id = bobs["result"]["taskId"].as_str().unwrap_or_else(|| panic!("bob's task: {bobs}")).to_owned();
    held.0.lock().unwrap().insert("user-bob".to_owned(), Vec::new());

    // The worker the server runs in process.
    let shutdown = Shutdown::new();
    let worker = {
        let (wired, shutdown) = (wired.clone(), shutdown.clone());
        tokio::spawn(async move { wired.run_mcp_tasks(WorkerOptions::default(), shutdown).await })
    };

    // A restart: a second Wired and router over the same database read what
    // the worker recorded.
    let restarted = Wired::new(&deps, Arc::new(Wiring)).expect("the wiring again");
    let again = router(&restarted, &deps);
    let done = settled(&again, "alice", &task_id).await;
    assert_eq!(done["result"]["status"], json!("completed"), "{done}");
    let content = &done["result"]["result"]["structuredContent"];
    assert_eq!(
        (&content["title"], &content["status"]),
        (&json!("Printer jam"), &json!("open")),
        "the task's result is the route's: {done}"
    );
    let refused = settled(&again, "bob", &bobs_id).await;
    let text = refused.to_string();
    assert!(
        refused["result"]["result"]["isError"] == json!(true) && text.contains("forbidden") && !text.contains("Printer jam"),
        "a revoked role's task is refused by the route: {refused}"
    );
    let still = call(&again, "alice", "tasks/get", json!({"taskId": other_id})).await;
    assert_eq!(still["result"]["status"], json!("cancelled"), "a cancelled task never runs: {still}");
    shutdown.cancel();
    let _ = tokio::time::timeout(Duration::from_secs(10), worker).await;
    drop((wired, restarted));
    cleanup().await;
    println!("the generated MCP task runner ran");
}
