//! MCP Tasks extension (`io.modelcontextprotocol/tasks`, SEP-2663).
//!
//! Matches the TypeScript (`mcp-tasks.ts`) and Go (`tasks.go`) runtimes so
//! generated servers and tests behave identically across all three languages.

use super::json::canonical_object;
use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};
use std::collections::HashMap;
use std::fmt;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{SystemTime, UNIX_EPOCH};

/// The SEP-2663 MCP Tasks extension identifier.
pub const MCP_TASKS_EXTENSION: &str = "io.modelcontextprotocol/tasks";

/// The `_meta` correlation key binding a request/notification to a task.
pub const MCP_RELATED_TASK_KEY: &str = "io.modelcontextprotocol/related-task";

/// Default polling interval suggested to clients in milliseconds.
pub const DEFAULT_TASK_POLL_INTERVAL_MS: u64 = 2000;

/// Default task retention TTL in milliseconds (24 hours).
pub const DEFAULT_TASK_TTL_MS: u64 = 24 * 60 * 60 * 1000;

const INVALID_PARAMS: i64 = -32602;

/// Task execution mode declared on a tool via `@mcp({ task: ... })`.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum TaskMode {
    Optional,
    Required,
}

/// Per-tool MCP Tasks configuration emitted by the compiler.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TaskToolConfig {
    pub mode: TaskMode,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub poll_interval_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ttl_seconds: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cancellable: Option<bool>,
}

impl TaskToolConfig {
    pub fn effective_poll_interval_ms(&self) -> u64 {
        self.poll_interval_ms
            .filter(|v| *v > 0)
            .unwrap_or(DEFAULT_TASK_POLL_INTERVAL_MS)
    }

    pub fn effective_ttl_ms(&self) -> u64 {
        self.ttl_seconds
            .filter(|v| *v > 0)
            .map_or(DEFAULT_TASK_TTL_MS, |s| s.saturating_mul(1000))
    }

    pub fn effective_cancellable(&self) -> bool {
        self.cancellable.unwrap_or(true)
    }
}

/// Task lifecycle states defined by SEP-2663.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum TaskStatus {
    Working,
    InputRequired,
    Completed,
    Failed,
    Cancelled,
}

impl TaskStatus {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Working => "working",
            Self::InputRequired => "input_required",
            Self::Completed => "completed",
            Self::Failed => "failed",
            Self::Cancelled => "cancelled",
        }
    }
}

/// JSON-RPC error payload stored on a failed task.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct TaskErrorPayload {
    pub code: i64,
    pub message: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub data: Option<Value>,
}

/// Polymorphic `tools/call` response when deferred into a background task.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CreateTaskResult {
    pub result_type: String,
    pub task_id: String,
    pub status: TaskStatus,
    pub created_at: String,
    pub last_updated_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub poll_interval_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ttl_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub status_message: Option<String>,
}

/// Task state returned by `tasks/get`, `tasks/update`, and `tasks/cancel`.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TaskRecord {
    pub task_id: String,
    pub status: TaskStatus,
    pub created_at: String,
    pub last_updated_at: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub poll_interval_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ttl_ms: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub status_message: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub input_requests: Option<Map<String, Value>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub result: Option<Map<String, Value>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<TaskErrorPayload>,
}

/// Parameters for creating a new task from a validated `tools/call`.
#[derive(Clone, Debug)]
pub struct TaskCreateRequest {
    pub caller: String,
    pub tool: String,
    pub operation: String,
    pub args: Map<String, Value>,
    pub idempotency_key: Option<String>,
    pub poll_interval_ms: u64,
    pub ttl_ms: u64,
    pub cancellable: bool,
    pub status_message: Option<String>,
    /// The caller's principal as the call established it, which a durable
    /// store keeps so the task runs with no more than the caller could do;
    /// `None` when the endpoint established none.
    pub caller_principal: Option<TaskCaller>,
}

/// The principal a task's call was made as: its subject, the calling
/// service's deployable, and the permissions the call held, an API key's
/// narrowing among them.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TaskCaller {
    /// The principal's subject; empty for a call with none.
    #[serde(default)]
    pub subject: String,
    /// The calling service's deployable, when a service called.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub deployable: Option<String>,
    /// The permissions the call held, as granted.
    #[serde(default)]
    pub permissions: Vec<String>,
    /// Whether the caller was a guest (#1360): the task runs as one, and
    /// sees no more than the call that made it.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub guest: bool,
}

/// Error returned by a [`TaskSet`] that maps directly to a JSON-RPC error.
#[derive(Clone, Debug)]
pub struct TaskError {
    pub code: i64,
    pub message: String,
    pub data: Option<Value>,
}

impl TaskError {
    pub fn invalid_params(message: impl Into<String>) -> Self {
        Self {
            code: INVALID_PARAMS,
            message: message.into(),
            data: None,
        }
    }
}

impl fmt::Display for TaskError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for TaskError {}

/// Backend wired into [`super::Options::tasks`] and
/// [`super::EndpointOptions::tasks`] for SEP-2663.
#[async_trait]
pub trait TaskSet: Send + Sync {
    async fn create(&self, req: TaskCreateRequest) -> Result<CreateTaskResult, TaskError>;
    async fn get(&self, caller: &str, task_id: &str) -> Result<Option<TaskRecord>, TaskError>;
    async fn update(
        &self,
        caller: &str,
        task_id: &str,
        input_responses: &Map<String, Value>,
    ) -> Result<TaskRecord, TaskError>;
    async fn cancel(&self, caller: &str, task_id: &str) -> Result<TaskRecord, TaskError>;
}

/// Builds the `_meta` correlation map binding a message to `task_id`.
pub fn related_task_meta(task_id: &str) -> Map<String, Value> {
    let mut meta = Map::new();
    meta.insert(
        MCP_RELATED_TASK_KEY.to_owned(),
        json!({ "taskId": task_id }),
    );
    meta
}

/// Clock returning Unix milliseconds.
pub type TaskClock = Arc<dyn Fn() -> u64 + Send + Sync>;

/// Task ID generator.
pub type TaskIdGenerator = Arc<dyn Fn() -> String + Send + Sync>;

/// Callback fired after `tasks/update` resumes a task.
pub type TaskUpdateHook =
    Arc<dyn Fn(&TaskRecord, &Map<String, Value>) -> Result<(), TaskError> + Send + Sync>;

/// Callback fired after `tasks/cancel` cancels a task.
pub type TaskCancelHook = Arc<dyn Fn(&TaskRecord) -> Result<(), TaskError> + Send + Sync>;

struct StoredTask {
    task_id: String,
    caller: String,
    tool: String,
    _operation: String,
    args_canonical: String,
    idempotency_key: Option<String>,
    status: TaskStatus,
    created_at_ms: u64,
    last_updated_at_ms: u64,
    expires_at_ms: u64,
    poll_interval_ms: u64,
    ttl_ms: u64,
    cancellable: bool,
    status_message: Option<String>,
    input_requests: Option<Map<String, Value>>,
    _input_responses: Option<Map<String, Value>>,
    result: Option<Map<String, Value>>,
    error: Option<TaskErrorPayload>,
}

impl StoredTask {
    fn to_record(&self) -> TaskRecord {
        TaskRecord {
            task_id: self.task_id.clone(),
            status: self.status,
            created_at: rfc3339_ms(self.created_at_ms),
            last_updated_at: rfc3339_ms(self.last_updated_at_ms),
            poll_interval_ms: Some(self.poll_interval_ms),
            ttl_ms: Some(self.ttl_ms),
            status_message: self.status_message.clone(),
            input_requests: (self.status == TaskStatus::InputRequired)
                .then(|| self.input_requests.clone())
                .flatten(),
            result: (self.status == TaskStatus::Completed)
                .then(|| self.result.clone())
                .flatten(),
            error: (self.status == TaskStatus::Failed)
                .then(|| self.error.clone())
                .flatten(),
        }
    }
}

struct StoreState {
    tasks: HashMap<String, StoredTask>,
    idempotency_index: HashMap<String, String>,
}

impl StoreState {
    fn prune_expired(&mut self, now_ms: u64) {
        let expired: Vec<String> = self
            .tasks
            .iter()
            .filter(|(_, task)| task.expires_at_ms <= now_ms)
            .map(|(id, _)| id.clone())
            .collect();
        for id in expired {
            if let Some(task) = self.tasks.remove(&id) {
                if let Some(key) = task.idempotency_key {
                    let dedupe = format!("{}\0{}\0{}", task.caller, task.tool, key);
                    self.idempotency_index.remove(&dedupe);
                }
            }
        }
    }
}

/// In-memory [`TaskSet`] enforcing caller isolation, TTL expiry, idempotency
/// deduplication, and SEP-2663 state transitions.
pub struct MemoryTaskStore {
    state: Mutex<StoreState>,
    clock: TaskClock,
    id_gen: TaskIdGenerator,
    on_update: Option<TaskUpdateHook>,
    on_cancel: Option<TaskCancelHook>,
}

impl Default for MemoryTaskStore {
    fn default() -> Self {
        Self::new()
    }
}

impl MemoryTaskStore {
    pub fn new() -> Self {
        Self {
            state: Mutex::new(StoreState {
                tasks: HashMap::new(),
                idempotency_index: HashMap::new(),
            }),
            clock: Arc::new(system_now_ms),
            id_gen: Arc::new(|| format!("tsk_{}", uuid::Uuid::new_v4().simple())),
            on_update: None,
            on_cancel: None,
        }
    }

    #[must_use]
    pub fn with_clock(mut self, clock: TaskClock) -> Self {
        self.clock = clock;
        self
    }

    #[must_use]
    pub fn with_id_generator(mut self, id_gen: TaskIdGenerator) -> Self {
        self.id_gen = id_gen;
        self
    }

    #[must_use]
    pub fn with_on_update(mut self, hook: TaskUpdateHook) -> Self {
        self.on_update = Some(hook);
        self
    }

    #[must_use]
    pub fn with_on_cancel(mut self, hook: TaskCancelHook) -> Self {
        self.on_cancel = Some(hook);
        self
    }

    /// Transitions a task into `input_required` with pending `input_requests`.
    pub fn set_input_required(
        &self,
        task_id: &str,
        input_requests: Map<String, Value>,
        status_message: Option<String>,
    ) -> Result<TaskRecord, TaskError> {
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        let Some(task) = state.tasks.get_mut(task_id) else {
            return Err(TaskError::invalid_params(format!(
                "Unknown task: {task_id:?}"
            )));
        };
        task.status = TaskStatus::InputRequired;
        task.input_requests = Some(input_requests);
        if let Some(msg) = status_message {
            task.status_message = Some(msg);
        }
        task.last_updated_at_ms = (self.clock)();
        Ok(task.to_record())
    }

    /// Updates a working task's `statusMessage`.
    pub fn set_progress(
        &self,
        task_id: &str,
        status_message: impl Into<String>,
    ) -> Result<TaskRecord, TaskError> {
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        let Some(task) = state.tasks.get_mut(task_id) else {
            return Err(TaskError::invalid_params(format!(
                "Unknown task: {task_id:?}"
            )));
        };
        task.status_message = Some(status_message.into());
        task.last_updated_at_ms = (self.clock)();
        Ok(task.to_record())
    }

    /// Marks a task `completed` with its terminal tool result.
    pub fn complete(
        &self,
        task_id: &str,
        result: Map<String, Value>,
        status_message: Option<String>,
    ) -> Result<TaskRecord, TaskError> {
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        let Some(task) = state.tasks.get_mut(task_id) else {
            return Err(TaskError::invalid_params(format!(
                "Unknown task: {task_id:?}"
            )));
        };
        task.status = TaskStatus::Completed;
        task.input_requests = None;
        task.result = Some(result);
        if let Some(msg) = status_message {
            task.status_message = Some(msg);
        }
        task.last_updated_at_ms = (self.clock)();
        Ok(task.to_record())
    }

    /// Marks a task `failed` with a JSON-RPC error payload.
    pub fn fail(
        &self,
        task_id: &str,
        error: TaskErrorPayload,
        status_message: Option<String>,
    ) -> Result<TaskRecord, TaskError> {
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        let Some(task) = state.tasks.get_mut(task_id) else {
            return Err(TaskError::invalid_params(format!(
                "Unknown task: {task_id:?}"
            )));
        };
        task.status = TaskStatus::Failed;
        task.input_requests = None;
        task.error = Some(error);
        if let Some(msg) = status_message {
            task.status_message = Some(msg);
        }
        task.last_updated_at_ms = (self.clock)();
        Ok(task.to_record())
    }
}

#[async_trait]
impl TaskSet for MemoryTaskStore {
    async fn create(&self, req: TaskCreateRequest) -> Result<CreateTaskResult, TaskError> {
        let now_ms = (self.clock)();
        let args_canonical = canonical_object(&req.args);
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        state.prune_expired(now_ms);

        if let Some(ref key) = req.idempotency_key {
            if !key.is_empty() {
                let dedupe = format!("{}\0{}\0{}", req.caller, req.tool, key);
                if let Some(existing_id) = state.idempotency_index.get(&dedupe).cloned() {
                    if let Some(existing) = state.tasks.get(&existing_id) {
                        if existing.expires_at_ms > now_ms {
                            if existing.args_canonical != args_canonical {
                                return Err(TaskError::invalid_params(format!(
                                    "Idempotency key {key:?} was already used with different arguments"
                                )));
                            }
                            return Ok(CreateTaskResult {
                                result_type: "task".to_owned(),
                                task_id: existing.task_id.clone(),
                                status: TaskStatus::Working,
                                created_at: rfc3339_ms(existing.created_at_ms),
                                last_updated_at: rfc3339_ms(existing.last_updated_at_ms),
                                poll_interval_ms: Some(existing.poll_interval_ms),
                                ttl_ms: Some(existing.ttl_ms),
                                status_message: existing.status_message.clone(),
                            });
                        }
                    }
                }
            }
        }

        let poll_ms = if req.poll_interval_ms > 0 {
            req.poll_interval_ms
        } else {
            DEFAULT_TASK_POLL_INTERVAL_MS
        };
        let ttl_ms = if req.ttl_ms > 0 {
            req.ttl_ms
        } else {
            DEFAULT_TASK_TTL_MS
        };
        let task_id = (self.id_gen)();
        let stored = StoredTask {
            task_id: task_id.clone(),
            caller: req.caller.clone(),
            tool: req.tool.clone(),
            _operation: req.operation,
            args_canonical,
            idempotency_key: req.idempotency_key.clone().filter(|k| !k.is_empty()),
            status: TaskStatus::Working,
            created_at_ms: now_ms,
            last_updated_at_ms: now_ms,
            expires_at_ms: now_ms.saturating_add(ttl_ms),
            poll_interval_ms: poll_ms,
            ttl_ms,
            cancellable: req.cancellable,
            status_message: req.status_message.clone(),
            input_requests: None,
            _input_responses: None,
            result: None,
            error: None,
        };
        let created = CreateTaskResult {
            result_type: "task".to_owned(),
            task_id: stored.task_id.clone(),
            status: TaskStatus::Working,
            created_at: rfc3339_ms(stored.created_at_ms),
            last_updated_at: rfc3339_ms(stored.last_updated_at_ms),
            poll_interval_ms: Some(stored.poll_interval_ms),
            ttl_ms: Some(stored.ttl_ms),
            status_message: stored.status_message.clone(),
        };
        if let Some(ref key) = stored.idempotency_key {
            let dedupe = format!("{}\0{}\0{}", req.caller, req.tool, key);
            state.idempotency_index.insert(dedupe, task_id.clone());
        }
        state.tasks.insert(task_id, stored);
        Ok(created)
    }

    async fn get(&self, caller: &str, task_id: &str) -> Result<Option<TaskRecord>, TaskError> {
        let now_ms = (self.clock)();
        let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        state.prune_expired(now_ms);
        Ok(state
            .tasks
            .get(task_id)
            .filter(|t| t.caller == caller && t.expires_at_ms > now_ms)
            .map(StoredTask::to_record))
    }

    async fn update(
        &self,
        caller: &str,
        task_id: &str,
        input_responses: &Map<String, Value>,
    ) -> Result<TaskRecord, TaskError> {
        let now_ms = (self.clock)();
        let record = {
            let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
            state.prune_expired(now_ms);
            let Some(task) = state.tasks.get_mut(task_id) else {
                return Err(TaskError::invalid_params(format!(
                    "Unknown task: {task_id:?}"
                )));
            };
            if task.caller != caller || task.expires_at_ms <= now_ms {
                return Err(TaskError::invalid_params(format!(
                    "Unknown task: {task_id:?}"
                )));
            }
            if task.status != TaskStatus::InputRequired
                || task.input_requests.as_ref().is_none_or(Map::is_empty)
            {
                return Err(TaskError::invalid_params(format!(
                    "Task {task_id:?} is not awaiting input (status: {})",
                    task.status.as_str()
                )));
            }
            let pending = task.input_requests.as_ref().unwrap();
            for key in pending.keys() {
                if !input_responses.contains_key(key) {
                    return Err(TaskError::invalid_params(format!(
                        "Task {task_id:?} requires input response for {key:?}"
                    )));
                }
            }
            for key in input_responses.keys() {
                if !pending.contains_key(key) {
                    return Err(TaskError::invalid_params(format!(
                        "Task {task_id:?} did not request input {key:?}"
                    )));
                }
            }
            task._input_responses = Some(input_responses.clone());
            task.input_requests = None;
            task.status = TaskStatus::Working;
            task.last_updated_at_ms = now_ms;
            task.to_record()
        };

        if let Some(hook) = &self.on_update {
            hook(&record, input_responses)?;
        }

        let state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
        Ok(state
            .tasks
            .get(task_id)
            .map_or(record, StoredTask::to_record))
    }

    async fn cancel(&self, caller: &str, task_id: &str) -> Result<TaskRecord, TaskError> {
        let now_ms = (self.clock)();
        let (record, invoke_hook) = {
            let mut state = self.state.lock().unwrap_or_else(PoisonError::into_inner);
            state.prune_expired(now_ms);
            let Some(task) = state.tasks.get_mut(task_id) else {
                return Err(TaskError::invalid_params(format!(
                    "Unknown task: {task_id:?}"
                )));
            };
            if task.caller != caller || task.expires_at_ms <= now_ms {
                return Err(TaskError::invalid_params(format!(
                    "Unknown task: {task_id:?}"
                )));
            }
            if task.status == TaskStatus::Cancelled {
                return Ok(task.to_record());
            }
            if !task.cancellable {
                return Err(TaskError::invalid_params(format!(
                    "Task {task_id:?} cannot be cancelled"
                )));
            }
            if matches!(task.status, TaskStatus::Completed | TaskStatus::Failed) {
                return Err(TaskError::invalid_params(format!(
                    "Task {task_id:?} is already in terminal state {:?}",
                    task.status.as_str()
                )));
            }
            task.status = TaskStatus::Cancelled;
            task.input_requests = None;
            task.last_updated_at_ms = now_ms;
            (task.to_record(), true)
        };

        if invoke_hook {
            if let Some(hook) = &self.on_cancel {
                hook(&record)?;
            }
        }
        Ok(record)
    }
}

pub(crate) fn system_now_ms() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |d| u64::try_from(d.as_millis()).unwrap_or(u64::MAX))
}

pub(crate) fn rfc3339_ms(ms: u64) -> String {
    let seconds = ms / 1000;
    let millis = ms % 1000;
    let of_day = seconds % 86_400;
    let (year, month, day) =
        crate::civil::from_days(i64::try_from(seconds / 86_400).unwrap_or(i64::MAX));
    format!(
        "{year:04}-{month:02}-{day:02}T{:02}:{:02}:{:02}.{millis:03}Z",
        of_day / 3600,
        of_day % 3600 / 60,
        of_day % 60
    )
}
