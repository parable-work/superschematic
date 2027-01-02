//! HTTP, event streams and MCP for the runtime and development hosts.
//! The transport handles framing and authentication. Each host schedules
//! its own store work and decides which tools its caller can invoke.

use std::sync::Arc;
use std::time::{Duration, Instant};

use async_trait::async_trait;
use axum::body::Body;
use axum::extract::{Request as AxumRequest, State};
use axum::response::Response;
use axum::Router;
use bytes::Bytes;
use serde_json::{Map, Value};
use superschematic_http_runtime::mcp::{
    self, CallOutcome, Confirmations, Options as McpOptions, ServerInfo, Tool, ToolError, ToolSet,
    MIN_CONFIRMATION_KEY_BYTES,
};
use superschematic_rules::{Caller, Refusal};
use superschematic_rules_handler::events::{self, EventsQuery};
use superschematic_rules_handler::http::{refusal_problem, HttpRequest, HttpResponse, Served};
use superschematic_rules_handler::hub::{SharedHub, Subscription, Watch};
use superschematic_rules_handler::{tools, QueuedEvent};

/// Reads the caller a request's headers establish; `None` for none (401).
pub type Authenticate = Arc<dyn Fn(&http::HeaderMap) -> Option<Caller> + Send + Sync>;

/// The largest body a route other than MCP's reads: 1 MiB.
pub const BODY_LIMIT: usize = 1024 * 1024;

/// The header local/dev callers name a subject by.
pub const SUBJECT_HEADER: &str = "x-superschematic-subject";
/// The header local/dev callers name their permissions by, separated by commas.
pub const PERMISSIONS_HEADER: &str = "x-superschematic-permissions";

/// How the router serves.
#[derive(Clone)]
pub struct Options<const DEVELOPMENT: bool> {
    pub authenticate: Authenticate,
    /// How long a waiting stream goes between reads of the queue when
    /// nothing wakes it: a unit the host serves wakes it once it commits,
    /// so the poll finds the writes of another process (D117).
    pub poll: Duration,
    /// How long a waiting stream goes between heartbeats.
    pub heartbeat: Duration,
    /// The name and version the MCP endpoint reports.
    pub server_info: ServerInfo,
    /// Mints and redeems the confirmations of the tools that ask (D93),
    /// each request's scoped to its namespace.
    pub confirmations: Confirmations,
}

impl<const DEVELOPMENT: bool> Options<DEVELOPMENT> {
    /// The options with a caller from `authenticate`, a read every 200
    /// milliseconds and a heartbeat every 5 seconds.
    pub fn new(authenticate: Authenticate) -> Self {
        let name = if DEVELOPMENT {
            "superschematic-dev"
        } else {
            "superschematic-runtime"
        };
        Self {
            authenticate,
            poll: Duration::from_millis(200),
            heartbeat: Duration::from_millis(5_000),
            server_info: ServerInfo::new(name, env!("CARGO_PKG_VERSION")),
            confirmations: random_confirmations(),
        }
    }

    /// The options with `confirmations` for the tools that ask.
    #[must_use]
    pub fn with_confirmations(mut self, confirmations: Confirmations) -> Self {
        self.confirmations = confirmations;
        self
    }
}

/// Confirmations under a key of [`MIN_CONFIRMATION_KEY_BYTES`] random
/// bytes, drawn now, good for the life of the process.
pub fn random_confirmations() -> Confirmations {
    use aws_lc_rs::rand::SecureRandom;
    let mut key = [0u8; MIN_CONFIRMATION_KEY_BYTES];
    aws_lc_rs::rand::SystemRandom::new()
        .fill(&mut key)
        .expect("the system's random source answers");
    Confirmations::new(&key).expect("a key of the shortest length a confirmation takes")
}

/// Development's callers: the subject [`SUBJECT_HEADER`] names, with the
/// permissions [`PERMISSIONS_HEADER`] lists, or `default` when a request
/// names none. Anyone who reaches the server is whoever they say, so it is
/// for a server only its developer reaches.
pub fn dev_callers(default: Option<Caller>) -> Authenticate {
    Arc::new(move |headers: &http::HeaderMap| {
        let header = |name: &str| {
            headers
                .get(name)
                .and_then(|value| value.to_str().ok())
                .map(str::trim)
                .filter(|value| !value.is_empty())
        };
        match header(SUBJECT_HEADER) {
            Some(subject) => {
                let permissions: Vec<String> = header(PERMISSIONS_HEADER)
                    .unwrap_or_default()
                    .split(',')
                    .map(str::trim)
                    .filter(|permission| !permission.is_empty())
                    .map(str::to_owned)
                    .collect();
                Some(Caller::new(subject, permissions))
            }
            None => default.clone(),
        }
    })
}

/// Store-specific operations behind the two axum routers. Each host owns
/// its scheduling: a single writer in development, per-namespace admission
/// and asynchronous bucket reads in runtime mode.
#[async_trait]
pub trait Host: Send + Sync + 'static {
    const MODE: &'static str;

    async fn http(
        &self,
        caller: Option<Caller>,
        request: HttpRequest,
        request_id: String,
    ) -> Served;

    async fn hub(&self) -> SharedHub;

    async fn events_head(&self, namespace: String, caller: Caller) -> Result<i64, Refusal>;

    async fn events_since(
        &self,
        caller: Caller,
        query: EventsQuery,
        cursor: i64,
    ) -> Result<(Vec<QueuedEvent>, i64), Refusal>;

    async fn tools(&self, namespace: String, caller: Caller) -> Result<Vec<Value>, Refusal>;

    async fn tool(
        &self,
        namespace: String,
        caller: Caller,
        name: String,
    ) -> Result<Option<Value>, Refusal> {
        let entries = self.tools(namespace, caller).await?;
        Ok(tools::offered(&entries, &name).cloned())
    }

    async fn call_tool(
        &self,
        namespace: String,
        caller: Caller,
        name: String,
        arguments: Map<String, Value>,
    ) -> Result<Option<Result<Value, Refusal>>, Refusal>;

    fn check_tool(call: &Value, arguments: &Map<String, Value>) -> Result<(), Refusal> {
        tools::request_of(call, arguments).map(|_| ())
    }

    fn tool_problem(refusal: &Refusal, request_id: &str) -> HttpResponse {
        refusal_problem(refusal, request_id)
    }
}

struct Routes<H, const DEVELOPMENT: bool> {
    host: H,
    options: Options<DEVELOPMENT>,
}

pub fn router<H: Host, const DEVELOPMENT: bool>(host: H, options: Options<DEVELOPMENT>) -> Router {
    Router::new()
        .fallback(serve::<H, DEVELOPMENT>)
        .with_state(Arc::new(Routes { host, options }))
}

/// Keep synchronous store operations off the async workers.
pub async fn blocking<T: Send + 'static>(run: impl FnOnce() -> T + Send + 'static) -> T {
    tokio::task::spawn_blocking(run)
        .await
        .unwrap_or_else(|error| std::panic::resume_unwind(error.into_panic()))
}

fn response_of(answer: HttpResponse) -> Response {
    let mut builder = Response::builder().status(answer.status);
    for (name, value) in &answer.headers {
        builder = builder.header(name, value);
    }
    builder
        .body(Body::from(answer.body))
        .unwrap_or_else(|_| Response::new(Body::empty()))
}

async fn serve<H: Host, const DEVELOPMENT: bool>(
    State(routes): State<Arc<Routes<H, DEVELOPMENT>>>,
    request: AxumRequest,
) -> Response {
    let (parts, body) = request.into_parts();
    let request_id = parts
        .headers
        .get("x-request-id")
        .and_then(|value| value.to_str().ok())
        .filter(|value| !value.is_empty())
        .map_or_else(|| uuid::Uuid::new_v4().to_string(), str::to_owned);
    let mcp_path = parts.uri.path().ends_with("/mcp");
    let limit = if mcp_path {
        mcp::MCP_MAX_BODY_BYTES
    } else {
        BODY_LIMIT
    };
    let Ok(bytes) = axum::body::to_bytes(body, limit).await else {
        return response_of(superschematic_rules_handler::http::problem(
            413,
            "Request body exceeds the accepted size",
            "payload_too_large",
            None,
            &request_id,
        ));
    };
    let caller = (routes.options.authenticate)(&parts.headers);
    let http_request = HttpRequest {
        method: parts.method.as_str().to_owned(),
        path: parts.uri.path().to_owned(),
        query: parts.uri.query().unwrap_or_default().to_owned(),
        headers: parts
            .headers
            .iter()
            .filter_map(|(name, value)| {
                value
                    .to_str()
                    .ok()
                    .map(|value| (name.as_str().to_owned(), value.to_owned()))
            })
            .collect(),
        body: (!bytes.is_empty()).then(|| bytes.to_vec()),
    };
    let served = routes
        .host
        .http(caller, http_request, request_id.clone())
        .await;
    match served {
        Served::Response(answer) => response_of(answer),
        Served::Stream { query, caller } => stream(routes, query, caller).await,
        Served::Mcp { namespace, caller } => {
            let mut request = http::Request::builder()
                .method(parts.method.clone())
                .uri(parts.uri.clone());
            for (name, value) in &parts.headers {
                request = request.header(name, value);
            }
            let Ok(request) = request.body(bytes) else {
                return response_of(superschematic_rules_handler::http::problem(
                    400,
                    "The request is not one MCP reads",
                    "bad_request",
                    None,
                    &request_id,
                ));
            };
            let confirmations = routes
                .options
                .confirmations
                .clone()
                .with_scope(namespace.clone());
            let tools = HostTools {
                host: &routes.host,
                caller: caller.clone(),
                namespace,
                request_id: request_id.clone(),
            };
            let options = McpOptions::new(routes.options.server_info.clone())
                .with_caller(mcp::caller_of(Some(&caller.subject), None))
                .with_confirmations(Arc::new(confirmations))
                .with_request_id(request_id);
            let answer = mcp::serve(&request, &tools, &options).await;
            let (parts, body) = answer.into_parts();
            Response::from_parts(parts, Body::from(body))
        }
    }
}

struct Pull {
    cursor: i64,
    ready: bool,
    beat: Instant,
    signals: Option<Subscription>,
    /// Notified once a unit this process served commits, which ends the
    /// wait for the next poll; forgotten when the stream goes.
    wake: Arc<tokio::sync::Notify>,
    _watch: Watch,
}

async fn stream<H: Host, const DEVELOPMENT: bool>(
    routes: Arc<Routes<H, DEVELOPMENT>>,
    query: EventsQuery,
    caller: Caller,
) -> Response {
    // A stream keeps its wake, and with signals subscribes, before its
    // first read, so a reader that opens it and then writes misses neither
    // the wake nor a signal sent between (D117).
    let hub = routes.host.hub().await;
    let wake = Arc::new(tokio::sync::Notify::new());
    let watch = {
        let wake = Arc::clone(&wake);
        Watch::open(&hub, Arc::new(move || wake.notify_one()))
    };
    let signals = query
        .signals
        .then(|| Subscription::open(&hub, &caller, &query));
    let start = match query.after {
        events::After::Cursor(cursor) => cursor,
        events::After::Head => match routes
            .host
            .events_head(query.namespace().to_owned(), caller.clone())
            .await
        {
            Ok(head) => head,
            Err(refusal) => return response_of(refusal_problem(&refusal, "")),
        },
    };
    let state = Pull {
        cursor: start,
        ready: false,
        beat: Instant::now(),
        signals,
        wake,
        _watch: watch,
    };
    let frames = futures_util::stream::unfold(state, move |mut state| {
        let routes = Arc::clone(&routes);
        let query = query.clone();
        let caller = caller.clone();
        async move {
            loop {
                let (events, next) = routes
                    .host
                    .events_since(caller.clone(), query.clone(), state.cursor)
                    .await
                    .ok()?;
                state.cursor = next;
                if !events.is_empty() {
                    let ns = query.namespace();
                    let text: String = events
                        .iter()
                        .map(|event| events::frame(event, ns))
                        .collect();
                    state.beat = Instant::now();
                    return Some((Ok::<Bytes, std::io::Error>(Bytes::from(text)), state));
                }
                if !state.ready {
                    state.ready = true;
                    state.beat = Instant::now();
                    let frame = events::ready_frame(state.cursor);
                    return Some((Ok(Bytes::from(frame)), state));
                }
                let held = state
                    .signals
                    .as_ref()
                    .map(Subscription::drain)
                    .unwrap_or_default();
                if !held.is_empty() {
                    let text: String = held
                        .iter()
                        .map(superschematic_rules_handler::signals::frame)
                        .collect();
                    state.beat = Instant::now();
                    return Some((Ok(Bytes::from(text)), state));
                }
                if state.beat.elapsed() >= routes.options.heartbeat {
                    state.beat = Instant::now();
                    return Some((Ok(Bytes::from_static(events::HEARTBEAT.as_bytes())), state));
                }
                // A commit in this process wakes the stream at once; the
                // poll finds another process's (a notify_one before the
                // wait leaves a permit, so none is missed).
                let _ = tokio::time::timeout(routes.options.poll, state.wake.notified()).await;
            }
        }
    });
    Response::builder()
        .status(200)
        .header("content-type", "text/event-stream")
        .header("cache-control", "no-store")
        .header("x-accel-buffering", "no")
        .body(Body::from_stream(frames))
        .unwrap_or_else(|_| Response::new(Body::empty()))
}

struct HostTools<'a, H> {
    host: &'a H,
    caller: Caller,
    namespace: String,
    request_id: String,
}

fn failed(message: String) -> ToolError {
    ToolError::Failed(message.into())
}

fn tool_of(entry: &Value) -> Result<Tool, ToolError> {
    serde_json::from_value::<Tool>(entry["tool"].clone())
        .map_err(|error| failed(format!("a tool reads as no MCP tool: {error}")))
}

impl<H: Host> HostTools<'_, H> {
    async fn entries(&self) -> Result<Vec<Value>, ToolError> {
        self.host
            .tools(self.namespace.clone(), self.caller.clone())
            .await
            .map_err(|refusal| failed(refusal.message))
    }

    async fn entry(&self, name: &str) -> Result<Option<Value>, ToolError> {
        self.host
            .tool(self.namespace.clone(), self.caller.clone(), name.to_owned())
            .await
            .map_err(|refusal| failed(refusal.message))
    }

    fn unknown(name: &str) -> ToolError {
        ToolError::unknown(format!("{} mode has no tool \"{name}\"", H::MODE))
    }
}

#[async_trait]
impl<H: Host> ToolSet for HostTools<'_, H> {
    async fn list(&self) -> Result<Vec<Tool>, ToolError> {
        self.entries().await?.iter().map(tool_of).collect()
    }

    /// The tool the handler marks `"confirm": true`, its policy asking
    /// (D93); `None` for any other, and for one the caller is not offered.
    async fn confirms(&self, name: &str) -> Result<Option<Tool>, ToolError> {
        self.entry(name)
            .await?
            .as_ref()
            .filter(|entry| entry["confirm"] == true)
            .map(tool_of)
            .transpose()
    }

    /// A call of a tool that asks whose arguments make no request is
    /// refused before anyone is asked, and mints and claims nothing (D98):
    /// the refusal the call itself would answer.
    async fn check(
        &self,
        name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<Option<CallOutcome>, ToolError> {
        let entry = self.entry(name).await?.ok_or_else(|| Self::unknown(name))?;
        if entry["confirm"] != true {
            return Ok(None);
        }
        let read = H::check_tool(&entry["call"], arguments);
        Ok(read.err().map(|refusal| {
            CallOutcome::Problem(H::tool_problem(&refusal, &self.request_id).json())
        }))
    }

    async fn call(
        &self,
        name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<CallOutcome, ToolError> {
        let called = self
            .host
            .call_tool(
                self.namespace.clone(),
                self.caller.clone(),
                name.to_owned(),
                arguments.clone(),
            )
            .await
            .map_err(|refusal| failed(refusal.message))?;
        match called {
            None => Err(Self::unknown(name)),
            Some(Ok(value)) => Ok(CallOutcome::Result(value)),
            Some(Err(refusal)) => Ok(CallOutcome::Problem(
                H::tool_problem(&refusal, &self.request_id).json(),
            )),
        }
    }
}
