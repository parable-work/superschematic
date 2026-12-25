//! An API's MCP endpoint on its generated router (D81, D116): the port of
//! the TypeScript runtime's `mountMcp` and `routerTools`. [`Mount::router`]
//! is the router of `POST`, `GET` and `DELETE /api/mcp`, which a generated
//! `build_router_with` merges into its own, so the endpoint is a route of
//! the router and of the generated `Api::handle` alike.
//!
//! The endpoint goes through the runtime like every route: its controls,
//! with the router's authenticators, establish the caller, and the list
//! holds the tools whose routes that caller may call. A `tools/call` is a
//! request to its operation's route, answered through [`crate::handle`] by
//! the router's own routes, carrying the endpoint request's credentials and
//! what its host said of the connection, so the route's service step,
//! permission check, row rule and validation apply unchanged. A call of a
//! tool that asks is first a request to the route's check (D98), on a
//! router of the checks that no client reaches.

use super::{
    caller_of, check_route_tools, outcome_of, problem_of, serve, tool_request, CallGate,
    CallOutcome, ConfirmationStore, Confirmations, EndpointTool, EventSet, Options, Problem,
    RouteTool, ServerInfo, TaskSet, TaskToolConfig, Tool, ToolError, ToolSet,
};
#[cfg(feature = "server")]
use super::{MCP_MAX_BODY_BYTES, MCP_PATH};
use crate::handle::{check_service_and_auth, check_service_and_auth_open_to_links};
#[cfg(feature = "server")]
use crate::request_id::request_ids;
use crate::request_id::{request_id_of, stamp_request_id};
use crate::response::{error_bytes_response, problem_body};
#[cfg(feature = "server")]
use crate::{error_response, handle, RouteControls};
use crate::{
    ApiError, Authenticator, OperationInfo, Principal, ServiceAuthenticator, ServiceCaller,
    TaskPrincipal, DEFAULT_OPENAPI_VERSION,
};
use async_trait::async_trait;
#[cfg(feature = "server")]
use axum::body::Body;
#[cfg(feature = "server")]
use axum::extract::{MatchedPath, OriginalUri, Request, State};
#[cfg(feature = "server")]
use axum::middleware::{from_fn, Next};
#[cfg(feature = "server")]
use axum::response::{IntoResponse, Response};
#[cfg(feature = "server")]
use axum::routing::post;
#[cfg(feature = "server")]
use axum::Router;
use bytes::Bytes;
#[cfg(feature = "server")]
use bytes::BytesMut;
use http::header::{ALLOW, WWW_AUTHENTICATE};
use http::request::Parts;
use http::{HeaderValue, Method, StatusCode};
#[cfg(feature = "server")]
use http_body_util::BodyExt;
use serde_json::{Map, Value};
use std::fmt;
use std::future::Future;
use std::pin::Pin;
use std::sync::Arc;

/// A hostless async handler dispatching a whole `http::Request<Bytes>` to a
/// whole `http::Response<Bytes>`.
pub type BytesHandler = Arc<
    dyn Fn(http::Request<Bytes>) -> Pin<Box<dyn Future<Output = http::Response<Bytes>> + Send>>
        + Send
        + Sync,
>;

/// Computes the `WWW-Authenticate` header value to attach to a 401 response
/// from the MCP endpoint (RFC 9728 section 5.1, #695).
pub type ChallengeFn = Arc<dyn Fn(&Parts) -> Option<String> + Send + Sync>;

/// The key an endpoint signs its confirmations with (D93): at least
/// [`super::MIN_CONFIRMATION_KEY_BYTES`] bytes, random, the same on every
/// instance of the server. A generated entrypoint passes the `@envVars`
/// secret `outputs.api.mcpConfirmationKey` names.
#[derive(Clone, PartialEq, Eq)]
pub struct ConfirmationKey(Vec<u8>);

impl ConfirmationKey {
    /// The key's bytes.
    pub fn as_bytes(&self) -> &[u8] {
        &self.0
    }
}

// Debug leaves the key out.
impl fmt::Debug for ConfirmationKey {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("ConfirmationKey(..)")
    }
}

impl From<Vec<u8>> for ConfirmationKey {
    fn from(key: Vec<u8>) -> Self {
        Self(key)
    }
}

impl From<&[u8]> for ConfirmationKey {
    fn from(key: &[u8]) -> Self {
        Self(key.to_vec())
    }
}

impl From<String> for ConfirmationKey {
    fn from(key: String) -> Self {
        Self(key.into_bytes())
    }
}

impl From<&str> for ConfirmationKey {
    fn from(key: &str) -> Self {
        Self(key.as_bytes().to_vec())
    }
}

/// The router options of an API's MCP endpoint: [`crate::RouterOptions`]'s
/// `mcp`, the TypeScript runtime's `McpOptions`. A router whose API has
/// `outputs.api.mcp` off reads none of it.
///
/// Two options are equal when their fields are and they share one
/// confirmation store, which compares by identity.
#[derive(Clone, Default)]
pub struct EndpointOptions {
    /// The name and version `initialize` reports; the API's name and its
    /// served OpenAPI version by default.
    pub server_info: Option<ServerInfo>,
    /// Instructions `initialize` gives the client.
    pub instructions: Option<String>,
    /// Requests per minute per client on the endpoint itself; none or 0
    /// for no limit. Each call's route keeps its own `@rateLimit`.
    pub rate_limit_per_minute: Option<u32>,
    /// Seconds a request to the endpoint may take before it answers 504;
    /// none or 0 for no limit. Each call's route keeps its own `@timeout`.
    pub timeout_seconds: Option<u64>,
    /// The key the endpoint signs its confirmations with (D93). Required
    /// when a tool confirms.
    pub confirmation_key: Option<ConfirmationKey>,
    /// Seconds a confirmation is good for;
    /// [`super::DEFAULT_CONFIRMATION_TTL_SECONDS`] unless set.
    pub confirmation_ttl_seconds: Option<u64>,
    /// Where a confirmation is claimed so it redeems once: a store in the
    /// process's memory unless given, so a token is single-use per
    /// instance. A server of several instances passes one they share.
    pub confirmation_store: Option<Arc<dyn ConfirmationStore>>,
    /// What holds each call before its route runs (D158): the agent
    /// dispatcher's gate, which holds an agent run's call to its autonomy.
    /// None runs every call its route admits.
    pub call_gate: Option<Arc<dyn CallGate>>,
    /// The tools the endpoint serves beside its routes' (#617): the
    /// calendar's and the search's, which a generated server passes for a
    /// database that has them.
    pub tools: Vec<Arc<dyn EndpointTool>>,
    /// The `WWW-Authenticate` header value an unauthenticated 401 response
    /// carries (RFC 9728 section 5.1, #695).
    pub challenge: Option<ChallengeFn>,
    /// MCP Tasks (`io.modelcontextprotocol/tasks`, SEP-2663) backend.
    pub tasks: Option<Arc<dyn TaskSet>>,
    /// MCP Events (`io.modelcontextprotocol/events`, SEP-3415) backend.
    pub events: Option<Arc<dyn EventSet>>,
    /// What runs the endpoint's durable tasks through its routes (#1106):
    /// the endpoint, once built, is what it runs each task's call through.
    pub task_runner: Option<McpRouteTaskRunner>,
    /// The operations a share link with nobody signed in may call (#1360),
    /// each as `<namespace>.<name>`: the generated router's, which names
    /// those whose routes admit one. Any other tool is not offered to a
    /// link, and an endpoint with none refuses it 401.
    pub open_to_links: Vec<&'static str>,
}

impl EndpointOptions {
    /// The options with the operations a share link may call (#1360).
    #[must_use]
    pub fn with_open_to_links(mut self, operations: &[&'static str]) -> Self {
        self.open_to_links = operations.to_vec();
        self
    }

    /// The options with the key the endpoint signs its confirmations with.
    #[must_use]
    pub fn with_confirmation_key(mut self, key: impl Into<ConfirmationKey>) -> Self {
        self.confirmation_key = Some(key.into());
        self
    }

    /// The options with the store the server's instances share.
    #[must_use]
    pub fn with_confirmation_store(mut self, store: Arc<dyn ConfirmationStore>) -> Self {
        self.confirmation_store = Some(store);
        self
    }

    /// The options with the gate each call passes before its route runs.
    #[must_use]
    pub fn with_call_gate(mut self, gate: Arc<dyn CallGate>) -> Self {
        self.call_gate = Some(gate);
        self
    }

    /// The options with `tools` beside the routes' tools.
    #[must_use]
    pub fn with_tools(mut self, tools: impl IntoIterator<Item = Arc<dyn EndpointTool>>) -> Self {
        self.tools.extend(tools);
        self
    }

    /// The options with the 401 `WWW-Authenticate` challenge callback (#695).
    #[must_use]
    pub fn with_challenge(mut self, challenge: ChallengeFn) -> Self {
        self.challenge = Some(challenge);
        self
    }

    /// The options with an MCP Tasks backend.
    #[must_use]
    pub fn with_tasks(mut self, tasks: Arc<dyn TaskSet>) -> Self {
        self.tasks = Some(tasks);
        self
    }

    /// The options with an MCP Events backend.
    #[must_use]
    pub fn with_events(mut self, events: Arc<dyn EventSet>) -> Self {
        self.events = Some(events);
        self
    }
    /// The options with the runner of the endpoint's durable tasks, which
    /// the built endpoint runs each task's call through (#1106).
    #[must_use]
    pub fn with_task_runner(mut self, runner: McpRouteTaskRunner) -> Self {
        self.task_runner = Some(runner);
        self
    }
}

// Debug leaves the key out, and says only whether a store is given.
impl fmt::Debug for EndpointOptions {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("EndpointOptions")
            .field("server_info", &self.server_info)
            .field("instructions", &self.instructions)
            .field("rate_limit_per_minute", &self.rate_limit_per_minute)
            .field("timeout_seconds", &self.timeout_seconds)
            .field("confirmation_key", &self.confirmation_key)
            .field("confirmation_ttl_seconds", &self.confirmation_ttl_seconds)
            .field(
                "confirmation_store",
                &self.confirmation_store.as_ref().map(|_| ".."),
            )
            .field("call_gate", &self.call_gate.as_ref().map(|_| ".."))
            .field(
                "tools",
                &self.tools.iter().map(|t| t.tool().name).collect::<Vec<_>>(),
            )
            .field("challenge", &self.challenge.as_ref().map(|_| ".."))
            .field("tasks", &self.tasks.as_ref().map(|_| ".."))
            .field("events", &self.events.as_ref().map(|_| ".."))
            .field("task_runner", &self.task_runner.as_ref().map(|_| ".."))
            .finish()
    }
}

impl PartialEq for EndpointOptions {
    fn eq(&self, other: &Self) -> bool {
        let same_store = match (&self.confirmation_store, &other.confirmation_store) {
            (None, None) => true,
            (Some(one), Some(other)) => std::ptr::addr_eq(Arc::as_ptr(one), Arc::as_ptr(other)),
            _ => false,
        };
        let same_gate = match (&self.call_gate, &other.call_gate) {
            (None, None) => true,
            (Some(one), Some(other)) => std::ptr::addr_eq(Arc::as_ptr(one), Arc::as_ptr(other)),
            _ => false,
        };
        let same_challenge = match (&self.challenge, &other.challenge) {
            (None, None) => true,
            (Some(one), Some(other)) => std::ptr::addr_eq(Arc::as_ptr(one), Arc::as_ptr(other)),
            _ => false,
        };
        let same_tools = self.tools.len() == other.tools.len()
            && self
                .tools
                .iter()
                .zip(&other.tools)
                .all(|(one, other)| std::ptr::addr_eq(Arc::as_ptr(one), Arc::as_ptr(other)));
        let same_tasks = match (&self.tasks, &other.tasks) {
            (None, None) => true,
            (Some(one), Some(other)) => std::ptr::addr_eq(Arc::as_ptr(one), Arc::as_ptr(other)),
            _ => false,
        };
        let same_events = match (&self.events, &other.events) {
            (None, None) => true,
            (Some(one), Some(other)) => std::ptr::addr_eq(Arc::as_ptr(one), Arc::as_ptr(other)),
            _ => false,
        };
        let same_runner = match (&self.task_runner, &other.task_runner) {
            (None, None) => true,
            (Some(one), Some(other)) => Arc::ptr_eq(&one.endpoint, &other.endpoint),
            _ => false,
        };
        same_store
            && same_runner
            && same_gate
            && same_challenge
            && same_tasks
            && same_events
            && same_tools
            && self.server_info == other.server_info
            && self.instructions == other.instructions
            && self.rate_limit_per_minute == other.rate_limit_per_minute
            && self.timeout_seconds == other.timeout_seconds
            && self.confirmation_key == other.confirmation_key
            && self.confirmation_ttl_seconds == other.confirmation_ttl_seconds
    }
}

impl Eq for EndpointOptions {}

/// Shared configuration for mounting an MCP endpoint directly over
/// [`BytesHandler`] callbacks with no axum router under it (D116).
pub struct DirectMount<'a> {
    pub api: &'a str,
    pub version: &'a str,
    pub requires_auth: bool,
    pub tools: &'a str,
    pub operations: &'a [OperationInfo],
    pub routes: BytesHandler,
    pub checks: Option<BytesHandler>,
    pub manual_routes: bool,
    pub authenticator: Option<Arc<dyn Authenticator>>,
    pub service_authenticator: Option<Arc<dyn ServiceAuthenticator>>,
}

/// A built hostless MCP endpoint that serves `POST`, `GET` and `DELETE` on
/// `/api/mcp` directly over `http::Request<Bytes>` -> `http::Response<Bytes>`.
pub struct DirectEndpoint {
    endpoint: Arc<Endpoint>,
    requires_auth: bool,
    service_authenticator: Option<Arc<dyn ServiceAuthenticator>>,
    challenge: Option<ChallengeFn>,
}

impl DirectMount<'_> {
    /// Builds a [`DirectEndpoint`] after validating the tool table, operations,
    /// confirmation key and authenticator.
    pub fn build(self, options: &EndpointOptions) -> Result<DirectEndpoint, String> {
        let (endpoint, _) = build_endpoint(
            self.api,
            self.version,
            self.requires_auth,
            self.tools,
            self.operations,
            self.routes,
            self.checks,
            self.manual_routes,
            self.authenticator,
            options,
        )?;
        let endpoint = Arc::new(endpoint);
        if let Some(runner) = &options.task_runner {
            runner.mount(&endpoint);
        }
        Ok(DirectEndpoint {
            endpoint,
            requires_auth: self.requires_auth,
            service_authenticator: self.service_authenticator,
            challenge: options.challenge.clone(),
        })
    }
}

impl DirectEndpoint {
    /// Answers a request to `/api/mcp` directly with no axum router.
    pub async fn handle(&self, mut request: http::Request<Bytes>) -> http::Response<Bytes> {
        let request_id = request_id_of(request.headers());
        if let Ok(header) = HeaderValue::from_str(&request_id) {
            request
                .headers_mut()
                .insert(crate::response::REQUEST_ID_HEADER, header);
        }
        if !matches!(
            *request.method(),
            Method::POST | Method::GET | Method::DELETE
        ) {
            let mut response = http::Response::new(Bytes::new());
            *response.status_mut() = StatusCode::METHOD_NOT_ALLOWED;
            response
                .headers_mut()
                .insert(ALLOW, HeaderValue::from_static("DELETE, GET, POST"));
            return stamp_request_id(response, &request_id);
        }
        let (mut parts, body) = request.into_parts();
        // A task's principal is an in-process call's, never a request's.
        parts.extensions.remove::<TaskPrincipal>();
        let challenge_header = self.challenge.as_ref().and_then(|f| f(&parts));
        let authenticator = if self.requires_auth {
            self.endpoint.authenticator.as_deref()
        } else {
            None
        };
        let service = self.service_authenticator.as_deref();
        let auth_result = if self.endpoint.open_to_links() {
            check_service_and_auth_open_to_links(&parts, service, None, authenticator, &[], None)
                .await
        } else {
            check_service_and_auth(&parts, service, None, authenticator, &[], None).await
        };
        let (service, principal) = match auth_result {
            Ok(pair) => pair,
            Err(err) => {
                let mut response = error_bytes_response(err);
                if response.status() == StatusCode::UNAUTHORIZED
                    && !response.headers().contains_key(WWW_AUTHENTICATE)
                {
                    if let Some(value) = challenge_header
                        .as_deref()
                        .and_then(|v| HeaderValue::from_str(v).ok())
                    {
                        response.headers_mut().insert(WWW_AUTHENTICATE, value);
                    }
                }
                return stamp_request_id(response, &request_id);
            }
        };
        parts.extensions.remove::<Principal>();
        parts.extensions.remove::<ServiceCaller>();
        let request = http::Request::from_parts(parts, body);
        let options = self
            .endpoint
            .server
            .clone()
            .with_caller(caller_of(
                principal.as_ref().map(|p| p.subject.as_str()),
                service.as_ref().map(|c| c.deployable.as_str()),
            ))
            .with_request_id(request_id.as_str())
            .with_event_permits(event_permits(
                self.endpoint.authenticator.clone(),
                principal.as_ref(),
            ))
            .with_caller_principal(task_caller(principal.as_ref(), service.as_ref()))
            .with_event_subscriber(super::EventSubscriber::of("", principal.as_ref()));
        let tools = RouterTools {
            endpoint: &self.endpoint,
            incoming: &request,
            principal,
            request_id: &request_id,
        };
        let mut response = serve(&request, &tools, &options).await;
        if response.status() == StatusCode::UNAUTHORIZED
            && !response.headers().contains_key(WWW_AUTHENTICATE)
        {
            if let Some(value) = challenge_header
                .as_deref()
                .and_then(|v| HeaderValue::from_str(v).ok())
            {
                response.headers_mut().insert(WWW_AUTHENTICATE, value);
            }
        }
        stamp_request_id(response, &request_id)
    }
}

#[allow(clippy::too_many_arguments)]
fn build_endpoint(
    api: &str,
    version: &str,
    requires_auth: bool,
    tools_json: &str,
    operations: &[OperationInfo],
    routes: BytesHandler,
    checks: Option<BytesHandler>,
    manual_routes: bool,
    authenticator: Option<Arc<dyn Authenticator>>,
    options: &EndpointOptions,
) -> Result<(Endpoint, Option<Arc<dyn Authenticator>>), String> {
    let tools: Vec<RouteTool> = serde_json::from_str(tools_json)
        .map_err(|error| format!("the MCP tool table of {api} does not read: {error}"))?;
    check_route_tools(&tools)?;
    for extra in &options.tools {
        let name = extra.tool().name;
        if tools.iter().any(|tool| tool.tool.name == name) {
            return Err(format!(
                "MCP tool {name} of {api} is both a route's and the endpoint's own"
            ));
        }
    }
    let mut entries = Vec::with_capacity(tools.len());
    for tool in tools {
        let operation = operations
            .iter()
            .find(|operation| {
                tool.operation
                    .strip_prefix(operation.namespace)
                    .and_then(|rest| rest.strip_prefix('.'))
                    == Some(operation.name)
            })
            .copied()
            .ok_or_else(|| {
                format!(
                    "MCP tool {} names operation {}, which the router of {api} does not have",
                    tool.tool.name, tool.operation
                )
            })?;
        let method = Method::from_bytes(operation.method.as_bytes()).map_err(|_| {
            format!(
                "MCP tool {}'s operation {} has the method {}, which is none",
                tool.tool.name, tool.operation, operation.method
            )
        })?;
        entries.push(Entry {
            open_to_links: options.open_to_links.contains(&tool.operation.as_str()),
            tool,
            operation,
            method,
        });
    }
    let confirmations = match entries.iter().find(|entry| entry.tool.confirm) {
        None => None,
        Some(confirming) => {
            let name = &confirming.tool.tool.name;
            let key = options.confirmation_key.as_ref().ok_or_else(|| {
                format!(
                    "MCP tool {name} of {api} runs only once the person confirms it, so RouterOptions.mcp.confirmation_key is required: a random secret of at least 32 bytes, the same on every instance (D93)"
                )
            })?;
            let refused = |error| format!("the MCP endpoint of {api}: {error}");
            let mut confirmations = Confirmations::new(key.as_bytes())
                .map_err(refused)?
                .with_scope(api);
            if let Some(seconds) = options.confirmation_ttl_seconds {
                confirmations = confirmations.with_ttl_seconds(seconds).map_err(refused)?;
            }
            if let Some(store) = &options.confirmation_store {
                confirmations = confirmations.with_store(Arc::clone(store));
            }
            Some(Arc::new(confirmations))
        }
    };
    let version = match version {
        "" => DEFAULT_OPENAPI_VERSION,
        version => version,
    };
    let mut server = Options::new(
        options
            .server_info
            .clone()
            .unwrap_or_else(|| ServerInfo::new(api, version)),
    );
    if let Some(instructions) = options
        .instructions
        .as_deref()
        .filter(|text| !text.is_empty())
    {
        server = server.with_instructions(instructions);
    }
    if let Some(confirmations) = confirmations {
        server = server.with_confirmations(confirmations);
    }
    if let Some(tasks) = &options.tasks {
        server = server.with_tasks(Arc::clone(tasks));
    }
    if let Some(events) = &options.events {
        server = server.with_events(Arc::clone(events));
    }
    let auth_for_controls = if requires_auth {
        let auth = authenticator.as_ref().ok_or_else(|| {
            format!("the MCP endpoint of {api} needs a caller, and its router has no authenticator")
        })?;
        Some(Arc::clone(auth))
    } else {
        None
    };
    Ok((
        Endpoint {
            api: api.to_owned(),
            entries,
            routes,
            checks,
            manual_routes,
            authenticator,
            call_gate: options.call_gate.clone(),
            tools: options.tools.clone(),
            server,
        },
        auth_for_controls,
    ))
}

/// What a generated router says about its MCP endpoint, and what it hands
/// it: the TypeScript runtime's `McpMount` with the router's parts beside
/// it.
#[cfg(feature = "server")]
pub struct Mount<'a> {
    /// The API's name: the server's default name, the scope a confirmation
    /// is bound to, and the name in an unknown tool's error.
    pub api: &'a str,
    /// The server's default version: the router's served OpenAPI version.
    pub version: &'a str,
    /// Whether the endpoint needs a caller: true when a route of the API
    /// does, so the endpoint authenticates as those routes do and answers
    /// 401 without a credential.
    pub requires_auth: bool,
    /// The build's tool table, as JSON: a list of [`RouteTool`], each
    /// naming its operation as `<namespace>.<name>`.
    pub tools: &'a str,
    /// The router's operation table, the generated `operations::ALL`.
    pub operations: &'a [OperationInfo],
    /// The router's routes, which a call runs through.
    pub routes: Router,
    /// The routes' checks (D98): a router that answers a request with what
    /// its route would refuse it with before the implementation runs, and
    /// with a success otherwise. None checks no call, and each is confirmed
    /// and refused, if at all, once it runs.
    pub checks: Option<Router>,
    /// Whether `routes` holds the `@manualRouteRegistration` operations'
    /// routes. A tool of one answers 501 where it does not.
    pub manual_routes: bool,
    /// The router's authenticator: it establishes the endpoint's caller,
    /// and says which tools' routes that caller may call. None for a router
    /// no route of which needs a caller.
    pub authenticator: Option<Arc<dyn Authenticator>>,
    /// The router's service authenticator, which verifies a service
    /// credential the endpoint's request carries (D37). None for a router
    /// with no service step.
    pub service_authenticator: Option<Arc<dyn ServiceAuthenticator>>,
    /// Whether the router serves with a transport under it
    /// ([`crate::RouterOptions::transport`]): without one the endpoint's
    /// rate limit and timeout are its host's (D116).
    pub transport: bool,
}

#[cfg(feature = "server")]
fn router_handler(router: Router) -> BytesHandler {
    Arc::new(move |request| {
        let router = router.clone();
        Box::pin(async move { handle(&router, request).await })
    })
}

#[cfg(feature = "server")]
impl Mount<'_> {
    /// The router of the API's MCP endpoint: `POST /api/mcp`, and `GET` and
    /// `DELETE`, which answer 405, each behind the endpoint's controls.
    /// Each request lists the tools whose routes its caller may call, by
    /// the route's auth requirement and the authenticator's `permits`, and
    /// runs a call through the routes, a call of a tool that confirms once
    /// the person confirms it, bound to the caller (D93), and only once its
    /// route's check admits it (D98).
    ///
    /// The `Err` says what is wrong with the mount: a tool table that does
    /// not read, two tools of one name, a tool that names an operation the
    /// router does not have, one that asks and takes the confirmation's
    /// argument, a tool that confirms with no confirmation key or a short
    /// one, and an endpoint that needs a caller with no authenticator.
    pub fn router(self, options: &EndpointOptions) -> Result<Router, String> {
        let (endpoint, auth_for_controls) = build_endpoint(
            self.api,
            self.version,
            self.requires_auth,
            self.tools,
            self.operations,
            router_handler(self.routes),
            self.checks.map(router_handler),
            self.manual_routes,
            self.authenticator,
            options,
        )?;

        // The endpoint's own controls, in a route's order: its rate limit,
        // the service step, the caller a route of the API needs, then its
        // timeout. It reads its body itself, up to the transport's limit.
        let mut controls = RouteControls::under(self.transport);
        if let Some(per_minute) = options.rate_limit_per_minute.filter(|limit| *limit > 0) {
            controls = controls.rate_limit(per_minute);
        }
        if let Some(authenticator) = &self.service_authenticator {
            controls = controls.identify_service(Arc::clone(authenticator));
        }
        if let Some(authenticator) = auth_for_controls {
            controls = controls.authorize(authenticator, &[]);
            if endpoint.open_to_links() {
                controls = controls.open_to_links();
            }
        }
        if let Some(seconds) = options.timeout_seconds.filter(|seconds| *seconds > 0) {
            controls = controls.timeout_seconds(seconds);
        }
        let endpoint = Arc::new(endpoint);
        if let Some(runner) = &options.task_runner {
            runner.mount(&endpoint);
        }
        let route = controls.apply(post(answer).get(answer).delete(answer));
        let mut router = Router::new().route(MCP_PATH, route).with_state(endpoint);
        if let Some(challenge) = options.challenge.clone() {
            router = router.layer(from_fn(move |request: Request, next: Next| {
                let challenge = Arc::clone(&challenge);
                async move {
                    let (parts, body) = request.into_parts();
                    let header_value = challenge(&parts);
                    let mut response = next.run(Request::from_parts(parts, body)).await;
                    if response.status() == StatusCode::UNAUTHORIZED
                        && !response.headers().contains_key(WWW_AUTHENTICATE)
                    {
                        if let Some(value) =
                            header_value.and_then(|v| HeaderValue::from_str(&v).ok())
                        {
                            response.headers_mut().insert(WWW_AUTHENTICATE, value);
                        }
                    }
                    response
                }
            }));
        }
        Ok(router.layer(from_fn(request_ids)))
    }
}

// One tool of the endpoint, and the operation whose route a call of it
// runs through.
struct Entry {
    tool: RouteTool,
    operation: OperationInfo,
    method: Method,
    // Whether the operation's route admits a share link with nobody signed
    // in (#1360).
    open_to_links: bool,
}

// A mounted endpoint: what every request to it is served with.
struct Endpoint {
    api: String,
    entries: Vec<Entry>,
    routes: BytesHandler,
    checks: Option<BytesHandler>,
    manual_routes: bool,
    authenticator: Option<Arc<dyn Authenticator>>,
    // What holds each call before its route runs (D158).
    call_gate: Option<Arc<dyn CallGate>>,
    // The tools beside the routes' (#617), offered to a caller alone.
    tools: Vec<Arc<dyn EndpointTool>>,
    // What the transport says about the server, without a request's caller
    // and id.
    server: Options,
}

impl Endpoint {
    // Whether a share link with nobody signed in may call some tool of the
    // endpoint, which then admits it and offers it those alone (#1360).
    fn open_to_links(&self) -> bool {
        self.entries.iter().any(|entry| entry.open_to_links)
    }
}

// answer serves one request to the endpoint, as the caller its controls
// established.
#[cfg(feature = "server")]
async fn answer(State(endpoint): State<Arc<Endpoint>>, request: Request) -> Response {
    let (mut parts, body) = request.into_parts();
    // What the endpoint's own route put on the request is no part of a
    // call's: the route of the call establishes its own.
    let principal = parts.extensions.remove::<Principal>();
    let service = parts.extensions.remove::<ServiceCaller>();
    parts.extensions.remove::<TaskPrincipal>();
    parts.extensions.remove::<MatchedPath>();
    parts.extensions.remove::<OriginalUri>();
    let request_id = request_id_of(&parts.headers);
    let Ok(body) = read_capped(body, MCP_MAX_BODY_BYTES).await else {
        return error_response(ApiError::bad_request("The request body could not be read"))
            .into_response();
    };
    let request = http::Request::from_parts(parts, body);
    let options = endpoint
        .server
        .clone()
        .with_caller(caller_of(
            principal
                .as_ref()
                .map(|principal| principal.subject.as_str()),
            service.as_ref().map(|caller| caller.deployable.as_str()),
        ))
        .with_request_id(request_id.as_str())
        .with_event_permits(event_permits(
            endpoint.authenticator.clone(),
            principal.as_ref(),
        ))
        .with_caller_principal(task_caller(principal.as_ref(), service.as_ref()))
        .with_event_subscriber(super::EventSubscriber::of("", principal.as_ref()));
    let tools = RouterTools {
        endpoint: &endpoint,
        incoming: &request,
        principal,
        request_id: &request_id,
    };
    serve(&request, &tools, &options).await.map(Body::from)
}

// task_caller is the principal a task the request creates runs as: the
// caller's subject and the permissions the call holds, an API key's
// narrowing among them, and the calling service; none for neither.
fn task_caller(
    principal: Option<&Principal>,
    service: Option<&ServiceCaller>,
) -> super::TaskCaller {
    super::TaskCaller {
        subject: principal.map(|p| p.subject.clone()).unwrap_or_default(),
        deployable: service.map(|s| s.deployable.clone()),
        permissions: principal.map(|p| p.permissions.clone()).unwrap_or_default(),
        guest: principal.is_some_and(|p| p.guest),
    }
}

// event_permits is whether the caller holds an event's required
// permissions, as the endpoint's authenticator checks a route's: none
// without a caller.
fn event_permits(
    authenticator: Option<Arc<dyn Authenticator>>,
    principal: Option<&Principal>,
) -> super::EventPermits {
    let held = principal
        .filter(|p| !p.is_link())
        .map(|p| p.permissions.clone());
    Arc::new(move |required: &[String]| match (&held, &authenticator) {
        (None, _) => false,
        (Some(held), Some(authenticator)) => authenticator.permits(held, required),
        (Some(held), None) => crate::auth::has_any_permission(held, required),
    })
}

// read_capped reads a body up to limit bytes and one frame past it, which
// the transport then refuses as too large without the rest being read.
#[cfg(feature = "server")]
async fn read_capped(mut body: Body, limit: usize) -> Result<Bytes, axum::Error> {
    let mut read = BytesMut::new();
    while let Some(frame) = body.frame().await {
        if let Ok(data) = frame?.into_data() {
            read.extend_from_slice(&data);
            if read.len() > limit {
                break;
            }
        }
    }
    Ok(read.freeze())
}

// The tools one request to the endpoint is served, as its caller.
struct RouterTools<'a> {
    endpoint: &'a Endpoint,
    incoming: &'a http::Request<Bytes>,
    principal: Option<Principal>,
    request_id: &'a str,
}

impl RouterTools<'_> {
    // offered is whether the caller may call the tool's route: its auth
    // requirement, by the authenticator's permits, admits the caller the
    // endpoint's controls established.
    fn offered(&self, entry: &Entry) -> bool {
        if !entry.operation.requires_auth {
            return true;
        }
        if self.principal.as_ref().is_some_and(Principal::is_link) {
            // The build opens no operation that needs a permission, and a
            // link holds none.
            return entry.open_to_links && entry.operation.permissions.is_empty();
        }
        self.endpoint
            .authenticator
            .as_ref()
            .is_some_and(|authenticator| {
                entry
                    .operation
                    .admit_end_user(authenticator.as_ref(), self.principal.clone())
                    .is_ok()
            })
    }

    // The caller of the tools beside the routes', the calendar's and the
    // search's, which are none of a share link's (#1360).
    fn person(&self) -> Option<&Principal> {
        self.principal.as_ref().filter(|p| !p.is_link())
    }

    // entry is the tool the caller is offered under name.
    fn entry(&self, name: &str) -> Result<&Entry, ToolError> {
        self.endpoint
            .entries
            .iter()
            .find(|entry| entry.tool.tool.name == name)
            .filter(|entry| self.offered(entry))
            .ok_or_else(|| {
                ToolError::unknown(format!(
                    "{} has no tool {}",
                    self.endpoint.api,
                    Value::from(name)
                ))
            })
    }

    // request_of is the request a call of the tool makes to its route, with
    // what the endpoint's host said of the connection, which the route's
    // authenticator reads as the endpoint's did (D116); or the refusal of
    // arguments no request carries, and of a manual operation's tool on a
    // router that holds no route for it.
    fn request_of(
        &self,
        entry: &Entry,
        arguments: &Map<String, Value>,
    ) -> Result<http::Request<Bytes>, Problem> {
        let mut request = tool_request(
            &entry.tool,
            &entry.method,
            entry.operation.path,
            arguments,
            self.incoming,
            self.request_id,
        )?;
        if entry.operation.manual && !self.endpoint.manual_routes {
            return Err(problem_body(
                &ApiError::not_implemented(format!(
                    "{} has no manual route handler",
                    entry.operation.name
                )),
                Some(self.request_id),
            ));
        }
        *request.extensions_mut() = self.incoming.extensions().clone();
        Ok(request)
    }
}

#[async_trait]
impl ToolSet for RouterTools<'_> {
    async fn list(&self) -> Result<Vec<Tool>, ToolError> {
        let mut tools: Vec<Tool> = self
            .endpoint
            .entries
            .iter()
            .filter(|entry| self.offered(entry))
            .map(|entry| entry.tool.listed())
            .collect();
        if self.person().is_some() {
            tools.extend(self.endpoint.tools.iter().map(|tool| tool.tool()));
        }
        Ok(tools)
    }

    async fn call(
        &self,
        name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<CallOutcome, ToolError> {
        if let Some(principal) = self.person() {
            if let Some(tool) = self.endpoint.tools.iter().find(|t| t.tool().name == name) {
                return tool.call(principal, arguments).await;
            }
        }
        let entry = self.entry(name)?;
        let mut request = match self.request_of(entry, arguments) {
            Ok(request) => request,
            Err(problem) => return Ok(CallOutcome::Problem(problem)),
        };
        // An agent run's call is held to its autonomy before its route runs
        // (D158, D183). Mark the inner route request when call_gate ran so
        // the underlying route handler does not gate it a second time (#622).
        if let Some(gate) = &self.endpoint.call_gate {
            if let Some(problem) = gate
                .check(self.principal.as_ref(), &entry.tool, arguments)
                .await?
            {
                return Ok(CallOutcome::Problem(problem));
            }
            request.extensions_mut().insert(crate::McpGated);
        }
        let path = request.uri().path().to_owned();
        let response = (self.endpoint.routes)(request).await;
        Ok(outcome_of(&response, self.request_id, &path))
    }

    async fn confirms(&self, name: &str) -> Result<Option<Tool>, ToolError> {
        Ok(self
            .endpoint
            .entries
            .iter()
            .find(|entry| entry.tool.tool.name == name)
            .filter(|entry| entry.tool.confirm && self.offered(entry))
            .map(|entry| entry.tool.tool.clone()))
    }

    // The call's request through its route's check (D98, #594): the same
    // request call makes, and every step of the route before the
    // implementation but its rate limit, peeking @idempotent stores read-only.
    async fn check(
        &self,
        name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<Option<CallOutcome>, ToolError> {
        let entry = self.entry(name)?;
        let request = match self.request_of(entry, arguments) {
            Ok(request) => request,
            Err(problem) => return Ok(Some(CallOutcome::Problem(problem))),
        };
        let Some(checks) = &self.endpoint.checks else {
            return Ok(None);
        };
        let path = request.uri().path().to_owned();
        let response = (checks)(request).await;
        if response
            .headers()
            .get(crate::idempotency::REPLAY_HEADER)
            .is_some_and(|value| value == "true")
        {
            return Ok(Some(outcome_of(&response, self.request_id, &path)));
        }
        Ok((response.status().as_u16() >= 400)
            .then(|| CallOutcome::Problem(problem_of(&response, self.request_id))))
    }

    async fn task_config(&self, name: &str) -> Result<Option<TaskToolConfig>, ToolError> {
        // A task runs after its request, whose share link may have ended by
        // then, so a link's call runs in the request (#1360).
        if self.principal.is_some() && self.person().is_none() {
            return Ok(None);
        }
        Ok(self
            .endpoint
            .entries
            .iter()
            .find(|entry| entry.tool.tool.name == name)
            .filter(|entry| self.offered(entry))
            .and_then(|entry| entry.tool.task.clone()))
    }
}

/// What runs an MCP endpoint's durable tasks (#1106): each task's tool
/// call, a request to the tool's route made in process as the task's
/// caller ([`TaskPrincipal`]), so the route's auth step, permission check,
/// gate, row rules and validation apply to the principal the task recorded,
/// narrowed to what the subject holds now. What the route answers, an
/// error among it, is the task's result, as `tools/call` would answer it.
/// The request is made in the tenant the worker runs the task in (#1269).
///
/// It runs nothing until an endpoint built with it
/// ([`EndpointOptions::with_task_runner`]) is mounted in the process: a
/// task it takes before then fails, saying so. Clones share the endpoint.
#[derive(Clone, Default)]
pub struct McpRouteTaskRunner {
    endpoint: Arc<std::sync::OnceLock<Arc<Endpoint>>>,
}

impl fmt::Debug for McpRouteTaskRunner {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("McpRouteTaskRunner")
            .field("mounted", &self.endpoint.get().is_some())
            .finish()
    }
}

impl McpRouteTaskRunner {
    /// A runner of no endpoint yet.
    pub fn new() -> Self {
        Self::default()
    }

    /// Whether an endpoint built with the runner is mounted.
    pub fn mounted(&self) -> bool {
        self.endpoint.get().is_some()
    }

    // mount makes the runner run its tasks through endpoint, the first
    // endpoint built with it.
    fn mount(&self, endpoint: &Arc<Endpoint>) {
        let _ = self.endpoint.set(Arc::clone(endpoint));
    }

    /// What a call of `tool` with `arguments` answers, as a `tools/call`
    /// result, run as `principal` (none: the request carries no caller).
    pub async fn call(
        &self,
        tool: &str,
        arguments: &Map<String, Value>,
        principal: Option<Principal>,
    ) -> Result<Value, String> {
        let endpoint = self.endpoint.get().ok_or_else(|| {
            format!("the server runs no MCP endpoint in this process, so the task's call of {tool} does not run here")
        })?;
        let entry = endpoint
            .entries
            .iter()
            .find(|entry| entry.tool.tool.name == tool)
            .ok_or_else(|| format!("{} has no tool {}", endpoint.api, Value::from(tool)))?;
        let request_id = request_id_of(&http::HeaderMap::new());
        let incoming = http::Request::new(Bytes::new());
        let mut request = match tool_request(
            &entry.tool,
            &entry.method,
            entry.operation.path,
            arguments,
            &incoming,
            &request_id,
        ) {
            Ok(request) => request,
            Err(problem) => {
                return Ok(super::transport::tool_result(CallOutcome::Problem(problem)))
            }
        };
        if entry.operation.manual && !endpoint.manual_routes {
            let problem = problem_body(
                &ApiError::not_implemented(format!(
                    "{} has no manual route handler",
                    entry.operation.name
                )),
                Some(&request_id),
            );
            return Ok(super::transport::tool_result(CallOutcome::Problem(problem)));
        }
        if let Some(gate) = &endpoint.call_gate {
            match gate.check(principal.as_ref(), &entry.tool, arguments).await {
                Ok(Some(problem)) => {
                    return Ok(super::transport::tool_result(CallOutcome::Problem(problem)))
                }
                Ok(None) => {}
                Err(err) => return Err(err.to_string()),
            }
            request.extensions_mut().insert(crate::McpGated);
        }
        if let Some(principal) = principal {
            request.extensions_mut().insert(TaskPrincipal(principal));
        }
        // The route runs in the tenant the call runs as (#1269): a task's
        // worker runs it in the task's tenant, and the request carries no
        // host or path to resolve one from, so it carries the tenant as a
        // request the tenant layer resolved does.
        #[cfg(any(feature = "postgres", feature = "sqlite"))]
        if let Some(tenant) = crate::tenancy::current_tenant() {
            request.extensions_mut().insert(tenant);
        }
        let path = request.uri().path().to_owned();
        let response = (endpoint.routes)(request).await;
        Ok(super::transport::tool_result(outcome_of(
            &response,
            &request_id,
            &path,
        )))
    }
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
#[async_trait]
impl super::McpTaskRunner for McpRouteTaskRunner {
    async fn run(
        &self,
        task: &super::McpTaskRow,
        caller: &super::TaskCaller,
        _progress: &super::McpTaskProgress,
    ) -> Result<super::McpTaskOutcome, super::TaskErrorPayload> {
        // The caller the task recorded, with the permissions it runs with;
        // a task of a call with no caller makes a request with none.
        let principal = (!caller.subject.is_empty()).then(|| Principal {
            subject: caller.subject.clone(),
            permissions: caller.permissions.clone(),
            guest: caller.guest,
            ..Principal::default()
        });
        // The task's operation key names the route when the row holds one,
        // else its tool does.
        let tool = self
            .endpoint
            .get()
            .and_then(|endpoint| {
                endpoint.entries.iter().find(|entry| {
                    !task.operation.is_empty() && entry.operation.name == task.operation
                })
            })
            .map_or(task.tool.as_str(), |entry| entry.tool.tool.name.as_str());
        let result = self
            .call(tool, &task.arguments, principal)
            .await
            .map_err(|message| super::TaskErrorPayload {
                code: -32603,
                message,
                data: None,
            })?;
        match result {
            Value::Object(result) => Ok(super::McpTaskOutcome::Completed(result)),
            other => Err(super::TaskErrorPayload {
                code: -32603,
                message: format!("the call answered {other}, which is no tool result"),
                data: None,
            }),
        }
    }
}

/// Whole-response equivalent of [`reached`] (204 No Content) for hostless
/// direct route checks.
pub fn reached_bytes() -> http::Response<Bytes> {
    let mut response = http::Response::new(Bytes::new());
    *response.status_mut() = StatusCode::NO_CONTENT;
    response
}

/// What a route's check answers a request nothing refused (D98): it would
/// reach the implementation. A generated router's check of a route runs
/// the route's controls but its rate limit, then its decoding, and answers
/// this in the implementation's place.
#[cfg(feature = "server")]
pub fn reached() -> Response {
    http::StatusCode::NO_CONTENT.into_response()
}
