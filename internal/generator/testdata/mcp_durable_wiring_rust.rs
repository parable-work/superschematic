//! The generated wiring of fixture-mcp-durable-api's Rust crate (#1106): the
//! MCP endpoint's task set that `Wired` builds over the database's
//! `@mcpTasks("tasks")` table, as the endpoint serves it, and the worker a
//! generated Rust worker runs for the `@mcpTasks("work")` queue,
//! `Wired::run_mcp_task_work`, which runs each task through the
//! implementation's `Wire::mcp_task_runner` as its caller. A task the
//! endpoint creates runs, is read through tasks/get from a second `Wired`
//! over the same database, as a restarted server reads it, and a cancelled
//! task never runs. The database is the SQLite file MCP_DURABLE_SQLITE_FILE
//! names, or the Postgres database MCP_DURABLE_DATABASE_URL names, as the
//! crate was built.

use std::sync::Arc;
use std::time::{Duration, Instant};

use api::runtime::mcp::{
    serve, CallOutcome, McpTaskOutcome, McpTaskProgress, McpTaskRow, McpTaskRunner, Options,
    ServerInfo, TaskCaller, TaskErrorPayload, TaskMode, TaskToolConfig, Tool, ToolError, ToolSet,
    MCP_TASKS_EXTENSION,
};
use api::runtime::worker::Options as WorkerOptions;
use api::runtime::Shutdown;
use api::{Wire, Wired, WiringDeps};
use async_trait::async_trait;
use bytes::Bytes;
use serde_json::{json, Map, Value};

/// The implementation's Wire: a runner that answers a task with its caller
/// and its arguments.
struct Wiring;

impl Wire for Wiring {
    fn mcp_task_runner(&self) -> Arc<dyn McpTaskRunner> {
        Arc::new(Echo)
    }
}

struct Echo;

#[async_trait]
impl McpTaskRunner for Echo {
    async fn run(
        &self,
        task: &McpTaskRow,
        caller: &TaskCaller,
        progress: &McpTaskProgress,
    ) -> Result<McpTaskOutcome, TaskErrorPayload> {
        progress.report("reading").await.map_err(|err| TaskErrorPayload {
            code: err.code,
            message: err.message,
            data: None,
        })?;
        let content = json!({"caller": caller.subject, "permissions": caller.permissions, "id": task.arguments["id"]});
        Ok(McpTaskOutcome::Completed(
            json!({"structuredContent": content}).as_object().cloned().unwrap_or_default(),
        ))
    }
}

/// The endpoint's tool, get_ticket, which the generated router's table
/// says runs as a task when the client asks for one.
struct Tickets;

#[async_trait]
impl ToolSet for Tickets {
    async fn list(&self) -> Result<Vec<Tool>, ToolError> {
        Ok(vec![Tool {
            name: "get_ticket".to_owned(),
            title: None,
            description: None,
            input_schema: json!({"type": "object"}),
            annotations: None,
            meta: None,
        }])
    }

    async fn call(&self, _name: &str, _arguments: &Map<String, Value>) -> Result<CallOutcome, ToolError> {
        Ok(CallOutcome::Result(json!({"sync": true})))
    }

    async fn task_config(&self, _name: &str) -> Result<Option<TaskToolConfig>, ToolError> {
        Ok(Some(TaskToolConfig {
            mode: TaskMode::Optional,
            poll_interval_ms: Some(1500),
            ttl_seconds: Some(3600),
            cancellable: Some(true),
        }))
    }
}

fn request(method: &str, mut params: Map<String, Value>) -> http::Request<Bytes> {
    params.insert(
        "_meta".to_owned(),
        json!({
            "io.modelcontextprotocol/protocolVersion": "2026-07-28",
            "io.modelcontextprotocol/clientInfo": {"name": "e2e", "version": "1.0.0"},
            "io.modelcontextprotocol/clientCapabilities": {"extensions": {MCP_TASKS_EXTENSION: {}}},
        }),
    );
    let body = json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": params});
    http::Request::builder()
        .method("POST")
        .uri("https://example.test/api/mcp")
        .header("content-type", "application/json")
        .header("mcp-protocol-version", "2026-07-28")
        .header("mcp-method", method)
        .body(Bytes::from(body.to_string()))
        .expect("a request")
}

async fn call(wired: &Wired, method: &str, params: Value) -> Value {
    let options = Options::new(ServerInfo::new("fixture-mcp-durable-api", "1.0.0"))
        .with_caller("user:alice")
        .with_caller_principal(TaskCaller {
            subject: "user:alice".to_owned(),
            deployable: None,
            permissions: vec!["tickets.read".to_owned()],
        })
        .with_tasks(wired.mcp_tasks());
    let params = params.as_object().cloned().unwrap_or_default();
    let response = serve(&request(method, params), &Tickets, &options).await;
    serde_json::from_slice(response.body()).expect("a JSON-RPC answer")
}

/// The database's runtime deps, as a generated server builds them.
fn deps() -> WiringDeps {
    __DEPS__
}

/// Drops what the test made in the database.
async fn cleanup() {
    __CLEANUP__
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_task_runs_through_the_generated_worker_and_survives_a_restart() {
    let wired = Wired::new(&deps(), Arc::new(Wiring)).expect("the wiring");
    // The worker the generated Rust worker runs.
    let shutdown = Shutdown::new();
    let worker = {
        let (wired, shutdown) = (wired.clone(), shutdown.clone());
        tokio::spawn(async move { wired.run_mcp_task_work(WorkerOptions::default(), shutdown).await })
    };

    let created = call(&wired, "tools/call", json!({"name": "get_ticket", "arguments": {"id": "t-1", "idempotencyKey": "k-1"}})).await;
    let task_id = created["result"]["taskId"].as_str().unwrap_or_else(|| panic!("a task: {created}")).to_owned();
    assert_eq!(created["result"]["pollIntervalMs"], json!(1500), "{created}");
    let again = call(&wired, "tools/call", json!({"name": "get_ticket", "arguments": {"id": "t-1", "idempotencyKey": "k-1"}})).await;
    assert_eq!(again["result"]["taskId"], json!(task_id), "an idempotent retry is the same task: {again}");

    // Another task, cancelled before the worker takes it.
    let other = call(&wired, "tools/call", json!({"name": "get_ticket", "arguments": {"id": "t-2"}})).await;
    let other_id = other["result"]["taskId"].as_str().expect("a second task").to_owned();
    let cancelled = call(&wired, "tasks/cancel", json!({"taskId": other_id})).await;
    assert_eq!(cancelled["result"]["status"], json!("cancelled"), "{cancelled}");

    // A restart: a second Wired over the same database reads what the
    // worker recorded.
    let restarted = Wired::new(&deps(), Arc::new(Wiring)).expect("the wiring again");
    let deadline = Instant::now() + Duration::from_secs(30);
    let done = loop {
        let got = call(&restarted, "tasks/get", json!({"taskId": task_id})).await;
        if got["result"]["status"] == json!("completed") {
            break got;
        }
        assert!(Instant::now() < deadline, "the task did not complete: {got}");
        tokio::time::sleep(Duration::from_millis(100)).await;
    };
    assert_eq!(
        done["result"]["result"]["structuredContent"],
        json!({"caller": "user:alice", "permissions": ["tickets.read"], "id": "t-1"}),
        "{done}"
    );
    let still = call(&restarted, "tasks/get", json!({"taskId": other_id})).await;
    assert_eq!(still["result"]["status"], json!("cancelled"), "a cancelled task never runs: {still}");
    shutdown.cancel();
    let _ = tokio::time::timeout(Duration::from_secs(10), worker).await;
    drop((wired, restarted));
    cleanup().await;
    println!("the generated MCP task worker ran");
}
