//! The agent dispatcher over a database's repositories on either dialect
//! (D158, D183, D193, #618), the TypeScript runtime's `createAgents`: run requests,
//! runs, their tokens and principals, autonomy and approvals, budgets,
//! stop switches, transcripts and administration.

use std::collections::BTreeMap;
use std::fmt;
use std::sync::{Arc, OnceLock, Weak};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};

use super::super::inbound::{
    Inbound, InboundError, RunRequest, SendApproval, SendDecision, SendInput, SteerRun,
    SteerRunInput, SteerRunOutcome,
};
use super::super::notify::{Notifier, NotifierError, RaiseInput, ReplyAction, ReplyContext};
use super::super::parties::{party_principal_as, role_named, same_uuid, PartyRef};
#[cfg(feature = "postgres")]
use super::super::postgres::deadpool_postgres;
use super::super::rowfeatures::RowRef;
use super::super::search_tables::SearchOptions;
use super::super::store::{
    in_task_tenant, Db, PartQueue, PgClient, PoolClient, PoolTransaction, Store, StoreGrants,
    StoreRepositories, TxRepositories,
};
use super::super::{
    rfc3339_millis, AccessCaller, Caller, Definition, Error, FindOptions, OrderBy, Values,
    WriteOptions, ACCESS_ROLES,
};
use super::actions::{
    build_action_record, ActionError, ActionRecord, ActionSpec, ActionStore, ActionTarget,
    EphemeralSecretStore, MemoryActionStore, MemoryEphemeralSecretStore,
    RunEphemeralCredentialProvider,
};
use super::activity::{
    project_run_activity, ActivityApprovalRow, ActivityQueryOptions, ActivityRunRecord,
    ActivitySchemaDisplay, ActivityTranscriptEntry, ActivityVfsMetrics, ProjectRunActivityInput,
    ProjectRunActivityResult,
};
use super::lifecycle::{HarnessIssueReport, LifecycleHookProvider, OnHarnessIssue, OnSilentTurn};
#[cfg(feature = "server")]
use super::memory::MemoryScope;
use super::memory::{
    AgentMemoryStore, MemoryError, MemorySizeLimits, StoreAgentMemoryStore, DEFAULT_COLD_MAX_BYTES,
    DEFAULT_CORE_MAX_BYTES,
};
use super::plane::{
    is_platform_tool_name, platform_permissions, require_plane2_caller, strip_builder_prod_secrets,
    strip_platform_permissions, AgentPlane,
};
use super::{
    best_policy, budget_crossing, default_autonomy, effective_autonomy, narrow_permissions,
    narrow_reaches, narrow_trust, params_hash, permissions, redact_text, trust_of, Autonomy,
    OperationClass, PolicyRow, RunTrust, DEFAULT_TRANSCRIPT_RETENTION_DAYS,
};
use crate::access::{reaches_of, ActiveGrantsFilter, IssueGrant, GRANT_TOKEN_PREFIX};
use crate::auth::{
    has_any_permission, ActingFor, Authenticator, GrantReach, Principal, PrincipalKind,
};
use crate::civil::parse_rfc3339;
use crate::mcp::{canonical_json, ToolSet};
use crate::orm::routes::acting;
use crate::providers::{
    default_internet_for_profile, profile_allows_bash, sandbox_size_preset, ModelUsage, Providers,
    RuntimeInterface, SandboxCost, SandboxLimits, SandboxProvider, SandboxSpec, SandboxState,
    SecretValue,
};
use crate::queue::{QueueDefinition, QueueError};
use crate::share::standing_of;
use crate::tenancy::{scope_tenant, tenant_of, TenantContext};
use crate::uuid62::parse_uuid;
use crate::BoxError;

/// A refusal of an agents call, or a failure: its status, its code and its
/// message. The TypeScript runtime's `AgentsError`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct AgentsError {
    pub status: u16,
    pub code: String,
    pub message: String,
}

impl AgentsError {
    /// A refusal of `status` and `code` that says `message`.
    pub fn new(status: u16, code: impl Into<String>, message: impl Into<String>) -> Self {
        Self {
            status,
            code: code.into(),
            message: message.into(),
        }
    }

    /// A failure of the database, a provider or a channel: 500 `failed`.
    pub fn failed(message: impl fmt::Display) -> Self {
        Self::new(500, "failed", message.to_string())
    }
}

impl fmt::Display for AgentsError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for AgentsError {}

impl From<Error> for AgentsError {
    fn from(err: Error) -> Self {
        match &err {
            Error::NotFound(_) | Error::ParentNotFound { .. } => {
                Self::new(404, "not_found", err.to_string())
            }
            Error::AccessRefused { .. } => Self::new(403, "forbidden", err.to_string()),
            Error::Refused(refusal) => Self::new(
                refusal.status,
                refusal.code.clone(),
                refusal.message.clone(),
            ),
            Error::Invalid(_) => Self::new(400, "invalid_argument", err.to_string()),
            _ => Self::failed(err),
        }
    }
}

impl From<QueueError> for AgentsError {
    fn from(err: QueueError) -> Self {
        Self::failed(err)
    }
}

impl From<NotifierError> for AgentsError {
    fn from(err: NotifierError) -> Self {
        Self::failed(err)
    }
}

impl From<InboundError> for AgentsError {
    fn from(err: InboundError) -> Self {
        match err {
            InboundError::Refused(message) => Self::new(403, "refused", message),
            InboundError::Orm(err) => err.into(),
            other => Self::failed(other),
        }
    }
}

impl From<BoxError> for AgentsError {
    fn from(err: BoxError) -> Self {
        match err.downcast::<AgentsError>() {
            Ok(agents) => *agents,
            Err(err) => match err.downcast::<Error>() {
                Ok(orm) => (*orm).into(),
                Err(err) => Self::failed(err),
            },
        }
    }
}

#[cfg(feature = "postgres")]
impl From<deadpool_postgres::tokio_postgres::Error> for AgentsError {
    fn from(err: deadpool_postgres::tokio_postgres::Error) -> Self {
        Self::failed(crate::error::chain(&err))
    }
}

#[cfg(feature = "postgres")]
impl From<deadpool_postgres::PoolError> for AgentsError {
    fn from(err: deadpool_postgres::PoolError) -> Self {
        Self::failed(format!("the database is unreachable: {err}"))
    }
}

type Result<T, E = AgentsError> = std::result::Result<T, E>;

/// Who asked for a run, or whom it acts for.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct PrincipalRef {
    /// `user`, `party`, `agent` or `route`.
    pub kind: String,
    pub subject: String,
    /// A party's table.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub table: Option<String>,
}

impl PrincipalRef {
    /// The user whose id is `subject`.
    pub fn user(subject: impl Into<String>) -> Self {
        Self {
            kind: "user".to_owned(),
            subject: subject.into(),
            table: None,
        }
    }
}

/// An ask's deadline: the row it was asked on, the message of its thread
/// and the question.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct AskDeadline {
    pub table: String,
    pub key: String,
    pub message: String,
    pub question: String,
}

/// A message of the dispatcher's queue (D158): a run request, whose step is
/// `start` (or none), and the dispatcher's own `watch` and `followUp`
/// steps. Section 7's inbound message (D157) is `{ trigger: "inbound",
/// party, message, grant }`.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AgentRunRequest {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub step: Option<String>,
    /// The agent, by name or key; none for an inbound message, which the
    /// definition whose `inbound` is set takes.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent: Option<String>,
    /// `route`, `assigned`, `schedule`, `principal` or `inbound`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub trigger: Option<String>,
    /// The row the run is about, which its timeline shows.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub subject_table: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub subject_key: Option<String>,
    /// More rows of the run's scope.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub targets: Option<Vec<RowRef>>,
    /// A route's event.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub event: Option<Value>,
    /// What the run is told: `{ task }`, the first message of its turns.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub input: Option<Values>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub requested_by: Option<PrincipalRef>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub acting_for: Option<PrincipalRef>,
    /// An inbound message's party, `{ table, key }` (D157).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub party: Option<RowRef>,
    /// An inbound message: its row's key as section 7's queue carries it,
    /// its row as `{ table, key }`, or its text as `{ body }`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message: Option<Value>,
    /// The party's active grant, whose target is the run's scope.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub grant: Option<String>,
    /// The channel kind an inbound message came on (`sms`, `email`), carried
    /// onto the run's input and behavior caller (`via`) when its tools run.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub channel: Option<String>,
    /// The run a watch, a retry, a follow-up or an approved start is of,
    /// its key in base62 as the repositories write it, whatever form the
    /// queue's column read in.
    #[serde(
        default,
        skip_serializing_if = "Option::is_none",
        deserialize_with = "wire_id"
    )]
    pub run: Option<String>,
    /// An ask's deadline.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ask: Option<AskDeadline>,
}

/// A key read from a queue's `UUID` column, hyphenated there, in the form
/// the repositories write it: base62.
fn wire_id<'de, D: serde::Deserializer<'de>>(deserializer: D) -> Result<Option<String>, D::Error> {
    let text = Option::<String>::deserialize(deserializer)?;
    Ok(text.map(|id| super::super::notify::same_id(&id)))
}

impl From<ActionError> for AgentsError {
    fn from(err: ActionError) -> Self {
        Self::new(err.status, err.code, err.message)
    }
}

impl From<MemoryError> for AgentsError {
    fn from(err: MemoryError) -> Self {
        Self::new(err.status, err.code, err.message)
    }
}

impl From<RunRequest> for AgentRunRequest {
    fn from(request: RunRequest) -> Self {
        let mut input = Values::new();
        if let Some(thread_id) = request.thread_id {
            input.insert("threadId".to_owned(), Value::String(thread_id));
        }
        if request.is_group {
            input.insert("isGroup".to_owned(), Value::Bool(true));
        }
        Self {
            trigger: Some(request.trigger),
            party: Some(RowRef::new(request.party.table, request.party.key)),
            message: Some(Value::String(request.message)),
            grant: Some(request.grant),
            channel: request.channel,
            input: (!input.is_empty()).then_some(input),
            ..Self::default()
        }
    }
}

/// A tool call paused at an approval or ephemeral action boundary.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PendingToolCall {
    pub id: String,
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub input: Option<Value>,
}

/// Durable Pi session checkpoint persisted across suspend-and-resume.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct RunCheckpoint {
    pub version: u32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub approval_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub action_id: Option<String>,
    pub suspended: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub suspended_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub object: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub session_entries: Vec<Value>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub pending_tool_calls: Vec<PendingToolCall>,
}

/// Live mid-run steering message delivered into an active agent run.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SteeringMessage {
    pub seq: i64,
    pub at: String,
    pub from: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub channel: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub thread_id: Option<String>,
    pub message: String,
}

/// Optional bridge exposing a service's generated MCP CRUD toolset to agent runs.
#[async_trait]
pub trait McpBridge: Send + Sync {
    async fn tools_for(
        &self,
        principal: &Principal,
    ) -> std::result::Result<Arc<dyn ToolSet>, BoxError>;
}

/// One entry of a run's transcript, redacted as it is written.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TranscriptEntry {
    #[serde(default)]
    pub at: String,
    /// `task`, `message`, `completion`, `call`, `credential`, `compaction` or `note`.
    pub kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub role: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub content: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub thinking: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub model: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub usage: Option<ModelUsage>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub compaction: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_call_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_calls: Option<Vec<Value>>,
    /// A completion's provider state, which the turns after it pass back.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub provider_state: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub args: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub outcome: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub untrusted: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub r#ref: Option<String>,
}

/// Bucket objects holding an archived transcript or its live segments.
#[async_trait]
pub trait TranscriptStore: Send + Sync {
    async fn put(&self, name: &str, body: String) -> Result<(), BoxError>;
    async fn get(&self, name: &str) -> Result<Option<String>, BoxError>;
    async fn delete(&self, name: &str) -> Result<(), BoxError>;
}

/// What a tool of the app is given: the repositories of a transaction
/// acting as the run's principal, whose reads and writes keep to its reach
/// and whose behaviors' commands run with its permissions, the principal,
/// the run's row and the arguments.
pub struct AgentToolContext<'a, 't> {
    pub repositories: &'a TxRepositories<'a, 't>,
    pub principal: &'a Principal,
    pub run: &'a Values,
    pub args: &'a Map<String, Value>,
}

/// What a tool of the app runs.
#[async_trait]
pub trait AgentToolRun: Send + Sync {
    /// Runs the tool; an [`AgentsError`] answers its status, an
    /// [`Error::NotFound`] 404 and [`Error::AccessRefused`] 403.
    async fn run(&self, ctx: &AgentToolContext<'_, '_>) -> Result<Value, BoxError>;
}

/// A tool of the app an agent may call through the run's MCP endpoint.
#[derive(Clone)]
pub struct AgentTool {
    pub description: String,
    pub input_schema: Value,
    /// What the tool is to the autonomy policy.
    pub class: OperationClass,
    /// The autonomy when no policy row names it; the class's default when
    /// none.
    pub mode: Option<Autonomy>,
    /// A permission the run's principal holds for the tool to be offered.
    pub permission: Option<String>,
    /// Its results carry outside content, which the run marks untrusted.
    pub untrusted: bool,
    pub run: Arc<dyn AgentToolRun>,
}

impl AgentTool {
    /// A tool of `class` described by `description`, taking `input_schema`.
    pub fn new(
        description: impl Into<String>,
        input_schema: Value,
        class: OperationClass,
        run: Arc<dyn AgentToolRun>,
    ) -> Self {
        Self {
            description: description.into(),
            input_schema,
            class,
            mode: None,
            permission: None,
            untrusted: false,
            run,
        }
    }
}

/// A tool the sandbox runs itself (a browser, a fetch with a credential):
/// offered to the model, run inside the instance.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AgentSandboxTool {
    pub name: String,
    pub description: String,
    pub input_schema: Value,
    #[serde(default)]
    pub untrusted: bool,
}

/// How a principal is asked in a row's thread; the row's Comments unless
/// the app gives one.
#[async_trait]
pub trait AskThread: Send + Sync {
    /// Posts `question` on `row` as the run, mentioning `principal`;
    /// answers the message's id.
    async fn post(
        &self,
        repositories: &TxRepositories<'_, '_>,
        row: &RowRef,
        question: &str,
        principal: Option<&str>,
    ) -> Result<String, BoxError>;
    /// Whether someone other than the run answered the message.
    async fn answered(
        &self,
        repositories: &TxRepositories<'_, '_>,
        row: &RowRef,
        message: &str,
        run: &str,
    ) -> Result<bool, BoxError>;
}

/// Makes the follow-up row of an ask nobody answered by its deadline.
#[async_trait]
pub trait FollowUp: Send + Sync {
    async fn follow_up(
        &self,
        repositories: &TxRepositories<'_, '_>,
        run: &Values,
        row: &RowRef,
        question: &str,
    ) -> Result<Option<RowRef>, BoxError>;
}

/// Returns a row assigned to an agent to its queue when the agent is
/// paused and its run cancelled.
#[async_trait]
pub trait OnReturn: Send + Sync {
    async fn on_return(
        &self,
        repositories: &TxRepositories<'_, '_>,
        run: &Values,
        row: &RowRef,
    ) -> Result<(), BoxError>;
}

/// Plain settings and secrets of the sandbox beside the run's own.
#[derive(Clone, Debug, Default)]
pub struct SandboxExtra {
    pub env: BTreeMap<String, String>,
    pub secrets: BTreeMap<String, SecretValue>,
}

/// What a run's sandbox is given beside the run's own, of its run and its
/// definition.
pub type SandboxSpecOf = Arc<dyn Fn(&Values, &Values) -> SandboxExtra + Send + Sync>;

/// Lookup returning optional `./vfs` metrics for a run ID (#943).
pub type ActivityVfsMetricsLookup = Arc<dyn Fn(&str) -> Option<ActivityVfsMetrics> + Send + Sync>;

/// Viewer-scoped target label resolver for the semantic activity feed (#943).
pub type ActivityTargetResolver =
    Arc<dyn Fn(&Principal, &str, &str) -> Option<String> + Send + Sync>;

/// The clock.
pub type Clock = Arc<dyn Fn() -> SystemTime + Send + Sync>;

/// The project's own permission matcher (D103, #587): whether permissions
/// `held` satisfy any of `required`, as a route it decides would answer,
/// the router's `Authenticator::permits`. TypeScript's `permissionMatcher`.
pub type PermissionMatcher = Arc<dyn Fn(&[String], &[String]) -> bool + Send + Sync>;

/// What [`Agents::gate`] answers: run the call, or the refusal the call
/// answers instead.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum GateOutcome {
    Run {
        mode: Autonomy,
        approval: Option<String>,
    },
    Refused {
        status: u16,
        code: String,
        detail: String,
        approval: Option<String>,
    },
}

impl GateOutcome {
    /// Whether the call runs.
    pub fn runs(&self) -> bool {
        matches!(self, GateOutcome::Run { .. })
    }

    /// The refusal as a problem document.
    pub fn problem(&self) -> Option<Value> {
        let GateOutcome::Refused {
            status,
            code,
            detail,
            approval,
        } = self
        else {
            return None;
        };
        let mut problem = json!({ "type": "about:blank", "title": code, "status": status, "detail": detail, "code": code });
        if let Some(approval) = approval {
            problem["approval"] = json!(approval);
        }
        Some(problem)
    }
}

#[derive(Clone, Debug)]
pub(super) struct Parts {
    pub definitions: String,
    pub runs: String,
    pub policies: String,
    pub approvals: String,
    pub controls: String,
}

pub(super) struct Inner {
    pub tables: Store,
    pub queue: PartQueue<AgentRunRequest>,
    pub definition: &'static Definition,
    pub requests: QueueDefinition,
    pub endpoint: String,
    pub base: String,
    pub providers: Arc<Providers>,
    pub sandbox_slot: Option<String>,
    pub model_slot: Option<String>,
    pub notifier: OnceLock<Notifier>,
    pub inbound: OnceLock<Inbound>,
    pub transcripts: Option<Arc<dyn TranscriptStore>>,
    pub tools: BTreeMap<String, AgentTool>,
    pub sandbox_tools: Vec<AgentSandboxTool>,
    pub search: Option<SearchOptions>,
    pub thread: Option<Arc<dyn AskThread>>,
    pub follow_up: Option<Arc<dyn FollowUp>>,
    pub on_return: Option<Arc<dyn OnReturn>>,
    pub sandbox_spec: Option<SandboxSpecOf>,
    pub dispatcher: Caller,
    pub cost_of: Arc<dyn Fn(&ModelUsage) -> i64 + Send + Sync>,
    pub sandbox_cost_of: Arc<dyn Fn(&SandboxCost) -> i64 + Send + Sync>,
    pub meter: String,
    pub watch_seconds: u64,
    pub ask_seconds: u64,
    pub approval_ttl_seconds: u64,
    pub retention_days: u64,
    pub redact: Vec<String>,
    pub now: Option<Clock>,
    pub parts: Parts,
    /// The controls' relation to the table of every agent's budget: its
    /// member and target.
    pub total: Option<(String, String)>,
    pub channel_trust: Option<String>,
    pub messages: Option<String>,
    pub suspend_on_approval: bool,
    pub lazy_tool_threshold: usize,
    pub action_store: Arc<dyn ActionStore>,
    pub action_secrets: Arc<dyn EphemeralSecretStore>,
    pub action_base_url: Option<String>,
    pub action_default_ttl_seconds: u64,
    pub raw_secret_env_keys: Vec<String>,
    pub plane: AgentPlane,
    pub blocked_platform_secret_keys: Vec<String>,
    pub mcp: OnceLock<Arc<dyn McpBridge>>,
    pub lifecycle_hooks: Vec<Arc<dyn LifecycleHookProvider>>,
    pub memory_store: Option<Arc<dyn AgentMemoryStore>>,
    pub memory_onboarding_nudge: bool,
    pub memory_limits: MemorySizeLimits,
    pub on_silent_turn: Option<OnSilentTurn>,
    pub on_harness_issue: Option<OnHarnessIssue>,
    pub permission_matcher: Option<PermissionMatcher>,
    /// The project's authenticator, when its `permits` is a rule of its own
    /// (`Authenticator::has_own_matcher`): the first one
    /// [`Agents::authenticator`] wraps, which a generated server's
    /// `Wired::wrap_authenticator` hands it (#587).
    pub authenticator_matcher: OnceLock<Arc<dyn Authenticator>>,
    pub activity_schema_display: Option<ActivitySchemaDisplay>,
    pub activity_vfs_metrics_of: Option<ActivityVfsMetricsLookup>,
    pub activity_resolve_target: Option<ActivityTargetResolver>,
    pub ifc: Option<super::ifc::IfcConfig>,
    pub ifc_policies: Option<crate::ifc::PolicyRegistry>,
}

/// The agent orchestration (D158). Build one with [`Agents::new`] and its
/// `with_` methods, share it (it is cheap to clone), give the notifier and
/// the inbound path once they are built ([`Agents::set_notifier`],
/// [`Agents::set_inbound`]), and run its request queue's worker with
/// [`Agents::worker_queue`] and [`Agents::handle`].
#[derive(Clone)]
pub struct Agents {
    pub(super) inner: Arc<Inner>,
}

impl fmt::Debug for Agents {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Agents")
            .field("parts", &self.inner.parts)
            .field("requests", &self.inner.requests.name)
            .field("endpoint", &self.inner.endpoint)
            .finish_non_exhaustive()
    }
}

pub(super) fn obj(value: Value) -> Values {
    match value {
        Value::Object(map) => map,
        _ => Values::new(),
    }
}

pub(super) fn eq(value: impl Into<Value>) -> Value {
    json!({ "eq": value.into() })
}

pub(super) fn string(row: &Values, member: &str) -> String {
    match row.get(member) {
        Some(Value::String(text)) => text.clone(),
        Some(Value::Null) | None => String::new(),
        Some(other) => other.to_string(),
    }
}

pub(super) fn opt(row: &Values, member: &str) -> Option<String> {
    Some(string(row, member)).filter(|text| !text.is_empty())
}

pub(super) fn number(row: &Values, member: &str) -> i64 {
    as_number(row.get(member))
}

pub(super) fn as_number(value: Option<&Value>) -> i64 {
    match value {
        Some(Value::Number(n)) => n
            .as_i64()
            .or_else(|| n.as_f64().map(|f| f as i64))
            .unwrap_or(0),
        Some(Value::String(s)) => s.parse().unwrap_or(0),
        _ => 0,
    }
}

pub(super) fn at_text(time: SystemTime) -> Value {
    Value::String(rfc3339_millis(time))
}

pub(super) fn many(limit: u32) -> FindOptions {
    FindOptions {
        limit: Some(limit),
        skip_count: true,
        ..FindOptions::default()
    }
}

pub(super) fn key(id: &str) -> Value {
    Value::String(id.to_owned())
}

fn ended(status: &str) -> bool {
    matches!(status, "done" | "failed" | "cancelled")
}

fn live(status: &str) -> bool {
    matches!(status, "running" | "waiting")
}

pub(super) fn millis_of(value: Option<&Value>) -> Option<i64> {
    match value? {
        Value::Number(n) => n.as_i64(),
        Value::String(s) => parse_rfc3339(s)
            .and_then(|t| t.duration_since(UNIX_EPOCH).ok())
            .map(|d| i64::try_from(d.as_millis()).unwrap_or(i64::MAX))
            .or_else(|| s.parse().ok()),
        _ => None,
    }
}

pub(super) fn millis(time: SystemTime) -> i64 {
    time.duration_since(UNIX_EPOCH)
        .map_or(0, |d| i64::try_from(d.as_millis()).unwrap_or(i64::MAX))
}

pub(super) fn targets_of(run: &Values) -> Vec<RowRef> {
    run.get("targets")
        .and_then(Value::as_array)
        .map(|items| {
            items
                .iter()
                .filter_map(|item| {
                    Some(RowRef::new(
                        item.get("table")?.as_str()?,
                        match item.get("key")? {
                            Value::String(s) => s.clone(),
                            other => other.to_string(),
                        },
                    ))
                })
                .collect()
        })
        .unwrap_or_default()
}

impl Agents {
    /// The orchestration over `tables`, the database's repositories, with
    /// `requests`, its `@agents("requests")` queue's descriptor, and
    /// `endpoint`, the URL the sandbox reaches the agent routes at. It
    /// refuses a database without every part, and an endpoint that is no
    /// URL.
    pub fn new(
        tables: impl Into<Store>,
        requests: QueueDefinition,
        endpoint: &str,
    ) -> Result<Self> {
        let tables: Store = tables.into();
        let definition = tables.definition()?;
        let queue = PartQueue::of(&tables, requests.clone())?;
        let part = |name: &str| {
            definition
                .tables
                .iter()
                .find(|table| table.agents.as_deref() == Some(name))
                .map(|table| table.name.clone())
                .ok_or_else(|| {
                    AgentsError::failed(format!(
                        "the agents: the database has no @agents(\"{name}\") table"
                    ))
                })
        };
        let parts = Parts {
            definitions: part("definitions")?,
            runs: part("runs")?,
            policies: part("policies")?,
            approvals: part("approvals")?,
            controls: part("controls")?,
        };
        let controls = definition.table(&parts.controls)?;
        let total = controls
            .relations
            .iter()
            .find(|relation| relation.target != parts.controls)
            .map(|relation| (format!("{}Id", relation.field), relation.target.clone()));
        let channel_trust = definition
            .tables
            .iter()
            .find(|table| table.notifier.as_deref() == Some("channelTrust"))
            .map(|table| table.name.clone());
        let messages = definition
            .tables
            .iter()
            .find(|table| table.conversations.as_deref() == Some("messages"))
            .map(|table| table.name.clone());
        let auto_memory_store: Option<Arc<dyn AgentMemoryStore>> = definition
            .tables
            .iter()
            .find(|table| table.agents.as_deref() == Some("memory"))
            .map(|table| {
                Arc::new(StoreAgentMemoryStore::new(
                    tables.clone(),
                    table.name.clone(),
                    None,
                )) as Arc<dyn AgentMemoryStore>
            });
        let endpoint = endpoint.trim_end_matches('/').to_owned();
        let base = endpoint
            .split_once("://")
            .map(|(_, rest)| rest)
            .and_then(|rest| rest.find('/').map(|at| rest[at..].to_owned()))
            .ok_or_else(|| {
                AgentsError::failed(format!(
                    "the agents: the endpoint {endpoint} is no URL with a path"
                ))
            })?;
        let action_store: Arc<dyn ActionStore> = Arc::new(MemoryActionStore::new());
        let action_secrets: Arc<dyn EphemeralSecretStore> =
            Arc::new(MemoryEphemeralSecretStore::new(None).map_err(AgentsError::from)?);
        Ok(Self {
            inner: Arc::new(Inner {
                tables,
                queue,
                definition,
                requests,
                endpoint,
                base,
                providers: Arc::new(Providers::none()),
                sandbox_slot: None,
                model_slot: None,
                notifier: OnceLock::new(),
                inbound: OnceLock::new(),
                transcripts: None,
                tools: BTreeMap::new(),
                sandbox_tools: Vec::new(),
                search: None,
                thread: None,
                follow_up: None,
                on_return: None,
                sandbox_spec: None,
                dispatcher: Caller {
                    subject: "agent-dispatcher".to_owned(),
                    ..Caller::default()
                },
                cost_of: Arc::new(|usage: &ModelUsage| {
                    i64::try_from(usage.input_tokens + usage.output_tokens).unwrap_or(i64::MAX)
                }),
                sandbox_cost_of: Arc::new(|cost: &SandboxCost| cost.wall_seconds.ceil() as i64),
                meter: "cost".to_owned(),
                watch_seconds: 5,
                ask_seconds: 86_400,
                approval_ttl_seconds: 86_400,
                retention_days: DEFAULT_TRANSCRIPT_RETENTION_DAYS,
                redact: Vec::new(),
                now: None,
                parts,
                total,
                channel_trust,
                messages,
                suspend_on_approval: false,
                lazy_tool_threshold: 30,
                action_store,
                action_secrets,
                action_base_url: None,
                action_default_ttl_seconds: 900,
                raw_secret_env_keys: Vec::new(),
                plane: AgentPlane::Product,
                blocked_platform_secret_keys: Vec::new(),
                mcp: OnceLock::new(),
                lifecycle_hooks: Vec::new(),
                memory_store: auto_memory_store,
                memory_onboarding_nudge: true,
                memory_limits: MemorySizeLimits {
                    core_max_bytes: DEFAULT_CORE_MAX_BYTES,
                    cold_max_bytes: DEFAULT_COLD_MAX_BYTES,
                },
                on_silent_turn: None,
                on_harness_issue: None,
                permission_matcher: None,
                authenticator_matcher: OnceLock::new(),
                activity_schema_display: None,
                activity_vfs_metrics_of: None,
                activity_resolve_target: None,
                ifc: None,
                ifc_policies: None,
            }),
        })
    }

    fn edit(mut self, change: impl FnOnce(&mut Inner)) -> Self {
        if let Some(inner) = Arc::get_mut(&mut self.inner) {
            change(inner);
        }
        self
    }

    /// Selects Plane 1 (`AgentPlane::Product`, default) or Plane 2 (`AgentPlane::Platform`).
    #[must_use]
    pub fn with_plane(self, plane: AgentPlane) -> Self {
        self.edit(|inner| inner.plane = plane)
    }

    /// Adds extra Production deploy secret key names to strip from Plane 2 Builder sandboxes.
    #[must_use]
    pub fn with_blocked_platform_secret_keys(self, keys: Vec<String>) -> Self {
        self.edit(|inner| inner.blocked_platform_secret_keys = keys)
    }

    /// The execution plane enforced by this dispatcher.
    pub fn plane(&self) -> AgentPlane {
        self.inner.plane
    }

    /// The orchestration with the environment's providers (D159): the
    /// sandbox and model slots the definitions name, or the defaults. Each
    /// `with_` method is for an orchestration not yet cloned.
    #[must_use]
    pub fn with_providers(self, providers: Arc<Providers>) -> Self {
        self.edit(|inner| inner.providers = providers)
    }

    /// The sandbox slot of a definition that names none; the first sandbox
    /// slot configured unless set.
    #[must_use]
    pub fn with_sandbox_slot(self, slot: impl Into<String>) -> Self {
        let slot = slot.into();
        self.edit(|inner| inner.sandbox_slot = Some(slot))
    }

    /// The model slot of a definition that names none; the first model
    /// slot configured unless set.
    #[must_use]
    pub fn with_model_slot(self, slot: impl Into<String>) -> Self {
        let slot = slot.into();
        self.edit(|inner| inner.model_slot = Some(slot))
    }

    /// Where a run's transcript goes when it ends; on the run row alone
    /// without one.
    #[must_use]
    pub fn with_transcripts(self, transcripts: Arc<dyn TranscriptStore>) -> Self {
        self.edit(|inner| inner.transcripts = Some(transcripts))
    }

    /// The app's tool `name`.
    #[must_use]
    pub fn with_tool(self, name: impl Into<String>, tool: AgentTool) -> Self {
        let name = name.into();
        self.edit(|inner| {
            inner.tools.insert(name, tool);
        })
    }

    /// A tool the sandbox runs itself.
    #[must_use]
    pub fn with_sandbox_tool(self, tool: AgentSandboxTool) -> Self {
        self.edit(|inner| inner.sandbox_tools.push(tool))
    }

    /// Search across tables (D155) as the tool `search`, run as the run's
    /// principal.
    #[must_use]
    pub fn with_search(self, options: SearchOptions) -> Self {
        self.edit(|inner| inner.search = Some(options))
    }

    /// How a principal is asked in a row's thread; the row's Comments
    /// unless set.
    #[must_use]
    pub fn with_thread(self, thread: Arc<dyn AskThread>) -> Self {
        self.edit(|inner| inner.thread = Some(thread))
    }

    /// Enables durable suspend-and-resume on `428 approval_required` and ephemeral actions.
    #[must_use]
    pub fn with_suspend_on_approval(self, enabled: bool) -> Self {
        self.edit(|inner| inner.suspend_on_approval = enabled)
    }

    /// Configures the lazy tool discovery threshold (`search_tools`); 0 disables lazy mode.
    #[must_use]
    pub fn with_lazy_tool_threshold(self, threshold: usize) -> Self {
        self.edit(|inner| inner.lazy_tool_threshold = threshold)
    }

    /// Configures a shared persistent [`ActionStore`].
    #[must_use]
    pub fn with_action_store(self, store: Arc<dyn ActionStore>) -> Self {
        self.edit(|inner| inner.action_store = store)
    }

    /// Configures a shared encrypted [`EphemeralSecretStore`].
    #[must_use]
    pub fn with_action_secrets(self, secrets: Arc<dyn EphemeralSecretStore>) -> Self {
        self.edit(|inner| inner.action_secrets = secrets)
    }

    /// Base URL prefixed to ephemeral action links (`https://<site>/a/<id>`).
    #[must_use]
    pub fn with_action_base_url(self, base_url: impl Into<String>) -> Self {
        let url = base_url.into();
        self.edit(|inner| inner.action_base_url = Some(url))
    }

    /// Default TTL (in seconds) for newly created ephemeral action links.
    #[must_use]
    pub fn with_action_ttl_seconds(self, ttl_seconds: u64) -> Self {
        self.edit(|inner| inner.action_default_ttl_seconds = ttl_seconds.clamp(30, 86_400))
    }

    /// Additional env/secret keys blocked from bash-enabled sandboxes.
    #[must_use]
    pub fn with_raw_secret_env_keys(self, keys: Vec<String>) -> Self {
        self.edit(|inner| inner.raw_secret_env_keys = keys)
    }

    /// Attaches a generated API MCP CRUD bridge once the router is built.
    pub fn attach_mcp(&self, bridge: Arc<dyn McpBridge>) -> bool {
        self.inner.mcp.set(bridge).is_ok()
    }

    /// Returns the ephemeral action store.
    pub fn action_store(&self) -> Arc<dyn ActionStore> {
        self.inner.action_store.clone()
    }

    /// Returns the one-shot encrypted secret store.
    pub fn action_secrets(&self) -> Arc<dyn EphemeralSecretStore> {
        self.inner.action_secrets.clone()
    }

    /// Returns a [`CredentialProvider`] scoped to `run_id`'s one-shot ephemeral secrets.
    pub fn ephemeral_credential_provider_for_run(
        &self,
        run_id: impl Into<String>,
    ) -> RunEphemeralCredentialProvider {
        RunEphemeralCredentialProvider {
            store: self.inner.action_secrets.clone(),
            run_id: run_id.into(),
            now: self.inner.now.clone(),
        }
    }

    /// What makes the follow-up row of an ask nobody answered.
    #[must_use]
    pub fn with_follow_up(self, follow_up: Arc<dyn FollowUp>) -> Self {
        self.edit(|inner| inner.follow_up = Some(follow_up))
    }

    /// Configures information-flow control (IFC) policies, table bindings,
    /// team expansion, and declassification approver callbacks (#924).
    pub fn with_ifc(self, config: super::ifc::IfcConfig) -> Result<Self> {
        let policies = super::ifc::build_policy_registry(&config)?;
        Ok(self.edit(|inner| {
            inner.ifc = Some(config);
            inner.ifc_policies = policies;
        }))
    }

    /// What returns an assigned row to its queue when its run is cancelled.
    #[must_use]
    pub fn with_on_return(self, on_return: Arc<dyn OnReturn>) -> Self {
        self.edit(|inner| inner.on_return = Some(on_return))
    }

    /// Plain settings and secrets of the sandbox beside the run's own: a
    /// credential provider's slot settings, say.
    #[must_use]
    pub fn with_sandbox_spec(self, spec: SandboxSpecOf) -> Self {
        self.edit(|inner| inner.sandbox_spec = Some(spec))
    }

    /// The behaviors' caller the dispatcher writes runs and controls as;
    /// `agent-dispatcher`, holding no permission, unless set.
    #[must_use]
    pub fn with_dispatcher(self, caller: Caller) -> Self {
        self.edit(|inner| inner.dispatcher = caller)
    }

    /// The units a turn's usage costs; its tokens unless set.
    #[must_use]
    pub fn with_cost_of(self, cost_of: Arc<dyn Fn(&ModelUsage) -> i64 + Send + Sync>) -> Self {
        self.edit(|inner| inner.cost_of = cost_of)
    }

    /// The units an instance costs; its wall seconds unless set.
    #[must_use]
    pub fn with_sandbox_cost_of(
        self,
        cost_of: Arc<dyn Fn(&SandboxCost) -> i64 + Send + Sync>,
    ) -> Self {
        self.edit(|inner| inner.sandbox_cost_of = cost_of)
    }

    /// The Budget meter of the controls; `cost` unless set.
    #[must_use]
    pub fn with_meter(self, meter: impl Into<String>) -> Self {
        let meter = meter.into();
        self.edit(|inner| inner.meter = meter)
    }

    /// How often a running instance is watched, in seconds; 5 unless set.
    #[must_use]
    pub fn with_watch_seconds(self, seconds: u64) -> Self {
        self.edit(|inner| inner.watch_seconds = seconds)
    }

    /// How long a run waits for an answer to its question; a day unless
    /// set.
    #[must_use]
    pub fn with_ask_seconds(self, seconds: u64) -> Self {
        self.edit(|inner| inner.ask_seconds = seconds)
    }

    /// How long a pending or approved approval holds; a day unless set.
    #[must_use]
    pub fn with_approval_ttl_seconds(self, seconds: u64) -> Self {
        self.edit(|inner| inner.approval_ttl_seconds = seconds)
    }

    /// How long a transcript is kept after its run ends, in days; 30 unless
    /// set.
    #[must_use]
    pub fn with_transcript_retention_days(self, days: u64) -> Self {
        self.edit(|inner| inner.retention_days = days)
    }

    /// More text a transcript entry is redacted of.
    #[must_use]
    pub fn with_redacted(self, text: impl Into<String>) -> Self {
        let text = text.into();
        self.edit(|inner| inner.redact.push(text))
    }

    /// The clock; the system's unless set, for a test.
    #[must_use]
    pub fn with_clock(self, now: Clock) -> Self {
        self.edit(|inner| inner.now = Some(now))
    }

    /// Registers a hidden lifecycle hook provider (`_Stop`, `_PostCompact`, #941).
    #[must_use]
    pub fn with_lifecycle_hook(self, provider: Arc<dyn LifecycleHookProvider>) -> Self {
        self.edit(|inner| inner.lifecycle_hooks.push(provider))
    }

    /// Sets the two-tier durable agent memory store (`@agents("memory")`, #942).
    #[must_use]
    pub fn with_memory_store(self, store: Arc<dyn AgentMemoryStore>) -> Self {
        self.edit(|inner| inner.memory_store = Some(store))
    }

    /// Configures whether an absent `core` memory emits an onboarding nudge (#942).
    #[must_use]
    pub fn with_memory_onboarding_nudge(self, enabled: bool) -> Self {
        self.edit(|inner| inner.memory_onboarding_nudge = enabled)
    }

    /// Configures hard byte caps for `core` and `cold` memory entries (#942).
    #[must_use]
    pub fn with_memory_limits(self, limits: MemorySizeLimits) -> Self {
        self.edit(|inner| inner.memory_limits = limits)
    }

    /// Configures a callback invoked when a silent-death turn is detected (#941).
    #[must_use]
    pub fn with_on_silent_turn(self, cb: OnSilentTurn) -> Self {
        self.edit(|inner| inner.on_silent_turn = Some(cb))
    }

    /// Configures a callback invoked when an agent calls `report_harness_issue`.
    #[must_use]
    pub fn with_on_harness_issue(self, cb: OnHarnessIssue) -> Self {
        self.edit(|inner| inner.on_harness_issue = Some(cb))
    }

    /// The project's own permission matcher (D103, #587), which decides the
    /// administration's checks (`agents.pause`, `agents.define`, an
    /// approval's permission, steering and the rest), as TypeScript's
    /// `permissionMatcher` option does. It wins over the matcher of the
    /// authenticator [`Agents::authenticator`] wraps; with neither, the
    /// dotted rule decides them ([`has_any_permission`]: `agents` covers
    /// `agents.pause`).
    #[must_use]
    pub fn with_permission_matcher(self, matcher: PermissionMatcher) -> Self {
        self.edit(|inner| inner.permission_matcher = Some(matcher))
    }

    /// Whether `held` grants `permission`, as a route the project's matcher
    /// decides would answer (D103, #587): by
    /// [`Agents::with_permission_matcher`]'s when the project gives one,
    /// else by the `permits` of the authenticator [`Agents::authenticator`]
    /// wraps when that rule is the project's own, the one its routes are
    /// held to, else by the dotted rule. Every administration check asks
    /// it; an agent's own tools are held to the dotted rule, as
    /// TypeScript's are.
    pub fn holds_permission(&self, held: &[String], permission: &str) -> bool {
        let required = [permission.to_owned()];
        if let Some(matcher) = &self.inner.permission_matcher {
            return matcher(held, &required);
        }
        match self.inner.authenticator_matcher.get() {
            Some(authenticator) => authenticator.permits(held, &required),
            None => has_any_permission(held, &required),
        }
    }

    /// Returns the redacted harness issues recorded for `run_id`.
    pub async fn harness_issues(
        &self,
        run_id: &str,
    ) -> Result<Vec<HarnessIssueReport>, AgentsError> {
        let Some(run) = self.run_row(run_id).await? else {
            return Ok(Vec::new());
        };
        let raw = run
            .get("input")
            .and_then(Value::as_object)
            .and_then(|m| m.get("_harnessIssues"))
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        let mut out = Vec::with_capacity(raw.len());
        for entry in raw {
            if let Ok(mut rep) = serde_json::from_value::<HarnessIssueReport>(entry) {
                rep.summary = self.redact_text(&rep.summary);
                rep.tool = rep.tool.map(|t| self.redact_text(&t));
                rep.evidence = rep.evidence.map(|e| self.redact_text(&e));
                out.push(rep);
            }
        }
        Ok(out)
    }

    /// Returns harness issues for `run_id` after enforcing viewer authorization.
    pub async fn harness_issues_for_viewer(
        &self,
        viewer: &Principal,
        run_id: &str,
    ) -> Result<Vec<HarnessIssueReport>, AgentsError> {
        if viewer.kind == PrincipalKind::Agent {
            return Err(AgentsError::new(
                403,
                "forbidden",
                "an agent run may not read harness issues",
            ));
        }
        let Some(run) = self.run_row(run_id).await? else {
            return Err(AgentsError::new(
                404,
                "not_found",
                format!("run {run_id} not found"),
            ));
        };
        let has_admin = [
            super::permissions::APPROVE,
            super::permissions::DEFINE,
            super::permissions::PAUSE,
            super::permissions::AUTONOMY,
            super::permissions::BUDGETS,
        ]
        .iter()
        .any(|need| self.holds_permission(&viewer.permissions, need));
        let is_requester = opt(&run, "requestedBy").as_deref() == Some(viewer.subject.as_str());
        if !has_admin && !is_requester {
            return Err(AgentsError::new(
                403,
                "forbidden",
                "insufficient permissions to read harness issues for this run",
            ));
        }
        self.harness_issues(run_id).await
    }

    /// Configures schema display hints for the semantic activity feed (#943).
    #[must_use]
    pub fn with_activity_schema_display(self, display: ActivitySchemaDisplay) -> Self {
        self.edit(|inner| inner.activity_schema_display = Some(display))
    }

    /// Configures optional `./vfs` metrics lookup per run ID for the semantic activity feed (#943).
    #[must_use]
    pub fn with_activity_vfs_metrics(self, lookup: ActivityVfsMetricsLookup) -> Self {
        self.edit(|inner| inner.activity_vfs_metrics_of = Some(lookup))
    }

    /// Configures an optional viewer-scoped target label resolver for the semantic activity feed (#943).
    #[must_use]
    pub fn with_activity_target_resolver(self, resolver: ActivityTargetResolver) -> Self {
        self.edit(|inner| inner.activity_resolve_target = Some(resolver))
    }

    /// Returns the configured durable agent memory store, if any (#942).
    pub fn memory_store(&self) -> Option<Arc<dyn AgentMemoryStore>> {
        self.inner.memory_store.clone()
    }

    /// Gives the orchestration the notifier an approval's request, a budget
    /// warning and a tell are raised through, once: the notifier is built
    /// with the orchestration's reply actions, so it comes after it. A
    /// second call changes nothing, and answers false.
    pub fn set_notifier(&self, notifier: Notifier) -> bool {
        self.inner.notifier.set(notifier).is_ok()
    }

    /// Gives the orchestration the inbound path (D157), once: an inbound
    /// message's run reads its message through it, and the `message_party`
    /// tool sends through it, held to its permission, identity, rate limit
    /// and the send's approval policy, [`Agents::send_approval`].
    pub fn set_inbound(&self, inbound: Inbound) -> bool {
        self.inner.inbound.set(inbound).is_ok()
    }

    /// The `@agents("requests")` queue's descriptor.
    pub fn requests(&self) -> &QueueDefinition {
        &self.inner.requests
    }

    /// The URL the sandbox reaches the agent routes at.
    pub fn endpoint(&self) -> &str {
        &self.inner.endpoint
    }

    /// The path the agent routes are served under: the endpoint's.
    pub fn base_path(&self) -> &str {
        &self.inner.base
    }

    pub(super) fn now(&self) -> SystemTime {
        self.inner
            .now
            .as_ref()
            .map_or_else(SystemTime::now, |now| now())
    }

    pub(super) fn store(&self) -> &Store {
        &self.inner.tables
    }

    #[cfg(feature = "server")]
    pub(super) fn tables(&self) -> &Store {
        &self.inner.tables
    }

    #[cfg(feature = "server")]
    pub(super) fn definition(&self) -> &'static Definition {
        self.inner.definition
    }

    #[cfg(feature = "server")]
    pub(super) fn parts(&self) -> &Parts {
        &self.inner.parts
    }

    #[cfg(feature = "server")]
    pub(super) fn inbound(&self) -> Option<&Inbound> {
        self.inner.inbound.get()
    }

    // ---- the repositories ----

    /// The repositories over `client` as the dispatcher: the system in the
    /// task's tenant (#923), whose behaviors' commands run as the
    /// dispatcher's caller.
    pub(super) fn sys<'c, C: PgClient>(
        &'c self,
        client: Db<'c, C>,
    ) -> Result<StoreRepositories<'c, C>> {
        let mut repositories = client
            .repositories(self.inner.definition)?
            .system_of_task()
            .with_caller(self.inner.dispatcher.clone());
        if let Some(keys) = self.inner.tables.keys() {
            repositories = repositories.with_keys(keys.as_ref());
        }
        Ok(repositories)
    }

    /// The repositories of `tx` as the system in the task's tenant (#923),
    /// whose behaviors' commands run as `caller` (the dispatcher's unless
    /// given), through the core.
    pub(super) fn sys_tx<'c, 't>(
        &'c self,
        tx: Db<'c, PoolTransaction<'t>>,
        caller: Option<Caller>,
    ) -> Result<StoreRepositories<'c, PoolTransaction<'t>>> {
        let mut repositories = tx
            .repositories(self.inner.definition)?
            .system_of_task()
            .with_caller(caller.unwrap_or_else(|| self.inner.dispatcher.clone()));
        if let Some(keys) = self.inner.tables.keys() {
            repositories = repositories.with_keys(keys.as_ref());
        }
        repositories = repositories.with_rules_of(&self.inner.tables);
        Ok(repositories)
    }

    /// The repositories of `tx` acting as `principal`: its reads and writes
    /// keep to its reach, and its behaviors' commands run with its
    /// permissions and, when set, the inbound channel (`via`) it came over.
    /// A tenant's rows are the task's tenant's (#923).
    pub(super) fn as_principal<'c, 't>(
        &'c self,
        tx: Db<'c, PoolTransaction<'t>>,
        principal: &Principal,
        channel: Option<&str>,
    ) -> Result<StoreRepositories<'c, PoolTransaction<'t>>> {
        let mut caller = Caller::of(Some(principal));
        if let Some(channel) = channel.filter(|c| !c.is_empty()) {
            caller.channel = Some(channel.to_owned());
        }
        let mut repositories = tx
            .repositories(self.inner.definition)?
            .acting(acting(Some(principal)))
            .with_access(AccessCaller::of(Some(principal)))
            .in_tenant_of_task()
            .with_caller(caller);
        if let Some(keys) = self.inner.tables.keys() {
            repositories = repositories.with_keys(keys.as_ref());
        }
        repositories = repositories.with_rules_of(&self.inner.tables);
        Ok(repositories)
    }

    /// [`Self::sys`] in `tenant`'s rows alone, when there is one (#923);
    /// with none, over a bare client, whose reads row-level security
    /// answers no tenant's rows.
    fn sys_of<'c, C: PgClient>(
        &'c self,
        client: Db<'c, C>,
        tenant: Option<&TenantContext>,
    ) -> Result<StoreRepositories<'c, C>> {
        let repositories = self.sys(client)?;
        Ok(match tenant {
            Some(_) => repositories.system_in(tenant),
            None => repositories.as_system(),
        })
    }

    /// The row of `table` that `filter` finds, in the task's tenant.
    pub(super) async fn find_one(&self, table: &str, filter: Value) -> Result<Option<Values>> {
        let filter = obj(filter);
        Ok(in_task_tenant!(self.store(), |db, tenant| {
            self.sys_of(db, tenant)?
                .table(table)?
                .find_one(Some(&filter), &FindOptions::default())
                .await?
        }))
    }

    /// The rows of `table` that `filter` finds, in the task's tenant.
    pub(super) async fn find_many(
        &self,
        table: &str,
        filter: Value,
        options: &FindOptions,
    ) -> Result<Vec<Values>> {
        let filter = obj(filter);
        Ok(in_task_tenant!(self.store(), |db, tenant| {
            self.sys_of(db, tenant)?
                .table(table)?
                .find_many(Some(&filter), options)
                .await?
                .rows
        }))
    }

    pub(super) async fn create(&self, table: &str, values: Value) -> Result<Values> {
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        let row = self
            .sys_tx(tx.db(), None)?
            .table(table)?
            .create_one(&obj(values))
            .await?;
        tx.commit().await?;
        Ok(row)
    }

    pub(super) async fn update(&self, table: &str, id: &str, values: Value) -> Result<Values> {
        self.update_as(table, id, values, None).await
    }

    async fn update_as(
        &self,
        table: &str,
        id: &str,
        values: Value,
        caller: Option<Caller>,
    ) -> Result<Values> {
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        let row = self
            .sys_tx(tx.db(), caller)?
            .table(table)?
            .update_one(&key(id), &obj(values), &WriteOptions::default())
            .await?;
        tx.commit().await?;
        Ok(row)
    }

    /// Runs `operation` of the behavior under `member` on the row `id` of
    /// `table` as the dispatcher, in a transaction of its own.
    async fn operation(
        &self,
        table: &str,
        member: &str,
        operation: &str,
        id: &str,
        params: Value,
        options: WriteOptions,
    ) -> Result<Value> {
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        let answer = self
            .sys_tx(tx.db(), None)?
            .table(table)?
            .operation(member, operation, &key(id), &params, &options)
            .await?;
        tx.commit().await?;
        Ok(answer)
    }

    fn owns(&self, table: &str, column: &str) -> bool {
        self.inner
            .definition
            .table(table)
            .ok()
            .and_then(|t| t.behaviors.as_ref())
            .is_some_and(|b| b.owned.iter().any(|c| c == column))
    }

    fn composes(&self, table: &str) -> bool {
        self.inner
            .definition
            .table(table)
            .ok()
            .is_some_and(|t| t.behaviors.is_some())
    }

    pub(super) async fn run_row(&self, id: &str) -> Result<Option<Values>> {
        if id.is_empty() {
            return Ok(None);
        }
        self.find_one(&self.inner.parts.runs, json!({ "id": { "eq": id } }))
            .await
    }

    pub(super) async fn definition_row(&self, id: &str) -> Result<Option<Values>> {
        if id.is_empty() {
            return Ok(None);
        }
        self.find_one(&self.inner.parts.definitions, json!({ "id": { "eq": id } }))
            .await
    }

    // ---- redaction and the transcript ----

    pub(super) fn redact_text(&self, text: &str) -> String {
        redact_text(text, &self.inner.redact)
    }

    pub(super) fn redact(&self, value: &Value) -> Value {
        match value {
            Value::String(text) => Value::String(self.redact_text(text)),
            Value::Array(_) | Value::Object(_) => {
                let text = serde_json::to_string(value).unwrap_or_default();
                serde_json::from_str(&self.redact_text(&text)).unwrap_or(Value::Null)
            }
            other => other.clone(),
        }
    }

    /// Compute a patch from the latest run while holding its row lock.
    /// Each external hook can arrive on a different pool connection. Keep
    /// its counters and transcript entry together in a single update.
    pub(super) async fn modify_run<T>(
        &self,
        run: &str,
        change: impl FnOnce(&Values, &mut Values) -> T,
    ) -> Result<Option<T>> {
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        let result = {
            let repositories = self.sys_tx(tx.db(), None)?;
            let runs = repositories.table(&self.inner.parts.runs)?;
            let by_id = obj(json!({"id": eq(run)}));
            let Some(row) = runs.find_one_for_update(&by_id).await? else {
                return Ok(None);
            };
            let mut update = Values::new();
            let result = change(&row, &mut update);
            if !update.is_empty() {
                runs.update_one(&key(run), &update, &WriteOptions::default())
                    .await?;
            }
            result
        };
        tx.commit().await?;
        Ok(Some(result))
    }

    /// Checkpoints and turn metadata share the input object with steering.
    /// Always merge them into the locked row, even if the caller read a
    /// snapshot earlier in the turn.
    pub(super) async fn modify_run_input(
        &self,
        run: &str,
        change: impl FnOnce(&mut Values),
    ) -> Result<()> {
        self.modify_run(run, |row, update| {
            let mut input = row
                .get("input")
                .and_then(Value::as_object)
                .cloned()
                .unwrap_or_default();
            change(&mut input);
            update.insert("input".to_owned(), Value::Object(input));
        })
        .await?
        .ok_or_else(|| AgentsError::new(404, "not_found", "no such run"))
    }

    /// Append entries to a locked run's patch. Redact each entry except
    /// for a completion's providerState, which later turns pass back as is.
    pub(super) fn append_entries(&self, row: &Values, update: &mut Values, entries: Vec<Value>) {
        let mut next: Vec<Value> = row
            .get("transcript")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        let at = rfc3339_millis(self.now());
        for entry in entries {
            let mut entry = obj(entry);
            let state = entry.remove("providerState");
            let mut written = Values::new();
            written.insert("at".to_owned(), json!(at));
            written.extend(entry);
            let mut written = obj(self.redact(&Value::Object(written)));
            if let Some(state) = state.filter(|s| !s.is_null()) {
                written.insert("providerState".to_owned(), state);
            }
            next.push(Value::Object(written));
        }
        update.insert("transcript".to_owned(), Value::Array(next));
    }

    pub(super) async fn append(&self, run: &str, entries: Vec<Value>) -> Result<()> {
        self.modify_run(run, |row, update| self.append_entries(row, update, entries))
            .await?;
        Ok(())
    }

    // ---- definitions, controls and budgets ----

    pub(super) async fn find_definition(&self, agent: &str) -> Result<Option<Values>> {
        let defs = &self.inner.parts.definitions;
        if let Some(found) = self
            .find_one(defs, json!({ "name": { "eq": agent } }))
            .await?
        {
            return Ok(Some(found));
        }
        if parse_uuid(agent).is_none() {
            return Ok(None);
        }
        Ok(self
            .find_one(defs, json!({ "id": { "eq": agent } }))
            .await
            .ok()
            .flatten())
    }

    /// The control row of `agent`, or of every agent for none, made when
    /// there is none: an agent's spends within every agent's budget.
    pub(super) async fn control_of(&self, agent: Option<&str>) -> Result<Values> {
        let controls = &self.inner.parts.controls;
        let filter = match agent {
            None => json!({ "agent": { "isNull": true } }),
            Some(agent) => json!({ "agent": { "eq": agent } }),
        };
        if let Some(found) = self.find_one(controls, filter).await? {
            return Ok(found);
        }
        let mut values = obj(json!({ "agent": agent }));
        if let (Some(agent), Some((column, _))) = (agent, &self.inner.total) {
            let _ = agent;
            let every = Box::pin(self.control_of(None)).await?;
            if let Some(total) = every.get(column).filter(|v| !v.is_null()) {
                values.insert(column.clone(), total.clone());
            }
        }
        self.create(controls, Value::Object(values)).await
    }

    /// Whether a Budget's meter on the row `id` of `table` fits one more
    /// unit; true for a table with no Budget.
    async fn fits(&self, table: &str, id: Option<&str>) -> bool {
        let Some(id) = id.filter(|id| !id.is_empty()) else {
            return true;
        };
        if !self.composes(table) {
            return true;
        }
        let params = json!({ "meter": self.inner.meter, "amount": 1 });
        match self
            .operation(
                table,
                "budget",
                "checkReserve",
                id,
                params,
                WriteOptions::default(),
            )
            .await
        {
            Ok(answer) => answer.get("fits").and_then(Value::as_bool).unwrap_or(false),
            Err(err) => {
                tracing::warn!(table = %table, detail = %err, "a budget's check did not answer");
                true
            }
        }
    }

    /// Where the agent stands: paused (itself or every agent), and whether
    /// it or every agent is over its cap.
    pub(super) async fn standing(&self, agent: &str) -> Result<Standing> {
        let every = self.control_of(None).await?;
        let own = self.control_of(Some(agent)).await?;
        let total_capped = match &self.inner.total {
            Some((column, target)) => {
                let from = if own.get(column).is_some_and(|v| !v.is_null()) {
                    &own
                } else {
                    &every
                };
                !self.fits(target, opt(from, column).as_deref()).await
            }
            None => false,
        };
        // The agent's own meter answers for every scope it spends within:
        // past every agent's cap it fits nowhere, which is not its own cap.
        let agent_capped = !total_capped
            && !self
                .fits(&self.inner.parts.controls, Some(&string(&own, "id")))
                .await;
        let paused_of = |row: &Values| {
            row.get("paused")
                .and_then(Value::as_bool)
                .unwrap_or(false)
                .then(|| opt(row, "pausedReason").unwrap_or_else(|| "stopped".to_owned()))
        };
        Ok(Standing {
            paused: paused_of(&every).or_else(|| paused_of(&own)),
            agent_capped,
            total_capped,
        })
    }

    pub(super) async fn raise_in<C: PgClient>(
        &self,
        client: Db<'_, C>,
        table: &str,
        key: &str,
        kind: &str,
        payload: Value,
        urgency: Option<&str>,
    ) -> Result<()> {
        let Some(notifier) = self.inner.notifier.get() else {
            return Ok(());
        };
        let declared = self
            .inner
            .definition
            .table(table)
            .is_ok_and(|t| t.events.iter().any(|e| e.kind == kind));
        if !declared {
            return Ok(());
        }
        let mut input = RaiseInput::of(table, key, kind);
        input.payload = obj(payload);
        input.urgency = urgency.map(str::to_owned);
        notifier.raise_in(client, input, false).await?;
        Ok(())
    }

    async fn raise(&self, table: &str, key: &str, kind: &str, payload: Value) -> Result<()> {
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        self.raise_in(tx.db(), table, key, kind, payload, None)
            .await?;
        tx.commit().await?;
        Ok(())
    }

    /// Records usage on the agent's control row: warns at its threshold
    /// and pauses the agent at its cap.
    pub(super) async fn meter_usage(&self, agent: &str, amount: i64) -> Result<()> {
        if amount <= 0 || !self.composes(&self.inner.parts.controls) {
            return Ok(());
        }
        let own = self.control_of(Some(agent)).await?;
        let own_id = string(&own, "id");
        let used = match self
            .operation(
                &self.inner.parts.controls,
                "budget",
                "recordUsage",
                &own_id,
                json!({ "meter": self.inner.meter, "amount": amount }),
                WriteOptions::default(),
            )
            .await
        {
            Ok(used) => used,
            Err(err) => {
                tracing::warn!(agent = %agent, detail = %err, "a run's usage was not metered");
                return Ok(());
            }
        };
        let limit = own
            .get("budgetLimit")
            .filter(|v| !v.is_null())
            .map(|v| as_number(Some(v)));
        let after = as_number(used.get("used"));
        let warn_at = own
            .get("warnAt")
            .filter(|v| !v.is_null())
            .map_or(80, |v| as_number(Some(v)));
        let crossing = budget_crossing(after - amount, after, limit, warn_at);
        if crossing.warns {
            self.raise(
                &self.inner.parts.controls,
                &own_id,
                "agent.budgetWarning",
                json!({ "used": after, "limit": limit, "warnAt": warn_at }),
            )
            .await?;
        }
        let overrun = used
            .get("overruns")
            .and_then(Value::as_array)
            .is_some_and(|overruns| {
                overruns.iter().any(|o| {
                    o.get("schema").and_then(Value::as_str) == Some(&self.inner.parts.controls)
                        && o.get("id").map(|id| match id {
                            Value::String(s) => s.clone(),
                            other => other.to_string(),
                        }) == Some(own_id.clone())
                })
            });
        if overrun || crossing.capped {
            self.set_paused(Some(agent), true, Some("budget"), Some("budget"))
                .await?;
        }
        Ok(())
    }

    // ---- runs ----

    fn sandbox_of(&self, definition: &Values) -> Result<(String, Arc<dyn SandboxProvider>)> {
        let slot = opt(definition, "sandboxSlot")
            .or_else(|| self.inner.sandbox_slot.clone())
            .or_else(|| {
                self.inner
                    .providers
                    .configured(Some(RuntimeInterface::Sandbox))
                    .first()
                    .map(|c| c.slot.clone())
            })
            .ok_or_else(|| AgentsError::failed("the agents: no sandbox slot is configured"))?;
        let provider = self.inner.providers.sandbox(&slot)?;
        Ok((slot, provider))
    }

    #[cfg(feature = "server")]
    pub(super) fn model_slot_of(&self, definition: &Values) -> Result<String> {
        opt(definition, "modelSlot")
            .or_else(|| self.inner.model_slot.clone())
            .or_else(|| {
                self.inner
                    .providers
                    .configured(Some(RuntimeInterface::Model))
                    .first()
                    .map(|c| c.slot.clone())
            })
            .ok_or_else(|| AgentsError::failed("the agents: no model slot is configured"))
    }

    #[cfg(feature = "server")]
    pub(super) fn providers(&self) -> &Providers {
        &self.inner.providers
    }

    /// Calls an operation of the run's Lease as the dispatcher, presenting
    /// the row's current token; nothing for a runs table with no Lease.
    async fn lease_call(&self, run: &str, operation: &str) {
        let runs = &self.inner.parts.runs;
        if !self.owns(runs, "leaseToken") {
            return;
        }
        let mut options = WriteOptions::default();
        if operation != "acquire" {
            let token = match self.run_row(run).await {
                Ok(Some(row)) => row.get("leaseToken").filter(|t| !t.is_null()).cloned(),
                _ => None,
            };
            let Some(token) = token else {
                return;
            };
            options.preconditions = Some(obj(
                json!({ "Lease": { "token": as_number(Some(&token)) } }),
            ));
        }
        if let Err(err) = self
            .operation(runs, "lease", operation, run, json!({}), options)
            .await
        {
            // A lease that lapsed is Lease's to expire; one never taken has
            // nothing to give back.
            tracing::warn!(run = %run, operation = %operation, detail = %err, "a run's lease did not hold");
        }
    }

    /// Moves a run's status, through its Workflow's transition when the
    /// runs table composes one, and writes `extra` before it: a reader that
    /// sees a run ended also sees its outcome, cost and transcript. A move
    /// its transitions lack is logged and left.
    pub(super) async fn move_run(&self, run: &str, status: &str, extra: Value) -> Result<()> {
        let runs = &self.inner.parts.runs;
        let mut extra = obj(extra);
        if !self.owns(runs, "status") {
            extra.insert("status".to_owned(), json!(status));
            self.update(runs, run, Value::Object(extra)).await?;
            return Ok(());
        }
        if !extra.is_empty() {
            self.update(runs, run, Value::Object(extra)).await?;
        }
        let Some(current) = self.run_row(run).await? else {
            return Ok(());
        };
        let from = string(&current, "status");
        if from != status {
            if let Err(err) = self
                .operation(
                    runs,
                    "status",
                    "transition",
                    run,
                    json!({ "to": status }),
                    WriteOptions::default(),
                )
                .await
            {
                tracing::warn!(run = %run, from = %from, to = %status, detail = %err, "a run did not move");
            }
        }
        Ok(())
    }

    /// What a run's instance cost, in the budget's units; nothing for a run
    /// with no instance, for a zero-backchannel remote-body run, or one whose
    /// cost does not read.
    async fn instance_cost(&self, run: &Values) -> i64 {
        if opt(run, "executionMode").as_deref() == Some(super::remote::EXECUTION_MODE_REMOTE_BODY) {
            return 0;
        }
        let (Some(instance), Some(slot)) = (opt(run, "instance"), opt(run, "sandboxSlot")) else {
            return 0;
        };
        let cost = match self.inner.providers.sandbox(&slot) {
            Ok(provider) => provider.cost(&instance).await,
            Err(err) => Err(err),
        };
        match cost {
            Ok(answer) => (self.inner.sandbox_cost_of)(&answer),
            Err(err) => {
                tracing::warn!(run = %string(run, "id"), detail = %err, "a sandbox cost was not read");
                0
            }
        }
    }

    /// The transcript a run leaves, redacted whole, its completions'
    /// `providerState` with the rest, since no later turn passes it back:
    /// in the bucket, when there is one, or on the run row. Answers the
    /// row's transcript and its object.
    async fn leave_transcript(&self, run_id: &str, run: &Values) -> Result<(Value, Value)> {
        let entries = self.redact(&run.get("transcript").cloned().unwrap_or(json!([])));
        let entries = if entries.is_null() {
            json!([])
        } else {
            entries
        };
        let Some(store) = &self.inner.transcripts else {
            let object = run.get("transcriptObject").cloned().unwrap_or(Value::Null);
            return Ok((entries, object));
        };
        let name = format!("agent-runs/{run_id}.json");
        store
            .put(&name, serde_json::to_string(&entries).unwrap_or_default())
            .await?;
        Ok((Value::Null, json!(name)))
    }

    /// Ends a run: its token revoked, its instance's cost metered, its
    /// transcript written, its outcome recorded and its lease released.
    pub(super) async fn finish(
        &self,
        run_id: &str,
        outcome: &str,
        detail: Option<&str>,
    ) -> Result<()> {
        let Some(run) = self.run_row(run_id).await? else {
            return Ok(());
        };
        let run_id = &string(&run, "id");
        if ended(&string(&run, "status")) {
            return Ok(());
        }
        self.revoke_grants_of(run_id).await?;
        let spent = self.instance_cost(&run).await;
        let cost = number(&run, "cost") + spent;
        let (transcript, transcript_object) = self.leave_transcript(run_id, &run).await?;
        let status = match outcome {
            "done" => "done",
            "failed" => "failed",
            _ => "cancelled",
        };
        // A run that asked and then ended runs again on its way to done or
        // failed.
        if string(&run, "status") == "waiting" && status != "cancelled" {
            self.move_run(run_id, "running", json!({})).await?;
        }
        self.move_run(
            run_id,
            status,
            json!({
                "outcome": outcome,
                "detail": detail,
                "cost": cost,
                "transcript": transcript,
                "transcriptObject": transcript_object,
                "endedAt": at_text(self.now()),
            }),
        )
        .await?;
        // The lease is given back once the run has ended, so its end moves
        // no state of a run in flight.
        self.lease_call(run_id, "release").await;
        // Hard-wipe any one-shot sealed secrets and clear any checkpoint for the ended run.
        let _ = self.inner.action_secrets.wipe_run(run_id).await;
        let _ = self.clear_checkpoint(run_id, &run).await;
        // The instance's cost counts once the run has ended, so a cap it
        // reaches pauses the agent without ending this run again.
        self.meter_usage(&string(&run, "agent"), spent).await?;
        if outcome != "done" && string(&run, "trigger") == "assigned" {
            if let (Some(table), Some(key)) = (opt(&run, "triggerTable"), opt(&run, "triggerKey")) {
                self.give_back(&run, &RowRef::new(table, key)).await?;
            }
        }
        self.reply_ended(&run, outcome, detail).await;
        Ok(())
    }

    /// A run that interpreted a reply (#602) ended: the notifier ends a reply
    /// it did not act on, and tells its sender.
    async fn reply_ended(&self, run: &Values, outcome: &str, detail: Option<&str>) {
        if string(run, "trigger") != "reply" {
            return;
        }
        let reply = run
            .get("input")
            .and_then(Value::as_object)
            .and_then(|input| input.get("reply"))
            .and_then(Value::as_str);
        self.reply_ended_id(&string(run, "id"), reply, outcome, detail)
            .await;
    }

    async fn reply_ended_id(
        &self,
        run_id: &str,
        reply_id: Option<&str>,
        outcome: &str,
        detail: Option<&str>,
    ) {
        let Some(notifier) = self.inner.notifier.get() else {
            return;
        };
        if let Err(err) = notifier.reply_run_ended(reply_id, outcome, detail).await {
            tracing::warn!(run = %run_id, detail = %err, "a reply run's end was not told");
        }
    }

    async fn revoke_grants_of(&self, run: &str) -> Result<()> {
        let held = self.grants_of(run).await?;
        let ids: Vec<String> = held.iter().map(|grant| string(grant, "id")).collect();
        self.revoke_grants(&ids).await
    }

    /// Revokes the grants `ids` now, in the task's tenant (#923).
    async fn revoke_grants(&self, ids: &[String]) -> Result<()> {
        if ids.is_empty() {
            return Ok(());
        }
        let now = self.now();
        in_task_tenant!(self.store(), |db, _tenant| {
            let system = self.sys(db)?;
            for id in ids {
                system.revoke_grant(id, now).await?;
            }
        });
        Ok(())
    }

    async fn give_back(&self, run: &Values, row: &RowRef) -> Result<()> {
        let Some(on_return) = &self.inner.on_return else {
            return Ok(());
        };
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        {
            let repositories = self.sys_tx(tx.db(), None)?;
            on_return.on_return(&repositories, run, row).await?;
        }
        tx.commit().await?;
        Ok(())
    }

    /// Ends a run in flight: cancels its instance and revokes its token.
    pub async fn cancel(
        &self,
        run_id: &str,
        outcome: Option<&str>,
        detail: Option<&str>,
    ) -> Result<()> {
        let Some(run) = self.run_row(run_id).await? else {
            return Ok(());
        };
        if ended(&string(&run, "status")) {
            return Ok(());
        }
        if opt(&run, "executionMode").as_deref() == Some(super::remote::EXECUTION_MODE_REMOTE_BODY)
        {
            // Zero-backchannel remote body (#930): deliver a Lease stop directive
            // and let finish() immediately revoke grants instead of calling sandbox.cancel.
            let runs = self.inner.parts.runs.clone();
            let _ = self
                .operation(
                    &runs,
                    "lease",
                    "direct",
                    run_id,
                    json!({
                        "name": "stop",
                        "dedupeKey": format!("stop:{run_id}"),
                        "data": { "outcome": outcome.unwrap_or("cancelled"), "detail": detail.unwrap_or("") }
                    }),
                    WriteOptions::default(),
                )
                .await;
        } else if let (Some(instance), Some(slot)) =
            (opt(&run, "instance"), opt(&run, "sandboxSlot"))
        {
            let cancelled = match self.inner.providers.sandbox(&slot) {
                Ok(provider) => provider.cancel(&instance).await,
                Err(err) => Err(err),
            };
            if let Err(err) = cancelled {
                tracing::warn!(run = %run_id, detail = %err, "an instance was not cancelled");
            }
        }
        self.finish(run_id, outcome.unwrap_or("cancelled"), detail)
            .await
    }

    fn run_fields(
        &self,
        request: &AgentRunRequest,
        definition: &Values,
        targets: &[RowRef],
    ) -> Values {
        let mut input = request.input.clone().unwrap_or_default();
        if let Some(message) = request.message.as_ref().filter(|m| !m.is_null()) {
            input.insert("message".to_owned(), message.clone());
        }
        if let Some(channel) = request.channel.as_deref().filter(|c| !c.is_empty()) {
            input.insert("channel".to_owned(), Value::String(channel.to_owned()));
        }
        let party = request.party.as_ref();
        let mut out = obj(json!({
            "agent": definition.get("id").cloned().unwrap_or(Value::Null),
            "agentName": definition.get("name").cloned().unwrap_or(Value::Null),
            "definitionVersion": number(definition, "_version"),
            "trigger": request.trigger.as_deref().unwrap_or("principal"),
            "triggerTable": request.subject_table.clone().or_else(|| party.map(|p| p.table.clone())),
            "triggerKey": request.subject_key.clone().or_else(|| party.map(|p| p.key.clone())),
            "event": request.event,
            "input": input,
            "requestedBy": request.requested_by.as_ref().map(|r| r.subject.clone()),
            "requestedByKind": request.requested_by.as_ref().map(|r| r.kind.clone()),
            "actingForKind": request.acting_for.as_ref().map(|r| r.kind.clone()).or_else(|| party.map(|_| "party".to_owned())),
            "actingFor": request.acting_for.as_ref().map(|r| r.subject.clone()).or_else(|| party.map(|p| p.key.clone())),
            "actingForTable": request.acting_for.as_ref().and_then(|r| r.table.clone()).or_else(|| party.map(|p| p.table.clone())),
            "targets": targets,
        }));
        for field in [
            "executionMode",
            "idleShutdownSeconds",
            "maxLifetimeSeconds",
            "singleInstance",
        ] {
            if let Some(val) = definition.get(field).filter(|v| !v.is_null()) {
                out.insert(field.to_owned(), val.clone());
            }
        }
        out
    }

    async fn refuse_run(
        &self,
        request: &AgentRunRequest,
        definition: Option<&Values>,
        outcome: &str,
        detail: &str,
    ) -> Result<()> {
        let Some(definition) = definition else {
            tracing::warn!(agent = ?request.agent, trigger = ?request.trigger, "a run request names no agent");
            if request.trigger.as_deref() == Some("reply") {
                let reply = request
                    .input
                    .as_ref()
                    .and_then(|input| input.get("reply"))
                    .and_then(Value::as_str);
                self.reply_ended_id("", reply, outcome, Some(detail)).await;
            }
            return Ok(());
        };
        let refused = self
            .create(
                &self.inner.parts.runs,
                Value::Object(self.run_fields(request, definition, &[])),
            )
            .await?;
        self.move_run(
            &string(&refused, "id"),
            "cancelled",
            json!({ "outcome": outcome, "detail": detail, "endedAt": at_text(self.now()) }),
        )
        .await?;
        self.reply_ended(&refused, outcome, Some(detail)).await;
        if request.trigger.as_deref() == Some("assigned") {
            if let (Some(table), Some(key)) = (&request.subject_table, &request.subject_key) {
                let run = obj(json!({ "agent": definition.get("id"), "trigger": "assigned" }));
                self.give_back(&run, &RowRef::new(table.clone(), key.clone()))
                    .await?;
            }
        }
        Ok(())
    }

    /// An inbound message by its key or `{ table, key }`: its text, its
    /// row reference, its recorded trust, and the channel (`via`) it came on.
    async fn read_inbound(
        &self,
        message: Option<&Value>,
    ) -> Result<Option<(String, Option<RowRef>, Option<String>, Option<String>)>> {
        match message {
            Some(Value::String(id)) => {
                let Some(inbound) = self.inner.inbound.get() else {
                    return Ok(None);
                };
                let Some(row) = inbound.message(id).await? else {
                    return Ok(None);
                };
                let row_ref = self
                    .inner
                    .messages
                    .as_ref()
                    .map(|table| RowRef::new(table.clone(), string(&row, "id")));
                Ok(Some((
                    string(&row, "body"),
                    row_ref,
                    opt(&row, "trust"),
                    opt(&row, "via"),
                )))
            }
            Some(Value::Object(obj)) => {
                let Some(table) = obj
                    .get("table")
                    .and_then(Value::as_str)
                    .filter(|s| !s.is_empty())
                else {
                    return Ok(None);
                };
                let key_str = match obj.get("key") {
                    Some(Value::String(s)) if !s.is_empty() => s.clone(),
                    Some(Value::Number(n)) => n.to_string(),
                    _ => return Ok(None),
                };
                let Ok(table_def) = self.inner.definition.table(table) else {
                    return Ok(None);
                };
                let mut filter = Map::new();
                filter.insert(table_def.key.clone(), eq(key_str.clone()));
                let Some(row) = self.find_one(table, Value::Object(filter)).await? else {
                    return Ok(None);
                };
                let row_key = opt(&row, &table_def.key).unwrap_or(key_str);
                Ok(Some((
                    string(&row, "body"),
                    Some(RowRef::new(table.to_owned(), row_key)),
                    opt(&row, "trust"),
                    opt(&row, "via"),
                )))
            }
            _ => Ok(None),
        }
    }

    /// The run's scope: the row it is about, the rows the request adds, and
    /// an inbound message's grant's target, the party's row and the
    /// message's; or why it has none.
    async fn scope_of(
        &self,
        request: &AgentRunRequest,
    ) -> Result<std::result::Result<Vec<RowRef>, String>> {
        let mut out: Vec<RowRef> = Vec::new();
        let mut add = |row: RowRef| {
            if !out.contains(&row) {
                out.push(row);
            }
        };
        if request.trigger.as_deref() == Some("inbound") {
            let (Some(grant_id), Some(party)) = (&request.grant, &request.party) else {
                return Ok(Err(
                    "an inbound message names its party and the party's grant".to_owned(),
                ));
            };
            let grants = self.grants_of(&party.key).await?;
            let Some(grant) = grants
                .iter()
                .find(|g| super::super::parties::same_uuid(&string(g, "id"), grant_id))
            else {
                return Ok(Err("the party holds no such active grant".to_owned()));
            };
            add(RowRef::new(
                string(grant, "targetType"),
                string(grant, "targetId"),
            ));
            // The party's own row, which a message to it reads, and the
            // message's.
            add(party.clone());
            if let Some((_, Some(row), _, _)) = self.read_inbound(request.message.as_ref()).await? {
                add(row);
            }
            return Ok(Ok(out));
        }
        if let (Some(table), Some(key)) = (&request.subject_table, &request.subject_key) {
            add(RowRef::new(table.clone(), key.clone()));
        }
        for target in request.targets.iter().flatten() {
            add(target.clone());
        }
        Ok(Ok(out))
    }

    pub(super) fn task_of(run: &Values, definition: &Values) -> String {
        let input = run
            .get("input")
            .and_then(Value::as_object)
            .cloned()
            .unwrap_or_default();
        let mut base = if let Some(task) = input.get("task").and_then(Value::as_str) {
            task.to_owned()
        } else if let Some(text) = input.get("inboundText").and_then(Value::as_str) {
            text.to_owned()
        } else {
            match input.get("message") {
                Some(Value::String(message)) => format!("An inbound message, {message}"),
                Some(Value::Object(message)) => message
                    .get("body")
                    .and_then(Value::as_str)
                    .map(str::to_owned)
                    .unwrap_or_default(),
                _ => String::new(),
            }
        };
        if base.is_empty() {
            base = opt(definition, "task")
                .or_else(|| opt(definition, "purpose"))
                .unwrap_or_else(|| {
                    format!(
                        "Work on {} {}",
                        opt(run, "triggerTable").unwrap_or_else(|| "the task".to_owned()),
                        string(run, "triggerKey")
                    )
                    .trim()
                    .to_owned()
                });
        }
        if base.starts_with("call ") && base[5..].chars().next().is_some_and(|c| !c.is_whitespace())
        {
            return base;
        }
        // Surface structured run.event payload (e.g., recurrence.opened occurrence key/due).
        if let Some(ev) = run.get("event").and_then(Value::as_object) {
            let kind = ev.get("kind").and_then(Value::as_str).unwrap_or_default();
            if let Some(payload) = ev.get("payload").filter(|p| !p.is_null()) {
                let raw = payload.to_string();
                if raw != "{}" {
                    if !kind.is_empty() {
                        base.push_str(&format!("\n\nEvent ({kind}): {raw}"));
                    } else {
                        base.push_str(&format!("\n\nEvent: {raw}"));
                    }
                }
            } else if !kind.is_empty() {
                base.push_str(&format!("\n\nEvent: {kind}"));
            }
        }
        base
    }

    async fn enqueue(&self, request: &AgentRunRequest, delay: Duration) -> Result<()> {
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        tx.db()
            .enqueue(&self.inner.requests, request, delay)
            .await?;
        tx.commit().await?;
        Ok(())
    }

    /// The run a request starts again, and the definition it runs; or that
    /// the request is spent (a run that is no longer queued or waiting).
    async fn definition_for(
        &self,
        request: &AgentRunRequest,
    ) -> Result<Option<(Option<Values>, Option<Values>)>> {
        if let Some(run) = &request.run {
            let Some(row) = self.run_row(run).await? else {
                return Ok(None);
            };
            if !matches!(string(&row, "status").as_str(), "queued" | "waiting") {
                return Ok(None);
            }
            let definition = self.definition_row(&string(&row, "agent")).await?;
            return Ok(Some((Some(row), definition)));
        }
        if let Some(agent) = &request.agent {
            return Ok(Some((None, self.find_definition(agent).await?)));
        }
        if request.trigger.as_deref() == Some("inbound") {
            let found = self
                .find_many(
                    &self.inner.parts.definitions,
                    json!({ "inbound": { "eq": true } }),
                    &FindOptions {
                        order_by: vec![OrderBy::asc("name")],
                        ..many(1)
                    },
                )
                .await?
                .into_iter()
                .next();
            return Ok(Some((None, found)));
        }
        Ok(Some((None, None)))
    }

    /// The run row of a new request, with its scope, and for an inbound
    /// message its grant, its text and its trust; none when the request is
    /// refused, as a run row that says why.
    async fn new_run(
        &self,
        request: &AgentRunRequest,
        definition: &Values,
    ) -> Result<Option<Values>> {
        let targets = match self.scope_of(request).await? {
            Ok(targets) => targets,
            Err(detail) => {
                self.refuse_run(request, Some(definition), "refused", &detail)
                    .await?;
                return Ok(None);
            }
        };
        let mut fields = self.run_fields(request, definition, &targets);
        if request.trigger.as_deref() == Some("inbound") {
            // The grant the run is under, which narrows its permissions and
            // its paths (D183).
            let mut input = fields
                .get("input")
                .and_then(Value::as_object)
                .cloned()
                .unwrap_or_default();
            input.insert("grant".to_owned(), json!(request.grant));
            let read = self.read_inbound(request.message.as_ref()).await?;
            if let Some((text, _, _, via)) = &read {
                input.insert("inboundText".to_owned(), json!(text));
                if let Some(via) = via {
                    input.insert("channel".to_owned(), json!(via));
                }
            }
            fields.insert("input".to_owned(), Value::Object(input));
            // The message's trust, as its row records it (D157): a sender
            // entered by hand, and a message the dispatcher cannot read or
            // that the request carries as text, is entered, whose run asks
            // before anything but a read (D183).
            let recorded = read.as_ref().and_then(|(_, _, trust, _)| trust.clone());
            fields.insert(
                "trust".to_owned(),
                json!(trust_of(recorded.as_deref()).as_str()),
            );
        }
        let run = self
            .create(&self.inner.parts.runs, Value::Object(fields))
            .await?;
        // The run on the timeline of the row that started it (D154): a
        // reference from the run, which the row lists among its backlinks.
        if let (Some(table), Some(key)) = (opt(&run, "triggerTable"), opt(&run, "triggerKey")) {
            self.refer_run(&string(&run, "id"), &RowRef::new(table, key))
                .await;
        }
        Ok(Some(run))
    }

    /// Whether a principal's run past every agent's cap waits for its
    /// approval: it asks, once, and waits until the approval is given, which
    /// it then spends.
    async fn waits_past_budget(&self, run: &Values, definition: &Values) -> Result<bool> {
        let approvals = &self.inner.parts.approvals;
        let run_id = string(run, "id");
        let pending = self
            .find_one(
                approvals,
                json!({
                    "run": { "eq": run_id },
                    "operation": { "eq": "agents.overBudget" },
                    "state": { "in": ["pending", "approved"] },
                }),
            )
            .await?;
        if let Some(approved) = pending
            .as_ref()
            .filter(|p| string(p, "state") == "approved")
        {
            self.update(
                approvals,
                &string(approved, "id"),
                json!({ "state": "used", "usedAt": at_text(self.now()) }),
            )
            .await?;
            return Ok(false);
        }
        if pending.is_none() {
            self.ask_approval(
                run,
                "agents.overBudget",
                OperationClass::MoneyMovement,
                &json!({ "agent": definition.get("name"), "run": run_id }),
                permissions::BUDGETS,
                &format!(
                    "Run {} past every agent's budget",
                    string(definition, "name")
                ),
            )
            .await?;
        }
        if string(run, "status") == "queued" {
            self.move_run(&run_id, "running", json!({})).await?;
        }
        self.move_run(&run_id, "waiting", json!({})).await?;
        Ok(true)
    }

    /// The run's token: a grant per target row, held by the run, ending at
    /// `ends_at`; answers the token and the grants' ids.
    async fn mint(
        &self,
        run_id: &str,
        role: &str,
        targets: &[RowRef],
        ends_at: SystemTime,
    ) -> Result<(String, Vec<String>)> {
        Ok(in_task_tenant!(self.store(), |db, _tenant| {
            let system = self.sys(db)?;
            let mut token = String::new();
            let mut grants: Vec<String> = Vec::new();
            for target in targets {
                let issued = system
                    .issue_grant(&IssueGrant {
                        holder: run_id.to_owned(),
                        holder_kind: PrincipalKind::Agent,
                        role: role.to_owned(),
                        target_type: target.table.clone(),
                        target_id: target.key.clone(),
                        starts_at: None,
                        ends_at: Some(ends_at),
                        ends_when: None,
                    })
                    .await?;
                grants.push(string(&issued.grant, "id"));
                if token.is_empty() {
                    token = issued.token;
                }
            }
            (token, grants)
        }))
    }

    async fn start(&self, request: AgentRunRequest) -> Result<()> {
        let Some((existing, definition)) = self.definition_for(&request).await? else {
            return Ok(());
        };
        let Some(definition) = definition else {
            return self
                .refuse_run(&request, None, "refused", "no such agent")
                .await;
        };
        let mode_opt = opt(&definition, "executionMode");
        let max_life_opt = definition
            .get("maxLifetimeSeconds")
            .filter(|v| !v.is_null())
            .map(|v| as_number(Some(v)));
        let idle_opt = definition
            .get("idleShutdownSeconds")
            .filter(|v| !v.is_null())
            .map(|v| as_number(Some(v)));
        if let Err(reason) =
            super::remote::validate_execution_config(mode_opt.as_deref(), max_life_opt, idle_opt)
        {
            return self
                .refuse_run(&request, Some(&definition), "refused", &reason)
                .await;
        }
        let agent_id = string(&definition, "id");
        let stand = self.standing(&agent_id).await?;
        let fail = async |outcome: &str, detail: &str| -> Result<()> {
            match &existing {
                Some(run) => self.finish(&string(run, "id"), outcome, Some(detail)).await,
                None => {
                    self.refuse_run(&request, Some(&definition), outcome, detail)
                        .await
                }
            }
        };
        if let Some(reason) = &stand.paused {
            return fail("paused", &format!("the agent is paused ({reason})")).await;
        }
        if stand.agent_capped {
            self.set_paused(Some(&agent_id), true, Some("budget"), Some("budget"))
                .await?;
            return fail("budget", "the agent reached its budget's cap").await;
        }
        let trigger = existing
            .as_ref()
            .and_then(|run| opt(run, "trigger"))
            .or_else(|| request.trigger.clone())
            .unwrap_or_else(|| "principal".to_owned());
        if stand.total_capped && trigger != "principal" {
            return fail(
                "budget",
                "every agent's budget reached its cap, and scheduled runs stop",
            )
            .await;
        }
        let run = match existing.clone() {
            Some(run) => run,
            None => match self.new_run(&request, &definition).await? {
                Some(run) => run,
                None => return Ok(()),
            },
        };
        // Every agent over its cap: a principal's run asks before it starts.
        if stand.total_capped && self.waits_past_budget(&run, &definition).await? {
            return Ok(());
        }
        self.launch(&run, &definition, &request).await
    }

    /// Starts a run's instance: the run moves to running, holds its lease,
    /// is given its token and its task, and its sandbox instance starts, or
    /// Retries records the failure.
    async fn launch(
        &self,
        run: &Values,
        definition: &Values,
        request: &AgentRunRequest,
    ) -> Result<()> {
        let runs = self.inner.parts.runs.clone();
        let run_id = string(run, "id");
        if matches!(string(run, "status").as_str(), "waiting" | "queued") {
            self.move_run(&run_id, "running", json!({})).await?;
        }
        self.lease_call(&run_id, "acquire").await;
        let limits = definition
            .get("limits")
            .and_then(Value::as_object)
            .cloned()
            .unwrap_or_default();
        let max_seconds = limits
            .get("maxSeconds")
            .map_or(3600, |v| as_number(Some(v)).max(0) as u64);
        let ends_at = self.now() + Duration::from_secs(max_seconds);
        let targets = targets_of(run);
        if targets.is_empty() {
            return self
                .finish(
                    &run_id,
                    "refused",
                    Some("the run has no target rows, so its token would reach nothing"),
                )
                .await;
        }
        let (token, grants) = self
            .mint(&run_id, &string(definition, "role"), &targets, ends_at)
            .await?;
        // The task is the transcript's first entry before the instance can
        // ask for its first turn.
        self.ensure_task_entry(run, definition).await?;
        let attempts = number(run, "attempts") + 1;
        if opt(definition, "executionMode").as_deref()
            == Some(super::remote::EXECUTION_MODE_REMOTE_BODY)
        {
            return self
                .dispatch_remote_body(run, definition, request, &grants, &token, attempts)
                .await;
        }
        match self
            .start_instance(run, definition, &limits, max_seconds, &token)
            .await
        {
            Ok((slot, instance)) => {
                self.update(
                    &runs,
                    &run_id,
                    json!({
                        "grants": grants,
                        "instance": instance.id,
                        "sandboxSlot": slot,
                        "startedAt": at_text(instance.started_at),
                        "attempts": attempts,
                    }),
                )
                .await?;
            }
            Err(detail) => {
                tracing::warn!(run = %run_id, detail = %detail, "a sandbox instance did not start");
                self.revoke_grants(&grants).await?;
                self.update(
                    &runs,
                    &run_id,
                    json!({ "grants": grants, "attempts": attempts }),
                )
                .await?;
                return self.retry(&run_id, request, &detail).await;
            }
        }
        let watch = AgentRunRequest {
            step: Some("watch".to_owned()),
            run: Some(run_id),
            ..AgentRunRequest::default()
        };
        self.enqueue(&watch, Duration::from_secs(self.inner.watch_seconds))
            .await
    }

    async fn ensure_task_entry(&self, run: &Values, definition: &Values) -> Result<()> {
        let has_transcript = run
            .get("transcript")
            .and_then(Value::as_array)
            .is_some_and(|t| !t.is_empty());
        if !has_transcript {
            let mut entry = json!({ "kind": "task", "role": "user", "content": Self::task_of(run, definition) });
            if string(run, "trigger") == "inbound" {
                entry["untrusted"] = json!(true);
            }
            self.append(&string(run, "id"), vec![entry]).await?;
        }
        Ok(())
    }

    async fn dispatch_remote_body(
        &self,
        run: &Values,
        definition: &Values,
        request: &AgentRunRequest,
        grants: &[String],
        token: &str,
        attempts: i64,
    ) -> Result<()> {
        let runs = self.inner.parts.runs.clone();
        let run_id = string(run, "id");
        match self.launch_remote_body(run, definition, token).await {
            Ok((slot, launched)) => {
                // Zero backchannel: persist only non-secret attemptId and never enqueue watch.
                self.update(
                    &runs,
                    &run_id,
                    json!({
                        "grants": grants,
                        "instance": launched.attempt_id,
                        "sandboxSlot": slot,
                        "startedAt": at_text(self.now()),
                        "attempts": attempts,
                    }),
                )
                .await?;
                Ok(())
            }
            Err(detail) => {
                tracing::warn!(run = %run_id, detail = %detail, "a remote agent body did not launch");
                self.revoke_grants(grants).await?;
                self.update(
                    &runs,
                    &run_id,
                    json!({ "grants": grants, "attempts": attempts }),
                )
                .await?;
                self.retry(&run_id, request, &detail).await
            }
        }
    }

    async fn launch_remote_body(
        &self,
        run: &Values,
        definition: &Values,
        token: &str,
    ) -> std::result::Result<(String, crate::providers::RemoteAgentLaunchResult), String> {
        let slot = opt(definition, "sandboxSlot")
            .or_else(|| {
                self.inner
                    .providers
                    .configured(Some(crate::providers::RuntimeInterface::RemoteLauncher))
                    .into_iter()
                    .next()
                    .map(|c| c.slot)
            })
            .ok_or_else(|| "no remote-launcher slot is configured (#930)".to_owned())?;
        let launcher = self
            .inner
            .providers
            .remote_launcher(&slot)
            .map_err(|e| e.to_string())?;
        let run_id = string(run, "id");
        let max_life = definition
            .get("maxLifetimeSeconds")
            .and_then(|v| (!v.is_null()).then(|| as_number(Some(v))))
            .filter(|&n| n > 0)
            .ok_or_else(|| "remote-body requires a positive maxLifetimeSeconds (#930)".to_owned())?
            as u64;
        let idle_sec = definition
            .get("idleShutdownSeconds")
            .and_then(|v| (!v.is_null()).then(|| as_number(Some(v))))
            .filter(|&n| n > 0)
            .map(|n| n as u64);
        let single_instance = definition
            .get("singleInstance")
            .and_then(Value::as_bool)
            .unwrap_or(true);
        let mut env = BTreeMap::new();
        env.insert("AGENT_RUN_ID".to_owned(), run_id.clone());
        env.insert("AGENT_ENDPOINT".to_owned(), self.inner.endpoint.clone());
        env.insert("AGENT_NAME".to_owned(), string(definition, "name"));
        env.insert(
            "AGENT_PLANE".to_owned(),
            self.inner.plane.as_str().to_owned(),
        );
        env.insert(
            "AGENT_EXECUTION_MODE".to_owned(),
            super::remote::EXECUTION_MODE_REMOTE_BODY.to_owned(),
        );
        if let Some(idle) = idle_sec {
            env.insert("AGENT_IDLE_SHUTDOWN_SECONDS".to_owned(), idle.to_string());
        }
        let mut secrets = BTreeMap::new();
        secrets.insert("AGENT_RUN_TOKEN".to_owned(), SecretValue::new(token));
        let spec = crate::providers::RemoteAgentLaunchSpec {
            protocol_version: crate::providers::REMOTE_AGENT_PROTOCOL_VERSION,
            agent_id: string(definition, "id"),
            run_id,
            image: opt(definition, "image"),
            command: definition
                .get("command")
                .and_then(Value::as_array)
                .map(|items| {
                    items
                        .iter()
                        .map(|c| match c {
                            Value::String(s) => s.clone(),
                            other => other.to_string(),
                        })
                        .collect()
                })
                .unwrap_or_default(),
            env,
            secrets,
            idle_shutdown_seconds: idle_sec,
            max_lifetime_seconds: max_life,
            single_instance,
            ..crate::providers::RemoteAgentLaunchSpec::default()
        };
        let launched = launcher.launch(&spec).await.map_err(|e| e.to_string())?;
        Ok((slot, launched))
    }

    async fn start_instance(
        &self,
        run: &Values,
        definition: &Values,
        limits: &Values,
        max_seconds: u64,
        token: &str,
    ) -> std::result::Result<(String, crate::providers::SandboxInstance), String> {
        let (slot, provider) = self.sandbox_of(definition).map_err(|e| e.message)?;
        let extra = self
            .inner
            .sandbox_spec
            .as_ref()
            .map(|of| of(run, definition))
            .unwrap_or_default();
        let credentials: Vec<Value> = definition
            .get("credentials")
            .and_then(Value::as_array)
            .map(|items| {
                items
                    .iter()
                    .map(|c| match c {
                        Value::String(reference) => json!({ "ref": reference }),
                        other => other.clone(),
                    })
                    .collect()
            })
            .unwrap_or_default();
        let mut env = extra.env;
        let mut secrets = extra.secrets;
        if self.inner.plane == AgentPlane::Platform {
            strip_builder_prod_secrets(&mut env, &self.inner.blocked_platform_secret_keys);
            strip_builder_prod_secrets(&mut secrets, &self.inner.blocked_platform_secret_keys);
        }
        let run_id = string(run, "id");
        env.insert("AGENT_RUN_ID".to_owned(), run_id.clone());
        env.insert("AGENT_ENDPOINT".to_owned(), self.inner.endpoint.clone());
        env.insert("AGENT_NAME".to_owned(), string(definition, "name"));
        env.insert(
            "AGENT_PLANE".to_owned(),
            self.inner.plane.as_str().to_owned(),
        );
        env.insert(
            "AGENT_DEFINITION_VERSION".to_owned(),
            number(definition, "_version").to_string(),
        );
        env.insert(
            "AGENT_CREDENTIALS".to_owned(),
            serde_json::to_string(&credentials).unwrap_or_else(|_| "[]".to_owned()),
        );
        let max_turns = limits
            .get("maxTurns")
            .map(|v| as_number(Some(v)))
            .filter(|&n| n > 0)
            .unwrap_or(40);
        env.insert("AGENT_MAX_TURNS".to_owned(), max_turns.to_string());
        let profile = limits
            .get("capabilityProfile")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or("app-only")
            .to_owned();
        env.insert("AGENT_CAPABILITY_PROFILE".to_owned(), profile.clone());
        let enable_internet = limits
            .get("enableInternet")
            .and_then(Value::as_bool)
            .unwrap_or_else(|| default_internet_for_profile(&profile));
        self.check_sandbox_ifc_boundary(run, definition, enable_internet)?;
        env.insert(
            "AGENT_ENABLE_INTERNET".to_owned(),
            if enable_internet { "1" } else { "0" }.to_owned(),
        );
        let size = limits
            .get("sandboxSize")
            .or_else(|| limits.get("size"))
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned);
        if let Some(sz) = &size {
            env.insert("AGENT_SANDBOX_SIZE".to_owned(), sz.clone());
        }
        if let Some(tools) = definition.get("tools").and_then(Value::as_array) {
            if let Ok(encoded) = serde_json::to_string(tools) {
                env.insert("AGENT_TOOLS".to_owned(), encoded);
            }
        }
        if self.inner.suspend_on_approval {
            env.insert("AGENT_SUSPEND_ON_APPROVAL".to_owned(), "1".to_owned());
        }
        secrets.insert("AGENT_RUN_TOKEN".to_owned(), SecretValue::new(token));
        // Hard security wall: never pass raw 1Password/vault tokens into a bash-enabled container.
        if profile_allows_bash(&profile) {
            for key in [
                "OP_SERVICE_ACCOUNT_TOKEN",
                "ONEPASSWORD_TOKEN",
                "VAULT_TOKEN",
            ]
            .into_iter()
            .chain(self.inner.raw_secret_env_keys.iter().map(String::as_str))
            {
                if key.is_empty() {
                    continue;
                }
                if env.contains_key(key) || secrets.contains_key(key) {
                    return Err(format!(
                        "raw credential key {key:?} cannot be passed into bash-enabled profile {profile:?}"
                    ));
                }
            }
        }
        let seconds = |member: &str| limits.get(member).map(|v| as_number(Some(v)).max(0) as u64);
        let preset = size.as_deref().and_then(sandbox_size_preset);
        let spec = SandboxSpec {
            run_id,
            image: opt(definition, "image"),
            command: definition
                .get("command")
                .and_then(Value::as_array)
                .map(|items| {
                    items
                        .iter()
                        .map(|c| match c {
                            Value::String(s) => s.clone(),
                            other => other.to_string(),
                        })
                        .collect()
                })
                .unwrap_or_default(),
            env,
            secrets,
            limits: SandboxLimits {
                wall_seconds: Some(
                    seconds("wallSeconds")
                        .or_else(|| preset.as_ref().and_then(|p| p.wall_seconds))
                        .unwrap_or(max_seconds),
                ),
                cpu_seconds: seconds("cpuSeconds")
                    .or_else(|| preset.as_ref().and_then(|p| p.cpu_seconds)),
                memory_mb: seconds("memoryMb")
                    .or_else(|| preset.as_ref().and_then(|p| p.memory_mb)),
            },
            capability_profile: Some(profile),
            enable_internet: Some(enable_internet),
            size,
        };
        let instance = provider.start(&spec).await.map_err(|err| err.to_string())?;
        Ok((slot, instance))
    }

    async fn refer_run(&self, run: &str, to: &RowRef) {
        if self.inner.definition.references.is_none() {
            return;
        }
        let added: std::result::Result<(), BoxError> = async {
            let mut client = self.store().client().await?;
            let tx = client.transaction().await?;
            self.sys_tx(tx.db(), None)?
                .references()?
                .add(
                    &RowRef::new(self.inner.parts.runs.clone(), run),
                    to,
                    "agentRun",
                )
                .await?;
            tx.commit().await?;
            Ok(())
        }
        .await;
        // A runs table without @references keeps no timeline entry.
        if let Err(err) = added {
            tracing::debug!(run = %run, detail = %err, "a run's timeline entry was not added");
        }
    }

    /// A failed start: Retries records it and its backoff says when the
    /// next starts; exhausted, the run fails.
    async fn retry(&self, run_id: &str, request: &AgentRunRequest, detail: &str) -> Result<()> {
        let runs = self.inner.parts.runs.clone();
        if !self.owns(&runs, "retriesTotal") {
            return self.finish(run_id, "failed", Some(detail)).await;
        }
        let message: String = detail.chars().take(500).collect();
        let attempt = match self
            .operation(
                &runs,
                "retries",
                "recordAttempt",
                run_id,
                json!({ "failure": "sandbox", "detail": { "message": message } }),
                WriteOptions::default(),
            )
            .await
        {
            Ok(attempt) => attempt,
            Err(err) => {
                return self
                    .finish(run_id, "failed", Some(&format!("{detail}; {err}")))
                    .await
            }
        };
        if attempt
            .get("exhausted")
            .and_then(Value::as_bool)
            .unwrap_or(false)
        {
            return self.finish(run_id, "failed", Some(detail)).await;
        }
        self.move_run(run_id, "queued", json!({})).await?;
        self.lease_call(run_id, "release").await;
        let now = millis(self.now());
        let at = millis_of(attempt.get("retryAt")).unwrap_or(now);
        let delay = Duration::from_millis(u64::try_from((at - now).max(0)).unwrap_or(0));
        let delay = Duration::from_secs(delay.as_secs() + u64::from(delay.subsec_nanos() > 0));
        let mut again = request.clone();
        again.step = Some("start".to_owned());
        again.run = Some(run_id.to_owned());
        self.enqueue(&again, delay).await
    }

    async fn watch(&self, run_id: &str) -> Result<()> {
        let Some(run) = self.run_row(run_id).await? else {
            return Ok(());
        };
        let (Some(instance), Some(slot)) = (opt(&run, "instance"), opt(&run, "sandboxSlot")) else {
            return Ok(());
        };
        if !live(&string(&run, "status"))
            || opt(&run, "executionMode").as_deref()
                == Some(super::remote::EXECUTION_MODE_REMOTE_BODY)
        {
            return Ok(());
        }
        let provider = self.inner.providers.sandbox(&slot)?;
        let status = provider.status(&instance).await?;
        match status.state {
            SandboxState::Running | SandboxState::Starting => {
                self.lease_call(run_id, "heartbeat").await;
                let watch = AgentRunRequest {
                    step: Some("watch".to_owned()),
                    run: Some(run_id.to_owned()),
                    ..AgentRunRequest::default()
                };
                self.enqueue(&watch, Duration::from_secs(self.inner.watch_seconds))
                    .await
            }
            SandboxState::Succeeded => {
                // If the container exited cleanly after durably suspending for an approval
                // or ephemeral action, stay in waiting until decide() / action submit resumes it.
                if string(&run, "status") == "waiting"
                    && Self::checkpoint_of(&run).is_some_and(|cp| cp.suspended)
                {
                    return Ok(());
                }
                let reported = opt(&run, "outcome").unwrap_or_else(|| "done".to_owned());
                self.finish(run_id, &reported, None).await
            }
            SandboxState::Cancelled => {
                self.finish(run_id, "cancelled", Some("the instance was cancelled"))
                    .await
            }
            SandboxState::Failed => {
                let detail = status.detail.unwrap_or_else(|| {
                    format!(
                        "the instance exited {}",
                        status.exit_code.map(|c| c.to_string()).unwrap_or_default()
                    )
                    .trim()
                    .to_owned()
                });
                self.finish(run_id, "failed", Some(&detail)).await
            }
        }
    }

    pub(super) fn thread(&self) -> Arc<dyn AskThread> {
        self.inner.thread.clone().unwrap_or_else(|| {
            Arc::new(CommentsThread {
                dispatcher: self.inner.dispatcher.clone(),
            })
        })
    }

    async fn follow_up(&self, request: &AgentRunRequest) -> Result<()> {
        let (Some(ask), Some(run_id)) = (&request.ask, &request.run) else {
            return Ok(());
        };
        let Some(run) = self.run_row(run_id).await? else {
            return Ok(());
        };
        let row = RowRef::new(ask.table.clone(), ask.key.clone());
        let answered = {
            let mut client = self.store().client().await?;
            let tx = client.transaction().await?;
            let answered = {
                let repositories = self.sys_tx(tx.db(), None)?;
                self.thread()
                    .answered(&repositories, &row, &ask.message, &string(&run, "id"))
                    .await?
            };
            tx.commit().await?;
            answered
        };
        if answered {
            return Ok(());
        }
        if let Some(follow_up) = &self.inner.follow_up {
            let mut client = self.store().client().await?;
            let tx = client.transaction().await?;
            {
                let repositories = self.sys_tx(tx.db(), None)?;
                follow_up
                    .follow_up(&repositories, &run, &row, &ask.question)
                    .await?;
            }
            tx.commit().await?;
        }
        self.append(
            &string(&run, "id"),
            vec![json!({ "kind": "note", "content": format!("nobody answered by the deadline: {}", ask.question) })],
        )
        .await
    }

    /// Handles one message of the request queue: the dispatcher's worker
    /// handler. A `@runRequests` queue's message (D157) is handed as
    /// [`AgentRunRequest::from`] it.
    pub async fn handle(&self, message: AgentRunRequest) -> Result<()> {
        match message.step.as_deref().unwrap_or("start") {
            "watch" => self.watch(message.run.as_deref().unwrap_or_default()).await,
            "followUp" => self.follow_up(&message).await,
            _ => self.start(message).await,
        }
    }

    /// The request queue over the tables' pool, as a worker claims it. A
    /// worker's prune of it is [`Agents::prune`]'s too.
    pub fn worker_queue(&self) -> PartQueue<AgentRunRequest> {
        self.inner.queue.clone()
    }

    /// Puts a run request on the dispatcher's queue in the caller's
    /// transaction, due after `delay`; a principal of kind agent may not
    /// request a run, and an inbound message's request names its party and
    /// its grant.
    pub fn request<'a, 'c: 'a>(
        &'a self,
        client: impl super::super::store::IntoDb<'c>,
        input: AgentRunRequest,
        delay: Duration,
    ) -> super::super::store::DbFuture<'a, Result<()>> {
        let client = client.into_db();
        Box::pin(async move {
            let input = self.requested(input)?;
            client.enqueue(&self.inner.requests, &input, delay).await?;
            Ok(())
        })
    }

    /// [`Agents::request`] in the caller's own transaction on a SQLite
    /// file (#618): `connection` is its rusqlite transaction, which the
    /// request commits with.
    #[cfg(feature = "sqlite")]
    pub fn request_sqlite(
        &self,
        connection: &super::super::sqlite::rusqlite::Connection,
        input: AgentRunRequest,
        delay: Duration,
    ) -> Result<()> {
        let input = self.requested(input)?;
        crate::queue::sqlite::enqueue_sqlite_in(connection, &self.inner.requests, &input, delay)?;
        Ok(())
    }

    /// A run request as the queue takes it: one an agent run made, and an
    /// inbound message's that names no party and grant, are refused.
    fn requested(&self, input: AgentRunRequest) -> Result<AgentRunRequest> {
        if input
            .requested_by
            .as_ref()
            .is_some_and(|r| r.kind == "agent")
        {
            return Err(AgentsError::new(
                403,
                "agents_cannot_request",
                "an agent run may not start a run: only the dispatcher starts one (D158)",
            ));
        }
        if input.trigger.as_deref() == Some("inbound")
            && (input.party.is_none() || input.grant.is_none())
        {
            return Err(AgentsError::new(
                400,
                "invalid_request",
                "an inbound message's request names its party and its grant",
            ));
        }
        let mut input = input;
        input.step = Some("start".to_owned());
        Ok(input)
    }

    // ---- the run's principal ----

    /// What the principal of `kind` whose id is `subject` may do, read in
    /// the task's tenant (#923).
    async fn permissions_of(
        &self,
        kind: &str,
        subject: &str,
        table: Option<&str>,
        grant: Option<&str>,
    ) -> Result<Vec<String>> {
        Ok(in_task_tenant!(self.store(), |db, tenant| {
            let system = self.sys(db)?.system_in(tenant);
            self.permissions_as(&system, kind, subject, table, grant)
                .await?
        }))
    }

    async fn permissions_as<C: PgClient>(
        &self,
        system: &StoreRepositories<'_, C>,
        kind: &str,
        subject: &str,
        table: Option<&str>,
        grant: Option<&str>,
    ) -> Result<Vec<String>> {
        let definition = self.inner.definition;
        let Some(roles) = definition.access_table(ACCESS_ROLES) else {
            return Ok(Vec::new());
        };
        let mut out: Vec<String> = Vec::new();
        let mut add = |role: Option<Values>| {
            for p in role
                .and_then(|r| r.get("permissions").cloned())
                .and_then(|p| p.as_array().cloned())
                .unwrap_or_default()
                .iter()
                .filter_map(Value::as_str)
            {
                if !out.iter().any(|q| q == p) {
                    out.push(p.to_owned());
                }
            }
        };
        if kind == "user" {
            let Ok(grants) = definition.table("UserRoleGrant") else {
                return Ok(Vec::new());
            };
            let rows = system
                .table(&grants.name)?
                .find_many(
                    Some(&obj(json!({ "userId": { "eq": subject } }))),
                    &many(1000),
                )
                .await?
                .rows;
            for grant in rows {
                let role = system
                    .table(&roles.name)?
                    .find_one(
                        Some(&obj(json!({ "id": { "eq": grant.get("roleId").cloned().unwrap_or(Value::Null) } }))),
                        &FindOptions::default(),
                    )
                    .await?;
                add(role);
            }
        } else if let Some(table) = table {
            // A party is what D157's party principal says it is: its active
            // grants' roles, or the one grant the run is under.
            return Ok(party_principal_as(
                system,
                &PartyRef::new(table, subject),
                grant,
                self.now(),
            )
            .await?
            .permissions);
        } else {
            for grant in system
                .active_grants(&ActiveGrantsFilter {
                    holder: Some(subject.to_owned()),
                    now: Some(self.now()),
                    ..ActiveGrantsFilter::default()
                })
                .await?
            {
                add(role_named(system, &string(&grant, "role")).await?);
            }
        }
        Ok(out)
    }

    /// The active grants of `holder`, read in the task's tenant (#923).
    async fn grants_of(&self, holder: &str) -> Result<Vec<Values>> {
        let filter = ActiveGrantsFilter {
            holder: Some(holder.to_owned()),
            now: Some(self.now()),
            ..ActiveGrantsFilter::default()
        };
        Ok(in_task_tenant!(self.store(), |db, tenant| {
            self.sys(db)?
                .system_in(tenant)
                .active_grants(&filter)
                .await?
        }))
    }

    async fn role_reaches(&self, name: &str) -> Result<BTreeMap<String, Vec<String>>> {
        let role = in_task_tenant!(self.store(), |db, tenant| {
            role_named(&self.sys(db)?.system_in(tenant), name).await?
        });
        let entries: Vec<String> = role
            .and_then(|r| r.get("reaches").cloned())
            .and_then(|r| r.as_array().cloned())
            .unwrap_or_default()
            .iter()
            .filter_map(Value::as_str)
            .map(str::to_owned)
            .collect();
        Ok(reaches_of(entries.iter().map(String::as_str)))
    }

    /// Whether a run for a principal reads as a guest (#1360): what the
    /// person is now, asked at each request, and not what the agent is.
    async fn for_a_guest(&self, kind: &str, subject: &str) -> Result<bool> {
        if matches!(kind, "party" | "agent") {
            return Ok(false);
        }
        Ok(in_task_tenant!(self.store(), |db, tenant| {
            let system = self.sys(db)?.system_in(tenant);
            standing_of(&system, subject).await?.guest
        }))
    }

    /// The principal a run's token resolves to (D158, D183), or none for a
    /// token that is no running run's: kind agent, acting for whom the run
    /// acts for, its permissions the role's narrowed to that principal's,
    /// its grants the run's, each reaching through only the paths the
    /// party's grant of the same target reaches too when it acts for a
    /// party, and its claims the run, the agent, the definition's version
    /// and the run's trust.
    ///
    /// Where the runs are a tenant's (#923), a token is a run's in the
    /// task's tenant alone, which the tenant layer sets, and no run's with
    /// no tenant.
    pub async fn principal_of(&self, token: &str) -> Result<Option<Principal>> {
        if !token.starts_with(GRANT_TOKEN_PREFIX) {
            return Ok(None);
        }
        let mut authenticator = StoreGrants::new(self.inner.tables.clone())?.admitting_runs();
        if let Some(now) = self.inner.now.clone() {
            authenticator = authenticator.with_clock(now);
        }
        let (parts, ()) = http::Request::builder()
            .header(http::header::AUTHORIZATION, format!("Bearer {token}"))
            .body(())
            .map_err(AgentsError::failed)?
            .into_parts();
        // An unknown, revoked or ended grant: no running run holds it.
        let Ok(Some(base)) = authenticator.authenticate(&parts).await else {
            return Ok(None);
        };
        if base.kind != PrincipalKind::Agent {
            return Ok(None);
        }
        let Some(run) = self.run_row(&base.subject).await? else {
            return Ok(None);
        };
        if !live(&string(&run, "status")) {
            return Ok(None);
        }
        let acting_for = match (opt(&run, "actingForKind"), opt(&run, "actingFor")) {
            (Some(kind), Some(subject)) => Some((kind, subject)),
            _ => None,
        };
        let input = run
            .get("input")
            .and_then(Value::as_object)
            .cloned()
            .unwrap_or_default();
        let run_grant = input
            .get("grant")
            .and_then(Value::as_str)
            .map(str::to_owned);
        // A run acting for a party reaches through no path the party's
        // grant does not (D183): the grant it runs under, or each active
        // grant of the party, read on every call, so a grant that ended
        // narrows it to nothing.
        let mut party_grants: Option<Vec<PartyReach>> = None;
        if let Some((kind, subject)) = &acting_for {
            if kind == "party" {
                let grants = self.grants_of(subject).await?;
                let mut held = Vec::new();
                for grant in grants {
                    if run_grant.as_deref().is_some_and(|g| {
                        !super::super::parties::same_uuid(&string(&grant, "id"), g)
                    }) {
                        continue;
                    }
                    held.push((
                        string(&grant, "targetType"),
                        string(&grant, "targetId"),
                        self.role_reaches(&string(&grant, "role")).await?,
                    ));
                }
                party_grants = Some(held);
            }
        }
        let own_grants = self.grants_of(&base.subject).await?;
        let mut reaches = Vec::new();
        for grant in own_grants {
            let target_type = string(&grant, "targetType");
            let target_id = string(&grant, "targetId");
            let own = self.role_reaches(&string(&grant, "role")).await?;
            let narrowed = match &party_grants {
                Some(party) => {
                    let of_target: Vec<BTreeMap<String, Vec<String>>> = party
                        .iter()
                        .filter(|(ty, id, _)| {
                            *ty == target_type && super::super::parties::same_uuid(id, &target_id)
                        })
                        .map(|(_, _, r)| r.clone())
                        .collect();
                    narrow_reaches(&own, &of_target)
                }
                None => own,
            };
            reaches.push(GrantReach {
                id: string(&grant, "id"),
                target_type,
                target_id,
                reaches: narrowed,
            });
        }
        let raw_permissions = match &acting_for {
            Some((kind, subject)) => {
                let actor = self
                    .permissions_of(
                        kind,
                        subject,
                        opt(&run, "actingForTable").as_deref(),
                        run_grant.as_deref(),
                    )
                    .await?;
                narrow_permissions(&base.permissions, &actor)
            }
            None => base.permissions.clone(),
        };
        let permissions = if self.inner.plane == AgentPlane::Product {
            strip_platform_permissions(&raw_permissions)
        } else {
            raw_permissions
        };
        let mut principal = Principal::new(base.subject.clone(), permissions)
            .of_kind(PrincipalKind::Agent)
            .with_grants(reaches);
        if let Some((kind, subject)) = acting_for {
            principal.guest = self.for_a_guest(&kind, &subject).await?;
            principal = principal.acting_for(ActingFor {
                kind: Some(match kind.as_str() {
                    "party" => PrincipalKind::Party,
                    "agent" => PrincipalKind::Agent,
                    _ => PrincipalKind::User,
                }),
                subject,
            });
        }
        if let Some(credential) = base.credential {
            principal = principal.with_credential(credential);
        }
        principal
            .claims
            .insert("run".to_owned(), json!(string(&run, "id")));
        principal
            .claims
            .insert("agent".to_owned(), json!(string(&run, "agent")));
        principal.claims.insert(
            "definitionVersion".to_owned(),
            json!(number(&run, "definitionVersion")),
        );
        principal
            .claims
            .insert("plane".to_owned(), json!(self.inner.plane.as_str()));
        if let Some(trust) = self.run_trust_of(&run).await? {
            principal
                .claims
                .insert("trust".to_owned(), json!(trust.as_str()));
        }
        Ok(Some(principal))
    }

    async fn channel_trust_level(&self, channel: &str) -> Result<Option<String>> {
        let Some(table) = &self.inner.channel_trust else {
            return Ok(Some("low".to_owned()));
        };
        let row = self
            .find_one(table, json!({ "channelKind": { "eq": channel } }))
            .await?;
        Ok(Some(
            row.as_ref()
                .and_then(|r| opt(r, "level"))
                .unwrap_or_else(|| "low".to_owned()),
        ))
    }

    async fn run_trust_of(&self, run: &Values) -> Result<Option<RunTrust>> {
        let Some(raw) = opt(run, "trust") else {
            return Ok(None);
        };
        let recorded = trust_of(Some(&raw));
        let channel = run
            .get("input")
            .and_then(Value::as_object)
            .and_then(|input| input.get("channel"))
            .and_then(Value::as_str)
            .filter(|c| !c.is_empty());
        let Some(channel) = channel else {
            return Ok(Some(recorded));
        };
        let level = self.channel_trust_level(channel).await?;
        Ok(Some(narrow_trust(recorded, level.as_deref())))
    }

    /// The authenticator of a run's token (D158): a request whose bearer is
    /// a running run's token is its principal; any other grant's token is
    /// the grant authenticator's; every other caller is `inner`'s.
    ///
    /// When `inner`'s `permits` is the project's own rule
    /// (`Authenticator::has_own_matcher`), the dispatcher's administration
    /// is held to it too, as the routes `inner` admits to are (#587), as a
    /// generated runner's behaviors are (`matched_by`) and as TypeScript's
    /// entrypoint hands its dispatcher `matcherOptionsOf`: a generated
    /// server's `Wired::wrap_authenticator` wraps the implementation's
    /// authenticator here. The first such `inner` is kept, and a matcher
    /// given to [`Agents::with_permission_matcher`] wins over it.
    pub fn authenticator(&self, inner: Option<Arc<dyn Authenticator>>) -> Result<RunAuthenticator> {
        if let Some(own) = inner.as_ref().filter(|inner| inner.has_own_matcher()) {
            let _ = self.inner.authenticator_matcher.set(Arc::clone(own));
        }
        let mut grants = StoreGrants::new(self.inner.tables.clone())?;
        if let Some(now) = self.inner.now.clone() {
            grants = grants.with_clock(now);
        }
        Ok(RunAuthenticator {
            agents: self.clone(),
            grants,
            inner,
        })
    }

    pub(super) async fn run_of(&self, principal: &Principal) -> Result<Values> {
        let id = principal
            .claims
            .get("run")
            .and_then(Value::as_str)
            .unwrap_or(&principal.subject)
            .to_owned();
        self.run_row(&id)
            .await?
            .ok_or_else(|| AgentsError::new(401, "unauthorized", "no such run"))
    }

    // ---- autonomy ----

    async fn policy_mode(
        &self,
        agent: &str,
        operation: &str,
        class: OperationClass,
    ) -> Result<Option<PolicyRow>> {
        let policies = &self.inner.parts.policies;
        let mut rows = self
            .find_many(policies, json!({ "agent": { "eq": agent } }), &many(500))
            .await?;
        rows.extend(
            self.find_many(policies, json!({ "agent": { "isNull": true } }), &many(500))
                .await?,
        );
        let rows: Vec<PolicyRow> = rows
            .iter()
            .map(|row| PolicyRow {
                agent: opt(row, "agent"),
                operation: opt(row, "operation"),
                operation_class: opt(row, "operationClass"),
                mode: string(row, "mode"),
                permission: opt(row, "permission"),
            })
            .collect();
        Ok(best_policy(&rows, operation, class).cloned())
    }

    pub(super) async fn ask_approval(
        &self,
        run: &Values,
        operation: &str,
        class: OperationClass,
        params: &Value,
        permission: &str,
        summary: &str,
    ) -> Result<Values> {
        self.ask_approval_with_declassification(
            run, operation, class, params, permission, summary, None,
        )
        .await
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) async fn ask_approval_with_declassification(
        &self,
        run: &Values,
        operation: &str,
        class: OperationClass,
        params: &Value,
        permission: &str,
        summary: &str,
        declassification: Option<&crate::ifc::DeclassificationMetadata>,
    ) -> Result<Values> {
        let approvals = &self.inner.parts.approvals;
        let hash = params_hash(operation, params);
        let expires = self.now() + Duration::from_secs(self.inner.approval_ttl_seconds);
        let has_ifc_col = self.table_has_field(approvals, "ifcDeclassification");
        let mut row_doc = json!({
            "agent": run.get("agent").cloned().unwrap_or(Value::Null),
            "run": run.get("id").cloned().unwrap_or(Value::Null),
            "operation": operation,
            "operationClass": class.as_str(),
            "params": self.redact(params),
            "paramsHash": hash,
            "summary": self.redact_text(summary),
            "permission": permission,
            "state": "pending",
            "expiresAt": at_text(expires),
        });
        if has_ifc_col {
            if let Some(meta) = declassification {
                let encoded = serde_json::to_value(meta)
                    .map_err(|err| AgentsError::failed(err.to_string()))?;
                row_doc["ifcDeclassification"] = encoded;
            }
        }
        let suppress_broadcast = declassification.is_some_and(|d| d.eligible_approvers.is_empty());
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        let created = {
            let repositories = self.sys_tx(tx.db(), None)?;
            let created = repositories
                .table(approvals)?
                .create_one(&obj(row_doc))
                .await?;
            if !suppress_broadcast {
                let mut payload = json!({ "operation": operation, "summary": summary });
                if let Some(meta) = declassification {
                    payload["eligibleApprovers"] = json!(meta.eligible_approvers);
                }
                self.raise_in(
                    tx.db(),
                    approvals,
                    &string(&created, "id"),
                    "approval.requested",
                    payload,
                    Some("urgent"),
                )
                .await?;
            }
            let current = repositories
                .table(&self.inner.parts.runs)?
                .find_one(
                    Some(&obj(json!({ "id": { "eq": string(run, "id") } }))),
                    &FindOptions::default(),
                )
                .await?
                .unwrap_or_default();
            repositories
                .table(&self.inner.parts.runs)?
                .update_one(
                    &key(&string(run, "id")),
                    &obj(json!({ "approvals": number(&current, "approvals") + 1 })),
                    &WriteOptions::default(),
                )
                .await?;
            created
        };
        tx.commit().await?;
        Ok(created)
    }

    /// Holds a call of `operation` with `args` to the run's autonomy
    /// policy (D158, D183): the most specific policy row, else `mode`, else
    /// `class`'s default, but a money movement asks, and so does every
    /// operation but a read of a run whose sender was entered by hand. An
    /// ask runs once an approval of the same parameters was approved, and
    /// spends it; another call of the operation supersedes the run's open
    /// approvals of it.
    pub async fn gate(
        &self,
        principal: &Principal,
        operation: &str,
        args: &Value,
        class: Option<OperationClass>,
        mode: Option<Autonomy>,
    ) -> Result<GateOutcome> {
        let run = self.run_of(principal).await?;
        let run_id = string(&run, "id");
        let class = class.unwrap_or(OperationClass::InternalWrite);
        let policy = self
            .policy_mode(&string(&run, "agent"), operation, class)
            .await?;
        let trust: Option<RunTrust> = self.run_trust_of(&run).await?;
        let chosen = policy
            .as_ref()
            .and_then(|p| Autonomy::parse(&p.mode))
            .or(mode)
            .unwrap_or_else(|| default_autonomy(class));
        let mode = effective_autonomy(chosen, class, trust);
        if mode != Autonomy::Ask {
            return Ok(GateOutcome::Run {
                mode,
                approval: None,
            });
        }
        let approvals = &self.inner.parts.approvals;
        let hash = params_hash(operation, args);
        let open = self
            .find_many(
                approvals,
                json!({
                    "run": { "eq": run_id },
                    "operation": { "eq": operation },
                    "state": { "in": ["pending", "approved"] },
                }),
                &many(100),
            )
            .await?;
        let now = millis(self.now());
        let live: Vec<Values> = open
            .into_iter()
            .filter(|a| millis_of(a.get("expiresAt")).is_none_or(|at| at > now))
            .collect();
        // A changed parameter: every open approval of another hash no
        // longer holds.
        for other in live.iter().filter(|a| string(a, "paramsHash") != hash) {
            self.update(
                approvals,
                &string(other, "id"),
                json!({ "state": "superseded" }),
            )
            .await?;
        }
        let same = live.into_iter().find(|a| string(a, "paramsHash") == hash);
        if let Some(same) = same.as_ref().filter(|a| string(a, "state") == "approved") {
            self.update(
                approvals,
                &string(same, "id"),
                json!({ "state": "used", "usedAt": at_text(self.now()) }),
            )
            .await?;
            if string(&run, "status") == "waiting" {
                self.move_run(&run_id, "running", json!({})).await?;
            }
            return Ok(GateOutcome::Run {
                mode,
                approval: Some(string(same, "id")),
            });
        }
        let denied = self
            .find_many(
                approvals,
                json!({
                    "run": { "eq": run_id },
                    "operation": { "eq": operation },
                    "paramsHash": { "eq": hash },
                    "state": { "eq": "denied" },
                }),
                &many(1),
            )
            .await?;
        if let Some(denied) = denied.first() {
            return Ok(GateOutcome::Refused {
                status: 403,
                code: "approval_denied".to_owned(),
                detail: format!("{operation} was denied"),
                approval: Some(string(denied, "id")),
            });
        }
        let approval = match same {
            Some(same) => same,
            None => {
                let sender = if trust == Some(RunTrust::Entered) {
                    ", for a sender entered by hand and not verified"
                } else {
                    ""
                };
                let permission = policy
                    .as_ref()
                    .and_then(|p| p.permission.clone())
                    .unwrap_or_else(|| permissions::APPROVE.to_owned());
                self.ask_approval(
                    &run,
                    operation,
                    class,
                    args,
                    &permission,
                    &format!(
                        "{} asks to run {operation} with {}{sender}",
                        string(&run, "agentName"),
                        canonical_json(args)
                    ),
                )
                .await?
            }
        };
        if string(&run, "status") == "running" {
            self.move_run(&run_id, "waiting", json!({})).await?;
        }
        Ok(GateOutcome::Refused {
            status: 428,
            code: "approval_required".to_owned(),
            detail: format!(
                "{operation} runs once someone holding {} approves it: approval {}",
                string(&approval, "permission"),
                string(&approval, "id")
            ),
            approval: Some(string(&approval, "id")),
        })
    }

    async fn decide_with<C: PgClient>(
        &self,
        client: Option<Db<'_, C>>,
        principal: &Principal,
        id: &str,
        state: &str,
        via: &str,
    ) -> Result<()> {
        let approvals = self.inner.parts.approvals.clone();
        let approval = self
            .find_one(&approvals, json!({ "id": { "eq": id } }))
            .await?
            .ok_or_else(|| AgentsError::new(404, "not_found", "no such approval"))?;
        let needs = string(&approval, "permission");
        if !self.holds_permission(&principal.permissions, &needs) {
            return Err(AgentsError::new(
                403,
                "forbidden",
                format!("approving needs {needs}"),
            ));
        }
        if principal.kind == PrincipalKind::Agent {
            return Err(AgentsError::new(
                403,
                "forbidden",
                "an agent run may not decide an approval",
            ));
        }
        self.check_declassification_approver(principal, &approval)?;
        let current = string(&approval, "state");
        if current != "pending" {
            return Err(AgentsError::new(
                409,
                "not_pending",
                format!("the approval is {current}"),
            ));
        }
        let decided = json!({
            "state": state,
            "decidedBy": principal.subject,
            "decidedVia": via,
            "decidedAt": at_text(self.now()),
        });
        match client {
            Some(client) => {
                self.sys(client)?
                    .table(&approvals)?
                    .update_one(&key(id), &obj(decided), &WriteOptions::default())
                    .await?;
            }
            None => {
                self.update(&approvals, id, decided).await?;
            }
        }
        // A message to a party held for this approval goes, or is refused,
        // with it (D157).
        if let (Some(holds), Some(inbound)) = (opt(&approval, "holds"), self.inner.inbound.get()) {
            if state == "approved" {
                let used = json!({ "state": "used", "usedAt": at_text(self.now()) });
                match client {
                    Some(client) => {
                        self.sys(client)?
                            .table(&approvals)?
                            .update_one(&key(id), &obj(used), &WriteOptions::default())
                            .await?;
                    }
                    None => {
                        self.update(&approvals, id, used).await?;
                    }
                }
                inbound.release(&holds).await?;
            } else {
                inbound
                    .reject(&holds, Some("its approval was denied"))
                    .await?;
            }
            if let Some(run) = opt(&approval, "run") {
                if self
                    .run_row(&run)
                    .await?
                    .is_some_and(|r| string(&r, "status") == "waiting")
                {
                    self.move_run(&run, "running", json!({})).await?;
                }
            }
        }
        if string(&approval, "operation") == "agents.overBudget" {
            self.resume_over_budget_on_approval(client, &approval, state)
                .await?;
        } else {
            // If the run durably suspended on this approval, resume it immediately in a fresh container.
            self.resume_suspended_on_approval(client, &approval, id)
                .await?;
        }
        Ok(())
    }

    async fn resume_over_budget_on_approval<C: PgClient>(
        &self,
        client: Option<Db<'_, C>>,
        approval: &Values,
        state: &str,
    ) -> Result<()> {
        let Some(run) = opt(approval, "run") else {
            return Ok(());
        };
        let step = if state == "approved" {
            "start"
        } else {
            "watch"
        };
        let request = AgentRunRequest {
            step: Some(step.to_owned()),
            run: Some(run.clone()),
            ..AgentRunRequest::default()
        };
        match client {
            Some(client) => {
                client
                    .enqueue(&self.inner.requests, &request, Duration::ZERO)
                    .await?
            }
            None => self.enqueue(&request, Duration::ZERO).await?,
        }
        if state == "denied" {
            self.finish(
                &run,
                "refused",
                Some("its approval to run past the budget was denied"),
            )
            .await?;
        }
        Ok(())
    }

    async fn resume_suspended_on_approval<C: PgClient>(
        &self,
        client: Option<Db<'_, C>>,
        approval: &Values,
        approval_id: &str,
    ) -> Result<()> {
        let Some(run_id) = opt(approval, "run") else {
            return Ok(());
        };
        let Some(run) = self.run_row(&run_id).await? else {
            return Ok(());
        };
        let Some(cp) = Self::checkpoint_of(&run) else {
            return Ok(());
        };
        let matches = cp.suspended
            && cp
                .approval_id
                .as_deref()
                .is_none_or(|aid| aid.is_empty() || same_uuid(aid, approval_id));
        if !matches {
            return Ok(());
        }
        let request = AgentRunRequest {
            step: Some("start".to_owned()),
            run: Some(run_id),
            ..AgentRunRequest::default()
        };
        match client {
            Some(client) => {
                client
                    .enqueue(&self.inner.requests, &request, Duration::ZERO)
                    .await?
            }
            None => self.enqueue(&request, Duration::ZERO).await?,
        }
        Ok(())
    }

    // ---- durable checkpoints, steering, and ephemeral actions ----

    pub(super) fn checkpoint_of(row: &Values) -> Option<RunCheckpoint> {
        let raw = row.get("input")?.as_object()?.get("_checkpoint")?;
        if raw.is_null() {
            return None;
        }
        serde_json::from_value(raw.clone()).ok()
    }

    #[cfg(feature = "server")]
    pub(super) async fn read_checkpoint(&self, row: &Values) -> Option<RunCheckpoint> {
        let mut cp = Self::checkpoint_of(row)?;
        if let (Some(object), Some(store)) = (&cp.object, &self.inner.transcripts) {
            if let Ok(Some(text)) = store.get(object).await {
                if let Ok(parsed) = serde_json::from_str::<Value>(&text) {
                    if let Some(entries) = parsed.get("sessionEntries").and_then(Value::as_array) {
                        cp.session_entries = entries.clone();
                    }
                }
            }
        }
        Some(cp)
    }

    #[cfg(feature = "server")]
    pub(super) async fn write_checkpoint(
        &self,
        run_id: &str,
        mut cp: RunCheckpoint,
    ) -> Result<RunCheckpoint> {
        cp.version = 1;
        let mut stored = cp.clone();
        if let Some(store) = &self.inner.transcripts {
            if !cp.session_entries.is_empty() {
                let object_key = format!("agent-runs/{run_id}/checkpoint.json");
                let payload = self.redact(&json!({ "sessionEntries": cp.session_entries }));
                store
                    .put(&object_key, payload.to_string())
                    .await
                    .map_err(AgentsError::failed)?;
                stored.object = Some(object_key);
                stored.session_entries.clear();
            }
        } else if !cp.session_entries.is_empty() {
            if let Value::Array(arr) = self.redact(&Value::Array(cp.session_entries)) {
                stored.session_entries = arr;
            }
        }
        if !cp.pending_tool_calls.is_empty() {
            if let Ok(redacted) = serde_json::from_value(self.redact(&json!(cp.pending_tool_calls)))
            {
                stored.pending_tool_calls = redacted;
            }
        }
        self.modify_run_input(run_id, |input| {
            input.insert("_checkpoint".to_owned(), json!(stored));
        })
        .await?;
        Ok(stored)
    }

    pub(super) async fn clear_checkpoint(&self, run_id: &str, row: &Values) -> Result<()> {
        let Some(cp) = Self::checkpoint_of(row) else {
            return Ok(());
        };
        if let (Some(object), Some(store)) = (cp.object, &self.inner.transcripts) {
            let _ = store.delete(&object).await;
        }
        self.modify_run_input(run_id, |input| {
            input.remove("_checkpoint");
        })
        .await
    }

    pub(super) fn steering_of(row: &Values) -> Vec<SteeringMessage> {
        row.get("input")
            .and_then(Value::as_object)
            .and_then(|m| m.get("_steering"))
            .and_then(|v| serde_json::from_value(v.clone()).ok())
            .unwrap_or_default()
    }

    pub(super) async fn append_steering(
        &self,
        run_id: &str,
        msg: SteeringMessage,
    ) -> Result<SteeringMessage> {
        self.modify_run(run_id, |row, update| {
            let mut list = Self::steering_of(row);
            let next_seq = list.iter().map(|m| m.seq).max().unwrap_or(0) + 1;
            let saved = SteeringMessage {
                seq: next_seq,
                at: rfc3339_millis(self.now()),
                from: msg.from,
                channel: msg.channel,
                thread_id: msg.thread_id,
                message: self.redact_text(&msg.message),
            };
            list.push(saved.clone());
            let mut input = row
                .get("input")
                .and_then(Value::as_object)
                .cloned()
                .unwrap_or_default();
            input.insert("_steering".to_owned(), json!(list));
            update.insert("input".to_owned(), Value::Object(input));
            self.append_entries(
                row,
                update,
                vec![json!({
                    "kind": "note",
                    "role": "user",
                    "content": format!("[steer from {}]: {}", saved.from, saved.message),
                })],
            );
            saved
        })
        .await?
        .ok_or_else(|| AgentsError::new(404, "not_found", "no such run"))
    }

    /// Appends a live steering directive to an active (`queued`/`running`/`waiting`) run.
    pub async fn steer(
        &self,
        as_: &Principal,
        run_id: &str,
        message: &str,
        channel: Option<&str>,
        from: Option<&str>,
        thread_id: Option<&str>,
    ) -> Result<SteeringMessage> {
        if as_.kind == PrincipalKind::Agent {
            return Err(AgentsError::new(
                403,
                "forbidden",
                "an agent run may not administer agents",
            ));
        }
        if !self.holds_permission(&as_.permissions, permissions::STEER) {
            return Err(AgentsError::new(
                403,
                "forbidden",
                format!("this needs {}", permissions::STEER),
            ));
        }
        if message.trim().is_empty() {
            return Err(AgentsError::new(
                400,
                "invalid_message",
                "steering message must not be empty",
            ));
        }
        let Some(run) = self.run_row(run_id).await? else {
            return Err(AgentsError::new(404, "not_found", "no such run"));
        };
        if ended(&string(&run, "status")) {
            return Err(AgentsError::new(
                409,
                "run_ended",
                "cannot steer a finished run",
            ));
        }
        self.append_steering(
            run_id,
            SteeringMessage {
                seq: 0,
                at: String::new(),
                from: from.unwrap_or(&as_.subject).to_owned(),
                channel: channel.map(str::to_owned),
                thread_id: thread_id.map(str::to_owned),
                message: message.to_owned(),
            },
        )
        .await
    }

    /// Finds the most recent active run bound to a group/chat `thread_id`.
    pub async fn find_active_run_by_thread(&self, thread_id: &str) -> Result<Option<Values>> {
        if thread_id.trim().is_empty() {
            return Ok(None);
        }
        let active = self
            .find_many(
                &self.inner.parts.runs,
                json!({ "status": { "in": ["running", "waiting", "queued"] } }),
                &many(200),
            )
            .await?;
        for row in active.into_iter().rev() {
            let tid = row
                .get("input")
                .and_then(Value::as_object)
                .and_then(|m| m.get("threadId"))
                .and_then(Value::as_str);
            if tid == Some(thread_id) {
                return Ok(Some(row));
            }
        }
        Ok(None)
    }

    /// Verifies the inbound sender's DB RBAC permissions (`agents.steer`) and routes
    /// their update into the active run bound to `input.thread_id`.
    pub async fn steer_from_inbound(
        &self,
        input: &SteerRunInput,
    ) -> Result<Option<SteerRunOutcome>> {
        let Some(thread_id) = input.thread_id.as_deref().filter(|s| !s.trim().is_empty()) else {
            return Ok(None);
        };
        if input.body.trim().is_empty() {
            return Ok(None);
        }
        let Some(run) = self.find_active_run_by_thread(thread_id).await? else {
            return Ok(None);
        };
        let perms = self
            .permissions_of(
                &input.sender.kind,
                &input.sender.subject,
                input.sender.table.as_deref(),
                None,
            )
            .await?;
        if !self.holds_permission(&perms, permissions::STEER) {
            return Ok(None);
        }
        let kind = match input.sender.kind.as_str() {
            "party" => PrincipalKind::Party,
            _ => PrincipalKind::User,
        };
        let principal = Principal {
            subject: input.sender.subject.clone(),
            kind,
            permissions: perms,
            ..Principal::default()
        };
        let run_id = string(&run, "id");
        if self
            .steer(
                &principal,
                &run_id,
                &input.body,
                Some(&input.channel),
                Some(&input.from),
                Some(thread_id),
            )
            .await
            .is_ok()
        {
            return Ok(Some(SteerRunOutcome {
                steered: true,
                run_id,
            }));
        }
        Ok(None)
    }

    pub(super) fn action_url(&self, id: &str) -> String {
        match self
            .inner
            .action_base_url
            .as_deref()
            .map(|u| u.trim_end_matches('/'))
            .filter(|u| !u.is_empty())
        {
            Some(base) => format!("{base}/a/{id}"),
            None => format!("/a/{id}"),
        }
    }

    /// Creates a validated ephemeral action link (`/a/<id>`) for `run`.
    pub async fn request_action(
        &self,
        run: &Values,
        spec: ActionSpec,
        ttl_seconds: Option<u64>,
    ) -> Result<(ActionRecord, String)> {
        let fallback_target = targets_of(run).into_iter().next().map(|t| ActionTarget {
            table: t.table,
            key: t.key,
        });
        let ttl = ttl_seconds.unwrap_or(self.inner.action_default_ttl_seconds);
        let rec = build_action_record(
            &string(run, "id"),
            &string(run, "agent"),
            &string(run, "agentName"),
            spec,
            fallback_target,
            ttl,
            self.now(),
        )
        .map_err(AgentsError::from)?;
        let created = self
            .inner
            .action_store
            .create(rec)
            .await
            .map_err(AgentsError::failed)?;
        let url = self.action_url(&created.id);
        Ok((created, url))
    }

    #[cfg(feature = "server")]
    pub(super) async fn can_see_target(
        &self,
        principal: &Principal,
        target: Option<&ActionTarget>,
    ) -> Result<bool> {
        let Some(target) = target.filter(|t| !t.table.is_empty() && !t.key.is_empty()) else {
            return Ok(true);
        };
        if self.inner.definition.table(&target.table).is_err() {
            return Ok(true);
        }
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        let repos = self.as_principal(tx.db(), principal, None)?;
        let table = repos.table(&target.table)?;
        let found = table
            .find_one(
                Some(&obj(json!({ "id": { "eq": target.key } }))),
                &FindOptions::default(),
            )
            .await?;
        Ok(found.is_some())
    }

    pub(super) async fn resume_after_action(
        &self,
        rec: &ActionRecord,
        outcome: &str,
        by: &str,
    ) -> Result<()> {
        if rec.run_id.is_empty() {
            return Ok(());
        }
        let payload = json!({
            "actionId": rec.id,
            "state": outcome,
            "by": by,
            "values": rec.values,
            "ephemeralRefs": rec.ephemeral_refs,
            "approvals": rec.approval_decisions,
        });
        let _ = self
            .append_steering(
                &rec.run_id,
                SteeringMessage {
                    seq: 0,
                    at: String::new(),
                    from: by.to_owned(),
                    channel: Some("action".to_owned()),
                    thread_id: None,
                    message: format!("Ephemeral action {} {outcome} by {by}: {payload}", rec.id),
                },
            )
            .await;
        if let Some(run) = self.run_row(&rec.run_id).await? {
            if let Some(cp) = Self::checkpoint_of(&run) {
                if cp.suspended
                    && cp
                        .action_id
                        .as_deref()
                        .is_none_or(|aid| aid.is_empty() || aid == rec.id)
                {
                    let req = AgentRunRequest {
                        step: Some("start".to_owned()),
                        run: Some(rec.run_id.clone()),
                        ..AgentRunRequest::default()
                    };
                    self.enqueue(&req, Duration::ZERO).await?;
                }
            }
        }
        Ok(())
    }

    /// Marks overdue open ephemeral actions expired, wipes their sealed secrets,
    /// and wakes any suspended runs waiting on those actions.
    pub async fn expire_actions(&self) -> Result<usize> {
        let expired = self
            .inner
            .action_store
            .expire_due(self.now())
            .await
            .map_err(AgentsError::failed)?;
        for rec in &expired {
            let _ = self.inner.action_secrets.wipe_action(&rec.id).await;
            let _ = self.resume_after_action(rec, "expired", "system").await;
        }
        Ok(expired.len())
    }

    #[cfg(feature = "server")]
    pub(super) async fn suspend_lease_release(&self, run_id: &str) {
        self.lease_call(run_id, "release").await;
    }

    #[cfg(feature = "server")]
    pub(super) async fn move_run_status(&self, run_id: &str, status: &str) -> Result<()> {
        self.move_run(run_id, status, json!({})).await
    }
}

#[async_trait]
impl SteerRun for Agents {
    async fn steer_run(
        &self,
        input: &SteerRunInput,
    ) -> std::result::Result<Option<SteerRunOutcome>, BoxError> {
        self.steer_from_inbound(input)
            .await
            .map_err(|err| Box::new(err) as BoxError)
    }
}

impl Agents {
    /// Approves an approval as `principal`, which holds its permission and
    /// is no agent run, on `via` (`api` unless given).
    pub async fn approve(&self, principal: &Principal, id: &str, via: Option<&str>) -> Result<()> {
        self.decide_with::<PoolClient>(None, principal, id, "approved", via.unwrap_or("api"))
            .await
    }

    /// Denies an approval as `principal`.
    pub async fn deny(&self, principal: &Principal, id: &str, via: Option<&str>) -> Result<()> {
        self.decide_with::<PoolClient>(None, principal, id, "denied", via.unwrap_or("api"))
            .await
    }

    /// The reply actions `approve` and `deny` of `approval.requested`, for
    /// the notifier's `with_reply` (D153): each decides the approval its
    /// notice is about, as the replier, on the reply's channel, releasing
    /// or refusing a message to a party it holds.
    pub fn reply_actions(&self) -> [(&'static str, Arc<dyn ReplyAction>); 2] {
        let weak = Arc::downgrade(&self.inner);
        [
            (
                "approve",
                Arc::new(Decide {
                    agents: weak.clone(),
                    state: "approved",
                    describe: "Approved",
                }),
            ),
            (
                "deny",
                Arc::new(Decide {
                    agents: weak,
                    state: "denied",
                    describe: "Denied",
                }),
            ),
        ]
    }

    // ---- administration ----

    /// Refuses `principal` unless it may administer agents with
    /// `permission`: an agent run never may, and anyone else holds it by the
    /// project's matcher ([`Agents::holds_permission`]).
    fn need(&self, principal: &Principal, permission: &str) -> Result<()> {
        if principal.kind == PrincipalKind::Agent {
            return Err(AgentsError::new(
                403,
                "forbidden",
                "an agent run may not administer agents",
            ));
        }
        if !self.holds_permission(&principal.permissions, permission) {
            return Err(AgentsError::new(
                403,
                "forbidden",
                format!("this needs {permission}"),
            ));
        }
        Ok(())
    }

    pub(super) async fn set_paused(
        &self,
        agent: Option<&str>,
        paused: bool,
        reason: Option<&str>,
        by: Option<&str>,
    ) -> Result<()> {
        let control = self.control_of(agent).await?;
        self.update(
            &self.inner.parts.controls,
            &string(&control, "id"),
            json!({
                "paused": paused,
                "pausedReason": if paused { reason } else { None },
                "pausedBy": if paused { by } else { None },
                "pausedAt": if paused { at_text(self.now()) } else { Value::Null },
            }),
        )
        .await?;
        if !paused {
            return Ok(());
        }
        let mut filter = json!({ "status": { "in": ["queued", "running", "waiting"] } });
        if let Some(agent) = agent {
            filter["agent"] = json!({ "eq": agent });
        }
        let runs = self
            .find_many(&self.inner.parts.runs, filter, &many(10_000))
            .await?;
        let budget = reason == Some("budget");
        let detail = if budget {
            "the agent reached its budget's cap".to_owned()
        } else {
            format!(
                "the {} paused",
                if agent.is_none() {
                    "agents are"
                } else {
                    "agent is"
                }
            )
        };
        for run in runs {
            Box::pin(self.cancel(
                &string(&run, "id"),
                Some(if budget { "budget" } else { "paused" }),
                Some(&detail),
            ))
            .await?;
        }
        Ok(())
    }

    async fn agent_id(&self, agent: Option<&str>) -> Result<Option<String>> {
        let Some(agent) = agent else {
            return Ok(None);
        };
        Ok(Some(
            self.find_definition(agent)
                .await?
                .map_or_else(|| agent.to_owned(), |d| string(&d, "id")),
        ))
    }

    /// Pauses an agent, or every agent for none, cancelling its runs in
    /// flight; `principal` holds `agents.pause`.
    pub async fn pause(
        &self,
        principal: &Principal,
        agent: Option<&str>,
        reason: Option<&str>,
    ) -> Result<()> {
        self.need(principal, permissions::PAUSE)?;
        let id = self.agent_id(agent).await?;
        self.set_paused(
            id.as_deref(),
            true,
            Some(reason.unwrap_or("stopped")),
            Some(&principal.subject),
        )
        .await
    }

    /// Resumes an agent, or every agent for none.
    pub async fn resume(&self, principal: &Principal, agent: Option<&str>) -> Result<()> {
        self.need(principal, permissions::PAUSE)?;
        let id = self.agent_id(agent).await?;
        self.set_paused(id.as_deref(), false, None, None).await
    }

    /// Writes an autonomy policy row for an agent (every agent for none) and
    /// an operation or a class, one of them; refuses one that lets an agent
    /// move money without asking.
    pub async fn set_policy(
        &self,
        principal: &Principal,
        agent: Option<&str>,
        operation: Option<&str>,
        class: Option<OperationClass>,
        mode: Autonomy,
        permission: Option<&str>,
    ) -> Result<Values> {
        self.need(principal, permissions::AUTONOMY)?;
        if operation.is_none() == class.is_none() {
            return Err(AgentsError::new(
                400,
                "invalid_policy",
                "a policy names an operation or a class, one of them",
            ));
        }
        let class_of =
            class.or_else(|| operation.and_then(|op| self.inner.tools.get(op).map(|t| t.class)));
        if class_of == Some(OperationClass::MoneyMovement) && mode != Autonomy::Ask {
            return Err(AgentsError::new(
                400,
                "money_asks",
                "an operation that moves money is ask and nothing else: an agent may only ask to move money (D158)",
            ));
        }
        let agent = self.agent_id(agent).await?;
        self.create(
            &self.inner.parts.policies,
            json!({
                "agent": agent,
                "operation": operation,
                "operationClass": class.map(OperationClass::as_str),
                "mode": mode.as_str(),
                "permission": permission,
            }),
        )
        .await
    }

    /// Sets an agent's budget, or every agent's for none: its limit (none
    /// for no limit) and the percent it warns at. A limit changes only as a
    /// principal holding the Budget's `limitPermission`.
    pub async fn set_budget(
        &self,
        principal: &Principal,
        agent: Option<&str>,
        limit: Option<i64>,
        warn_at: Option<i64>,
    ) -> Result<()> {
        self.need(principal, permissions::BUDGETS)?;
        let id = self.agent_id(agent).await?;
        let control = self.control_of(id.as_deref()).await?;
        let mut update = json!({ "budgetLimit": limit });
        if let Some(warn_at) = warn_at {
            update["warnAt"] = json!(warn_at);
        }
        let caller = Some(Caller::of(Some(principal)));
        self.update_as(
            &self.inner.parts.controls,
            &string(&control, "id"),
            update,
            caller.clone(),
        )
        .await?;
        // Every agent's limit is the limit of the budget their meters spend
        // within.
        if id.is_none() {
            if let Some((column, target)) = &self.inner.total {
                if let Some(total) = opt(&control, column) {
                    self.update_as(target, &total, json!({ "budgetLimit": limit }), caller)
                        .await?;
                }
            }
        }
        Ok(())
    }

    fn check_define_plane(&self, principal: &Principal, input: &Values) -> Result<()> {
        if self.inner.plane == AgentPlane::Platform {
            return require_plane2_caller(principal, platform_permissions::DEVELOP)
                .map_err(|e| AgentsError::new(e.status, e.code, e.message));
        }
        let requested_plane = input
            .get("plane")
            .and_then(Value::as_str)
            .or_else(|| {
                input
                    .get("limits")
                    .and_then(Value::as_object)
                    .and_then(|m| m.get("plane"))
                    .and_then(Value::as_str)
            })
            .map(str::trim)
            .filter(|s| !s.is_empty());
        if requested_plane.is_some_and(|p| !p.eq_ignore_ascii_case("product")) {
            return Err(AgentsError::new(
                403,
                "plane_escalation_forbidden",
                "Plane 1 product dispatcher cannot define Plane 2 platform agents",
            ));
        }
        if let Some(tools) = input.get("tools").and_then(Value::as_array) {
            for entry in tools.iter().filter_map(Value::as_str) {
                let text = entry.trim();
                if !text.starts_with('!') && is_platform_tool_name(text) {
                    return Err(AgentsError::new(
                        403,
                        "plane_escalation_forbidden",
                        format!("Plane 1 product agent cannot allowlist Plane 2 tool {text}"),
                    ));
                }
            }
        }
        Ok(())
    }

    /// Writes or edits an agent's definition, by its name; its credential
    /// references need `agents.credentials` too, and each is a reference
    /// alone.
    pub async fn define(&self, principal: &Principal, input: Values) -> Result<Values> {
        self.need(principal, permissions::DEFINE)?;
        self.check_define_plane(principal, &input)?;
        let defs = self.inner.parts.definitions.clone();
        let existing = match input.get("name").and_then(Value::as_str) {
            Some(name) => {
                self.find_one(&defs, json!({ "name": { "eq": name } }))
                    .await?
            }
            None => None,
        };
        if let Some(credentials) = input.get("credentials") {
            let before = existing
                .as_ref()
                .and_then(|e| e.get("credentials").cloned())
                .unwrap_or(Value::Null);
            if canonical_json(credentials) != canonical_json(&before) {
                self.need(principal, permissions::CREDENTIALS)?;
            }
            for reference in credentials.as_array().into_iter().flatten() {
                let text = match reference {
                    Value::String(s) => Some(s.as_str()),
                    Value::Object(o) => o.get("ref").and_then(Value::as_str),
                    _ => None,
                };
                if text.is_none_or(str::is_empty) {
                    return Err(AgentsError::new(
                        400,
                        "invalid_credentials",
                        "a credential is named by its reference alone",
                    ));
                }
            }
        }
        let written = match existing {
            Some(existing) => {
                self.update(&defs, &string(&existing, "id"), Value::Object(input))
                    .await?
            }
            None => self.create(&defs, Value::Object(input)).await?,
        };
        self.control_of(Some(&string(&written, "id"))).await?;
        Ok(written)
    }

    /// Projects a run's semantic activity feed (`Verb -> Object -> Outcome`) while
    /// enforcing viewer-scoped `@audience` reference resolution (never `as_system()`) (#943).
    pub async fn activity(
        &self,
        principal: &Principal,
        run_id: &str,
        opts: ActivityQueryOptions,
    ) -> Result<ProjectRunActivityResult> {
        if principal.kind == PrincipalKind::Agent {
            return Err(AgentsError::new(
                403,
                "forbidden",
                "an agent run may not read run activity feeds",
            ));
        }
        let Some(run) = self.run_row(run_id).await? else {
            return Err(AgentsError::new(
                404,
                "not_found",
                format!("run {run_id} not found"),
            ));
        };
        let has_admin = [
            permissions::APPROVE,
            permissions::DEFINE,
            permissions::PAUSE,
            permissions::AUTONOMY,
            permissions::BUDGETS,
        ]
        .iter()
        .any(|need| self.holds_permission(&principal.permissions, need));
        let is_requester = opt(&run, "requestedBy")
            .as_deref()
            .is_some_and(|req| req == principal.subject);

        let mut resolved_labels = self
            .inner
            .activity_schema_display
            .as_ref()
            .map(|d| d.resolved_labels.clone())
            .unwrap_or_default();
        let mut can_view_target = false;
        let targets = targets_of(&run);
        if !targets.is_empty() {
            for target in &targets {
                if target.table.is_empty() || target.key.is_empty() {
                    continue;
                }
                let ref_key = format!("{}:{}", target.table, target.key);
                if let Some(resolver) = &self.inner.activity_resolve_target {
                    match resolver(principal, &target.table, &target.key) {
                        Some(label) => {
                            can_view_target = true;
                            resolved_labels.insert(ref_key, Some(label));
                        }
                        None => {
                            resolved_labels.insert(ref_key, None);
                        }
                    }
                    continue;
                }
                if self.inner.definition.table(&target.table).is_err() {
                    resolved_labels.insert(ref_key, None);
                    continue;
                }
                // Resolve strictly as the viewing principal (never as_system) so restricted titles never leak!
                let resolved = async {
                    let mut client = self.store().client().await?;
                    let tx = client.transaction().await?;
                    let repos = self.as_principal(tx.db(), principal, None)?;
                    let tbl = repos.table(&target.table)?;
                    let row = tbl
                        .find_one(
                            Some(&obj(json!({ "id": { "eq": target.key } }))),
                            &FindOptions::default(),
                        )
                        .await?;
                    Ok::<Option<Values>, AgentsError>(row)
                }
                .await;
                match resolved {
                    Ok(Some(row)) => {
                        can_view_target = true;
                        let lbl = opt(&row, "title")
                            .or_else(|| opt(&row, "name"))
                            .unwrap_or_else(|| format!("{} #{}", target.table, target.key));
                        resolved_labels.insert(ref_key, Some(lbl));
                    }
                    _ => {
                        resolved_labels.insert(ref_key, None);
                    }
                }
            }
        }

        if !has_admin && !is_requester && !can_view_target {
            return Err(AgentsError::new(
                403,
                "forbidden",
                "not authorized to inspect this run activity",
            ));
        }

        let transcript: Vec<ActivityTranscriptEntry> = self
            .transcript(run_id)
            .await?
            .iter()
            .map(ActivityTranscriptEntry::from)
            .collect();
        let approval_rows = self
            .find_many(
                &self.inner.parts.approvals,
                json!({ "run": { "eq": run_id } }),
                &many(200),
            )
            .await?;
        let approvals: Vec<ActivityApprovalRow> = approval_rows
            .iter()
            .map(|r| ActivityApprovalRow {
                id: string(r, "id"),
                operation: string(r, "operation"),
                operation_class: opt(r, "operationClass"),
                params: r.get("params").filter(|v| !v.is_null()).cloned(),
                summary: opt(r, "summary"),
                state: string(r, "state"),
                requested_at: opt(r, "requestedAt"),
                decided_by: opt(r, "decidedBy"),
                decided_via: opt(r, "decidedVia"),
                decided_at: opt(r, "decidedAt"),
            })
            .collect();

        let mut display = self
            .inner
            .activity_schema_display
            .clone()
            .unwrap_or_default();
        display.resolved_labels = resolved_labels;
        let vfs_metrics = self
            .inner
            .activity_vfs_metrics_of
            .as_ref()
            .and_then(|f| f(run_id));
        let in_map = run.get("input").and_then(Value::as_object).cloned();
        let waiting_for = in_map
            .as_ref()
            .and_then(|m| m.get("_checkpoint"))
            .and_then(Value::as_object)
            .and_then(|cp| cp.get("waitingFor"))
            .and_then(Value::as_str)
            .map(str::to_owned);

        Ok(project_run_activity(ProjectRunActivityInput {
            run: ActivityRunRecord {
                id: string(&run, "id"),
                status: string(&run, "status"),
                outcome: opt(&run, "outcome"),
                detail: opt(&run, "detail"),
                agent_name: opt(&run, "agentName"),
                waiting_for,
                input: in_map,
                created_at: opt(&run, "createdAt"),
                started_at: opt(&run, "startedAt"),
                ended_at: opt(&run, "endedAt"),
                lease_heartbeat_at: opt(&run, "leaseHeartbeatAt"),
                lease_expires_at: opt(&run, "leaseExpiresAt"),
            },
            transcript,
            approvals,
            vfs_metrics,
            schema_display: Some(display),
            visible_records: None,
            include_suppressed: opts.include_suppressed,
            raw: opts.raw,
            limit: opts.limit,
            before: opts.before,
            max_detail_bytes: None,
            redact_secrets: self.inner.redact.clone(),
            now: Some(self.now()),
        }))
    }

    /// Computes the `(agentId, scopeKey)` memory isolation key for a run (#942).
    #[cfg(feature = "server")]
    pub(super) fn memory_scope_of(&self, run: &Values) -> MemoryScope {
        let in_map = run.get("input").and_then(Value::as_object);
        let scope_key = in_map
            .and_then(|m| m.get("scopeKey"))
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .unwrap_or_else(|| "global".to_owned());
        MemoryScope {
            agent_id: string(run, "agent"),
            scope_key,
        }
    }

    /// Resolves effective memory tier byte caps from dispatcher defaults + definition `limits` (#942).
    #[cfg(feature = "server")]
    pub(super) fn memory_limits_of(&self, definition: &Values) -> MemorySizeLimits {
        let mut out = self.inner.memory_limits;
        if let Some(limits) = definition.get("limits").and_then(Value::as_object) {
            if let Some(n) = limits
                .get("coreMaxBytes")
                .and_then(Value::as_u64)
                .filter(|&n| n > 0)
            {
                out.core_max_bytes = n as usize;
            }
            if let Some(n) = limits
                .get("coldMaxBytes")
                .and_then(Value::as_u64)
                .filter(|&n| n > 0)
            {
                out.cold_max_bytes = n as usize;
            }
        }
        out
    }

    /// A run's redacted transcript. Reads both inline and bucket-backed
    /// runs, including a live run written by the TypeScript dispatcher.
    pub async fn transcript(&self, run_id: &str) -> Result<Vec<TranscriptEntry>> {
        let Some(mut run) = self.run_row(run_id).await? else {
            return Ok(Vec::new());
        };
        let mut retried = false;
        let entries = loop {
            let (Some(store), Some(object)) =
                (&self.inner.transcripts, opt(&run, "transcriptObject"))
            else {
                break run.remove("transcript").unwrap_or(json!([]));
            };
            if opt(&run, "transcriptPrunedAt").is_some() {
                return Ok(Vec::new());
            }
            match super::transcript::read(store.as_ref(), run_id, &object).await {
                Ok(entries) => break entries,
                Err(err) if !retried => {
                    // A finish or prune may have retired this snapshot while we read it.
                    let Some(latest) = self.run_row(run_id).await? else {
                        return Ok(Vec::new());
                    };
                    if opt(&latest, "transcriptPrunedAt").is_none()
                        && opt(&latest, "transcriptObject").as_deref() == Some(object.as_str())
                    {
                        return Err(err);
                    }
                    retried = true;
                    run = latest;
                }
                Err(err) => return Err(err),
            }
        };
        let mut entries = self.redact(&entries);
        super::transcript::text_blocks(&mut entries);
        Ok(serde_json::from_value(entries).unwrap_or_default())
    }

    /// Deletes up to `limit` transcripts past their retention, stamping
    /// each run; answers how many.
    pub async fn prune(&self, limit: u32) -> Result<u64> {
        let Some(store) = &self.inner.transcripts else {
            return Ok(0);
        };
        let before = self.now() - Duration::from_secs(self.inner.retention_days * 86_400);
        let old = self
            .find_many(
                &self.inner.parts.runs,
                json!({
                    "endedAt": { "lt": at_text(before) },
                    "transcriptObject": { "isNull": false },
                    "transcriptPrunedAt": { "isNull": true },
                }),
                &many(limit),
            )
            .await?;
        for run in &old {
            store.delete(&string(run, "transcriptObject")).await?;
            self.update(
                &self.inner.parts.runs,
                &string(run, "id"),
                json!({ "transcriptPrunedAt": at_text(self.now()) }),
            )
            .await?;
        }
        Ok(old.len() as u64)
    }

    /// The same policy as the gate's for any send (D158): `allow` for a
    /// principal that is no agent run, `allow` when the run's call runs,
    /// `ask` while its approval waits, `deny` when it was denied.
    pub async fn send_policy(
        &self,
        principal: Option<&Principal>,
        operation: &str,
        params: &Value,
    ) -> Result<SendDecision> {
        let Some(principal) =
            principal.filter(|p| p.kind == PrincipalKind::Agent && p.claims.contains_key("run"))
        else {
            return Ok(SendDecision::Allow);
        };
        let gated = self
            .gate(
                principal,
                operation,
                params,
                Some(OperationClass::MessageParty),
                None,
            )
            .await?;
        Ok(match gated {
            GateOutcome::Run { .. } => SendDecision::Allow,
            GateOutcome::Refused { status: 428, .. } => SendDecision::Ask,
            GateOutcome::Refused { .. } => SendDecision::Deny,
        })
    }

    /// The parameters of a send an approval is bound to: its party,
    /// channel, subject and body.
    pub(super) fn send_params(
        party: &PartyRef,
        channel: &str,
        subject: Option<&str>,
        body: &str,
    ) -> Value {
        let mut params = json!({ "party": { "table": party.table, "key": party.key }, "channel": channel, "body": body });
        if let Some(subject) = subject {
            params["subject"] = json!(subject);
        }
        params
    }

    /// The inbound path's send approval (D157's `with_approval`): a send as
    /// an agent run is `send_message`, class messageParty, of its party,
    /// channel, subject and body.
    pub fn send_approval(&self) -> Arc<dyn SendApproval> {
        Arc::new(SendPolicy {
            agents: Arc::downgrade(&self.inner),
        })
    }
}

/// A grant of the party a run acts for: its target's type and key, and the
/// paths its role reaches.
type PartyReach = (String, String, BTreeMap<String, Vec<String>>);

/// Where an agent stands.
pub(super) struct Standing {
    pub paused: Option<String>,
    pub agent_capped: bool,
    pub total_capped: bool,
}

/// The authenticator of a run's token ([`Agents::authenticator`]).
pub struct RunAuthenticator {
    agents: Agents,
    grants: StoreGrants,
    inner: Option<Arc<dyn Authenticator>>,
}

#[async_trait]
impl Authenticator for RunAuthenticator {
    async fn authenticate(
        &self,
        request: &http::request::Parts,
    ) -> Result<Option<Principal>, crate::ApiError> {
        match crate::auth::bearer_token(&request.headers) {
            Some(token) if token.starts_with(GRANT_TOKEN_PREFIX) => {
                let resolved = self.agents.principal_of(token);
                let resolved = match tenant_of(&request.extensions) {
                    Some(tenant) => scope_tenant(tenant, resolved).await,
                    None => resolved.await,
                };
                match resolved {
                    Ok(Some(principal)) => Ok(Some(principal)),
                    // A grant's token that is no running run's is any other
                    // grant's.
                    _ => self.grants.authenticate(request).await,
                }
            }
            _ => match &self.inner {
                Some(inner) => inner.authenticate(request).await,
                None => Ok(None),
            },
        }
    }

    fn permits(&self, held: &[String], required: &[String]) -> bool {
        match &self.inner {
            Some(inner) => inner.permits(held, required),
            None => crate::auth::has_any_permission(held, required),
        }
    }

    fn has_own_matcher(&self) -> bool {
        self.inner
            .as_ref()
            .is_some_and(|inner| inner.has_own_matcher())
    }

    async fn called(
        &self,
        principal: Option<&Principal>,
        operation: &str,
        method: &http::Method,
    ) -> Result<(), crate::ApiError> {
        match &self.inner {
            Some(inner) => inner.called(principal, operation, method).await,
            None => Ok(()),
        }
    }
}

struct Decide {
    agents: Weak<Inner>,
    state: &'static str,
    describe: &'static str,
}

#[async_trait]
impl ReplyAction for Decide {
    fn permission(&self) -> Option<&str> {
        Some(permissions::APPROVE)
    }

    fn describe(&self) -> Option<&str> {
        Some(self.describe)
    }

    async fn run(&self, ctx: &ReplyContext<'_, '_>) -> Result<Value, BoxError> {
        let inner = self
            .agents
            .upgrade()
            .ok_or("the agent dispatcher is gone")?;
        let agents = Agents { inner };
        let id = ctx
            .subject_key()
            .ok_or("the notice is about no approval")?
            .to_owned();
        agents
            .decide_with(
                Some(ctx.repositories.db()),
                ctx.principal,
                &id,
                self.state,
                ctx.channel,
            )
            .await
            .map_err(|err| -> BoxError { Box::new(err) })?;
        Ok(json!({ "approval": id }))
    }
}

struct SendPolicy {
    agents: Weak<Inner>,
}

#[async_trait]
impl SendApproval for SendPolicy {
    async fn approve(&self, input: &SendInput) -> Result<SendDecision, BoxError> {
        let inner = self
            .agents
            .upgrade()
            .ok_or("the agent dispatcher is gone")?;
        let agents = Agents { inner };
        let params = Agents::send_params(
            &input.party,
            &input.channel,
            input.subject.as_deref(),
            &input.body,
        );
        Ok(agents
            .send_policy(Some(&input.as_), "send_message", &params)
            .await?)
    }
}

/// The row's Comments, as an ask's thread (D158).
struct CommentsThread {
    dispatcher: Caller,
}

#[async_trait]
impl AskThread for CommentsThread {
    async fn post(
        &self,
        repositories: &TxRepositories<'_, '_>,
        row: &RowRef,
        question: &str,
        principal: Option<&str>,
    ) -> Result<String, BoxError> {
        let mut params = json!({ "body": question });
        if let Some(principal) = principal {
            params["mentions"] = json!([principal]);
        }
        let posted = repositories
            .table(&row.table)?
            .operation(
                "comments",
                "post",
                &key(&row.key),
                &params,
                &WriteOptions::default(),
            )
            .await
            .map_err(|err| -> BoxError {
                Box::new(AgentsError::new(
                    400,
                    "no_thread",
                    format!("{} keeps no Comments to ask in: {err}", row.table),
                ))
            })?;
        let id = posted
            .get("id")
            .or_else(|| posted.get("message").and_then(|m| m.get("id")))
            .or_else(|| posted.get("message"))
            .cloned()
            .unwrap_or(Value::Null);
        Ok(match id {
            Value::String(s) => s,
            Value::Null => String::new(),
            other => other.to_string(),
        })
    }

    async fn answered(
        &self,
        repositories: &TxRepositories<'_, '_>,
        row: &RowRef,
        message: &str,
        run: &str,
    ) -> Result<bool, BoxError> {
        let _ = &self.dispatcher;
        let thread: i64 = message.parse().unwrap_or(0);
        let listed = repositories
            .table(&row.table)?
            .operation(
                "comments",
                "listMessages",
                &key(&row.key),
                &json!({ "thread": thread, "limit": 100 }),
                &WriteOptions::default(),
            )
            .await;
        let Ok(listed) = listed else {
            return Ok(false);
        };
        let items = listed
            .get("items")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        Ok(items.iter().any(|m| {
            as_number(m.get("id")) != thread
                && m.get("author").map(|a| match a {
                    Value::String(s) => s.clone(),
                    other => other.to_string(),
                }) != Some(run.to_owned())
        }))
    }
}
