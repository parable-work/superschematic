//! Runtime mode's routes over HTTP as an axum router (the `server` feature,
//! D117): [`crate::Runtime::http`] behind one fallback route, each call of
//! a store serialized in its own namespace, the event and signal stream as SSE
//! (woken when a unit the host serves commits, and polled for another
//! server's writes), and the MCP endpoint through the HTTP runtime's
//! stateless transport (`superschematic_http_runtime::mcp`), over the
//! caller's live-type tools plus `plan` and `publish`.
//!
//! A tool whose invocation policy asks (D93; the handler marks it
//! `"confirm": true`) runs only once the person confirms the call, as on a
//! generated server and in development mode. [`Options::confirmations`]
//! mints and redeems them, scoped to the namespace: by default under a key
//! drawn at start, with the claims kept in process. A runtime environment
//! with more than one server gives every one the same key and a store
//! they share ([`Options::with_confirmations`]), as a generated server's
//! stack does.

use std::cell::OnceCell;
use std::collections::{BTreeMap, BTreeSet};
use std::sync::{mpsc, Arc, Mutex, PoisonError, Weak};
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
use superschematic_rules::{Caller, Code, Refusal};
use superschematic_rules_handler::access::is_valid_namespace;
use superschematic_rules_handler::events::{self, EventsQuery};
use superschematic_rules_handler::http::{
    decode_segment, refusal_problem, HttpRequest, HttpResponse,
};
use tokio::sync::{OwnedSemaphorePermit, Semaphore};

use crate::http::{asked, Serving};
use crate::requests::{problem_of, FeatureRequest};
use crate::{Runtime, RuntimeStore, Served};

/// A registry of namespace stores. Requests borrow one store at a time.
pub type Shared = Arc<Mutex<Runtime>>;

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
pub struct Options {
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

impl Options {
    /// The options with a caller from `authenticate`, a read every 200
    /// milliseconds and a heartbeat every 5 seconds.
    pub fn new(authenticate: Authenticate) -> Self {
        Options {
            authenticate,
            poll: Duration::from_millis(200),
            heartbeat: Duration::from_millis(5_000),
            server_info: ServerInfo::new("superschematic-runtime", env!("CARGO_PKG_VERSION")),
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

/// Header-based caller authenticator for local/test servers: reads
/// [`SUBJECT_HEADER`] and [`PERMISSIONS_HEADER`], or falls back to `default`.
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

#[derive(Clone)]
struct Routes {
    runtime: Registry,
    options: Options,
}

type Gates = Arc<Mutex<BTreeMap<String, Weak<Semaphore>>>>;

/// Admission cannot take the host lock on an async worker. A host may
/// also be using the direct, synchronous API under that lock.
#[derive(Clone)]
struct Registry {
    host: Shared,
    gates: Gates,
    jobs: bool,
    hub: crate::hub::SharedHub,
}

/// The router: every path to runtime mode's HTTP routes, a path no route
/// serves the handler's 404.
pub fn router(runtime: Shared, options: Options) -> Router {
    let runtime = {
        let host = runtime.lock().unwrap_or_else(PoisonError::into_inner);
        Registry {
            host: Arc::clone(&runtime),
            gates: Arc::clone(&host.dispatch.gates),
            jobs: host.plans.is_some(),
            hub: Arc::clone(host.hub()),
        }
    };
    Router::new()
        .fallback(serve)
        .with_state(Routes { runtime, options })
}

/// A namespace has one connection. Its next request waits for a permit
/// asynchronously, before it consumes a blocking thread. A job closes the
/// semaphore so that even callers already queued receive a busy refusal.
#[derive(Default)]
pub(super) struct Dispatch {
    gates: Gates,
    /// Set only while a store is actually lent out, under the host lock.
    /// A request that is waiting for the host must not interrupt a direct
    /// caller in the middle of a transaction.
    lent: BTreeSet<String>,
    serving: Option<(String, OwnedSemaphorePermit)>,
}

fn busy(namespace: &str) -> Refusal {
    Refusal::new(
        Code::Busy,
        format!("namespace {namespace} is busy, retry after its current operation finishes"),
    )
}

impl Dispatch {
    /// The shared host must not open another connection in a namespace a
    /// request owns. A request, in turn, may use only its own namespace.
    pub(super) fn check(&self, namespace: &str) -> Result<(), Refusal> {
        if let Some((name, _)) = &self.serving {
            if name != namespace {
                return Err(crate::values::internal("request crossed namespaces"));
            }
        } else if self.lent.contains(namespace) {
            return Err(busy(namespace));
        }
        Ok(())
    }

    pub(super) fn waiting(&self) {
        if let Some((_, permit)) = &self.serving {
            permit.semaphore().close();
        }
    }
}

impl Registry {
    fn gate(&self, namespace: &str) -> Arc<Semaphore> {
        let mut gates = self.gates.lock().unwrap_or_else(PoisonError::into_inner);
        let entry = gates.entry(namespace.to_owned()).or_default();
        entry.upgrade().unwrap_or_else(|| {
            let gate = Arc::new(Semaphore::new(1));
            *entry = Arc::downgrade(&gate);
            gate
        })
    }
}

/// Direct access through Runtime::store and Runtime::sqlite predates the
/// router, and returns borrowed references. Such a caller can still wait
/// for the primary connection while holding Shared. The worker returns it
/// through the channel *before* locking Shared again.
#[derive(Default)]
pub(super) struct Primary {
    store: OnceCell<RuntimeStore>,
    returned: Option<mpsc::Receiver<RuntimeStore>>,
}

impl Primary {
    pub(super) fn new(store: RuntimeStore) -> Self {
        Self {
            store: OnceCell::from(store),
            returned: None,
        }
    }

    fn lend(&mut self) -> (Self, mpsc::Sender<RuntimeStore>) {
        let (send, recv) = mpsc::channel();
        let store = std::mem::replace(
            self,
            Self {
                store: OnceCell::new(),
                returned: Some(recv),
            },
        );
        (Self::new(store.into_store()), send)
    }

    fn into_store(self) -> RuntimeStore {
        self.store
            .into_inner()
            .unwrap_or_else(|| Self::receive(&self.returned))
    }

    fn receive(returned: &Option<mpsc::Receiver<RuntimeStore>>) -> RuntimeStore {
        returned
            .as_ref()
            .expect("primary store")
            .recv()
            .expect("store returned by request")
    }
}

impl std::ops::Deref for Primary {
    type Target = RuntimeStore;

    fn deref(&self) -> &RuntimeStore {
        self.store.get_or_init(|| Self::receive(&self.returned))
    }
}

impl std::ops::DerefMut for Primary {
    fn deref_mut(&mut self) -> &mut RuntimeStore {
        if self.store.get().is_none() {
            let _ = self.store.set(Self::receive(&self.returned));
        }
        self.store.get_mut().expect("initialized")
    }
}

/// Move the selected store and its recalculation queue to the request.
/// An absent secondary stays absent until normal routing and admission
/// decide whether to mount it. No connection or file is opened under the
/// registry lock. Drop also returns the store on cancellation or unwind.
struct RequestRuntime {
    shared: Shared,
    runtime: Runtime,
    primary: Option<mpsc::Sender<RuntimeStore>>,
}

impl RequestRuntime {
    fn take(shared: Shared, namespace: String, permit: OwnedSemaphorePermit) -> Self {
        let mut host = shared.lock().unwrap_or_else(PoisonError::into_inner);
        host.dispatch.lent.insert(namespace.clone());
        let mut namespaces = BTreeMap::new();
        let (store, primary) = if namespace == host.primary_namespace {
            let (store, send) = host.store.lend();
            (store, Some(send))
        } else {
            if let Some((name, store)) = host.namespaces.remove_entry(&namespace) {
                namespaces.insert(name, store);
            }
            (Primary::default(), None)
        };
        let mut recalculations = crate::recalculate::Recalculations::default();
        recalculations.take_from(&mut host.recalculations, &namespace);
        let runtime = Runtime {
            core: Arc::clone(&host.core),
            declarations: Arc::clone(&host.declarations),
            primary_namespace: host.primary_namespace.clone(),
            store,
            namespaces,
            namespace_dir: host.namespace_dir.clone(),
            sqlite_path: host.sqlite_path.clone(),
            dialect: host.dialect,
            bucket: host.bucket.clone(),
            dispatch: Dispatch {
                serving: Some((namespace, permit)),
                gates: Arc::clone(&host.dispatch.gates),
                lent: BTreeSet::new(),
            },
            binaries: host.binaries.clone(),
            plans: host.plans.clone(),
            clock: Arc::clone(&host.clock),
            runner: host.runner.clone(),
            drain: host.drain,
            policy: host.policy.clone(),
            formulas: host.formulas.clone(),
            beside: host.beside.clone(),
            recalculations,
            hub: Arc::clone(&host.hub),
            #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
            jit: host.jit.clone(),
        };
        drop(host);
        Self {
            shared,
            runtime,
            primary,
        }
    }
}

impl Drop for RequestRuntime {
    fn drop(&mut self) {
        if let Some(send) = self.primary.take() {
            let _ = send.send(std::mem::take(&mut self.runtime.store).into_store());
        }
        let mut host = self.shared.lock().unwrap_or_else(PoisonError::into_inner);
        if let Some((name, store)) = self.runtime.namespaces.pop_first() {
            host.namespaces.insert(name, store);
        }
        if let Some((namespace, permit)) = self.runtime.dispatch.serving.take() {
            host.dispatch.lent.remove(&namespace);
            host.recalculations
                .take_from(&mut self.runtime.recalculations, &namespace);
            let mut gates = host
                .dispatch
                .gates
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            let closed = permit.semaphore().is_closed();
            drop(permit);
            // A completed job's closed gate must not affect the next
            // request. Do not retain arbitrary names from request paths.
            if closed
                || gates
                    .get(&namespace)
                    .is_some_and(|gate| gate.strong_count() == 0)
            {
                gates.remove(&namespace);
            }
        }
    }
}

async fn blocking<T>(
    runtime: &Registry,
    namespace: &str,
    publish: bool,
    call: impl FnOnce(&mut Runtime) -> Result<T, Refusal> + Send + 'static,
) -> Result<T, Refusal>
where
    T: Send + 'static,
{
    let permit = runtime
        .gate(namespace)
        .acquire_owned()
        .await
        .map_err(|_| busy(namespace))?;
    let shared = Arc::clone(&runtime.host);
    let namespace = namespace.to_owned();
    let run = move || {
        let mut lease = RequestRuntime::take(shared, namespace, permit);
        call(&mut lease.runtime)
    };
    if publish && runtime.jobs {
        // A remote job can take an hour. Neither its polling nor the
        // callers it turns away should occupy Tokio's blocking pool.
        let (send, recv) = tokio::sync::oneshot::channel();
        std::thread::Builder::new()
            .name("runtime-publish".into())
            .spawn(move || {
                let _ = send.send(std::panic::catch_unwind(std::panic::AssertUnwindSafe(run)));
            })
            .map_err(|error| crate::values::internal(format!("cannot start publish: {error}")))?;
        return recv
            .await
            .map_err(|_| crate::values::internal("publish worker stopped"))?
            .unwrap_or_else(|panic| std::panic::resume_unwind(panic));
    }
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

async fn serve(State(routes): State<Routes>, request: AxumRequest) -> Response {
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
    // All three routers decode these two path segments before dispatch.
    // Leave invalid paths and unauthenticated requests to their normal
    // route errors, even while a valid namespace is being migrated.
    let mut path = http_request.path.split('/').skip(1);
    let namespace = if caller.is_some()
        && path.next().and_then(decode_segment).as_deref() == Some("namespaces")
    {
        path.next()
            .and_then(decode_segment)
            .filter(|ns| is_valid_namespace(ns))
    } else {
        None
    };
    let publish = namespace.is_some()
        && http_request.method.eq_ignore_ascii_case("POST")
        && path.next().and_then(decode_segment).as_deref() == Some("publish")
        && path.next().is_none();
    let namespace = namespace.unwrap_or_default();
    // The bucket is asked between two steps, while the runtime serves other
    // requests.
    let asks = Arc::new((caller, http_request, request_id.clone()));
    let mut read = None;
    let served = loop {
        let asks = Arc::clone(&asks);
        let held = read.take();
        let step = blocking(&routes.runtime, &namespace, publish, move |runtime| {
            let (caller, request, id) = &*asks;
            Ok(runtime.http_step(caller.as_ref(), request, id, held.as_ref()))
        })
        .await;
        match step {
            Err(refusal) => return response_of(refusal_problem(&refusal, &request_id)),
            Ok(Serving::Done(served)) => break *served,
            Ok(Serving::Bucket(call)) => match asked(call.run().await, &request_id) {
                Ok(bytes) => read = Some(bytes),
                Err(response) => break Served::Response(response),
            },
        }
    };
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
            let tools = RuntimeTools {
                runtime: routes.runtime.clone(),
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
    done: bool,
    signals: Option<crate::hub::Subscription>,
    /// Notified once a unit this process served commits, which ends the
    /// wait for the next poll; forgotten when the stream goes.
    wake: Arc<tokio::sync::Notify>,
    _watch: crate::hub::Watch,
}

async fn stream(routes: Routes, query: EventsQuery, caller: Caller) -> Response {
    // A stream keeps its wake, and with signals subscribes, before its
    // first read, so a reader that opens it and then writes misses neither
    // the wake nor a signal sent between (D117).
    let hub = &routes.runtime.hub;
    let wake = Arc::new(tokio::sync::Notify::new());
    let watch = {
        let wake = Arc::clone(&wake);
        crate::hub::Watch::open(hub, Arc::new(move || wake.notify_one()))
    };
    let signals = query
        .signals
        .then(|| crate::hub::Subscription::open(hub, &caller, &query));
    let start = {
        let (current, caller) = (query.clone(), caller.clone());
        blocking(&routes.runtime, query.namespace(), false, move |runtime| {
            runtime
                .events_head_as(current.namespace(), &caller)
                .map(|head| current.start(head))
        })
        .await
    };
    let start = match start {
        Ok(start) => start,
        Err(refusal) => return response_of(refusal_problem(&refusal, "")),
    };
    let state = Pull {
        cursor: start,
        ready: false,
        beat: Instant::now(),
        done: false,
        signals,
        wake,
        _watch: watch,
    };
    let frames = futures_util::stream::unfold(state, move |mut state| {
        let routes = routes.clone();
        let query = query.clone();
        let caller = caller.clone();
        async move {
            if state.done {
                return None;
            }
            loop {
                let (cursor, query_now, caller_now) = (state.cursor, query.clone(), caller.clone());
                let read = blocking(&routes.runtime, query.namespace(), false, move |runtime| {
                    runtime.events_since(&caller_now, &query_now, cursor)
                })
                .await;
                let (events, next) = match read {
                    Ok(read) => read,
                    Err(_) => return None,
                };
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
                    .map(crate::hub::Subscription::drain)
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

struct RuntimeTools {
    runtime: Registry,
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

impl RuntimeTools {
    async fn entries(&self) -> Result<Vec<Value>, ToolError> {
        let (caller, namespace) = (self.caller.clone(), self.namespace.clone());
        blocking(&self.runtime, &self.namespace, false, move |runtime| {
            runtime.tools_in(&namespace, &caller)
        })
        .await
        .map_err(|refusal| failed(refusal.message))
    }
}

#[async_trait]
impl ToolSet for RuntimeTools {
    async fn list(&self) -> Result<Vec<Tool>, ToolError> {
        self.entries().await?.iter().map(tool_of).collect()
    }

    /// The tool the handler marks `"confirm": true`, its policy asking
    /// (D93); `None` for any other, and for one the caller is not offered.
    async fn confirms(&self, name: &str) -> Result<Option<Tool>, ToolError> {
        self.entries()
            .await?
            .iter()
            .find(|entry| entry["tool"]["name"] == name && entry["confirm"] == true)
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
        let entries = self.entries().await?;
        let Some(entry) = entries.iter().find(|entry| entry["tool"]["name"] == name) else {
            return Err(ToolError::unknown(format!(
                "runtime mode has no tool \"{name}\""
            )));
        };
        if entry["confirm"] != true {
            return Ok(None);
        }
        let read = match FeatureRequest::called(&entry["call"], arguments) {
            Ok(Some(_)) => Ok(()),
            Ok(None) => superschematic_rules_handler::tools::request_of(&entry["call"], arguments)
                .map(|_| ()),
            Err(refusal) => Err(refusal),
        };
        Ok(read
            .err()
            .map(|refusal| CallOutcome::Problem(problem_of(&refusal, &self.request_id).json())))
    }

    async fn call(
        &self,
        name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<CallOutcome, ToolError> {
        let (caller, namespace, handle, given) = (
            self.caller.clone(),
            self.namespace.clone(),
            name.to_owned(),
            arguments.clone(),
        );
        let called = blocking(
            &self.runtime,
            &self.namespace,
            name == "publish",
            move |runtime| runtime.call_tool_in(&namespace, &caller, &handle, &given),
        )
        .await
        .map_err(|refusal| failed(refusal.message))?;
        match called {
            None => Err(ToolError::unknown(format!(
                "runtime mode has no tool \"{name}\""
            ))),
            Some(Ok(value)) => Ok(CallOutcome::Result(value)),
            Some(Err(refusal)) => Ok(CallOutcome::Problem(
                problem_of(&refusal, &self.request_id).json(),
            )),
        }
    }
}
