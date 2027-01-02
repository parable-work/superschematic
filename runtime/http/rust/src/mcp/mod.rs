//! The MCP endpoint of a generated API (D81, D116): `POST /api/mcp` serves
//! the API's visible `@mcp` operations as MCP tools over the streamable
//! HTTP transport, statelessly, as the TypeScript runtime's `mcp.ts` serves
//! them and the Go runtime's mcp package does, with the conventions this
//! module copied from the engine's own endpoint, which went with the engine
//! (D103, #587). The three are held to the exchanges the engine recorded,
//! `runtime/engine/testdata/http/mcp.json`.
//!
//! - The 2025 revisions (a request with no per-request `_meta` envelope):
//!   `initialize`, negotiating one of [`MCP_INITIALIZE_VERSIONS`], `ping`,
//!   `tools/list` and `tools/call`, alone or in a batch. A request answers
//!   200 with a `text/event-stream` body of one `message` event per
//!   request; notifications and posted responses alone answer 202.
//! - 2026-07-28 (a request whose `params._meta` carries the
//!   `io.modelcontextprotocol/protocolVersion` claim): `server/discover`,
//!   `ping`, `tools/list` and `tools/call`, each answered as one JSON body,
//!   every result marked complete and stamped with the server's identity.
//! - GET and DELETE answer 405: a stateless server keeps no session and
//!   opens no stream.
//!
//! [`serve`] is the transport over any [`ToolSet`]. It takes a request
//! whose body is read and answers a response whose body is bytes, so it
//! needs no HTTP server; it awaits its tool set and its confirmation store
//! and nothing else, so it needs no executor beyond one that polls it. A
//! generated router mounts it as a route of its own ([`Mount`], which its
//! [`crate::RouterOptions`]' [`EndpointOptions`] configure), with a tool
//! set whose call is a request to the tool's route as the caller the
//! endpoint's own request authenticated (D116): [`RouteTool`] is a tool of
//! that table, [`tool_request`] the request a call makes, and
//! [`outcome_of`] what the route's response comes to. A call the route
//! refuses returns a tool error (`isError`) whose structured content is the
//! problem document the route answered; a tool the caller has not got is a
//! JSON-RPC invalid-params error.
//!
//! A tool whose invocation policy is ask runs only once the person confirms
//! the call (D93; [`ToolSet::confirms`], [`Confirmations`]):
//!
//! - A 2026-07-28 client whose envelope's capabilities elicit forms is
//!   asked in band: the call answers `input_required` with one
//!   `elicitation/create`, whose message is the call's summary, and its
//!   `requestState` a confirmation the client sends back with the person's
//!   answer. `accept` runs the call; `decline` and `cancel` are a tool
//!   error, `confirmation_declined`, and run nothing.
//! - Any other client, every client of the 2025 revisions among them, gets
//!   a two-step confirmation: the call answers a tool error,
//!   `confirmation_required`, whose details hold the summary and a
//!   `confirmationToken`, and runs nothing; the same call with that token
//!   in its `confirmationToken` argument runs.
//!
//! A token binds the tool, the caller and the exact arguments, expires, is
//! claimed once, and is an HMAC under the endpoint's confirmation key; one
//! that does not redeem asks again, saying why.
//!
//! Only a call that would reach the tool's implementation is confirmed
//! (D98): before the endpoint mints a confirmation, asks a client to
//! elicit, or redeems a token or a `requestState`, it checks the call
//! ([`ToolSet::check`]), on a generated router through its route's own
//! checks. A call they refuse answers their refusal at once, a tool error
//! carrying the route's problem, and mints and claims nothing.

mod confirm;
mod events;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod events_bridge;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod events_sql;
mod json;
mod mount;
mod route;
mod tasks;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod tasks_sql;
mod transport;
#[cfg(all(feature = "http-client", any(feature = "postgres", feature = "sqlite")))]
mod webhook_deliveries;
mod webhook_endpoints;
mod webhook_policy;

use crate::BoxError;
use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use std::fmt;
use std::sync::Arc;

pub use confirm::{
    ConfirmationBinding, ConfirmationClock, ConfirmationMode, ConfirmationRefusal,
    ConfirmationStore, ConfirmationToken, Confirmations, ConfirmationsError,
    MemoryConfirmationStore, MemoryStoreConfirmationStore, CONFIRMATION_ARGUMENT,
    CONFIRMATION_DECLARATION, CONFIRMATION_DECLINED, CONFIRMATION_INPUT, CONFIRMATION_REQUIRED,
    DEFAULT_CONFIRMATION_TTL_SECONDS, DEFAULT_MAX_CONFIRMATION_CLAIMS, MIN_CONFIRMATION_KEY_BYTES,
};
pub use events::{
    default_event_filter_match, event_row_id, sign_standard_webhook, sign_standard_webhook_with,
    validate_webhook_callback_url, validate_webhook_callback_url_with_policy,
    verify_standard_webhook, EventAuthorizer, EventClock, EventDefinition, EventError,
    EventFilterMatcher, EventOccurrence, EventPollRequest, EventPollResult, EventSet,
    EventStreamRequest, EventStreamResult, EventSubscribeRequest, EventSubscribeResult,
    EventSubscriber, EventUnsubscribeResult, MemoryEventStore, StandardWebhookHeaders, WebhookBody,
    DEFAULT_EVENT_WEBHOOK_MAX_TTL_SECONDS, DEFAULT_STANDARD_WEBHOOK_TOLERANCE_SECONDS,
    EVENT_DELIVERY_POLL, EVENT_DELIVERY_PUSH, EVENT_DELIVERY_WEBHOOK, EVENT_ID_NAMESPACE,
    MCP_EVENTS_EXTENSION,
};
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use events_bridge::{
    EventProjection, EventSource, McpEventBridge, McpEventDelivery, NotifierSubjectAuthorizer,
    SecretMask, SecretRule,
};
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use events_sql::{
    EventPublish, EventSubjectAuthorizer, McpEventLogColumns, McpEventLogTable,
    McpEventSubscriptionColumns, McpEventSubscriptionTable, McpWebhookEndpointColumns, SqlEventSet,
    DEFAULT_EVENT_RETENTION_SECONDS, DEFAULT_EVENT_STREAM_FALLBACK, DEFAULT_EVENT_STREAM_WAIT,
    MCP_EVENTS_NOTICE_CHANNEL,
};
pub use json::canonical_json;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) use json::field_json;
#[cfg(feature = "server")]
pub use mount::{reached, Mount};
pub use mount::{
    reached_bytes, BytesHandler, ChallengeFn, ConfirmationKey, DirectEndpoint, DirectMount,
    EndpointOptions, McpRouteTaskRunner,
};
pub use route::{
    caller_of, check_route_tools, outcome_of, problem_of, tool_request, with_confirmation_argument,
    with_idempotency_argument, ArgumentLocation, RouteTool, ToolArgument, ToolAutonomy,
    ToolIdempotency, IDEMPOTENCY_ARGUMENT,
};
// The multiplexed subscription socket's request to a route (#927) is
// encoded as a tool's is.
#[cfg(feature = "server")]
pub(crate) use route::{encode, wire_text, PATH_KEPT, QUERY_KEPT};
pub use tasks::{
    related_task_meta, CreateTaskResult, MemoryTaskStore, TaskCaller, TaskCancelHook, TaskClock,
    TaskCreateRequest, TaskError, TaskErrorPayload, TaskIdGenerator, TaskMode, TaskRecord, TaskSet,
    TaskStatus, TaskToolConfig, TaskUpdateHook, DEFAULT_TASK_POLL_INTERVAL_MS, DEFAULT_TASK_TTL_MS,
    MCP_RELATED_TASK_KEY, MCP_TASKS_EXTENSION,
};
#[cfg(all(feature = "identity", any(feature = "postgres", feature = "sqlite")))]
pub use tasks_sql::IdentityTaskPermissions;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use tasks_sql::{
    narrow_task_permissions, McpTaskAction, McpTaskColumns, McpTaskOutcome, McpTaskPermissions,
    McpTaskProgress, McpTaskRow, McpTaskRunner, McpTaskTable, McpTaskWork, McpTaskWorker,
    NoMcpTaskRunner, SqlTaskSet, DEFAULT_TASK_CHECK_INTERVAL,
};
pub use transport::serve;
#[cfg(all(feature = "http-client", any(feature = "postgres", feature = "sqlite")))]
pub use webhook_deliveries::{
    McpWebhookDeliveries, WebhookDeliveryError, WebhookDeliveryQueue,
    DEFAULT_WEBHOOK_DISABLE_AFTER, DEFAULT_WEBHOOK_TIMEOUT,
};
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use webhook_endpoints::WebhookEndpoints;
pub use webhook_endpoints::{
    CreateWebhookEndpointInput, Operations as WebhookEndpointOperations,
    RotateWebhookEndpointSecretInput, UpdateWebhookEndpointInput, WebhookDelivery,
    WebhookDeliveryState, WebhookEndpoint, WebhookEndpointCaller, WebhookEndpointDisabledReason,
    WebhookEndpointHandler, WebhookEndpointSecret, WebhookEndpointStatus, WebhookEvent,
    DEFAULT_WEBHOOK_SECRET_OVERLAP_SECONDS, MAX_WEBHOOK_SECRET_OVERLAP_SECONDS, WEBHOOK_TEST_EVENT,
};
#[cfg(feature = "http-client")]
pub use webhook_policy::{
    webhook_http_client, webhook_http_client_with, WebhookLookup, WebhookResolver,
};
pub use webhook_policy::{
    WebhookCidr, WebhookPolicy, WebhookPolicyError, WebhookRefusal, WebhookRefusalReason,
    MCP_WEBHOOK_ALLOW_CIDRS, MCP_WEBHOOK_ALLOW_HOSTS, MCP_WEBHOOK_ALLOW_HTTP,
};

/// The 2025 revisions `initialize` negotiates, the newest first: the one a
/// client asks for when it is here, else the first.
pub const MCP_INITIALIZE_VERSIONS: [&str; 5] = [
    "2025-11-25",
    "2025-06-18",
    "2025-03-26",
    "2024-11-05",
    "2024-10-07",
];

/// The revisions `server/discover` offers: those a request names in its
/// `_meta` envelope.
pub const MCP_DISCOVER_VERSIONS: [&str; 1] = ["2026-07-28"];

/// The largest body the endpoint reads, the official SDK's limit.
pub const MCP_MAX_BODY_BYTES: usize = 4 * 1024 * 1024;

/// The most messages a batch holds, the official SDK's limit.
pub const MCP_MAX_BATCH: usize = 100;

/// Where a generated router serves its MCP endpoint.
pub const MCP_PATH: &str = "/api/mcp";

/// A problem document (RFC 9457) as JSON: what [`crate::problem_body`]
/// writes, or the object a route answered a refusal with.
pub type Problem = Value;

/// The name and version `initialize` and every 2026-07-28 result report.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct ServerInfo {
    /// The server's name: the API's by default.
    pub name: String,
    /// The server's version: the API's served OpenAPI version by default.
    pub version: String,
}

impl ServerInfo {
    /// The server info of `name` at `version`.
    pub fn new(name: impl Into<String>, version: impl Into<String>) -> Self {
        Self {
            name: name.into(),
            version: version.into(),
        }
    }
}

/// What the transport says about the server, and what one request brings
/// to it: its caller and its id.
#[derive(Clone)]
pub struct Options {
    /// The name and version the server reports.
    pub server_info: ServerInfo,
    /// Instructions `initialize` gives the client; none when absent or
    /// empty.
    pub instructions: Option<String>,
    /// Mints and redeems the confirmations of the tools the tool set's
    /// [`ToolSet::confirms`] names (D93). Without it a call of such a tool
    /// is refused and runs nothing.
    pub confirmations: Option<Arc<Confirmations>>,
    /// Who is calling, which a confirmation is bound to ([`caller_of`]);
    /// empty for no one.
    pub caller: String,
    /// The request id a confirmation's problem carries; a fresh one unless
    /// given.
    pub request_id: Option<String>,
    /// MCP Tasks (`io.modelcontextprotocol/tasks`, SEP-2663) backend.
    pub tasks: Option<Arc<dyn TaskSet>>,
    /// MCP Events (`io.modelcontextprotocol/events`, SEP-3415) backend.
    pub events: Option<Arc<dyn EventSet>>,
    /// Whether the caller holds an event's required permissions
    /// ([`EventDefinition::required_permissions`]): an event it does not
    /// hold them for is unknown to it. Without it, only events that
    /// require none are offered.
    pub event_permits: Option<EventPermits>,
    /// The caller's principal, which a task created for the request keeps.
    pub caller_principal: Option<TaskCaller>,
    /// Who the caller is to the events extension (#1106): a webhook
    /// subscription records it, and a set that checks an occurrence's row
    /// reads it as its principal. The caller alone unless set.
    pub event_subscriber: Option<EventSubscriber>,
}

/// Whether a request's caller holds permissions a definition requires,
/// given those required, which are never empty.
pub type EventPermits = Arc<dyn Fn(&[String]) -> bool + Send + Sync>;

impl fmt::Debug for Options {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Options")
            .field("server_info", &self.server_info)
            .field("instructions", &self.instructions)
            .field("confirmations", &self.confirmations)
            .field("caller", &self.caller)
            .field("request_id", &self.request_id)
            .field("tasks", &self.tasks.as_ref().map(|_| ".."))
            .field("events", &self.events.as_ref().map(|_| ".."))
            .field("event_permits", &self.event_permits.as_ref().map(|_| ".."))
            .field("caller_principal", &self.caller_principal)
            .field("event_subscriber", &self.event_subscriber)
            .finish()
    }
}

impl Options {
    /// The options of a server that reports `server_info`, with no
    /// instructions, no confirmations, no caller and no request id.
    pub fn new(server_info: ServerInfo) -> Self {
        Self {
            server_info,
            instructions: None,
            confirmations: None,
            caller: String::new(),
            request_id: None,
            tasks: None,
            events: None,
            event_permits: None,
            caller_principal: None,
            event_subscriber: None,
        }
    }

    /// The options with the instructions `initialize` gives the client.
    #[must_use]
    pub fn with_instructions(mut self, instructions: impl Into<String>) -> Self {
        self.instructions = Some(instructions.into());
        self
    }

    /// The options with the confirmations of the tools that ask.
    #[must_use]
    pub fn with_confirmations(mut self, confirmations: Arc<Confirmations>) -> Self {
        self.confirmations = Some(confirmations);
        self
    }

    /// The options of a request from `caller`.
    #[must_use]
    pub fn with_caller(mut self, caller: impl Into<String>) -> Self {
        self.caller = caller.into();
        self
    }

    /// The options of the request whose id is `request_id`.
    #[must_use]
    pub fn with_request_id(mut self, request_id: impl Into<String>) -> Self {
        self.request_id = Some(request_id.into());
        self
    }

    /// The options with an MCP Tasks (`io.modelcontextprotocol/tasks`) backend.
    #[must_use]
    pub fn with_tasks(mut self, tasks: Arc<dyn TaskSet>) -> Self {
        self.tasks = Some(tasks);
        self
    }

    /// The options with an MCP Events (`io.modelcontextprotocol/events`) backend.
    #[must_use]
    pub fn with_events(mut self, events: Arc<dyn EventSet>) -> Self {
        self.events = Some(events);
        self
    }

    /// The options whose caller holds the required permissions `permits`
    /// admits.
    #[must_use]
    pub fn with_event_permits(mut self, permits: EventPermits) -> Self {
        self.event_permits = Some(permits);
        self
    }

    /// The options of a request whose caller's principal is `principal`.
    #[must_use]
    pub fn with_caller_principal(mut self, principal: TaskCaller) -> Self {
        self.caller_principal = Some(principal);
        self
    }

    /// The options of a request whose caller is `subscriber` to the events
    /// extension.
    #[must_use]
    pub fn with_event_subscriber(mut self, subscriber: EventSubscriber) -> Self {
        self.event_subscriber = Some(subscriber);
        self
    }

    /// Who the caller is to the events extension: its subscriber, whose
    /// caller is always the request's.
    pub(crate) fn event_reader(&self) -> EventSubscriber {
        let mut reader = self
            .event_subscriber
            .clone()
            .unwrap_or_else(|| EventSubscriber::caller_only(""));
        reader.caller.clone_from(&self.caller);
        reader
    }

    /// Whether the caller may see `def`: it requires no permission, or
    /// the caller holds one it requires.
    pub(crate) fn admits_event(&self, def: &EventDefinition) -> bool {
        def.required_permissions.is_empty()
            || self
                .event_permits
                .as_ref()
                .is_some_and(|permits| permits(&def.required_permissions))
    }
}

/// A tool as `tools/list` answers it.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Tool {
    /// The tool's handle, its wire identifier.
    pub name: String,
    /// The tool's title, which a confirmation's summary leads with.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub title: Option<String>,
    /// What the tool does.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    /// The JSON Schema of its arguments.
    #[serde(rename = "inputSchema")]
    pub input_schema: Value,
    /// Its MCP annotations, `readOnlyHint` among them.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub annotations: Option<Map<String, Value>>,
    /// Its `_meta`: the guidance and the invocation policy.
    #[serde(rename = "_meta", default, skip_serializing_if = "Option::is_none")]
    pub meta: Option<Map<String, Value>>,
}

/// One item of a tool result's content.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Content {
    /// Text.
    Text {
        /// The text.
        text: String,
    },
    /// A body that is neither JSON nor text, embedded.
    Resource {
        /// Where the resource is: the route's path.
        uri: String,
        /// Its media type.
        mime_type: String,
        /// Its bytes, in base64.
        blob: String,
    },
}

impl Content {
    /// The item as a tool result's `content` holds it.
    pub fn to_value(&self) -> Value {
        match self {
            Self::Text { text } => json!({"type": "text", "text": text}),
            Self::Resource {
                uri,
                mime_type,
                blob,
            } => json!({
                "type": "resource",
                "resource": {"uri": uri, "mimeType": mime_type, "blob": blob},
            }),
        }
    }
}

/// What a tool call came to.
#[derive(Clone, Debug, PartialEq)]
pub enum CallOutcome {
    /// A JSON result, sent as text and, for an object, as structured
    /// content.
    Result(Value),
    /// Content of another kind, sent as it is.
    Content(Vec<Content>),
    /// A refusal, sent as a tool error whose structured content is the
    /// problem document.
    Problem(Problem),
}

/// Why a tool set did not answer.
#[derive(Debug)]
pub enum ToolError {
    /// A tool the set has not got, or does not offer the caller: the
    /// JSON-RPC invalid-params error, with this message.
    UnknownTool(String),
    /// Any other failure: the JSON-RPC internal error, whose message stays
    /// off the wire and goes to the log.
    Failed(BoxError),
}

impl ToolError {
    /// The error of a tool the set has not got, as `message` says it: on a
    /// generated router, `<api> has no tool "<name>"`.
    pub fn unknown(message: impl Into<String>) -> Self {
        Self::UnknownTool(message.into())
    }
}

impl fmt::Display for ToolError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::UnknownTool(message) => f.write_str(message),
            Self::Failed(error) => error.fmt(f),
        }
    }
}

impl std::error::Error for ToolError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::UnknownTool(_) => None,
            Self::Failed(error) => Some(error.as_ref()),
        }
    }
}

impl From<BoxError> for ToolError {
    fn from(error: BoxError) -> Self {
        Self::Failed(error)
    }
}

/// The tools one request is served: those its caller is offered, and how a
/// call runs. Its methods are asynchronous because a call is a request to
/// a route, whose implementation is (D116); [`serve`] awaits them in turn.
#[async_trait]
pub trait ToolSet: Send + Sync {
    /// The tools the caller is offered, as `tools/list` answers them.
    async fn list(&self) -> Result<Vec<Tool>, ToolError>;

    /// Runs the tool `name` with `arguments`. [`ToolError::UnknownTool`]
    /// for a tool the set has not got.
    async fn call(
        &self,
        name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<CallOutcome, ToolError>;

    /// The tool `name` names when a call of it runs only once the person
    /// confirms it, its invocation policy being ask (D93); `None` for a
    /// tool that runs as called, or one the set has not got, whose call
    /// refuses it. The endpoint confirms the call before it calls
    /// [`ToolSet::call`], which never sees the `confirmationToken`
    /// argument. Without it no tool confirms.
    async fn confirms(&self, _name: &str) -> Result<Option<Tool>, ToolError> {
        Ok(None)
    }

    /// Checks a call of the tool `name` with `arguments` before its
    /// implementation runs (D98, #594): returns a refusal or a cached
    /// idempotent replay [`CallOutcome`], or `None` when the call would reach
    /// the implementation and needs confirmation. [`ToolError::UnknownTool`]
    /// for a tool the set has not got, as [`ToolSet::call`].
    async fn check(
        &self,
        _name: &str,
        _arguments: &Map<String, Value>,
    ) -> Result<Option<CallOutcome>, ToolError> {
        Ok(None)
    }

    /// Per-tool `@mcp({ task })` configuration (SEP-2663), when declared.
    async fn task_config(&self, _name: &str) -> Result<Option<TaskToolConfig>, ToolError> {
        Ok(None)
    }
}

/// What holds a call of a generated router's tool before its route runs
/// (D158, D183): the agent dispatcher's, which holds an agent run's call to
/// the run's autonomy by the tool's `@autonomy` ([`RouteTool::autonomy`]).
/// A problem refuses the call with it; `None` lets it run.
#[async_trait]
pub trait CallGate: Send + Sync {
    /// The refusal of a call of `tool` with `arguments` by `principal`, the
    /// endpoint's caller, or `None` to run it.
    async fn check(
        &self,
        principal: Option<&crate::auth::Principal>,
        tool: &RouteTool,
        arguments: &Map<String, Value>,
    ) -> Result<Option<Problem>, BoxError>;
}

/// A tool of a generated router's MCP endpoint that is no route's (#617):
/// the calendar's and the search's (`orm::calendar::CalendarTool`,
/// `orm::search_tables::SearchTool`), which run over the repositories as
/// the endpoint's caller reads them. The endpoint lists one to a caller
/// alone, and holds no call of one to a gate: each is a read.
#[async_trait]
pub trait EndpointTool: Send + Sync {
    /// What `tools/list` answers of it.
    fn tool(&self) -> Tool;

    /// Runs a call with `arguments` as `principal`, the caller the
    /// endpoint's controls established: its result, or a problem for
    /// arguments it cannot read.
    async fn call(
        &self,
        principal: &crate::auth::Principal,
        arguments: &Map<String, Value>,
    ) -> Result<CallOutcome, ToolError>;
}

/// Reports whether a tool name is a hidden internal lifecycle hook (bare name prefixed with `_`,
/// e.g. `_Stop`, `_PostCompact`) (#941).
pub fn is_hidden_lifecycle_hook_name(name: &str) -> bool {
    let bare = name.rsplit_once('.').map_or(name, |(_, rest)| rest);
    bare.starts_with('_')
}
