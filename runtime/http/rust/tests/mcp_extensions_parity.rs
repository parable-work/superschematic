use async_trait::async_trait;
use bytes::Bytes;
use http::header::CONTENT_TYPE;
use http::{Request, StatusCode};
use serde::Deserialize;
use serde_json::{json, Map, Value};
use std::collections::HashMap;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use superschematic_http_runtime::mcp::{
    related_task_meta, serve, sign_standard_webhook, validate_webhook_callback_url,
    verify_standard_webhook, CallOutcome, EventDefinition, MemoryEventStore, MemoryTaskStore,
    Options, ServerInfo, TaskToolConfig, Tool, ToolError, ToolSet, MCP_EVENTS_EXTENSION,
    MCP_RELATED_TASK_KEY, MCP_TASKS_EXTENSION,
};

fn testdata_path(file: &str) -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../testdata")
        .join(file)
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct TasksCorpus {
    tools: Vec<CorpusTool>,
    scenarios: Vec<TaskScenario>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct CorpusTool {
    name: String,
    description: Option<String>,
    input_schema: Value,
    task: TaskToolConfig,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct SetInputRequiredSpec {
    task_ref: String,
    input_requests: Map<String, Value>,
    status_message: Option<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct CompleteTaskSpec {
    task_ref: String,
    result: Map<String, Value>,
    status_message: Option<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct TaskScenario {
    name: String,
    caller: String,
    method: String,
    #[serde(default)]
    client_tasks_extension: bool,
    advance_ms: Option<u64>,
    set_input_required: Option<SetInputRequiredSpec>,
    complete_task: Option<CompleteTaskSpec>,
    params: Option<Map<String, Value>>,
    task_ref: Option<String>,
    input_responses: Option<Map<String, Value>>,
    expect_status: u16,
    expect_result_type: Option<String>,
    expect_extension: Option<String>,
    expect_tool_error_code: Option<String>,
    expect_structured_content: Option<Value>,
    expect_task_status: Option<String>,
    expect_poll_interval_ms: Option<u64>,
    expect_ttl_ms: Option<u64>,
    expect_same_task_id_as: Option<String>,
    expect_task_result_structured: Option<Value>,
    expect_rpc_error_code: Option<i64>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct EventsCorpus {
    definitions: Vec<EventDefinition>,
    standard_webhook_vectors: Vec<WebhookVector>,
    ssrf_cases: Vec<SsrfCase>,
    published_events: Vec<PublishedEvent>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct WebhookVector {
    name: String,
    secret: String,
    webhook_id: String,
    timestamp: i64,
    body: String,
    expected_signature: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct SsrfCase {
    url: String,
    allowed: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct PublishedEvent {
    event_id: String,
    name: String,
    timestamp: String,
    data: Value,
    allowed_callers: Vec<String>,
}

struct ParityToolSet {
    tools: Vec<Tool>,
    configs: HashMap<String, TaskToolConfig>,
}

#[async_trait]
impl ToolSet for ParityToolSet {
    async fn list(&self) -> Result<Vec<Tool>, ToolError> {
        Ok(self.tools.clone())
    }

    async fn call(
        &self,
        _name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<CallOutcome, ToolError> {
        let mut out = arguments.clone();
        out.insert("sync".to_owned(), Value::Bool(true));
        Ok(CallOutcome::Result(Value::Object(out)))
    }

    async fn task_config(&self, name: &str) -> Result<Option<TaskToolConfig>, ToolError> {
        Ok(self.configs.get(name).cloned())
    }
}

fn modern_request(
    id: i64,
    method: &str,
    mut params: Map<String, Value>,
    tasks_ext: bool,
) -> Request<Bytes> {
    let mut caps = Map::new();
    if tasks_ext {
        caps.insert("extensions".to_owned(), json!({ MCP_TASKS_EXTENSION: {} }));
    }
    params.insert(
        "_meta".to_owned(),
        json!({
            "io.modelcontextprotocol/protocolVersion": "2026-07-28",
            "io.modelcontextprotocol/clientInfo": { "name": "parity-client", "version": "1.0.0" },
            "io.modelcontextprotocol/clientCapabilities": Value::Object(caps),
        }),
    );
    let body = json!({
        "jsonrpc": "2.0",
        "id": id,
        "method": method,
        "params": Value::Object(params),
    });
    Request::builder()
        .method("POST")
        .uri("https://example.test/api/mcp")
        .header(CONTENT_TYPE, "application/json")
        .header("mcp-protocol-version", "2026-07-28")
        .header("mcp-method", method)
        .body(Bytes::from(body.to_string()))
        .unwrap()
}

#[tokio::test]
async fn mcp_tasks_parity_corpus() {
    let raw = std::fs::read_to_string(testdata_path("mcp_tasks_parity.json")).unwrap();
    let corpus: TasksCorpus = serde_json::from_str(&raw).unwrap();

    // 2026-07-28T00:00:00.000Z in ms
    let clock_ms = Arc::new(AtomicU64::new(1_785_196_800_000));
    let seq = Arc::new(AtomicU64::new(0));
    let clock_clone = Arc::clone(&clock_ms);
    let seq_clone = Arc::clone(&seq);

    let store = Arc::new(
        MemoryTaskStore::new()
            .with_clock(Arc::new(move || clock_clone.load(Ordering::SeqCst)))
            .with_id_generator(Arc::new(move || {
                format!("tsk_{}", seq_clone.fetch_add(1, Ordering::SeqCst) + 1)
            })),
    );

    let rel = related_task_meta("tsk_1");
    assert_eq!(
        rel.get(MCP_RELATED_TASK_KEY),
        Some(&json!({"taskId": "tsk_1"}))
    );

    let mut tools = Vec::new();
    let mut configs = HashMap::new();
    for t in corpus.tools {
        tools.push(Tool {
            name: t.name.clone(),
            title: None,
            description: t.description,
            input_schema: t.input_schema,
            annotations: None,
            meta: None,
        });
        configs.insert(t.name, t.task);
    }
    let tool_set = ParityToolSet { tools, configs };
    let mut captured: HashMap<String, String> = HashMap::new();

    for (idx, sc) in corpus.scenarios.into_iter().enumerate() {
        if let Some(adv) = sc.advance_ms {
            clock_ms.fetch_add(adv, Ordering::SeqCst);
        }
        if let Some(req) = sc.set_input_required {
            let tid = captured.get(&req.task_ref).unwrap();
            store
                .set_input_required(tid, req.input_requests, req.status_message)
                .unwrap();
        }
        if let Some(comp) = sc.complete_task {
            let tid = captured.get(&comp.task_ref).unwrap();
            store
                .complete(tid, comp.result, comp.status_message)
                .unwrap();
        }
        let mut params = sc.params.unwrap_or_default();
        if let Some(ref tref) = sc.task_ref {
            params.insert(
                "taskId".to_owned(),
                Value::String(captured.get(tref).unwrap().clone()),
            );
        }
        if let Some(responses) = sc.input_responses {
            params.insert("inputResponses".to_owned(), Value::Object(responses));
        }
        let req = modern_request(
            (idx + 1) as i64,
            &sc.method,
            params,
            sc.client_tasks_extension,
        );
        let opts = Options::new(ServerInfo::new("parity-api", "1.0.0"))
            .with_caller(&sc.caller)
            .with_tasks(Arc::clone(&store) as Arc<_>);
        let res = serve(&req, &tool_set, &opts).await;
        assert_eq!(res.status().as_u16(), sc.expect_status, "{}", sc.name);
        let body: Value = serde_json::from_slice(res.body()).unwrap();

        if let Some(code) = sc.expect_rpc_error_code {
            assert_eq!(body["error"]["code"].as_i64(), Some(code), "{}", sc.name);
            continue;
        }
        assert!(body.get("error").is_none(), "{}: {:?}", sc.name, body);
        let result = &body["result"];
        if let Some(rt) = sc.expect_result_type {
            assert_eq!(
                result["resultType"].as_str(),
                Some(rt.as_str()),
                "{}",
                sc.name
            );
        }
        if let Some(ext) = sc.expect_extension {
            assert!(
                result["capabilities"]["extensions"].get(&ext).is_some(),
                "{}: missing extension {ext}",
                sc.name
            );
        }
        if let Some(code) = sc.expect_tool_error_code {
            assert_eq!(result["isError"], Value::Bool(true), "{}", sc.name);
            assert_eq!(
                result["structuredContent"]["code"].as_str(),
                Some(code.as_str()),
                "{}",
                sc.name
            );
        }
        if let Some(expected_sc) = sc.expect_structured_content {
            assert_eq!(result["structuredContent"], expected_sc, "{}", sc.name);
        }
        if let Some(st) = sc.expect_task_status {
            assert_eq!(result["status"].as_str(), Some(st.as_str()), "{}", sc.name);
        }
        if let Some(poll) = sc.expect_poll_interval_ms {
            assert_eq!(result["pollIntervalMs"].as_u64(), Some(poll), "{}", sc.name);
        }
        if let Some(ttl) = sc.expect_ttl_ms {
            assert_eq!(result["ttlMs"].as_u64(), Some(ttl), "{}", sc.name);
        }
        if let Some(tid) = result["taskId"].as_str() {
            captured.insert(sc.name.clone(), tid.to_owned());
        }
        if let Some(ref other) = sc.expect_same_task_id_as {
            assert_eq!(
                result["taskId"].as_str(),
                captured.get(other).map(String::as_str),
                "{}",
                sc.name
            );
        }
        if let Some(expected_res) = sc.expect_task_result_structured {
            assert_eq!(
                result["result"]["structuredContent"], expected_res,
                "{}",
                sc.name
            );
        }
    }
}

#[tokio::test]
async fn mcp_events_parity_corpus() {
    let raw = std::fs::read_to_string(testdata_path("mcp_events_parity.json")).unwrap();
    let corpus: EventsCorpus = serde_json::from_str(&raw).unwrap();

    // 1. Standard Webhooks golden vectors
    for vec in &corpus.standard_webhook_vectors {
        let hdrs = sign_standard_webhook(
            &vec.secret,
            &vec.webhook_id,
            vec.timestamp,
            vec.body.as_bytes(),
        )
        .unwrap();
        assert_eq!(
            hdrs.webhook_signature, vec.expected_signature,
            "{}",
            vec.name
        );
        let mut map = HashMap::new();
        map.insert("webhook-id".to_owned(), hdrs.webhook_id);
        map.insert("webhook-timestamp".to_owned(), hdrs.webhook_timestamp);
        map.insert("webhook-signature".to_owned(), hdrs.webhook_signature);
        assert!(verify_standard_webhook(
            &vec.secret,
            &map,
            vec.body.as_bytes(),
            vec.timestamp + 60,
            300
        ));
        assert!(!verify_standard_webhook(
            &vec.secret,
            &map,
            vec.body.as_bytes(),
            vec.timestamp + 301,
            300
        ));
        let tampered = format!("{} ", vec.body);
        assert!(!verify_standard_webhook(
            &vec.secret,
            &map,
            tampered.as_bytes(),
            vec.timestamp,
            300
        ));
    }

    // 2. SSRF cases
    for tc in &corpus.ssrf_cases {
        let res = validate_webhook_callback_url(&tc.url, false);
        assert_eq!(res.is_ok(), tc.allowed, "url={}", tc.url);
    }

    // 3. Full JSON-RPC event flows
    let store = Arc::new(
        MemoryEventStore::new(corpus.definitions)
            .with_max_retained(2)
            .with_webhook_max_ttl_seconds(3600)
            .with_clock(Arc::new(|| 1_785_196_800_000)) // 2026-07-28T00:00:00.000Z
            .with_authorizer(Arc::new(|caller, def| {
                caller == "user:alice" || def.name == "ticket.changed"
            })),
    );
    let tool_set = ParityToolSet {
        tools: Vec::new(),
        configs: HashMap::new(),
    };

    let call = |caller: &str, method: &str, params: Value| {
        let store = Arc::clone(&store);
        let tool_set = &tool_set;
        let caller = caller.to_owned();
        let method = method.to_owned();
        async move {
            let map = params.as_object().cloned().unwrap_or_default();
            let req = modern_request(1, &method, map, false);
            let opts = Options::new(ServerInfo::new("events-api", "1.0.0"))
                .with_caller(&caller)
                .with_events(store as Arc<_>);
            serve(&req, tool_set, &opts).await
        }
    };

    // discover
    let disc: Value = serde_json::from_slice(
        call("user:alice", "server/discover", json!({}))
            .await
            .body(),
    )
    .unwrap();
    assert_eq!(
        disc["result"]["capabilities"]["extensions"][MCP_EVENTS_EXTENSION],
        json!({"deliveryModes": ["poll", "push", "webhook"]})
    );

    // events/list
    let list_alice: Value =
        serde_json::from_slice(call("user:alice", "events/list", json!({})).await.body()).unwrap();
    assert_eq!(list_alice["result"]["events"].as_array().unwrap().len(), 2);
    let list_bob: Value =
        serde_json::from_slice(call("user:bob", "events/list", json!({})).await.body()).unwrap();
    assert_eq!(list_bob["result"]["events"].as_array().unwrap().len(), 1);

    // events/poll bootstrap
    let boot: Value = serde_json::from_slice(
        call(
            "user:alice",
            "events/poll",
            json!({"name": "ticket.changed", "cursor": null}),
        )
        .await
        .body(),
    )
    .unwrap();
    assert_eq!(boot["result"]["cursor"], json!("0"));
    assert_eq!(boot["result"]["events"], json!([]));

    // Publish events
    let [e1, e2, e3] = &corpus.published_events[0..3] else {
        panic!("expected 3 published events");
    };
    store.publish(
        &e1.name,
        e1.data.clone(),
        Some(e1.event_id.clone()),
        Some(e1.timestamp.clone()),
        e1.allowed_callers.clone(),
    );
    store.publish(
        &e2.name,
        e2.data.clone(),
        Some(e2.event_id.clone()),
        Some(e2.timestamp.clone()),
        e2.allowed_callers.clone(),
    );

    let poll_filtered: Value = serde_json::from_slice(
        call(
            "user:alice",
            "events/poll",
            json!({"name": "ticket.changed", "arguments": {"status": "closed"}, "cursor": "0"}),
        )
        .await
        .body(),
    )
    .unwrap();
    assert_eq!(
        poll_filtered["result"]["events"].as_array().unwrap().len(),
        1
    );
    assert_eq!(
        poll_filtered["result"]["events"][0]["eventId"],
        json!("evt_2")
    );

    let poll_bob: Value = serde_json::from_slice(
        call(
            "user:bob",
            "events/poll",
            json!({"name": "ticket.changed", "cursor": "0"}),
        )
        .await
        .body(),
    )
    .unwrap();
    assert_eq!(poll_bob["result"]["events"].as_array().unwrap().len(), 1);
    assert_eq!(poll_bob["result"]["events"][0]["eventId"], json!("evt_1"));

    // Evict seq 1 and 2 so min_seq = 3, then cursor "1" reports truncated=true
    store.publish(
        &e3.name,
        e3.data.clone(),
        Some(e3.event_id.clone()),
        Some(e3.timestamp.clone()),
        e3.allowed_callers.clone(),
    );
    store.publish(
        "ticket.changed",
        json!({"id": "t3", "status": "open"}),
        Some("evt_4".to_owned()),
        None,
        vec!["user:alice".to_owned()],
    );
    let poll_evicted: Value = serde_json::from_slice(
        call(
            "user:alice",
            "events/poll",
            json!({"name": "ticket.changed", "cursor": "1"}),
        )
        .await
        .body(),
    )
    .unwrap();
    assert_eq!(poll_evicted["result"]["truncated"], json!(true));
    assert_eq!(
        poll_evicted["result"]["events"][0]["eventId"],
        json!("evt_4")
    );

    // events/stream SSE frames
    let stream_res = call(
        "user:alice",
        "events/stream",
        json!({"name": "ticket.changed", "cursor": "2"}),
    )
    .await;
    assert_eq!(stream_res.status(), StatusCode::OK);
    assert_eq!(
        stream_res.headers().get(CONTENT_TYPE).unwrap(),
        "text/event-stream"
    );
    let stream_text = String::from_utf8_lossy(stream_res.body());
    assert!(stream_text.contains("notifications/events/occurrence"));
    assert!(stream_text.contains("evt_4"));
    assert!(stream_text.contains("\"resultType\":\"complete\""));

    // subscribe denied on non-webhook event
    let sub_denied: Value = serde_json::from_slice(
        call(
            "user:alice",
            "events/subscribe",
            json!({
                "name": "ticket.changed",
                "callbackUrl": "https://hooks.example.com/events",
                "secret": "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
            }),
        )
        .await
        .body(),
    )
    .unwrap();
    assert_eq!(sub_denied["error"]["code"], json!(-32602));

    // subscribe succeeds with TTL clamping + unsubscribe
    let sub_ok: Value = serde_json::from_slice(
        call(
            "user:alice",
            "events/subscribe",
            json!({
                "name": "order.shipped",
                "callbackUrl": "https://hooks.example.com/events",
                "secret": "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw",
                "ttlSeconds": 999999
            }),
        )
        .await
        .body(),
    )
    .unwrap();
    let sub_id = sub_ok["result"]["subscriptionId"].as_str().unwrap();
    assert!(sub_id.starts_with("sub_"));
    assert_eq!(
        sub_ok["result"]["expiresAt"],
        json!("2026-07-28T01:00:00.000Z")
    );

    let unsub_bob: Value = serde_json::from_slice(
        call(
            "user:bob",
            "events/unsubscribe",
            json!({"subscriptionId": sub_id}),
        )
        .await
        .body(),
    )
    .unwrap();
    assert_eq!(unsub_bob["result"]["unsubscribed"], json!(false));

    let unsub_alice: Value = serde_json::from_slice(
        call(
            "user:alice",
            "events/unsubscribe",
            json!({"subscriptionId": sub_id}),
        )
        .await
        .body(),
    )
    .unwrap();
    assert_eq!(unsub_alice["result"]["unsubscribed"], json!(true));
}
