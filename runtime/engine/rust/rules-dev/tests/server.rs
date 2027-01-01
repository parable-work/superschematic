//! The axum binding (the `server` feature, D117): the routes in process
//! through the router, a caller from development's headers or none (401),
//! the event stream's frames from a cursor, its `ready` event and its
//! heartbeat, the signals a stream opened with them sends beside the events
//! (D77's primitive 2: a streamed reply's draft and a caller's typing), and
//! the MCP endpoint's `initialize`, `tools/list` and `tools/call` through
//! the HTTP runtime's transport.

#![cfg(feature = "server")]

use std::sync::{Arc, Mutex};
use std::time::Duration;

use axum::body::Body;
use futures_util::StreamExt;
use serde_json::{json, Value};
use superschematic_rules::Caller;
use superschematic_rules_dev::server::{dev_callers, router, Options, SUBJECT_HEADER};
use superschematic_rules_dev::Dev;
use superschematic_rules_handler::{Store, StoreWrite, Unit};
use tower::ServiceExt;

fn app() -> (axum::Router, Arc<Mutex<Dev>>) {
    let dev = Arc::new(Mutex::new(
        Dev::memory()
            .expect("SQLite opens")
            .with_clock(|| 1_767_225_600_000),
    ));
    let mut options = Options::new(dev_callers(Some(Caller::new("developer", ["Task"]))));
    options.poll = Duration::from_millis(10);
    options.heartbeat = Duration::from_millis(50);
    (router(Arc::clone(&dev), options), dev)
}

async fn send(
    app: &axum::Router,
    method: &str,
    path: &str,
    headers: &[(&str, &str)],
    body: Option<Value>,
) -> (u16, Value, http::HeaderMap) {
    let mut request = http::Request::builder().method(method).uri(path);
    for (name, value) in headers {
        request = request.header(*name, *value);
    }
    let body = match body {
        Some(value) => {
            request = request.header("content-type", "application/json");
            Body::from(serde_json::to_vec(&value).expect("JSON"))
        }
        None => Body::empty(),
    };
    let response = app
        .clone()
        .oneshot(request.body(body).expect("a request"))
        .await
        .expect("an answer");
    let status = response.status().as_u16();
    let headers = response.headers().clone();
    let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
        .await
        .expect("the body");
    let value = serde_json::from_slice(&bytes)
        .unwrap_or_else(|_| Value::String(String::from_utf8_lossy(&bytes).into_owned()));
    (status, value, headers)
}

fn task() -> Value {
    json!({"name": "Task",
        "fields": [{"name": "title", "typeRef": {"name": "string"}, "required": true}],
        "behaviors": [{"name": "Workflow", "field": "status", "config": {
            "states": ["todo", "done"], "transitions": [{"from": "todo", "to": "done"}]}}]})
}

async fn published(app: &axum::Router) {
    let (status, body, _) = send(
        app,
        "POST",
        "/namespaces/default/schemas",
        &[],
        Some(task()),
    )
    .await;
    assert_eq!(status, 200, "{body}");
    let (status, body, _) = send(
        app,
        "POST",
        "/namespaces/default/schemas/Task/publish",
        &[],
        None,
    )
    .await;
    assert_eq!(status, 200, "{body}");
}

#[tokio::test(flavor = "multi_thread")]
async fn the_routes_serve_in_process_as_the_callers_headers_say() {
    let (app, _) = app();
    published(&app).await;
    let (status, created, headers) = send(
        &app,
        "POST",
        "/namespaces/default/schemas/Task/instances",
        &[(SUBJECT_HEADER, "alice"), ("x-request-id", "r-7")],
        Some(json!({"id": "t1", "data": {"title": "Desk"}})),
    )
    .await;
    assert_eq!(status, 201, "{created}");
    assert_eq!(created["meta"]["requestId"], "r-7");
    assert_eq!(
        headers.get("etag").and_then(|v| v.to_str().ok()),
        Some("\"1\"")
    );
    let (status, got, _) = send(
        &app,
        "GET",
        "/namespaces/default/schemas/Task/instances/t1",
        &[],
        None,
    )
    .await;
    assert_eq!(status, 200);
    assert_eq!(got["data"]["status"], "todo");
    let (status, missing, _) = send(&app, "GET", "/nowhere", &[], None).await;
    assert_eq!((status, missing["code"].as_str()), (404, Some("not_found")));

    // With no default caller, a request that names none is 401.
    let dev = Arc::new(Mutex::new(Dev::memory().expect("SQLite opens")));
    let closed = router(dev, Options::new(dev_callers(None)));
    let (status, refused, _) = send(&closed, "GET", "/namespaces/default/schemas", &[], None).await;
    assert_eq!(
        (status, refused["code"].as_str()),
        (401, Some("unauthorized"))
    );
}

fn event(dev: &Arc<Mutex<Dev>>, id: &str) {
    let mut dev = dev.lock().expect("the host");
    let store = dev.store();
    store.begin().expect("begun");
    store
        .apply(&Unit {
            signals: Vec::new(),
            fresh: Vec::new(),
            writes: vec![StoreWrite::Event {
                type_name: "Task".into(),
                id: id.into(),
                use_id: "Schedules".into(),
                kind: "run".into(),
                at: 1_767_225_600_000,
                payload: json!({}),
            }],
        })
        .expect("the event applies");
    store.commit().expect("committed");
}

async fn next(frames: &mut axum::body::BodyDataStream) -> String {
    let frame = tokio::time::timeout(Duration::from_secs(5), frames.next())
        .await
        .expect("a frame in time")
        .expect("a frame")
        .expect("its bytes");
    String::from_utf8(frame.to_vec()).expect("text")
}

#[tokio::test(flavor = "multi_thread")]
async fn the_event_stream_sends_from_its_cursor_then_ready_then_what_comes() {
    let (app, dev) = app();
    published(&app).await;
    event(&dev, "t1");
    event(&dev, "t2");
    let request = http::Request::builder()
        .uri("/namespaces/default/events?after=1")
        .header("accept", "text/event-stream")
        .body(Body::empty())
        .expect("a request");
    let response = app.clone().oneshot(request).await.expect("an answer");
    assert_eq!(response.status(), 200);
    assert_eq!(
        response
            .headers()
            .get("content-type")
            .and_then(|v| v.to_str().ok()),
        Some("text/event-stream")
    );
    let mut frames = response.into_body().into_data_stream();
    let first = next(&mut frames).await;
    assert!(first.starts_with("id: 2\ndata: {"), "{first}");
    assert!(first.contains("\"instanceId\":\"t2\""), "{first}");
    assert_eq!(
        next(&mut frames).await,
        "id: 2\nevent: ready\ndata: {\"cursor\":2}\n\n"
    );
    // What is written while it waits reaches it, and while nothing comes
    // it beats.
    event(&dev, "t3");
    let third = next(&mut frames).await;
    assert!(third.starts_with("id: 3\n"), "{third}");
    assert_eq!(next(&mut frames).await, ": heartbeat\n\n");
}

#[tokio::test(flavor = "multi_thread")]
async fn a_write_the_host_serves_wakes_a_waiting_stream_before_its_poll() {
    let dev = Arc::new(Mutex::new(
        Dev::memory()
            .expect("SQLite opens")
            .with_clock(|| 1_767_225_600_000),
    ));
    // A poll and a heartbeat no test waits out.
    let mut options = Options::new(dev_callers(Some(Caller::new("developer", ["Task"]))));
    options.poll = Duration::from_secs(600);
    options.heartbeat = Duration::from_secs(600);
    let app = router(Arc::clone(&dev), options);
    published(&app).await;
    let request = http::Request::builder()
        .uri("/namespaces/default/events?after=head")
        .header("accept", "text/event-stream")
        .body(Body::empty())
        .expect("a request");
    let response = app.clone().oneshot(request).await.expect("an answer");
    let mut frames = response.into_body().into_data_stream();
    assert!(next(&mut frames).await.contains("event: ready"));

    // The stream is pulled, finds nothing and waits. An event written
    // around the host, as another process would write it, wakes nothing;
    // the create the host then serves wakes the stream, which reads the
    // queue and finds it.
    let waiting = tokio::spawn(async move { next(&mut frames).await });
    tokio::time::sleep(Duration::from_millis(200)).await;
    event(&dev, "t9");
    let (status, created, _) = send(
        &app,
        "POST",
        "/namespaces/default/schemas/Task/instances",
        &[],
        Some(json!({"id": "t1", "data": {"title": "Desk"}})),
    )
    .await;
    assert_eq!(status, 201, "{created}");
    let woken = waiting.await.expect("the stream's pull");
    assert!(woken.contains("\"instanceId\":\"t9\""), "{woken}");
}

// note is a type whose rows hold a conversation (Comments, D77).
fn note() -> Value {
    json!({"name": "Note",
        "fields": [{"name": "title", "typeRef": {"name": "string"}, "required": true}],
        "behaviors": [{"name": "Comments", "config": {"composeTimeoutMs": 5000}}]})
}

// frame_data is a frame's event name and its data as JSON.
fn frame_data(frame: &str) -> (Option<&str>, Value) {
    let event = frame.lines().find_map(|line| line.strip_prefix("event: "));
    let data = frame
        .lines()
        .find_map(|line| line.strip_prefix("data: "))
        .map(|text| serde_json::from_str(text).expect("JSON"))
        .unwrap_or(Value::Null);
    (event, data)
}

#[tokio::test(flavor = "multi_thread")]
async fn a_stream_opened_with_signals_sends_a_drafts_chunks_and_a_callers_typing() {
    let (app, _) = app();
    for (path, body) in [
        ("/namespaces/default/schemas", Some(note())),
        ("/namespaces/default/schemas/Note/publish", None),
        (
            "/namespaces/default/schemas/Note/instances",
            Some(json!({"id": "n1", "data": {"title": "Plan"}})),
        ),
    ] {
        let (status, answer, _) = send(&app, "POST", path, &[], body).await;
        assert!(status < 300, "{path}: {answer}");
    }
    // A reader opens the stream with signals before it reads.
    let request = http::Request::builder()
        .uri("/namespaces/default/events?after=head&signals=1&schema=Note")
        .header("accept", "text/event-stream")
        .header(SUBJECT_HEADER, "carol")
        .body(Body::empty())
        .expect("a request");
    let response = app.clone().oneshot(request).await.expect("an answer");
    assert_eq!(response.status(), 200);
    let mut frames = response.into_body().into_data_stream();
    assert!(next(&mut frames).await.contains("event: ready"));

    let bob = [(SUBJECT_HEADER, "bob")];
    let operation =
        |name: &str| format!("/namespaces/default/schemas/Note/instances/n1/operations/{name}");
    let (status, begun, _) = send(&app, "POST", &operation("begin"), &bob, Some(json!({}))).await;
    assert_eq!(status, 200, "{begun}");
    assert_eq!(begun["data"]["state"], "composing");
    let (status, appended, _) = send(
        &app,
        "POST",
        &operation("appendDraft"),
        &bob,
        Some(json!({"message": 1, "text": "Half a th"})),
    )
    .await;
    assert_eq!(status, 200, "{appended}");
    assert_eq!(
        appended["data"],
        json!({"message": 1, "offset": 0, "length": 9})
    );
    let chunk = next(&mut frames).await;
    let (event, data) = frame_data(&chunk);
    assert_eq!(event, Some("signal"), "{chunk}");
    assert!(!chunk.contains("id: "), "a signal has no id: {chunk}");
    assert_eq!(
        data,
        json!({"namespace": "default", "schema": "Note", "instanceId": "n1", "behavior": "Comments",
            "name": "draft", "data": {"message": 1, "offset": 0, "text": "Half a th"},
            "from": "bob", "at": 1_767_225_600_000_i64})
    );

    // A caller's typing reaches the stream; a draft is no caller's to send,
    // and data its schema refuses is refused.
    let signal = |name: &str| {
        format!("/namespaces/default/schemas/Note/instances/n1/signals/Comments/{name}")
    };
    let (status, _, _) = send(
        &app,
        "POST",
        &signal("typing"),
        &bob,
        Some(json!({"thread": 1})),
    )
    .await;
    assert_eq!(status, 204);
    let typed = next(&mut frames).await;
    let (event, data) = frame_data(&typed);
    assert_eq!(event, Some("signal"));
    assert_eq!(
        (
            data["name"].as_str(),
            data["data"].clone(),
            data["from"].as_str()
        ),
        (Some("typing"), json!({"thread": 1}), Some("bob"))
    );
    let (status, refused, _) = send(&app, "POST", &signal("draft"), &bob, Some(json!({}))).await;
    assert_eq!(
        (status, refused["code"].as_str()),
        (403, Some("forbidden")),
        "{refused}"
    );
    let (status, refused, _) = send(
        &app,
        "POST",
        &signal("viewing"),
        &bob,
        Some(json!({"x": 1})),
    )
    .await;
    assert_eq!(
        (status, refused["code"].as_str()),
        (400, Some("invalid_argument")),
        "{refused}"
    );
    let (status, missing, _) = send(
        &app,
        "POST",
        "/namespaces/default/schemas/Note/instances/n9/signals/Comments/typing",
        &bob,
        None,
    )
    .await;
    assert_eq!(status, 404, "{missing}");

    // The draft finishes into a posted message, whose body the draft is.
    let (status, finished, _) = send(
        &app,
        "POST",
        &operation("finish"),
        &bob,
        Some(json!({"message": 1})),
    )
    .await;
    assert_eq!(status, 200, "{finished}");
    assert_eq!(
        (
            finished["data"]["state"].as_str(),
            finished["data"]["body"].as_str()
        ),
        (Some("posted"), Some("Half a th"))
    );
    let (_, read, _) = send(
        &app,
        "GET",
        "/namespaces/default/schemas/Note/instances/n1",
        &[(SUBJECT_HEADER, "carol")],
        None,
    )
    .await;
    assert_eq!(read["data"]["commentsMessages"], 1, "{read}");
}

#[tokio::test]
async fn a_custom_mcp_name_does_not_change_the_hosts_tool_errors() {
    use superschematic_http_runtime::mcp::ServerInfo;
    use superschematic_rules_runtime::{server as runtime, Runtime};

    let authenticate = dev_callers(Some(Caller::new("developer", ["Task"])));
    let server_info = ServerInfo::new("custom", "1");
    let development = router(
        Arc::new(Mutex::new(Dev::memory().expect("development store"))),
        Options {
            server_info: server_info.clone(),
            ..Options::new(authenticate.clone())
        },
    );
    let runtime = runtime::router(
        Arc::new(Mutex::new(
            Runtime::open(":memory:").expect("runtime store"),
        )),
        runtime::Options {
            server_info,
            ..runtime::Options::new(authenticate)
        },
    );
    for (app, mode) in [(development, "development"), (runtime, "runtime")] {
        let (status, answer, _) = send(
            &app,
            "POST",
            "/namespaces/default/mcp",
            &[("accept", "application/json, text/event-stream")],
            Some(json!({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                "params": {"name": "missing", "arguments": {}}})),
        )
        .await;
        assert_eq!(status, 200, "{answer}");
        let message = mcp_message(&answer);
        assert_eq!(message["error"]["code"], -32602, "{message}");
        assert_eq!(
            message["error"]["message"],
            format!("{mode} mode has no tool \"missing\"")
        );
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn the_mcp_endpoint_lists_and_calls_the_callers_tools() {
    let (app, _) = app();
    published(&app).await;
    for (path, body) in [
        ("/namespaces/default/schemas", Some(note())),
        ("/namespaces/default/schemas/Note/publish", None),
    ] {
        let (status, answer, _) = send(&app, "POST", path, &[], body).await;
        assert_eq!(status, 200, "{path}: {answer}");
    }
    let rpc = |id: i64, method: &str, params: Value| json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params});
    let accept = [("accept", "application/json, text/event-stream")];
    let (status, initialized, _) = send(
        &app,
        "POST",
        "/namespaces/default/mcp",
        &accept,
        Some(rpc(
            1,
            "initialize",
            json!({"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "test", "version": "1"}}),
        )),
    )
    .await;
    assert_eq!(status, 200);
    let text = initialized.as_str().unwrap_or_default().to_owned();
    assert!(text.contains("superschematic-dev"), "{text}");
    let message = |text: &str| -> Value {
        let data = text
            .lines()
            .find_map(|line| line.strip_prefix("data: "))
            .expect("a message");
        serde_json::from_str(data).expect("JSON-RPC")
    };
    let (_, listed, _) = send(
        &app,
        "POST",
        "/namespaces/default/mcp",
        &accept,
        Some(rpc(2, "tools/list", json!({}))),
    )
    .await;
    let listed = message(listed.as_str().unwrap_or_default());
    let tools = listed["result"]["tools"].as_array().expect("tools");
    let annotations_of = |name: &str| -> Value {
        tools
            .iter()
            .find(|tool| tool["name"] == name)
            .unwrap_or_else(|| panic!("tool {name} missing"))["annotations"]
            .clone()
    };
    let read_only =
        json!({"readOnlyHint": true, "destructiveHint": false, "idempotentHint": false});
    let write = json!({"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false});
    for name in [
        "list_schemas",
        "describe_schema",
        "task_get",
        "task_list",
        "note_list_messages",
    ] {
        assert_eq!(annotations_of(name), read_only, "{name}");
    }
    for name in [
        "define_schema",
        "publish_schema",
        "task_create",
        "task_update",
        "task_delete",
        "task_transition",
        "note_post",
        "note_mark_read",
    ] {
        assert_eq!(annotations_of(name), write, "{name}");
    }
    let (_, called, _) = send(
        &app,
        "POST",
        "/namespaces/default/mcp",
        &accept,
        Some(rpc(
            3,
            "tools/call",
            json!({"name": "task_create", "arguments": {"data": {"id": "t1", "title": "Desk"}}}),
        )),
    )
    .await;
    let called = message(called.as_str().unwrap_or_default());
    assert_eq!(
        called["result"]["structuredContent"]["status"], "todo",
        "{called}"
    );
    let (_, refused, _) = send(
        &app,
        "POST",
        "/namespaces/default/mcp",
        &accept,
        Some(rpc(
            4,
            "tools/call",
            json!({"name": "task_create", "arguments": {"data": {"id": "t1", "title": "Again"}}}),
        )),
    )
    .await;
    let refused = message(refused.as_str().unwrap_or_default());
    assert_eq!(refused["result"]["isError"], true, "{refused}");
    assert_eq!(refused["result"]["structuredContent"]["code"], "conflict");
}

/// acme.Rating's declaration, its `rate` asking `always` as acme's policy
/// spells it, with `rate`'s policy set to `invocation` when given.
fn rating(invocation: Option<&str>) -> Value {
    let text = std::fs::read_to_string(concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../testdata/rules/acme-rating.transcript.json"
    ))
    .expect("the acme.Rating transcript");
    let transcript: Value = serde_json::from_str(&text).expect("JSON");
    let mut declared = transcript["declarations"][0].clone();
    if let Some(invocation) = invocation {
        declared["operations"][0]["invocationPolicy"] = json!(invocation);
    }
    declared
}

/// acme.Rating's declaration with `rate`'s invocation policy `ask`.
fn asking_rating() -> Value {
    rating(Some("ask"))
}

/// acme's invocation policy, as its extension registers it: `confirm`,
/// `never` by default, `always` confirmed.
fn acme_policy() -> superschematic_rules_handler::InvocationPolicy {
    superschematic_rules_handler::InvocationPolicy {
        extension: "acme".into(),
        key: "confirm".into(),
        values: vec!["never".into(), "always".into()],
        default: "never".into(),
        confirm: vec!["always".into()],
    }
}

/// A server over a store of Product, rated by acme.Rating, whose
/// confirmations read `clock` (Unix milliseconds) and the product p1.
async fn rating_app(clock: Arc<std::sync::atomic::AtomicU64>) -> axum::Router {
    rating_app_under(asking_rating(), None, clock).await
}

/// A server over a store of Product, rated by acme.Rating as `declared`
/// declares it, its tools under `policy` when given, whose confirmations
/// read `clock` (Unix milliseconds), and the product p1.
async fn rating_app_under(
    declared: Value,
    policy: Option<superschematic_rules_handler::InvocationPolicy>,
    clock: Arc<std::sync::atomic::AtomicU64>,
) -> axum::Router {
    use std::sync::atomic::Ordering;
    use superschematic_http_runtime::mcp::Confirmations;
    use superschematic_rules_dev::SqliteStore;
    use superschematic_rules_handler::Declarations;

    let core = superschematic_rules_behaviors::core_declaring(std::slice::from_ref(&declared))
        .expect("the core runs acme.Rating");
    let mut declarations = Declarations::ported_with(&[declared]).expect("the files read");
    if let Some(policy) = policy {
        declarations = declarations
            .with_invocation_policy(policy)
            .expect("the policy is well formed");
    }
    let store = SqliteStore::memory(&declarations).expect("SQLite opens");
    let dev = Arc::new(Mutex::new(
        Dev::over(core, declarations, store).with_clock(|| 1_767_225_600_000),
    ));
    let confirmations = Confirmations::new(&[7u8; 32])
        .expect("a key")
        .with_clock(Arc::new(move || clock.load(Ordering::SeqCst)));
    let options = Options::new(dev_callers(Some(Caller::new("developer", ["Product"]))))
        .with_confirmations(confirmations);
    let app = router(dev, options);
    let product = json!({"name": "Product",
        "fields": [{"name": "title", "typeRef": {"name": "string"}}],
        "behaviors": [{"name": "acme.Rating", "config": {"maxStars": 5}}]});
    for (path, body) in [
        ("/namespaces/default/schemas", Some(product)),
        ("/namespaces/default/schemas/Product/publish", None),
        (
            "/namespaces/default/schemas/Product/instances",
            Some(json!({"id": "p1", "data": {"title": "Desk lamp"}})),
        ),
    ] {
        let (status, answer, _) = send(&app, "POST", path, &[], body).await;
        assert!(status == 200 || status == 201, "{path}: {answer}");
    }
    app
}

/// The JSON-RPC message of an MCP answer: the one `message` event of a
/// 2025 client's stream, or a 2026-07-28 client's JSON body.
fn mcp_message(answer: &Value) -> Value {
    match answer.as_str() {
        Some(text) => {
            let data = text
                .lines()
                .find_map(|line| line.strip_prefix("data: "))
                .expect("a message");
            serde_json::from_str(data).expect("JSON-RPC")
        }
        None => answer.clone(),
    }
}

/// The result of a `tools/call` of `name` with `arguments` as `subject`,
/// from a 2025 client.
async fn call_tool(app: &axum::Router, subject: &str, name: &str, arguments: Value) -> Value {
    let (status, answer, _) = send(
        app,
        "POST",
        "/namespaces/default/mcp",
        &[
            ("accept", "application/json, text/event-stream"),
            (SUBJECT_HEADER, subject),
            ("x-superschematic-permissions", "Product"),
        ],
        Some(json!({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
            "params": {"name": name, "arguments": arguments}})),
    )
    .await;
    assert_eq!(status, 200, "{answer}");
    let message = mcp_message(&answer);
    assert!(message["result"].is_object(), "{message}");
    message["result"].clone()
}

/// How many ratings p1 holds.
async fn ratings(app: &axum::Router) -> Value {
    let summary = call_tool(
        app,
        "developer",
        "product_rating_summary",
        json!({"id": "p1"}),
    )
    .await;
    assert!(summary["isError"].is_null(), "{summary}");
    summary["structuredContent"]["ratingCount"].clone()
}

#[tokio::test(flavor = "multi_thread")]
async fn a_tool_that_asks_runs_once_with_the_token_its_first_call_answered() {
    let clock = Arc::new(std::sync::atomic::AtomicU64::new(1_767_225_600_000));
    let app = rating_app(Arc::clone(&clock)).await;

    // tools/list says which tool asks, and where its token goes.
    let (_, listed, _) = send(
        &app,
        "POST",
        "/namespaces/default/mcp",
        &[("accept", "application/json, text/event-stream")],
        Some(json!({"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}})),
    )
    .await;
    let listed = mcp_message(&listed);
    let tools = listed["result"]["tools"].as_array().expect("tools");
    let rate = tools
        .iter()
        .find(|tool| tool["name"] == "product_rate")
        .expect("product_rate");
    assert_eq!(rate["_meta"]["invocationPolicy"], "ask");
    assert_eq!(
        rate["inputSchema"]["properties"]["confirmationToken"]["type"],
        "string"
    );
    for tool in tools.iter().filter(|tool| tool["name"] != "product_rate") {
        assert_eq!(tool["_meta"]["invocationPolicy"], "auto", "{tool}");
    }

    // A read runs as called, with no confirmation.
    assert_eq!(ratings(&app).await, 0);

    let arguments = json!({"id": "p1", "params": {"stars": 4}});
    let asked = call_tool(&app, "ann", "product_rate", arguments.clone()).await;
    assert_eq!(asked["isError"], true, "{asked}");
    let required = &asked["structuredContent"];
    assert_eq!(required["status"], 428, "{asked}");
    assert_eq!(required["code"], "confirmation_required");
    assert_eq!(
        required["details"]["summary"],
        "Product: rate (product_rate) with {\"id\":\"p1\",\"params\":{\"stars\":4}}"
    );
    let token = required["details"]["confirmationToken"].clone();
    assert!(token
        .as_str()
        .is_some_and(|token| token.starts_with("v1.token.")));
    assert_eq!(ratings(&app).await, 0, "asking runs nothing");

    // Another caller's call, or the same caller's with other arguments, does
    // not redeem it, and does not spend it.
    let mut confirmed = arguments.clone();
    confirmed["confirmationToken"] = token.clone();
    let other = call_tool(&app, "ben", "product_rate", confirmed.clone()).await;
    assert_eq!(other["structuredContent"]["details"]["refused"], "mismatch");
    let mut changed = confirmed.clone();
    changed["params"]["stars"] = json!(5);
    let changed = call_tool(&app, "ann", "product_rate", changed).await;
    assert_eq!(
        changed["structuredContent"]["details"]["refused"],
        "mismatch"
    );
    let mut forged = arguments.clone();
    forged["confirmationToken"] = json!("v1.token.1.AAAA.BBBB.CCCC");
    let forged = call_tool(&app, "ann", "product_rate", forged).await;
    assert_eq!(forged["structuredContent"]["details"]["refused"], "invalid");
    assert_eq!(ratings(&app).await, 0);

    let rated = call_tool(&app, "ann", "product_rate", confirmed.clone()).await;
    assert!(rated["isError"].is_null(), "{rated}");
    assert_eq!(rated["structuredContent"]["ratingCount"], 1, "{rated}");
    assert_eq!(ratings(&app).await, 1);

    // The token is spent: the same call asks again.
    let again = call_tool(&app, "ann", "product_rate", confirmed).await;
    assert_eq!(again["structuredContent"]["code"], "confirmation_required");
    assert_eq!(again["structuredContent"]["details"]["refused"], "used");
    assert_eq!(ratings(&app).await, 1);
}

#[tokio::test(flavor = "multi_thread")]
async fn an_expired_confirmation_runs_nothing_and_a_bad_call_is_refused_unasked() {
    use std::sync::atomic::Ordering;
    let clock = Arc::new(std::sync::atomic::AtomicU64::new(1_767_225_600_000));
    let app = rating_app(Arc::clone(&clock)).await;
    let arguments = json!({"id": "p1", "params": {"stars": 4}});
    let asked = call_tool(&app, "ann", "product_rate", arguments.clone()).await;
    let mut confirmed = arguments;
    confirmed["confirmationToken"] =
        asked["structuredContent"]["details"]["confirmationToken"].clone();
    // Ten minutes and a second later.
    clock.fetch_add(601_000, Ordering::SeqCst);
    let late = call_tool(&app, "ann", "product_rate", confirmed).await;
    assert_eq!(late["structuredContent"]["code"], "confirmation_required");
    assert_eq!(late["structuredContent"]["details"]["refused"], "expired");
    assert_eq!(ratings(&app).await, 0);

    // A call that makes no request is refused before anyone is asked (D98).
    let bad = call_tool(&app, "ann", "product_rate", json!({"params": {"stars": 4}})).await;
    assert_eq!(bad["isError"], true, "{bad}");
    assert_eq!(bad["structuredContent"]["status"], 400, "{bad}");
    assert!(bad["structuredContent"]["details"]["confirmationToken"].is_null());
}

#[tokio::test(flavor = "multi_thread")]
async fn a_client_that_elicits_is_asked_in_band_and_the_call_runs_on_accept() {
    let clock = Arc::new(std::sync::atomic::AtomicU64::new(1_767_225_600_000));
    let app = rating_app(clock).await;
    let call = |more: Value| {
        let mut params = json!({
            "name": "product_rate",
            "arguments": {"id": "p1", "params": {"stars": 3}},
            "_meta": {
                "io.modelcontextprotocol/protocolVersion": "2026-07-28",
                "io.modelcontextprotocol/clientInfo": {"name": "t", "version": "1"},
                "io.modelcontextprotocol/clientCapabilities": {"elicitation": {"form": {}}},
            },
        });
        for (key, value) in more.as_object().into_iter().flatten() {
            params[key] = value.clone();
        }
        let app = app.clone();
        async move {
            let (status, answer, _) = send(
                &app,
                "POST",
                "/namespaces/default/mcp",
                &[
                    ("accept", "application/json, text/event-stream"),
                    ("mcp-protocol-version", "2026-07-28"),
                    (SUBJECT_HEADER, "ann"),
                ],
                Some(json!({"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})),
            )
            .await;
            assert_eq!(status, 200, "{answer}");
            mcp_message(&answer)["result"].clone()
        }
    };
    let asked = call(json!({})).await;
    assert_eq!(asked["resultType"], "input_required", "{asked}");
    assert_eq!(
        asked["inputRequests"]["confirm"]["method"],
        "elicitation/create"
    );
    assert_eq!(ratings(&app).await, 0);
    let declined = call(json!({
        "inputResponses": {"confirm": {"action": "decline"}},
        "requestState": asked["requestState"],
    }))
    .await;
    assert_eq!(
        declined["structuredContent"]["code"], "confirmation_declined",
        "{declined}"
    );
    assert_eq!(ratings(&app).await, 0);
    let asked = call(json!({})).await;
    let accepted = call(json!({
        "inputResponses": {"confirm": {"action": "accept"}},
        "requestState": asked["requestState"],
    }))
    .await;
    assert_eq!(
        accepted["structuredContent"]["ratingCount"], 1,
        "{accepted}"
    );
    assert_eq!(ratings(&app).await, 1);
}

/// With acme's policy registered, acme.Rating's own `always` confirms,
/// every tool carries the policy under acme's key with its default, and a
/// value acme's policy does not confirm runs as called (the core's policy,
/// which does not hold `never`, would ask).
#[tokio::test(flavor = "multi_thread")]
async fn an_extensions_registered_policy_is_honored() {
    let clock = Arc::new(std::sync::atomic::AtomicU64::new(1_767_225_600_000));
    let app = rating_app_under(rating(None), Some(acme_policy()), Arc::clone(&clock)).await;
    let (_, listed, _) = send(
        &app,
        "POST",
        "/namespaces/default/mcp",
        &[("accept", "application/json, text/event-stream")],
        Some(json!({"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}})),
    )
    .await;
    let listed = mcp_message(&listed);
    for tool in listed["result"]["tools"].as_array().expect("tools") {
        let expected = if tool["name"] == "product_rate" {
            json!({"confirm": "always"})
        } else {
            json!({"confirm": "never"})
        };
        assert_eq!(tool["_meta"], expected, "{tool}");
    }
    let arguments = json!({"id": "p1", "params": {"stars": 4}});
    let asked = call_tool(&app, "ann", "product_rate", arguments.clone()).await;
    assert_eq!(
        asked["structuredContent"]["code"], "confirmation_required",
        "{asked}"
    );
    assert_eq!(ratings(&app).await, 0);
    let mut confirmed = arguments;
    confirmed["confirmationToken"] =
        asked["structuredContent"]["details"]["confirmationToken"].clone();
    let rated = call_tool(&app, "ann", "product_rate", confirmed).await;
    assert_eq!(rated["structuredContent"]["ratingCount"], 1, "{rated}");

    let app = rating_app_under(rating(Some("never")), Some(acme_policy()), clock).await;
    let rated = call_tool(
        &app,
        "ann",
        "product_rate",
        json!({"id": "p1", "params": {"stars": 2}}),
    )
    .await;
    assert!(rated["isError"].is_null(), "{rated}");
    assert_eq!(rated["structuredContent"]["ratingCount"], 1, "{rated}");
}
