//! The durable MCP task and event sets (#1106) on a SQLite file of the
//! test's own and, with the postgres feature, on the Postgres
//! SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL names, in a schema of the
//! test's own. Each holds the tables of `testdata/mcp/sql_create*.sql`, the
//! DDL the SQL generator writes for `@mcpTasks("tasks")`, `@queue()
//! @mcpTasks("work")`, `@mcpEvents("log")` and `@mcpEvents("subscriptions")`
//! classes, and `mcp_task_work.json` is the work queue's descriptor.
//!
//! The shared parity vectors the in-memory stores pass
//! (`runtime/http/testdata/mcp_*_parity.json`) run here through `serve`
//! against each SQL store. The log's event ids are UUIDs, so the corpus's
//! `evt_N` ids are written as a UUID that ends in N, and its
//! `allowedCallers` as the occurrence's subject, which the test's subject
//! authorizer reads. The tests beyond the vectors: the work queue's
//! messages and their worker, a task read by a second store over the same
//! database (a restart, or another replica), and a stream that waits for
//! the next occurrence and wakes when another store publishes it.

// Each scenario function walks its corpus or its steps in order, with an
// assertion per expectation.
#![allow(clippy::cognitive_complexity)]

use std::collections::HashMap;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use bytes::Bytes;
use http::header::CONTENT_TYPE;
use http::Request;
use serde::Deserialize;
use serde_json::{json, Map, Value};
use superschematic_http_runtime::mcp::{
    serve, CallOutcome, EventDefinition, EventPublish, EventSet, EventStreamRequest,
    EventSubjectAuthorizer, McpEventLogTable, McpEventSubscriptionTable, McpTaskOutcome,
    McpTaskPermissions, McpTaskProgress, McpTaskRow, McpTaskRunner, McpTaskTable, McpTaskWork,
    McpTaskWorker, Options, ServerInfo, SqlEventSet, SqlTaskSet, TaskCaller, TaskCreateRequest,
    TaskErrorPayload, TaskSet, TaskStatus, TaskToolConfig, Tool, ToolError, ToolSet,
    MCP_TASKS_EXTENSION,
};
use superschematic_http_runtime::orm::sqlite::Database;
use superschematic_http_runtime::orm::FieldKeyring;
use superschematic_http_runtime::queue::QueueDefinition;

fn shared_testdata(file: &str) -> String {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../testdata")
        .join(file);
    std::fs::read_to_string(&path).unwrap_or_else(|err| panic!("read {}: {err}", path.display()))
}

fn testdata(file: &str) -> String {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("tests/testdata/mcp")
        .join(file);
    std::fs::read_to_string(&path).unwrap_or_else(|err| panic!("read {}: {err}", path.display()))
}

fn work_queue() -> QueueDefinition {
    QueueDefinition::parse(&testdata("mcp_task_work.json")).unwrap()
}

/// A key secret of one key, as a DB service's field keys are.
fn keys() -> Arc<FieldKeyring> {
    use base64::Engine as _;
    let secret = base64::engine::general_purpose::STANDARD.encode([7_u8; 32]);
    Arc::new(FieldKeyring::parse(&secret).unwrap())
}

// 2026-07-28T00:00:00.000Z
const EPOCH_MS: u64 = 1_785_196_800_000;

/// The database of one test.
enum Db {
    Sqlite {
        db: Arc<Database>,
        path: PathBuf,
    },
    #[cfg(feature = "postgres")]
    Postgres(pg::PgDb),
}

impl Db {
    fn sqlite(name: &str) -> Db {
        let dir = std::env::temp_dir().join(format!(
            "mcp-sql-{name}-{}-{}",
            std::process::id(),
            uuid::Uuid::new_v4().simple()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("mcp.sqlite");
        let connection = rusqlite::Connection::open(&path).unwrap();
        connection
            .execute_batch(&testdata("sql_create_sqlite.sql"))
            .unwrap();
        drop(connection);
        Db::Sqlite {
            db: Arc::new(Database::open(&path).unwrap()),
            path,
        }
    }

    /// The same database, opened again, as a restarted server opens it.
    fn reopen(&self) -> Db {
        match self {
            Db::Sqlite { path, .. } => Db::Sqlite {
                db: Arc::new(Database::open(path).unwrap()),
                path: path.clone(),
            },
            #[cfg(feature = "postgres")]
            Db::Postgres(pg) => Db::Postgres(pg.reopen()),
        }
    }

    fn tasks(&self) -> SqlTaskSet {
        match self {
            Db::Sqlite { db, .. } => SqlTaskSet::sqlite(Arc::clone(db), &McpTaskTable::DEFAULT),
            #[cfg(feature = "postgres")]
            Db::Postgres(pg) => SqlTaskSet::postgres(pg.pool.clone(), &McpTaskTable::DEFAULT),
        }
    }

    fn events(&self, defs: Vec<EventDefinition>) -> SqlEventSet {
        match self {
            Db::Sqlite { db, .. } => {
                SqlEventSet::sqlite(Arc::clone(db), &McpEventLogTable::DEFAULT, defs)
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(pg) => {
                SqlEventSet::postgres(pg.pool.clone(), &McpEventLogTable::DEFAULT, defs)
            }
        }
    }

    /// The column `column` of the rows of `table`, as text, in insertion
    /// order of `order_by`.
    async fn column(&self, table: &str, column: &str, order_by: &str) -> Vec<String> {
        match self {
            Db::Sqlite { path, .. } => {
                let connection = rusqlite::Connection::open(path).unwrap();
                let mut statement = connection
                    .prepare(&format!("SELECT {column} FROM {table} ORDER BY {order_by}"))
                    .unwrap();
                statement
                    .query_map([], |row| row.get::<_, String>(0))
                    .unwrap()
                    .collect::<Result<Vec<_>, _>>()
                    .unwrap()
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(pg) => {
                let client = pg.pool.get().await.unwrap();
                client
                    .query(
                        &format!("SELECT {column}::text FROM {table} ORDER BY {order_by}"),
                        &[],
                    )
                    .await
                    .unwrap()
                    .iter()
                    .map(|row| row.get(0))
                    .collect()
            }
        }
    }

    async fn close(self) {
        match self {
            Db::Sqlite { path, .. } => {
                let _ = std::fs::remove_dir_all(path.parent().unwrap());
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(pg) => pg.close().await,
        }
    }
}

#[cfg(feature = "postgres")]
mod pg {
    use super::testdata;
    use superschematic_http_runtime::postgres::{connect, Pool};
    use superschematic_http_runtime::stackconfig::Database;

    pub const URL_ENV: &str = "SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL";

    pub struct PgDb {
        pub admin: Pool,
        pub pool: Pool,
        pub schema: String,
        pub scoped: String,
        pub owner: bool,
    }

    impl PgDb {
        pub async fn open() -> Option<PgDb> {
            let Some(url) = std::env::var(URL_ENV).ok().filter(|url| !url.is_empty()) else {
                eprintln!("skipped: {URL_ENV} is unset");
                return None;
            };
            let schema = format!("mcp_sql_test_{}", uuid::Uuid::new_v4().simple());
            let admin = connect(&Database::Url(url.clone())).unwrap();
            admin
                .get()
                .await
                .unwrap()
                .batch_execute(&format!("CREATE SCHEMA {schema}"))
                .await
                .unwrap();
            let separator = if url.contains('?') { '&' } else { '?' };
            let scoped = format!("{url}{separator}options=-csearch_path%3D{schema}%2Cpublic");
            let pool = connect(&Database::Url(scoped.clone())).unwrap();
            let ddl: String = testdata("sql_create.sql")
                .lines()
                .filter(|line| !line.starts_with("CREATE EXTENSION"))
                .map(|line| format!("{line}\n"))
                .collect();
            pool.get().await.unwrap().batch_execute(&ddl).await.unwrap();
            Some(PgDb {
                admin,
                pool,
                schema,
                scoped,
                owner: true,
            })
        }

        /// A second pool over the same schema, as another replica holds.
        pub fn reopen(&self) -> PgDb {
            PgDb {
                admin: self.admin.clone(),
                pool: connect(&Database::Url(self.scoped.clone())).unwrap(),
                schema: self.schema.clone(),
                scoped: self.scoped.clone(),
                owner: false,
            }
        }

        pub fn database(&self) -> Database {
            Database::Url(self.scoped.clone())
        }

        pub async fn close(self) {
            self.pool.close();
            if self.owner {
                let client = self.admin.get().await.unwrap();
                client
                    .batch_execute(&format!("DROP SCHEMA {} CASCADE", self.schema))
                    .await
                    .unwrap();
            }
        }
    }
}

// ---------------------------------------------------------------------------
// The shared parity vectors.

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
    published_events: Vec<PublishedEvent>,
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
    tasks: bool,
) -> Request<Bytes> {
    let mut caps = Map::new();
    if tasks {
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
    let body =
        json!({"jsonrpc": "2.0", "id": id, "method": method, "params": Value::Object(params)});
    Request::builder()
        .method("POST")
        .uri("https://example.test/api/mcp")
        .header(CONTENT_TYPE, "application/json")
        .header("mcp-protocol-version", "2026-07-28")
        .header("mcp-method", method)
        .body(Bytes::from(body.to_string()))
        .unwrap()
}

async fn tasks_parity(db: &Db) {
    let corpus: TasksCorpus =
        serde_json::from_str(&shared_testdata("mcp_tasks_parity.json")).unwrap();
    let clock_ms = Arc::new(AtomicU64::new(EPOCH_MS));
    let clock = Arc::clone(&clock_ms);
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
    let store = Arc::new(
        db.tasks()
            .with_clock(Arc::new(move || clock.load(Ordering::SeqCst)))
            .with_work_queue(work_queue())
            .with_tool_configs(configs.iter().map(|(name, config)| (name.as_str(), config))),
    );
    let tool_set = ParityToolSet { tools, configs };
    let mut captured: HashMap<String, String> = HashMap::new();
    for (idx, sc) in corpus.scenarios.into_iter().enumerate() {
        if let Some(adv) = sc.advance_ms {
            clock_ms.fetch_add(adv, Ordering::SeqCst);
        }
        if let Some(req) = sc.set_input_required {
            let tid = &captured[&req.task_ref];
            store
                .set_input_required(tid, req.input_requests, req.status_message)
                .await
                .unwrap();
        }
        if let Some(comp) = sc.complete_task {
            let tid = &captured[&comp.task_ref];
            store
                .complete(tid, comp.result, comp.status_message)
                .await
                .unwrap();
        }
        let mut params = sc.params.unwrap_or_default();
        if let Some(ref tref) = sc.task_ref {
            params.insert("taskId".to_owned(), Value::String(captured[tref].clone()));
        }
        if let Some(responses) = sc.input_responses {
            params.insert("inputResponses".to_owned(), Value::Object(responses));
        }
        let req = modern_request(
            i64::try_from(idx).unwrap() + 1,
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
            assert_eq!(
                body["error"]["code"].as_i64(),
                Some(code),
                "{}: {body}",
                sc.name
            );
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
        if let Some(expected) = sc.expect_structured_content {
            assert_eq!(result["structuredContent"], expected, "{}", sc.name);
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
        if let Some(expected) = sc.expect_task_result_structured {
            assert_eq!(
                result["result"]["structuredContent"], expected,
                "{}",
                sc.name
            );
        }
    }
    // Each task the corpus created enqueued its start, a resume followed its
    // tasks/update, and a cancel its tasks/cancel.
    let mut actions = db
        .column("mcp_task_work_queue", "action", "created_at, action")
        .await;
    actions.sort();
    assert_eq!(
        actions,
        ["cancel", "resume", "start", "start", "start"],
        "work messages"
    );
}

/// The corpus's event id `evt_N` as the UUID the log holds.
fn event_uuid(label: &str) -> String {
    let n: u64 = label.trim_start_matches("evt_").parse().unwrap();
    format!("00000000-0000-4000-8000-{n:012}")
}

/// The Unix milliseconds of a corpus time on the day of [`EPOCH_MS`],
/// `2026-07-28THH:MM:SS.mmmZ`.
fn ms_of(rfc3339: &str) -> u64 {
    let clock = rfc3339
        .strip_prefix("2026-07-28T")
        .and_then(|rest| rest.strip_suffix('Z'))
        .unwrap_or_else(|| panic!("a corpus time on 2026-07-28: {rfc3339}"));
    let (hms, millis) = clock.split_once('.').unwrap();
    let parts: Vec<u64> = hms.split(':').map(|p| p.parse().unwrap()).collect();
    EPOCH_MS + ((parts[0] * 60 + parts[1]) * 60 + parts[2]) * 1000 + millis.parse::<u64>().unwrap()
}

/// The test's subject authorizer: an occurrence about `callers` is seen by
/// the callers its key lists.
struct CallerList;

#[async_trait]
impl EventSubjectAuthorizer for CallerList {
    async fn allows(&self, caller: &str, table: &str, key: &str) -> bool {
        table == "callers" && key.split(',').any(|c| c == caller)
    }
}

fn publish_of(e: &PublishedEvent) -> EventPublish {
    EventPublish {
        name: e.name.clone(),
        data: e.data.clone(),
        event_id: Some(event_uuid(&e.event_id)),
        timestamp_ms: Some(ms_of(&e.timestamp)),
        subject_table: "callers".to_owned(),
        subject_key: e.allowed_callers.join(","),
    }
}

async fn events_parity(db: &Db) {
    let corpus: EventsCorpus =
        serde_json::from_str(&shared_testdata("mcp_events_parity.json")).unwrap();
    let store = Arc::new(
        db.events(corpus.definitions)
            .with_max_retained(2)
            .with_webhook_max_ttl_seconds(3600)
            .with_clock(Arc::new(|| EPOCH_MS))
            .with_authorizer(Arc::new(|caller, def| {
                caller == "user:alice" || def.name == "ticket.changed"
            }))
            .with_subject_authorizer(Arc::new(CallerList))
            .with_subscriptions(&McpEventSubscriptionTable::DEFAULT, keys())
            .with_stream_wait(Duration::ZERO, Duration::from_secs(1)),
    );
    let tool_set = ParityToolSet {
        tools: Vec::new(),
        configs: HashMap::new(),
    };
    let call = |caller: &str, method: &str, params: Value| {
        let store = Arc::clone(&store);
        let tool_set = &tool_set;
        let (caller, method) = (caller.to_owned(), method.to_owned());
        async move {
            let req = modern_request(
                1,
                &method,
                params.as_object().cloned().unwrap_or_default(),
                false,
            );
            let opts = Options::new(ServerInfo::new("events-api", "1.0.0"))
                .with_caller(&caller)
                .with_events(store as Arc<_>);
            serve(&req, tool_set, &opts).await
        }
    };
    let body =
        |res: http::Response<Bytes>| -> Value { serde_json::from_slice(res.body()).unwrap() };

    let disc = body(call("user:alice", "server/discover", json!({})).await);
    assert_eq!(
        disc["result"]["capabilities"]["extensions"]["io.modelcontextprotocol/events"],
        json!({"deliveryModes": ["poll", "push", "webhook"]})
    );
    let alice = body(call("user:alice", "events/list", json!({})).await);
    assert_eq!(alice["result"]["events"].as_array().unwrap().len(), 2);
    let bob = body(call("user:bob", "events/list", json!({})).await);
    assert_eq!(bob["result"]["events"].as_array().unwrap().len(), 1);

    let boot = body(
        call(
            "user:alice",
            "events/poll",
            json!({"name": "ticket.changed", "cursor": null}),
        )
        .await,
    );
    assert_eq!(boot["result"]["cursor"], json!("0"));
    assert_eq!(boot["result"]["events"], json!([]));

    let [e1, e2, e3] = &corpus.published_events[0..3] else {
        panic!("expected 3 published events");
    };
    let first = store.publish(publish_of(e1)).await.unwrap();
    assert_eq!(first.cursor, "1");
    assert_eq!(first.timestamp, e1.timestamp);
    store.publish(publish_of(e2)).await.unwrap();

    let filtered = body(
        call(
            "user:alice",
            "events/poll",
            json!({"name": "ticket.changed", "arguments": {"status": "closed"}, "cursor": "0"}),
        )
        .await,
    );
    let events = filtered["result"]["events"].as_array().unwrap();
    assert_eq!(events.len(), 1, "{filtered}");
    assert_eq!(events[0]["eventId"], json!(event_uuid("evt_2")));
    assert_eq!(events[0]["timestamp"], json!(e2.timestamp));
    assert_eq!(events[0]["data"], e2.data);

    let polled = body(
        call(
            "user:bob",
            "events/poll",
            json!({"name": "ticket.changed", "cursor": "0"}),
        )
        .await,
    );
    let events = polled["result"]["events"].as_array().unwrap();
    assert_eq!(events.len(), 1, "{polled}");
    assert_eq!(events[0]["eventId"], json!(event_uuid("evt_1")));

    // Two more publishes leave seq 3 and 4 of the two the log keeps, so a
    // cursor of 1 has expired.
    store.publish(publish_of(e3)).await.unwrap();
    store
        .publish(
            EventPublish::new("ticket.changed", json!({"id": "t3", "status": "open"}))
                .about("callers", "user:alice"),
        )
        .await
        .map(|mut occurrence| {
            occurrence.event_id = event_uuid("evt_4");
            occurrence
        })
        .unwrap();
    let evicted = body(
        call(
            "user:alice",
            "events/poll",
            json!({"name": "ticket.changed", "cursor": "1"}),
        )
        .await,
    );
    assert_eq!(evicted["result"]["truncated"], json!(true), "{evicted}");
    assert_eq!(evicted["result"]["events"][0]["cursor"], json!("4"));
    assert_eq!(evicted["result"]["events"][0]["truncated"], json!(true));
    assert_eq!(evicted["result"]["cursor"], json!("4"));

    let stream = call(
        "user:alice",
        "events/stream",
        json!({"name": "ticket.changed", "cursor": "2"}),
    )
    .await;
    assert_eq!(stream.status(), http::StatusCode::OK);
    assert_eq!(
        stream.headers().get(CONTENT_TYPE).unwrap(),
        "text/event-stream"
    );
    let text = String::from_utf8_lossy(stream.body());
    assert!(text.contains("notifications/events/occurrence"), "{text}");
    assert!(text.contains(r#""cursor":"4""#), "{text}");
    assert!(text.contains(r#""resultType":"complete""#), "{text}");

    let denied = body(
        call(
            "user:alice",
            "events/subscribe",
            json!({
                "name": "ticket.changed",
                "callbackUrl": "https://hooks.example.com/events",
                "secret": "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
            }),
        )
        .await,
    );
    assert_eq!(denied["error"]["code"], json!(-32602));

    let subscribed = body(
        call(
            "user:alice",
            "events/subscribe",
            json!({
                "name": "order.shipped",
                "callbackUrl": "https://hooks.example.com/events",
                "secret": "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw",
                "ttlSeconds": 999_999
            }),
        )
        .await,
    );
    let sub_id = subscribed["result"]["subscriptionId"]
        .as_str()
        .unwrap()
        .to_owned();
    assert!(sub_id.starts_with("sub_"), "{subscribed}");
    assert_eq!(
        subscribed["result"]["expiresAt"],
        json!("2026-07-28T01:00:00.000Z")
    );
    assert_eq!(subscribed["result"]["cursor"], json!("4"));
    // The secret is kept sealed for its row, once, as the ORM seals an
    // Encrypted<string>: one open of the column gives the secret.
    let secrets = db
        .column("mcp_event_subscription", "secret", "created_at")
        .await;
    let ids = db
        .column("mcp_event_subscription", "id", "created_at")
        .await;
    assert_eq!(secrets.len(), 1);
    assert_ne!(secrets[0], "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw");
    let opened = keys()
        .open(
            superschematic_http_runtime::orm::FieldCell {
                table: "McpEventSubscription",
                field: "secret",
                row: &ids[0],
            },
            &secrets[0],
        )
        .unwrap();
    assert_eq!(opened, "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw");

    let unsub_bob = body(
        call(
            "user:bob",
            "events/unsubscribe",
            json!({"subscriptionId": sub_id}),
        )
        .await,
    );
    assert_eq!(unsub_bob["result"]["unsubscribed"], json!(false));
    let unsub_alice = body(
        call(
            "user:alice",
            "events/unsubscribe",
            json!({"subscriptionId": sub_id}),
        )
        .await,
    );
    assert_eq!(unsub_alice["result"]["unsubscribed"], json!(true));
    let again = body(
        call(
            "user:alice",
            "events/unsubscribe",
            json!({"subscriptionId": sub_id}),
        )
        .await,
    );
    assert_eq!(again["result"]["unsubscribed"], json!(false));
}

// ---------------------------------------------------------------------------
// The work queue, a second store over the database, and the stream's wait.

/// A runner that completes `export.run` with its arguments, asks once for
/// a region of `region.pick`, fails `broken.tool`, and waits for its
/// cancellation on `slow.tool`.
struct TestRunner;

#[async_trait]
impl McpTaskRunner for TestRunner {
    async fn run(
        &self,
        task: &McpTaskRow,
        caller: &TaskCaller,
        progress: &McpTaskProgress,
    ) -> Result<McpTaskOutcome, TaskErrorPayload> {
        progress.report("running").await.unwrap();
        match task.tool.as_str() {
            "whoami" => Ok(McpTaskOutcome::Completed(
                json!({"structuredContent": {"subject": caller.subject, "permissions": caller.permissions}})
                    .as_object()
                    .unwrap()
                    .clone(),
            )),
            "broken.tool" => Err(TaskErrorPayload {
                code: -32000,
                message: "it broke".to_owned(),
                data: None,
            }),
            "region.pick" => match &task.input_responses {
                Some(responses) => Ok(McpTaskOutcome::Completed(
                    json!({"structuredContent": {"region": responses["region"]["content"]["region"]}})
                        .as_object()
                        .unwrap()
                        .clone(),
                )),
                None => Ok(McpTaskOutcome::InputRequired {
                    input_requests: json!({"region": {"method": "elicitation/create"}})
                        .as_object()
                        .unwrap()
                        .clone(),
                    status_message: Some("Pick a region".to_owned()),
                }),
            },
            _ => Ok(McpTaskOutcome::Completed(
                json!({"structuredContent": task.arguments}).as_object().unwrap().clone(),
            )),
        }
    }
}

fn create_request(caller: &str, tool: &str, args: Value, key: Option<&str>) -> TaskCreateRequest {
    TaskCreateRequest {
        caller: caller.to_owned(),
        tool: tool.to_owned(),
        operation: String::new(),
        args: args.as_object().cloned().unwrap_or_default(),
        idempotency_key: key.map(str::to_owned),
        poll_interval_ms: 500,
        ttl_ms: 60_000,
        cancellable: true,
        status_message: None,
        caller_principal: Some(TaskCaller {
            subject: caller.to_owned(),
            deployable: None,
            permissions: vec!["tickets.read".to_owned()],
        }),
    }
}

/// The permissions each subject holds now: bob's role is revoked.
struct Roles;

#[async_trait]
impl McpTaskPermissions for Roles {
    async fn current(
        &self,
        subject: &str,
    ) -> Result<Option<Vec<String>>, superschematic_http_runtime::BoxError> {
        Ok(match subject {
            "user:alice" => Some(vec!["tickets".to_owned(), "admin".to_owned()]),
            "user:bob" => Some(Vec::new()),
            _ => None,
        })
    }
}

/// A task runs with no more permissions than its call held: an API key's
/// narrowing holds though the subject's roles grant more, a revoked role
/// takes its permissions, and a row with no principal fails.
async fn task_principal(db: &Db) {
    let store = db.tasks().with_work_queue(work_queue());
    let worker = McpTaskWorker::new(store.clone(), Arc::new(TestRunner))
        .with_current_permissions(Arc::new(Roles));
    let narrowed = store
        .create(create_request("user:alice", "whoami", json!({}), None))
        .await
        .unwrap();
    let revoked = store
        .create(create_request("user:bob", "whoami", json!({}), None))
        .await
        .unwrap();
    let mut anonymous = create_request("user:carol", "whoami", json!({}), None);
    anonymous.caller_principal = None;
    let anonymous = store.create(anonymous).await.unwrap();
    assert_eq!(drain(db, &worker).await, 3);
    let got = store
        .get("user:alice", &narrowed.task_id)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(
        got.result.unwrap()["structuredContent"],
        json!({"subject": "user:alice", "permissions": ["tickets.read"]}),
        "the key's narrowing holds"
    );
    let got = store
        .get("user:bob", &revoked.task_id)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(
        got.result.unwrap()["structuredContent"],
        json!({"subject": "user:bob", "permissions": []}),
        "a revoked role takes its permissions"
    );
    let got = store
        .get("user:carol", &anonymous.task_id)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(got.status, TaskStatus::Failed);
    assert!(
        got.error
            .unwrap()
            .message
            .contains("records no caller principal"),
        "a row with no principal does not run"
    );
}

/// An event that requires a permission is unknown to a caller without it:
/// events/list leaves it out, and poll, stream and subscribe refuse it.
async fn event_permissions(db: &Db) {
    let defs: Vec<EventDefinition> = serde_json::from_value(json!([
        {"name": "ticket.changed", "inputSchema": {}, "payloadSchema": {},
         "deliveryModes": ["poll", "push", "webhook"], "requiredPermissions": ["tickets.read"]},
        {"name": "status.changed", "inputSchema": {}, "payloadSchema": {},
         "deliveryModes": ["poll"]}
    ]))
    .unwrap();
    let store = Arc::new(
        db.events(defs)
            .with_subscriptions(&McpEventSubscriptionTable::DEFAULT, keys())
            .with_stream_wait(Duration::ZERO, Duration::from_secs(1)),
    );
    let tool_set = ParityToolSet {
        tools: Vec::new(),
        configs: HashMap::new(),
    };
    for (held, sees) in [(vec![], false), (vec!["tickets".to_owned()], true)] {
        let call = |method: &str, params: Value| {
            let held = held.clone();
            let store = Arc::clone(&store);
            let tool_set = &tool_set;
            let method = method.to_owned();
            async move {
                let req = modern_request(1, &method, params.as_object().cloned().unwrap(), false);
                let opts = Options::new(ServerInfo::new("events-api", "1.0.0"))
                    .with_caller("user:dana")
                    .with_events(store as Arc<_>)
                    .with_event_permits(Arc::new(move |required: &[String]| {
                        superschematic_http_runtime::has_any_permission(&held, required)
                    }));
                let res = serve(&req, tool_set, &opts).await;
                let text = String::from_utf8_lossy(res.body()).into_owned();
                (res, text)
            }
        };
        let (res, _) = call("events/list", json!({})).await;
        let body: Value = serde_json::from_slice(res.body()).unwrap();
        let names: Vec<&str> = body["result"]["events"]
            .as_array()
            .unwrap()
            .iter()
            .map(|e| e["name"].as_str().unwrap())
            .collect();
        assert_eq!(names.contains(&"ticket.changed"), sees, "{body}");
        assert!(names.contains(&"status.changed"));
        assert!(
            !body.to_string().contains("requiredPermissions"),
            "never sent"
        );
        for (method, params) in [
            (
                "events/poll",
                json!({"name": "ticket.changed", "cursor": "0"}),
            ),
            (
                "events/stream",
                json!({"name": "ticket.changed", "cursor": "0"}),
            ),
            (
                "events/subscribe",
                json!({"name": "ticket.changed", "callbackUrl": "https://hooks.example.com/e",
                       "secret": "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"}),
            ),
        ] {
            let (_, text) = call(method, params).await;
            assert_eq!(
                text.contains("Unknown event"),
                !sees,
                "{method} as a caller holding {held:?}: {text}"
            );
        }
    }
}

/// Runs each ready message of the work queue through `worker`, in order.
async fn drain(db: &Db, worker: &McpTaskWorker) -> usize {
    let ids = db
        .column("mcp_task_work_queue", "task_id", "created_at, action")
        .await;
    let actions = db
        .column("mcp_task_work_queue", "action", "created_at, action")
        .await;
    let n = ids.len();
    for (task_id, action) in ids.into_iter().zip(actions) {
        worker
            .handle(McpTaskWork { task_id, action })
            .await
            .unwrap();
    }
    match db {
        Db::Sqlite { path, .. } => {
            let connection = rusqlite::Connection::open(path).unwrap();
            connection
                .execute("DELETE FROM mcp_task_work_queue", [])
                .unwrap();
        }
        #[cfg(feature = "postgres")]
        Db::Postgres(pg) => {
            pg.pool
                .get()
                .await
                .unwrap()
                .batch_execute("DELETE FROM mcp_task_work_queue")
                .await
                .unwrap();
        }
    }
    n
}

async fn work_and_restart(db: &Db) {
    let store = db.tasks().with_work_queue(work_queue());
    let worker = McpTaskWorker::new(store.clone(), Arc::new(TestRunner));
    let done = store
        .create(create_request(
            "user:alice",
            "export.run",
            json!({"format": "csv"}),
            Some("k1"),
        ))
        .await
        .unwrap();
    let again = store
        .create(create_request(
            "user:alice",
            "export.run",
            json!({"format": "csv"}),
            Some("k1"),
        ))
        .await
        .unwrap();
    assert_eq!(
        again.task_id, done.task_id,
        "an idempotent retry is the same task"
    );
    let broken = store
        .create(create_request("user:alice", "broken.tool", json!({}), None))
        .await
        .unwrap();
    let asks = store
        .create(create_request("user:alice", "region.pick", json!({}), None))
        .await
        .unwrap();
    let cancelled = store
        .create(create_request("user:alice", "slow.tool", json!({}), None))
        .await
        .unwrap();
    store
        .cancel("user:alice", &cancelled.task_id)
        .await
        .unwrap();
    assert_eq!(drain(db, &worker).await, 5, "four starts and a cancel");

    // A restart: a new store over the database reads what the worker
    // recorded.
    let reopened = db.reopen();
    let after = reopened.tasks().with_work_queue(work_queue());
    let got = after
        .get("user:alice", &done.task_id)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(got.status, TaskStatus::Completed);
    assert_eq!(got.status_message.as_deref(), Some("running"));
    assert_eq!(
        got.result.unwrap()["structuredContent"],
        json!({"format": "csv"})
    );
    assert!(after
        .get("user:bob", &done.task_id)
        .await
        .unwrap()
        .is_none());
    let failed = after
        .get("user:alice", &broken.task_id)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(failed.status, TaskStatus::Failed);
    assert_eq!(failed.error.unwrap().message, "it broke");
    let stopped = after
        .get("user:alice", &cancelled.task_id)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(
        stopped.status,
        TaskStatus::Cancelled,
        "a cancelled task never runs"
    );
    let waiting = after
        .get("user:alice", &asks.task_id)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(waiting.status, TaskStatus::InputRequired);
    assert_eq!(waiting.status_message.as_deref(), Some("Pick a region"));

    // tasks/update on the second store resumes it, and the worker of the
    // first finishes it.
    let responses = json!({"region": {"action": "accept", "content": {"region": "eu"}}});
    let resumed = after
        .update("user:alice", &asks.task_id, responses.as_object().unwrap())
        .await
        .unwrap();
    assert_eq!(resumed.status, TaskStatus::Working);
    assert_eq!(drain(db, &worker).await, 1, "a resume");
    let picked = store
        .get("user:alice", &asks.task_id)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(picked.status, TaskStatus::Completed);
    assert_eq!(
        picked.result.unwrap()["structuredContent"],
        json!({"region": "eu"})
    );
    reopened.close().await;
}

async fn expiry_and_prune(db: &Db) {
    let clock_ms = Arc::new(AtomicU64::new(EPOCH_MS));
    let clock = Arc::clone(&clock_ms);
    let store = db
        .tasks()
        .with_work_queue(work_queue())
        .with_clock(Arc::new(move || clock.load(Ordering::SeqCst)));
    let task = store
        .create(create_request(
            "user:alice",
            "export.run",
            json!({"a": 1}),
            Some("k"),
        ))
        .await
        .unwrap();
    clock_ms.fetch_add(60_000, Ordering::SeqCst);
    assert!(
        store
            .get("user:alice", &task.task_id)
            .await
            .unwrap()
            .is_none(),
        "expired"
    );
    assert!(store.cancel("user:alice", &task.task_id).await.is_err());
    // An expired key makes a new task, with other arguments too.
    let fresh = store
        .create(create_request(
            "user:alice",
            "export.run",
            json!({"a": 2}),
            Some("k"),
        ))
        .await
        .unwrap();
    assert_ne!(fresh.task_id, task.task_id);
    assert_eq!(
        store.prune(10).await.unwrap(),
        0,
        "the create pruned it already"
    );
    assert!(store.load(&task.task_id).await.unwrap().is_none());
    // A task's id that is no task, and one that is no UUID, are unknown.
    assert!(store
        .get("user:alice", "not-a-task")
        .await
        .unwrap()
        .is_none());
    assert!(store
        .get("user:alice", &uuid::Uuid::new_v4().to_string())
        .await
        .unwrap()
        .is_none());
}

async fn stream_waits(publisher: &Db, reader: &Db, wake_within: Duration) {
    let defs: Vec<EventDefinition> =
        serde_json::from_str::<EventsCorpus>(&shared_testdata("mcp_events_parity.json"))
            .unwrap()
            .definitions;
    let streams = reader
        .events(defs.clone())
        .with_stream_wait(Duration::from_secs(20), Duration::from_secs(30));
    let streams = with_hub(streams, reader).await;
    let publishes = publisher.events(defs);
    let started = std::time::Instant::now();
    let waiting = tokio::spawn(async move {
        streams
            .stream(
                "user:alice",
                EventStreamRequest {
                    name: "ticket.changed".to_owned(),
                    arguments: Map::new(),
                    cursor: None,
                },
            )
            .await
            .unwrap()
    });
    tokio::time::sleep(Duration::from_millis(1500)).await;
    let published = publishes
        .publish(EventPublish::new(
            "ticket.changed",
            json!({"id": "t9", "status": "open"}),
        ))
        .await
        .unwrap();
    let result = tokio::time::timeout(Duration::from_secs(25), waiting)
        .await
        .unwrap()
        .unwrap();
    let waited = started.elapsed();
    assert_eq!(result.events.len(), 1);
    assert_eq!(result.events[0].event_id, published.event_id);
    assert_eq!(result.cursor, published.cursor);
    assert!(
        waited < Duration::from_millis(1500) + wake_within,
        "the stream woke after {waited:?}"
    );
}

#[cfg(feature = "postgres")]
async fn with_hub(set: SqlEventSet, db: &Db) -> SqlEventSet {
    match db {
        Db::Postgres(pg) => {
            let hub = superschematic_http_runtime::subscribe::SubscriptionHub::new();
            let listener =
                superschematic_http_runtime::subscribe::spawn_postgres_subscription_listener(
                    pg.database(),
                    hub.clone(),
                );
            // The listener lives as long as the test's process.
            std::mem::forget(listener);
            set.with_hub(&hub)
        }
        Db::Sqlite { .. } => set,
    }
}

#[cfg(not(feature = "postgres"))]
async fn with_hub(set: SqlEventSet, _db: &Db) -> SqlEventSet {
    set
}

#[tokio::test(flavor = "multi_thread")]
async fn sqlite_tasks_parity() {
    let db = Db::sqlite("tasks-parity");
    tasks_parity(&db).await;
    db.close().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn sqlite_events_parity() {
    let db = Db::sqlite("events-parity");
    events_parity(&db).await;
    db.close().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn sqlite_work_and_restart() {
    let db = Db::sqlite("work");
    work_and_restart(&db).await;
    db.close().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn sqlite_task_principal() {
    let db = Db::sqlite("principal");
    task_principal(&db).await;
    db.close().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn sqlite_event_permissions() {
    let db = Db::sqlite("event-permissions");
    event_permissions(&db).await;
    db.close().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn sqlite_expiry_and_prune() {
    let db = Db::sqlite("expiry");
    expiry_and_prune(&db).await;
    db.close().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn sqlite_stream_wakes_on_commit() {
    // Two event sets over one file: the reader's stream wakes on the
    // file's commit, not its own publish.
    let db = Db::sqlite("stream");
    stream_waits(&db, &db, Duration::from_secs(2)).await;
    db.close().await;
}

#[cfg(feature = "postgres")]
mod postgres {
    use super::*;

    #[tokio::test(flavor = "multi_thread")]
    async fn postgres_tasks_parity() {
        let Some(pg) = pg::PgDb::open().await else {
            return;
        };
        let db = Db::Postgres(pg);
        tasks_parity(&db).await;
        db.close().await;
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn postgres_events_parity() {
        let Some(pg) = pg::PgDb::open().await else {
            return;
        };
        let db = Db::Postgres(pg);
        events_parity(&db).await;
        db.close().await;
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn postgres_work_and_restart() {
        let Some(pg) = pg::PgDb::open().await else {
            return;
        };
        let db = Db::Postgres(pg);
        work_and_restart(&db).await;
        db.close().await;
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn postgres_task_principal() {
        let Some(pg) = pg::PgDb::open().await else {
            return;
        };
        let db = Db::Postgres(pg);
        task_principal(&db).await;
        db.close().await;
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn postgres_event_permissions() {
        let Some(pg) = pg::PgDb::open().await else {
            return;
        };
        let db = Db::Postgres(pg);
        event_permissions(&db).await;
        db.close().await;
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn postgres_expiry_and_prune() {
        let Some(pg) = pg::PgDb::open().await else {
            return;
        };
        let db = Db::Postgres(pg);
        expiry_and_prune(&db).await;
        db.close().await;
    }

    /// Two replicas over one database: a stream on one wakes on the other's
    /// publish through the change notice, well before its fallback read.
    #[tokio::test(flavor = "multi_thread")]
    async fn postgres_stream_wakes_across_replicas() {
        let Some(pg) = pg::PgDb::open().await else {
            return;
        };
        let a = Db::Postgres(pg);
        let b = a.reopen();
        stream_waits(&a, &b, Duration::from_secs(3)).await;
        b.close().await;
        a.close().await;
    }

    /// A task one replica creates the other reads, cancels and sees
    /// cancelled, and the other's caller isolation holds.
    #[tokio::test(flavor = "multi_thread")]
    async fn postgres_tasks_across_replicas() {
        let Some(pg) = pg::PgDb::open().await else {
            return;
        };
        let a = Db::Postgres(pg);
        let b = a.reopen();
        let (one, two) = (
            a.tasks().with_work_queue(work_queue()),
            b.tasks().with_work_queue(work_queue()),
        );
        let task = one
            .create(create_request(
                "user:alice",
                "export.run",
                json!({"x": 1}),
                Some("same"),
            ))
            .await
            .unwrap();
        let retried = two
            .create(create_request(
                "user:alice",
                "export.run",
                json!({"x": 1}),
                Some("same"),
            ))
            .await
            .unwrap();
        assert_eq!(retried.task_id, task.task_id);
        assert!(two.get("user:bob", &task.task_id).await.unwrap().is_none());
        let cancelled = two.cancel("user:alice", &task.task_id).await.unwrap();
        assert_eq!(cancelled.status, TaskStatus::Cancelled);
        let seen = one.get("user:alice", &task.task_id).await.unwrap().unwrap();
        assert_eq!(seen.status, TaskStatus::Cancelled);
        b.close().await;
        a.close().await;
    }
}
