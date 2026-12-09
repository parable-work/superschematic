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
//! role was revoked since the call is refused by the route.
//!
//! A change of a ticket's status raises ticket.changed, which the notifier's
//! worker bridges into the MCP event log: a stream on a second `Wired`
//! wakes with it, projected into the API's view, and events/poll serves
//! it. Its webhook subscriptions each get a delivery, which
//! `Wired::run_mcp_webhook_deliveries` POSTs: a receiver the allowlist
//! admits gets it signed, as the runtime's verifier checks; a failing one
//! gets it twice, its retry, then it is dead; and an address the policy
//! refuses is never contacted. The database is the SQLite file
//! MCP_DURABLE_SQLITE_FILE names, or the Postgres database
//! MCP_DURABLE_DATABASE_URL names, as the crate was built.

use std::collections::HashMap;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use api::runtime::mcp::{
    verify_standard_webhook, EndpointOptions, EventSet, EventStreamRequest, EventSubscriber, McpTaskPermissions,
    MCP_TASKS_EXTENSION,
};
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

/// The ticket whose change the events test makes, which the seed wrote too.
const CHANGED: &str = "5d2c8e1a-3b4f-4a6e-8c9d-0e1f2a3b4c5d";

/// The changed ticket's secret note, which no occurrence carries.
const NOTE: &str = "n0te-SECRET-9f3a";

/// A webhook's signing secret, as a client sends it.
const SECRET: &str = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw";

/// How many of the tests are done: the last drops what they made.
static DONE: AtomicUsize = AtomicUsize::new(0);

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

/// Drops what the tests made once both are done.
async fn finished() {
    if DONE.fetch_add(1, Ordering::SeqCst) == 1 {
        cleanup().await;
    }
}

/// Runs `sql` on the database, as a script or another writer would.
async fn exec(deps: &WiringDeps, sql: &str) {
    __EXEC__
}

/// The one number `sql` reads from the database.
async fn scalar(deps: &WiringDeps, sql: &str) -> i64 {
    __SCALAR__
}

/// The event set a second replica reads, whose streams wake on another's
/// appends.
fn reader_events(wired: &Wired) -> Arc<dyn EventSet> {
    __READER__
}

/// The router a generated server mounts over `wired`: the API's routes and
/// its MCP endpoint, whose tasks `wired` keeps and runs through those
/// routes.
fn router(wired: &Wired, deps: &WiringDeps) -> axum::Router {
    let keys = api::tables::field_keys(&deps.config).expect("the field keys");
    let implementations = Implementations::new(Handlers { authenticator: Arc::new(Bearer) }, deps.db.clone(), keys);
    api::build_router_with(
        implementations,
        RouterOptions {
            mcp: EndpointOptions::default()
                .with_tasks(wired.mcp_tasks())
                .with_task_runner(wired.mcp_route_runner())
                .with_events(wired.mcp_events()),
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
    finished().await;
    println!("the generated MCP task runner ran");
}

/// What a webhook receiver was sent: each POST's path, headers and body.
#[derive(Clone, Default)]
struct Received(Arc<Mutex<Vec<(String, HashMap<String, String>, Vec<u8>)>>>);

impl Received {
    fn to(&self, path: &str) -> Vec<(HashMap<String, String>, Vec<u8>)> {
        self.0
            .lock()
            .unwrap()
            .iter()
            .filter(|(at, _, _)| at == path)
            .map(|(_, headers, body)| (headers.clone(), body.clone()))
            .collect()
    }

    fn count(&self) -> usize {
        self.0.lock().unwrap().len()
    }
}

/// A webhook receiver on `address`, which answers a POST to /fail with 500
/// and any other with 204: its base URL.
async fn receiver(address: &str, received: Received) -> String {
    let listener = tokio::net::TcpListener::bind(address).await.expect("a receiver's port");
    let local = listener.local_addr().expect("its address");
    let app = axum::Router::new().route(
        "/{*path}",
        axum::routing::post(move |uri: http::Uri, headers: http::HeaderMap, body: axum::body::Bytes| {
            let received = received.clone();
            async move {
                let headers = headers
                    .iter()
                    .map(|(name, value)| (name.as_str().to_owned(), value.to_str().unwrap_or_default().to_owned()))
                    .collect();
                received.0.lock().unwrap().push((uri.path().to_owned(), headers, body.to_vec()));
                if uri.path() == "/fail" {
                    http::StatusCode::INTERNAL_SERVER_ERROR
                } else {
                    http::StatusCode::NO_CONTENT
                }
            }
        }),
    );
    tokio::spawn(async move { axum::serve(listener, app).await.expect("the receiver") });
    format!("http://{local}")
}

/// Waits until `check` holds, up to 30 seconds.
async fn eventually(what: &str, check: impl Fn() -> bool) {
    let deadline = Instant::now() + Duration::from_secs(30);
    while !check() {
        assert!(Instant::now() < deadline, "{what}");
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_ticket_change_is_bridged_into_the_log_and_delivered_to_webhooks() {
    let deps = deps();
    let wired = Wired::new(&deps, Arc::new(Wiring)).expect("the wiring");
    let routes = router(&wired, &deps);
    let received = Received::default();
    let base = receiver("127.0.0.1:0", received.clone()).await;
    // A receiver on an address the policy refuses: ::1 is loopback, and the
    // allowlist admits 127.0.0.1 alone.
    let refused = Received::default();
    let refused_base = receiver("[::1]:0", refused.clone()).await;

    let subscribe = |path: String| {
        let routes = routes.clone();
        async move {
            call(
                &routes,
                "alice",
                "events/subscribe",
                json!({"name": "ticket.changed", "callbackUrl": path, "secret": SECRET}),
            )
            .await
        }
    };
    let ok = subscribe(format!("{base}/ok")).await;
    let ok_id = ok["result"]["subscriptionId"].as_str().unwrap_or_else(|| panic!("a subscription: {ok}")).to_owned();
    let failing = subscribe(format!("{base}/fail")).await;
    assert!(failing["result"]["subscriptionId"].is_string(), "{failing}");
    let moved = subscribe(format!("{base}/moved")).await;
    assert!(moved["result"]["subscriptionId"].is_string(), "{moved}");
    // A callback the policy refuses is refused when it is subscribed...
    for url in [format!("{refused_base}/never"), "http://10.0.0.7/hook".to_owned()] {
        let refusal = subscribe(url.clone()).await;
        assert!(refusal["error"].is_object(), "{url} is refused: {refusal}");
    }
    // ...and when its address changed since: the delivery dies, unsent.
    exec(
        &deps,
        &format!("UPDATE mcp_event_subscription SET callback_url = '{refused_base}/moved' WHERE callback_url = '{base}/moved'"),
    )
    .await;

    // A stream on another replica waits for the next occurrence.
    let reader = Wired::new(&deps, Arc::new(Wiring)).expect("a second wiring");
    let streams = reader_events(&reader);
    let alice = EventSubscriber {
        caller: "user-alice".to_owned(),
        subject: "user-alice".to_owned(),
        kind: "user".to_owned(),
        permissions: vec!["tickets.read".to_owned()],
    };
    let waiting = {
        let (streams, alice) = (Arc::clone(&streams), alice.clone());
        tokio::spawn(async move {
            streams
                .stream_as(
                    &alice,
                    EventStreamRequest { name: "ticket.changed".to_owned(), arguments: Map::new(), cursor: Some("0".to_owned()) },
                )
                .await
        })
    };
    tokio::time::sleep(Duration::from_millis(500)).await;

    // The notifier's worker and the deliveries' worker the server runs.
    let shutdown = Shutdown::new();
    let notify = {
        let (wired, shutdown) = (wired.clone(), shutdown.clone());
        tokio::spawn(async move { wired.run_notice_work(WorkerOptions::default(), shutdown).await })
    };
    let deliver = {
        let (wired, shutdown) = (wired.clone(), shutdown.clone());
        tokio::spawn(async move { wired.run_mcp_webhook_deliveries(WorkerOptions::default(), shutdown).await })
    };

    // A writer changes the ticket's status, which raises ticket.changed.
    exec(&deps, &format!("UPDATE ticket SET status = 'closed' WHERE id = '{CHANGED}'")).await;

    let streamed = tokio::time::timeout(Duration::from_secs(30), waiting)
        .await
        .expect("the stream woke")
        .expect("the stream ran")
        .expect("the stream's events");
    assert_eq!(streamed.events.len(), 1, "{streamed:?}");
    let occurrence = &streamed.events[0];
    assert_eq!(occurrence.name, "ticket.changed");
    assert_eq!(
        (&occurrence.data["title"], &occurrence.data["status"]),
        (&json!("Toner low"), &json!("closed")),
        "{occurrence:?}"
    );
    assert!(occurrence.data.get("createdAt").is_none(), "the row, as the API's view: {occurrence:?}");
    assert_eq!(occurrence.data["note"], json!(null), "the view's secret field is cleared: {occurrence:?}");
    let leaked = format!("SELECT COUNT(*) FROM mcp_event_log WHERE CAST(payload_json AS TEXT) LIKE '%{NOTE}%'");
    assert_eq!(scalar(&deps, &leaked).await, 0, "the log holds no secret");
    assert_eq!(scalar(&deps, "SELECT COUNT(*) FROM mcp_event_log").await, 1, "the log holds the occurrence");

    let polled = call(&routes, "alice", "events/poll", json!({"name": "ticket.changed", "cursor": "0"})).await;
    assert_eq!(polled["result"]["events"][0]["eventId"], json!(occurrence.event_id), "{polled}");
    assert_eq!(polled["result"]["events"].as_array().map(Vec::len), Some(1), "appended once: {polled}");

    // The admitted receiver gets the occurrence, signed.
    eventually("the webhook was delivered", || !received.to("/ok").is_empty()).await;
    let (headers, body) = received.to("/ok").remove(0);
    let now = std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).unwrap().as_secs() as i64;
    assert!(verify_standard_webhook(SECRET, &headers, &body, now, 300), "the signature verifies: {headers:?}");
    assert_eq!(headers.get("webhook-id"), Some(&occurrence.event_id));
    assert!(!String::from_utf8_lossy(&body).contains(NOTE), "the webhook's body holds no secret");
    let posted: Value = serde_json::from_slice(&body).expect("a JSON body");
    assert_eq!(posted["subscriptionId"], json!(ok_id), "{posted}");
    assert_eq!(posted["eventId"], json!(occurrence.event_id), "{posted}");
    assert_eq!(posted["data"]["status"], json!("closed"), "{posted}");

    // The failing receiver is retried once, then its delivery is dead.
    eventually("the failing webhook was retried", || received.to("/fail").len() == 2).await;
    let dead = "SELECT COUNT(*) FROM mcp_event_delivery_queue WHERE state = 'dead'";
    let deadline = Instant::now() + Duration::from_secs(30);
    while scalar(&deps, dead).await < 2 {
        assert!(Instant::now() < deadline, "the failing and the refused deliveries die");
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    tokio::time::sleep(Duration::from_secs(2)).await;
    assert_eq!(received.to("/fail").len(), 2, "no retry after it is dead");
    assert_eq!(refused.count(), 0, "a refused address is never contacted");
    assert_eq!(received.to("/ok").len(), 1, "delivered once");

    shutdown.cancel();
    let _ = tokio::time::timeout(Duration::from_secs(10), notify).await;
    let _ = tokio::time::timeout(Duration::from_secs(10), deliver).await;
    drop((wired, reader));
    finished().await;
    println!("the bridged events were delivered");
}
