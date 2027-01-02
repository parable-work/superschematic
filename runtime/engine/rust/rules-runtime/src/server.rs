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

use async_trait::async_trait;
use axum::Router;
use serde_json::{Map, Value};
use superschematic_rules::{Caller, Code, Refusal};
use superschematic_rules_handler::access::is_valid_namespace;
use superschematic_rules_handler::events::EventsQuery;
use superschematic_rules_handler::http::{
    decode_segment, refusal_problem, HttpRequest, HttpResponse,
};
use superschematic_rules_handler::hub::SharedHub;
use superschematic_rules_handler::{tools, QueuedEvent};
use tokio::sync::{OwnedSemaphorePermit, Semaphore};

use crate::http::{asked, Serving};
use crate::requests::{problem_of, FeatureRequest};
use crate::{Runtime, RuntimeStore, Served};

/// A registry of namespace stores. Requests borrow one store at a time.
pub type Shared = Arc<Mutex<Runtime>>;

#[doc(hidden)]
pub mod transport;
pub use transport::{
    dev_callers, random_confirmations, Authenticate, BODY_LIMIT, PERMISSIONS_HEADER, SUBJECT_HEADER,
};

/// Options for runtime mode's router.
pub type Options = transport::Options<false>;

type Gates = Arc<Mutex<BTreeMap<String, Weak<Semaphore>>>>;

/// Admission cannot take the host lock on an async worker. A host may
/// also be using the direct, synchronous API under that lock.
struct Registry {
    host: Shared,
    gates: Gates,
    jobs: bool,
    hub: SharedHub,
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
    transport::router(runtime, options)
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
    namespace: String,
    publish: bool,
    call: impl FnOnce(&mut Runtime) -> Result<T, Refusal> + Send + 'static,
) -> Result<T, Refusal>
where
    T: Send + 'static,
{
    let permit = runtime
        .gate(&namespace)
        .acquire_owned()
        .await
        .map_err(|_| busy(&namespace))?;
    let shared = Arc::clone(&runtime.host);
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
    transport::blocking(run).await
}

#[async_trait]
impl transport::Host for Registry {
    const MODE: &'static str = "runtime";

    async fn http(
        &self,
        caller: Option<Caller>,
        http_request: HttpRequest,
        request_id: String,
    ) -> Served {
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
        loop {
            let asks = Arc::clone(&asks);
            let held = read.take();
            let step = blocking(self, namespace.clone(), publish, move |runtime| {
                let (caller, request, id) = &*asks;
                Ok(runtime.http_step(caller.as_ref(), request, id, held.as_ref()))
            })
            .await;
            match step {
                Err(refusal) => return Served::Response(refusal_problem(&refusal, &request_id)),
                Ok(Serving::Done(served)) => return *served,
                Ok(Serving::Bucket(call)) => match asked(call.run().await, &request_id) {
                    Ok(bytes) => read = Some(bytes),
                    Err(response) => return Served::Response(response),
                },
            }
        }
    }

    async fn hub(&self) -> SharedHub {
        Arc::clone(&self.hub)
    }

    async fn events_head(&self, namespace: String, caller: Caller) -> Result<i64, Refusal> {
        blocking(self, namespace.clone(), false, move |runtime| {
            runtime.events_head_as(&namespace, &caller)
        })
        .await
    }

    async fn events_since(
        &self,
        caller: Caller,
        query: EventsQuery,
        cursor: i64,
    ) -> Result<(Vec<QueuedEvent>, i64), Refusal> {
        let namespace = query.namespace().to_owned();
        blocking(self, namespace, false, move |runtime| {
            runtime.events_since(&caller, &query, cursor)
        })
        .await
    }

    async fn tools(&self, namespace: String, caller: Caller) -> Result<Vec<Value>, Refusal> {
        blocking(self, namespace.clone(), false, move |runtime| {
            runtime.tools_in(&namespace, &caller)
        })
        .await
    }

    async fn tool(
        &self,
        namespace: String,
        caller: Caller,
        name: String,
    ) -> Result<Option<Value>, Refusal> {
        blocking(self, namespace.clone(), false, move |runtime| {
            runtime.tool_in(&namespace, &caller, &name)
        })
        .await
    }

    async fn call_tool(
        &self,
        namespace: String,
        caller: Caller,
        name: String,
        arguments: Map<String, Value>,
    ) -> Result<Option<Result<Value, Refusal>>, Refusal> {
        blocking(self, namespace.clone(), name == "publish", move |runtime| {
            runtime.call_tool_in(&namespace, &caller, &name, &arguments)
        })
        .await
    }

    fn check_tool(call: &Value, arguments: &Map<String, Value>) -> Result<(), Refusal> {
        if FeatureRequest::called(call, arguments)?.is_some() {
            return Ok(());
        }
        tools::request_of(call, arguments).map(|_| ())
    }

    fn tool_problem(refusal: &Refusal, request_id: &str) -> HttpResponse {
        problem_of(refusal, request_id)
    }
}
