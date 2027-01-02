//! The MCP Tasks extension's durable task set (SEP-2663, #1106): a
//! [`TaskSet`] over the API database's `@mcpTasks("tasks")` table, on
//! Postgres through the `postgres` feature's pool and on a SQLite file
//! through the `sqlite` feature's, as the idempotency store reaches them.
//!
//! It keeps the in-memory store's rules: a task belongs to the caller that
//! created it and is unknown to every other, it is unknown once its TTL
//! has passed, a repeated call with the same idempotency key returns the
//! live task it made (and is refused with other arguments), and the states
//! move as SEP-2663 says. Times are the store's clock, written into the
//! row, so every replica over the database reads one task alike.
//!
//! With the `@queue() @mcpTasks("work")` queue's descriptor
//! ([`SqlTaskSet::with_work_queue`]), the task's creation, its
//! `tasks/update` and its `tasks/cancel` each enqueue a work message
//! (`start`, `resume`, `cancel`) in the same transaction as the task's row,
//! which the generated worker claims ([`McpTaskWorker`]).
//!
//! On a `@tenantScoped` table ([`McpTaskTable::tenant`], #1269) a task is
//! its tenant's: every statement names the tenant the call runs as, and on
//! Postgres runs with `app.tenant_id` set, as the event set's do (#1166).
//! A call that runs as no tenant is refused. Another tenant's task is
//! unknown, the work message is stamped with the tenant as a
//! `@tenantScoped` queue's is, and its worker runs it in that tenant.

#![cfg_attr(not(any(feature = "postgres", feature = "sqlite")), allow(dead_code))]

use std::collections::HashMap;
use std::sync::{Arc, Mutex, PoisonError};

use async_trait::async_trait;
use serde_json::{json, Map, Value};

use super::json::canonical_object;
use super::sql::{int, optional, scoped, text, transaction, Database, Dialect};
use super::tasks::{
    rfc3339_ms, system_now_ms, CreateTaskResult, TaskCaller, TaskClock, TaskCreateRequest,
    TaskError, TaskErrorPayload, TaskRecord, TaskSet, TaskStatus, TaskToolConfig,
    DEFAULT_TASK_POLL_INTERVAL_MS, DEFAULT_TASK_TTL_MS,
};
use crate::orm::store::{SqlRow, SqlValue};
use crate::queue::QueueDefinition;
use crate::sql_text::quote_identifier as quote;

const INTERNAL_ERROR: i64 = -32603;

/// The most expired tasks one create deletes on its way.
const PRUNE_ON_CREATE: i64 = 100;

/// The column names of an `@mcpTasks("tasks")` table, as the SQL generator
/// writes the fields the loader adds to it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct McpTaskColumns {
    pub id: &'static str,
    pub caller_subject: &'static str,
    pub tool_name: &'static str,
    pub operation_key: &'static str,
    pub idempotency_key: &'static str,
    pub arguments_json: &'static str,
    pub status: &'static str,
    pub status_message: &'static str,
    pub input_requests_json: &'static str,
    pub input_responses_json: &'static str,
    pub result_json: &'static str,
    pub error_json: &'static str,
    pub poll_interval_ms: &'static str,
    pub expires_at: &'static str,
    pub created_at: &'static str,
    pub updated_at: &'static str,
    pub caller_json: &'static str,
}

/// An `@mcpTasks("tasks")` table: its SQL name and its columns', and the
/// column of its tenant when the table is a tenant's (#1269).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct McpTaskTable {
    pub table: &'static str,
    pub columns: McpTaskColumns,
    /// The tenant's column of a `@tenantScoped` table: a task belongs to
    /// the tenant of the call that made it, and no other tenant reads it.
    /// `None` for a table of the deployment.
    pub tenant: Option<&'static str>,
}

impl McpTaskTable {
    /// The table of a class named `McpTask`, with the loader's columns.
    pub const DEFAULT: McpTaskTable = McpTaskTable {
        table: "mcp_task",
        columns: McpTaskColumns {
            id: "id",
            caller_subject: "caller_subject",
            tool_name: "tool_name",
            operation_key: "operation_key",
            idempotency_key: "idempotency_key",
            arguments_json: "arguments_json",
            status: "status",
            status_message: "status_message",
            input_requests_json: "input_requests_json",
            input_responses_json: "input_responses_json",
            result_json: "result_json",
            error_json: "error_json",
            poll_interval_ms: "poll_interval_ms",
            expires_at: "expires_at",
            created_at: "created_at",
            updated_at: "updated_at",
            caller_json: "caller_json",
        },
        tenant: None,
    };
}

/// A step of the `@mcpTasks("work")` queue, its message's `action`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum McpTaskAction {
    /// Run a task tools/call created.
    Start,
    /// Run a task again with the input tasks/update answered.
    Resume,
    /// Stop a task tasks/cancel cancelled.
    Cancel,
    /// Delete the expired tasks.
    Prune,
}

impl McpTaskAction {
    /// The action as the queue's `action` column holds it.
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Start => "start",
            Self::Resume => "resume",
            Self::Cancel => "cancel",
            Self::Prune => "prune",
        }
    }

    /// The action `text` names.
    pub fn parse(text: &str) -> Option<Self> {
        match text {
            "start" => Some(Self::Start),
            "resume" => Some(Self::Resume),
            "cancel" => Some(Self::Cancel),
            "prune" => Some(Self::Prune),
            _ => None,
        }
    }
}

/// A task's row as the store reads it: what the worker runs a task from.
#[derive(Clone, Debug, PartialEq)]
pub struct McpTaskRow {
    pub task_id: String,
    pub caller: String,
    pub tool: String,
    pub operation: String,
    pub arguments: Map<String, Value>,
    pub idempotency_key: Option<String>,
    pub status: TaskStatus,
    pub status_message: Option<String>,
    pub input_requests: Option<Map<String, Value>>,
    pub input_responses: Option<Map<String, Value>>,
    pub result: Option<Map<String, Value>>,
    pub error: Option<TaskErrorPayload>,
    pub poll_interval_ms: u64,
    pub expires_at_ms: u64,
    pub created_at_ms: u64,
    pub updated_at_ms: u64,
    /// The principal the task's call was made as; `None` for a row that
    /// holds none, which the worker does not run.
    pub caller_principal: Option<TaskCaller>,
}

impl McpTaskRow {
    /// Whether the task's TTL has passed at `now_ms`.
    pub fn expired(&self, now_ms: u64) -> bool {
        self.expires_at_ms <= now_ms
    }

    /// Whether the task has ended: completed, failed or cancelled.
    pub fn terminal(&self) -> bool {
        matches!(
            self.status,
            TaskStatus::Completed | TaskStatus::Failed | TaskStatus::Cancelled
        )
    }

    fn ttl_ms(&self) -> u64 {
        self.expires_at_ms.saturating_sub(self.created_at_ms)
    }

    /// The task as `tasks/get` answers it.
    pub fn to_record(&self) -> TaskRecord {
        TaskRecord {
            task_id: self.task_id.clone(),
            status: self.status,
            created_at: rfc3339_ms(self.created_at_ms),
            last_updated_at: rfc3339_ms(self.updated_at_ms),
            poll_interval_ms: Some(self.poll_interval_ms),
            ttl_ms: Some(self.ttl_ms()),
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

    fn to_created(&self) -> CreateTaskResult {
        CreateTaskResult {
            result_type: "task".to_owned(),
            task_id: self.task_id.clone(),
            status: TaskStatus::Working,
            created_at: rfc3339_ms(self.created_at_ms),
            last_updated_at: rfc3339_ms(self.updated_at_ms),
            poll_interval_ms: Some(self.poll_interval_ms),
            ttl_ms: Some(self.ttl_ms()),
            status_message: self.status_message.clone(),
        }
    }
}

/// What a transition of a task's row does with it.
enum Transition {
    /// Leaves the row as it was read.
    Unchanged,
    /// Writes the row back, and enqueues the work action when there is one.
    Write(Option<McpTaskAction>),
}

/// What a create found or made.
enum Created {
    Existing(McpTaskRow),
    Inserted(McpTaskRow),
}

fn status_of(text: &str) -> Option<TaskStatus> {
    match text {
        "working" => Some(TaskStatus::Working),
        "input_required" => Some(TaskStatus::InputRequired),
        "completed" => Some(TaskStatus::Completed),
        "failed" => Some(TaskStatus::Failed),
        "cancelled" => Some(TaskStatus::Cancelled),
        _ => None,
    }
}

fn unknown(task_id: &str) -> TaskError {
    TaskError::invalid_params(format!("Unknown task: {task_id:?}"))
}

// internal is the internal error of a store's failure, which carries
// what failed: the endpoint logs it, once, and answers "Internal error"
// (#1170); a worker logs it as its message's failure.
fn internal(operation: &str, err: impl std::fmt::Display) -> TaskError {
    TaskError {
        code: INTERNAL_ERROR,
        message: format!("mcp tasks: {operation} failed: {err}"),
        data: None,
    }
}

fn object_of(text: Option<String>) -> Option<Map<String, Value>> {
    text.and_then(|t| match serde_json::from_str::<Value>(&t) {
        Ok(Value::Object(map)) => Some(map),
        _ => None,
    })
}

fn text_of_object(map: Option<&Map<String, Value>>) -> Option<String> {
    map.map(canonical_object)
}

/// A task's principal as its column holds it.
fn principal_json(principal: Option<&TaskCaller>) -> Option<String> {
    principal.and_then(|p| serde_json::to_string(p).ok())
}

/// The statements of a task set, with the dialect's placeholders. On a
/// tenant's table (#1269) each names the tenant too, as the event set's do
/// (#1166): the insert writes it, its value the insert's last, and every
/// WHERE matches it, its value after the WHERE's others and before a
/// LIMIT's. The sweep alone names none: it deletes every tenant's expired
/// tasks.
struct Statements {
    /// The live task of a caller, a tool and an idempotency key: caller,
    /// tool, key, now (tenant).
    find_idempotent: String,
    /// Inserts a task: id, caller, tool, operation, key, arguments,
    /// status, status message, poll interval, expires at, created at,
    /// updated at, caller principal (tenant).
    insert: String,
    /// A task's row: id (tenant).
    select: String,
    /// A task's row, held for the transaction: id (tenant).
    select_for_update: String,
    /// Writes a task's mutable columns: status, status message, input
    /// requests, input responses, result, error, updated at, id (tenant).
    update: String,
    /// Deletes up to a limit of the expired tasks a create meets, its
    /// tenant's on a tenant's table: now (tenant), limit.
    prune_own: String,
    /// Deletes up to a limit of the expired tasks, every tenant's: now,
    /// limit.
    prune: String,
    /// The tenant's column of the table, when it is a tenant's.
    tenant: Option<&'static str>,
}

impl Statements {
    fn new(t: &McpTaskTable, postgres: bool) -> Self {
        let d = Dialect { postgres };
        let table = quote(t.table);
        let c = &t.columns;
        let q = |name: &str| quote(name);
        let select_list = [
            d.read_uuid(&q(c.id)),
            q(c.caller_subject),
            q(c.tool_name),
            q(c.operation_key),
            q(c.idempotency_key),
            d.read_json(&q(c.arguments_json)),
            q(c.status),
            q(c.status_message),
            d.read_json(&q(c.input_requests_json)),
            d.read_json(&q(c.input_responses_json)),
            d.read_json(&q(c.result_json)),
            d.read_json(&q(c.error_json)),
            q(c.poll_interval_ms),
            d.read_time(&q(c.expires_at)),
            d.read_time(&q(c.created_at)),
            d.read_time(&q(c.updated_at)),
            d.read_json(&q(c.caller_json)),
        ]
        .join(", ");
        let (uuid, json, time) = (d.write_uuid(), d.write_json(), d.write_time());
        let lock = if postgres { " FOR UPDATE" } else { "" };
        // A tenant's column, the insert's last column and value and every
        // WHERE's last condition; on Postgres a uuid the text is cast to.
        let (tenant_column, tenant_value, tenant_and) = match t.tenant {
            Some(column) => (
                format!(", {}", q(column)),
                format!(", {uuid}"),
                format!(" AND {} = {uuid}", q(column)),
            ),
            None => Default::default(),
        };
        Self {
            find_idempotent: d.bind(format!(
                "SELECT {select_list} FROM {table} WHERE {} = ? AND {} = ? AND {} = ? AND {} > {time}{tenant_and} \
                 ORDER BY {} DESC LIMIT 1",
                q(c.caller_subject),
                q(c.tool_name),
                q(c.idempotency_key),
                q(c.expires_at),
                q(c.created_at),
            )),
            insert: d.bind(format!(
                "INSERT INTO {table} ({}, {}, {}, {}, {}, {}, {}, {}, {}, {}, {}, {}, {}{tenant_column}) \
                 VALUES ({uuid}, ?, ?, ?, ?, {json}, ?, ?, ?, {time}, {time}, {time}, {json}{tenant_value})",
                q(c.id),
                q(c.caller_subject),
                q(c.tool_name),
                q(c.operation_key),
                q(c.idempotency_key),
                q(c.arguments_json),
                q(c.status),
                q(c.status_message),
                q(c.poll_interval_ms),
                q(c.expires_at),
                q(c.created_at),
                q(c.updated_at),
                q(c.caller_json),
            )),
            select: d.bind(format!(
                "SELECT {select_list} FROM {table} WHERE {} = {uuid}{tenant_and}",
                q(c.id)
            )),
            select_for_update: d.bind(format!(
                "SELECT {select_list} FROM {table} WHERE {} = {uuid}{tenant_and}{lock}",
                q(c.id)
            )),
            update: d.bind(format!(
                "UPDATE {table} SET {} = ?, {} = ?, {} = {json}, {} = {json}, {} = {json}, {} = {json}, {} = {time} \
                 WHERE {} = {uuid}{tenant_and}",
                q(c.status),
                q(c.status_message),
                q(c.input_requests_json),
                q(c.input_responses_json),
                q(c.result_json),
                q(c.error_json),
                q(c.updated_at),
                q(c.id),
            )),
            prune_own: d.bind(format!(
                "DELETE FROM {table} WHERE {} IN (SELECT {} FROM {table} WHERE {} <= {time}{tenant_and} LIMIT ?)",
                q(c.id),
                q(c.id),
                q(c.expires_at),
            )),
            prune: d.bind(format!(
                "DELETE FROM {table} WHERE {} IN (SELECT {} FROM {table} WHERE {} <= {time} LIMIT ?)",
                q(c.id),
                q(c.id),
                q(c.expires_at),
            )),
            tenant: t.tenant,
        }
    }
}

/// The columns of a row as either dialect hands them over, before they
/// are read into a [`McpTaskRow`].
struct RawRow {
    id: String,
    caller: String,
    tool: String,
    operation: String,
    idempotency_key: Option<String>,
    arguments: Option<String>,
    status: String,
    status_message: Option<String>,
    input_requests: Option<String>,
    input_responses: Option<String>,
    result: Option<String>,
    error: Option<String>,
    poll_interval_ms: i64,
    expires_at_ms: u64,
    created_at_ms: u64,
    updated_at_ms: u64,
    caller_json: Option<String>,
}

fn task_of(
    rows: Result<Vec<RawRow>, crate::orm::Error>,
    d: Dialect,
    operation: &str,
) -> Result<Option<McpTaskRow>, TaskError> {
    // Keep each driver's original operation label on malformed rows.
    let decode = if d.postgres { "read" } else { operation };
    rows.and_then(optional)
        .map_err(|err| internal(operation, err))?
        .map(|raw| raw.into_row().map_err(|err| internal(decode, err)))
        .transpose()
}

impl RawRow {
    fn read(row: &SqlRow<'_>, d: Dialect) -> Result<Self, crate::orm::Error> {
        Ok(Self {
            id: row.get(0)?,
            caller: row.get(1)?,
            tool: row.get(2)?,
            operation: row.get(3)?,
            idempotency_key: row.get(4)?,
            arguments: row.get(5)?,
            status: row.get(6)?,
            status_message: row.get(7)?,
            input_requests: row.get(8)?,
            input_responses: row.get(9)?,
            result: row.get(10)?,
            error: row.get(11)?,
            poll_interval_ms: row.get(12)?,
            expires_at_ms: d.millis(row, 13)?,
            created_at_ms: d.millis(row, 14)?,
            updated_at_ms: d.millis(row, 15)?,
            caller_json: row.get(16)?,
        })
    }

    fn into_row(self) -> Result<McpTaskRow, String> {
        let status = status_of(&self.status)
            .ok_or_else(|| format!("task {} has the status {:?}", self.id, self.status))?;
        let error = match self.error {
            None => None,
            Some(text) => Some(
                serde_json::from_str::<TaskErrorPayload>(&text)
                    .map_err(|err| format!("task {}'s error does not read: {err}", self.id))?,
            ),
        };
        Ok(McpTaskRow {
            task_id: self.id,
            caller: self.caller,
            tool: self.tool,
            operation: self.operation,
            arguments: object_of(self.arguments).unwrap_or_default(),
            idempotency_key: self.idempotency_key,
            status,
            status_message: self.status_message,
            input_requests: object_of(self.input_requests),
            input_responses: object_of(self.input_responses),
            result: object_of(self.result),
            error,
            poll_interval_ms: u64::try_from(self.poll_interval_ms).unwrap_or(0),
            expires_at_ms: self.expires_at_ms,
            created_at_ms: self.created_at_ms,
            updated_at_ms: self.updated_at_ms,
            // A principal that does not read is none: the task fails.
            caller_principal: self
                .caller_json
                .and_then(|text| serde_json::from_str(&text).ok()),
        })
    }
}

/// The work message of `action` on `task_id`, as the queue's descriptor
/// writes its fields.
fn work_message(task_id: &str, action: McpTaskAction) -> Value {
    json!({"taskId": task_id, "action": action.as_str()})
}

/// The durable [`TaskSet`] over an `@mcpTasks("tasks")` table, on Postgres
/// or on a SQLite file.
#[derive(Clone)]
pub struct SqlTaskSet {
    db: Database,
    sql: Arc<Statements>,
    work: Option<Arc<QueueDefinition>>,
    clock: TaskClock,
    cancellable: Arc<Mutex<HashMap<String, bool>>>,
}

impl std::fmt::Debug for SqlTaskSet {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("SqlTaskSet").finish_non_exhaustive()
    }
}

impl SqlTaskSet {
    /// The task set on Postgres, over the pool of the API's database, in
    /// the table `names` names.
    #[cfg(feature = "postgres")]
    pub fn postgres(pool: crate::postgres::Pool, names: &McpTaskTable) -> Self {
        Self::of(Database::Postgres(pool), Statements::new(names, true))
    }

    /// The task set on the API's SQLite file (D116), in the table `names`
    /// names.
    #[cfg(feature = "sqlite")]
    pub fn sqlite(db: Arc<crate::orm::sqlite::Database>, names: &McpTaskTable) -> Self {
        Self::of(Database::Sqlite(db), Statements::new(names, false))
    }

    fn of(db: Database, sql: Statements) -> Self {
        Self {
            db,
            sql: Arc::new(sql),
            work: None,
            clock: Arc::new(system_now_ms),
            cancellable: Arc::new(Mutex::new(HashMap::new())),
        }
    }

    /// The set with the clock its times are read from.
    #[must_use]
    pub fn with_clock(mut self, clock: TaskClock) -> Self {
        self.clock = clock;
        self
    }

    /// The set that enqueues a message of the `@queue() @mcpTasks("work")`
    /// queue `definition` describes with each task it creates, resumes and
    /// cancels, in the same transaction.
    #[must_use]
    pub fn with_work_queue(mut self, definition: QueueDefinition) -> Self {
        self.work = Some(Arc::new(definition));
        self
    }

    /// The set with the `@mcp({ task })` configuration of each tool, by
    /// its name: whether `tasks/cancel` may cancel its tasks, which the
    /// table does not hold. A tool it does not name is cancellable unless
    /// a create of this set said otherwise.
    #[must_use]
    pub fn with_tool_configs<'a>(
        self,
        configs: impl IntoIterator<Item = (&'a str, &'a TaskToolConfig)>,
    ) -> Self {
        {
            let mut cancellable = self
                .cancellable
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            for (name, config) in configs {
                cancellable.insert(name.to_owned(), config.effective_cancellable());
            }
        }
        self
    }

    /// The set with the `@mcp({ task })` configuration of each tool of a
    /// generated router's tool table, its JSON (`router::mcp::TOOLS`).
    ///
    /// # Errors
    ///
    /// When `tools` is no JSON array of tools.
    pub fn with_tools_json(self, tools: &str) -> Result<Self, serde_json::Error> {
        #[derive(serde::Deserialize)]
        struct Tool {
            name: String,
            #[serde(default)]
            task: Option<TaskToolConfig>,
        }
        let tools: Vec<Tool> = serde_json::from_str(tools)?;
        Ok(self.with_tool_configs(
            tools
                .iter()
                .filter_map(|tool| Some((tool.name.as_str(), tool.task.as_ref()?))),
        ))
    }

    fn now(&self) -> u64 {
        (self.clock)()
    }

    /// The tenant a statement of `operation` names (#1269): the one the
    /// call runs as, on a tenant's table, refused when it runs as none, as
    /// the event set refuses one (#1166); none on a table of the
    /// deployment.
    fn tenant_for(&self, operation: &str) -> Result<Option<String>, TaskError> {
        if self.sql.tenant.is_none() {
            return Ok(None);
        }
        super::sql::current_tenant_id()
            .map(Some)
            .ok_or_else(|| internal(operation, "no tenant context: the tasks are a tenant's"))
    }

    /// A task's row whatever its caller and its TTL, or `None` for a task
    /// the table does not hold: what the worker runs it from. On a
    /// tenant's table it is a task of the tenant the call runs as, which
    /// for the worker is its message's (#1269).
    pub async fn load(&self, task_id: &str) -> Result<Option<McpTaskRow>, TaskError> {
        let tenant = self.tenant_for("get")?;
        if !self.valid_id(task_id) {
            return Ok(None);
        }
        let d = self.db.dialect();
        let rows = self
            .db
            .query(
                &self.sql.select,
                &scoped(vec![text(task_id)], tenant.as_deref()),
                tenant.as_deref(),
                move |row| RawRow::read(row, d),
            )
            .await;
        task_of(rows, d, "get")
    }

    /// Updates a working task's `statusMessage`. A task that has ended
    /// keeps its own.
    pub async fn set_progress(
        &self,
        task_id: &str,
        status_message: impl Into<String>,
    ) -> Result<TaskRecord, TaskError> {
        let message = status_message.into();
        let now = self.now();
        self.worker_transition(task_id, move |row| {
            row.status_message = Some(message);
            row.updated_at_ms = now;
            Ok(Transition::Write(None))
        })
        .await
    }

    /// Moves a working task into `input_required` with `input_requests`.
    pub async fn set_input_required(
        &self,
        task_id: &str,
        input_requests: Map<String, Value>,
        status_message: Option<String>,
    ) -> Result<TaskRecord, TaskError> {
        let now = self.now();
        self.worker_transition(task_id, move |row| {
            row.status = TaskStatus::InputRequired;
            row.input_requests = Some(input_requests);
            if let Some(message) = status_message {
                row.status_message = Some(message);
            }
            row.updated_at_ms = now;
            Ok(Transition::Write(None))
        })
        .await
    }

    /// Marks a task `completed` with its tool result. A task that has
    /// ended, cancelled among them, keeps its state.
    pub async fn complete(
        &self,
        task_id: &str,
        result: Map<String, Value>,
        status_message: Option<String>,
    ) -> Result<TaskRecord, TaskError> {
        let now = self.now();
        self.worker_transition(task_id, move |row| {
            row.status = TaskStatus::Completed;
            row.input_requests = None;
            row.result = Some(result);
            if let Some(message) = status_message {
                row.status_message = Some(message);
            }
            row.updated_at_ms = now;
            Ok(Transition::Write(None))
        })
        .await
    }

    /// Marks a task `failed` with a JSON-RPC error. A task that has ended
    /// keeps its state.
    pub async fn fail(
        &self,
        task_id: &str,
        error: TaskErrorPayload,
        status_message: Option<String>,
    ) -> Result<TaskRecord, TaskError> {
        let now = self.now();
        self.worker_transition(task_id, move |row| {
            row.status = TaskStatus::Failed;
            row.input_requests = None;
            row.error = Some(error);
            if let Some(message) = status_message {
                row.status_message = Some(message);
            }
            row.updated_at_ms = now;
            Ok(Transition::Write(None))
        })
        .await
    }

    /// Deletes up to `limit` tasks whose TTL has passed, and returns how
    /// many it deleted. On a tenant's table it sweeps every tenant's, on
    /// Postgres under the row-level security bypass a sweep runs with, as
    /// the idempotency keys' does (#1269).
    pub async fn prune(&self, limit: usize) -> Result<u64, TaskError> {
        let now = self.now();
        let limit = i64::try_from(limit).unwrap_or(i64::MAX);
        let failed = |err| internal("prune", err);
        let mut client = self.db.client().await.map_err(failed)?;
        let params = [self.db.dialect().time(now), int(limit)];
        if self.sql.tenant.is_none() || !self.db.postgres() {
            return client
                .db()
                .execute(&self.sql.prune, &params)
                .await
                .map_err(failed);
        }
        let tx = client.transaction().await.map_err(failed)?;
        tx.apply_system_bypass().await.map_err(failed)?;
        let deleted = tx.execute(&self.sql.prune, &params).await.map_err(failed)?;
        tx.commit().await.map_err(failed)?;
        Ok(deleted)
    }

    /// Enqueues a prune of the expired tasks on the work queue, which its
    /// worker runs; nothing without a work queue. A `@tenantScoped` queue
    /// takes the message in the tenant the call runs as, and refuses one
    /// of none, as it does any message (#923); the prune it starts sweeps
    /// every tenant's tasks all the same.
    pub async fn enqueue_prune(&self) -> Result<(), TaskError> {
        let Some(work) = &self.work else {
            return Ok(());
        };
        let message = json!({"taskId": uuid::Uuid::nil().to_string(), "action": "prune"});
        let failed = |err| internal("enqueue prune", err);
        let mut client = self.db.client().await.map_err(failed)?;
        // A held SQLite write keeps the queue on the task's connection
        // and in its tenant scope. Postgres inserts directly on the pool.
        if self.db.postgres() {
            return client
                .db()
                .enqueue(work, &message, std::time::Duration::ZERO)
                .await
                .map_err(|err| internal("enqueue prune", err));
        }
        let tx = client.transaction().await.map_err(failed)?;
        tx.db()
            .enqueue(work, &message, std::time::Duration::ZERO)
            .await
            .map_err(|err| internal("enqueue prune", err))?;
        tx.commit().await.map_err(failed)
    }

    fn valid_id(&self, task_id: &str) -> bool {
        if self.db.postgres() {
            uuid::Uuid::parse_str(task_id).is_ok()
        } else {
            !task_id.is_empty()
        }
    }

    /// A transition the worker makes: refused for an unknown task, and
    /// none at all for a task that has ended.
    async fn worker_transition(
        &self,
        task_id: &str,
        change: impl FnOnce(&mut McpTaskRow) -> Result<Transition, TaskError> + Send + 'static,
    ) -> Result<TaskRecord, TaskError> {
        let row = self
            .transition(task_id, move |row| {
                if row.terminal() {
                    return Ok(Transition::Unchanged);
                }
                change(row)
            })
            .await?;
        row.map(|row| row.to_record())
            .ok_or_else(|| unknown(task_id))
    }

    async fn transition(
        &self,
        task_id: &str,
        change: impl FnOnce(&mut McpTaskRow) -> Result<Transition, TaskError> + Send + 'static,
    ) -> Result<Option<McpTaskRow>, TaskError> {
        let tenant = self.tenant_for("update")?;
        if !self.valid_id(task_id) {
            return Ok(None);
        }
        let failed = |err| internal("update", err);
        let tenant = tenant.as_deref();
        let d = self.db.dialect();
        let mut client = self.db.client().await.map_err(failed)?;
        let tx = transaction(&mut client, tenant).await.map_err(failed)?;
        // SELECT FOR UPDATE on Postgres, the file's IMMEDIATE writer on
        // SQLite. A refused transition drops the transaction untouched.
        let rows = tx
            .query(
                &self.sql.select_for_update,
                &scoped(vec![text(task_id)], tenant),
                |row| RawRow::read(row, d),
            )
            .await;
        let Some(mut row) = task_of(rows, d, "update")? else {
            return Ok(None);
        };
        let Transition::Write(action) = change(&mut row)? else {
            return Ok(Some(row));
        };
        let error = row
            .error
            .as_ref()
            .map(serde_json::to_string)
            .transpose()
            .map_err(|err| internal("update", err))?;
        let params = scoped(
            vec![
                text(row.status.as_str()),
                SqlValue::Text(row.status_message.clone()),
                SqlValue::Text(text_of_object(row.input_requests.as_ref())),
                SqlValue::Text(text_of_object(row.input_responses.as_ref())),
                SqlValue::Text(text_of_object(row.result.as_ref())),
                SqlValue::Text(error),
                d.time(row.updated_at_ms),
                text(task_id),
            ],
            tenant,
        );
        tx.execute(&self.sql.update, &params)
            .await
            .map_err(failed)?;
        if let (Some(work), Some(action)) = (&self.work, action) {
            tx.db()
                .enqueue(
                    work,
                    &work_message(task_id, action),
                    std::time::Duration::ZERO,
                )
                .await
                .map_err(|err| internal("update", err))?;
        }
        tx.commit().await.map_err(failed)?;
        Ok(Some(row))
    }

    /// The idempotency check, insert, and work message share one
    /// transaction. On SQLite the held write also holds the task's tenant.
    async fn insert(
        &self,
        row: McpTaskRow,
        now: u64,
        tenant: Option<&str>,
    ) -> Result<Created, TaskError> {
        let failed = |err| internal("create", err);
        let mut client = self.db.client().await.map_err(failed)?;
        let tx = transaction(&mut client, tenant).await.map_err(failed)?;
        let d = self.db.dialect();
        if let Some(key) = &row.idempotency_key {
            if d.postgres {
                // One create of a tenant's caller's key at a time.
                // Text holds no NUL, so the parts are a JSON array.
                let lock = match tenant {
                    Some(tenant) => json!([row.caller, row.tool, key, tenant]),
                    None => json!([row.caller, row.tool, key]),
                };
                tx.execute(
                    "SELECT pg_advisory_xact_lock(hashtext($1))",
                    &[text(lock.to_string())],
                )
                .await
                .map_err(failed)?;
            }
            let params = scoped(
                vec![text(&row.caller), text(&row.tool), text(key), d.time(now)],
                tenant,
            );
            let rows = tx
                .query(&self.sql.find_idempotent, &params, |row| {
                    RawRow::read(row, d)
                })
                .await;
            if let Some(existing) = task_of(rows, d, "create")? {
                tx.commit().await.map_err(failed)?;
                return Ok(Created::Existing(existing));
            }
        }
        let mut prune = scoped(vec![d.time(now)], tenant);
        prune.push(int(PRUNE_ON_CREATE));
        tx.execute(&self.sql.prune_own, &prune)
            .await
            .map_err(failed)?;
        let params = scoped(
            vec![
                text(&row.task_id),
                text(&row.caller),
                text(&row.tool),
                text(&row.operation),
                SqlValue::Text(row.idempotency_key.clone()),
                text(canonical_object(&row.arguments)),
                text(row.status.as_str()),
                SqlValue::Text(row.status_message.clone()),
                int(i64::try_from(row.poll_interval_ms).unwrap_or(i64::MAX)),
                d.time(row.expires_at_ms),
                d.time(row.created_at_ms),
                d.time(row.updated_at_ms),
                SqlValue::Text(principal_json(row.caller_principal.as_ref())),
            ],
            tenant,
        );
        tx.execute(&self.sql.insert, &params)
            .await
            .map_err(failed)?;
        if let Some(work) = &self.work {
            let message = work_message(&row.task_id, McpTaskAction::Start);
            tx.db()
                .enqueue(work, &message, std::time::Duration::ZERO)
                .await
                .map_err(|err| internal("create", err))?;
        }
        tx.commit().await.map_err(failed)?;
        Ok(Created::Inserted(row))
    }
}

#[async_trait]
impl TaskSet for SqlTaskSet {
    async fn create(&self, req: TaskCreateRequest) -> Result<CreateTaskResult, TaskError> {
        // A task is kept in the tenant of the call that makes it (#1269).
        let tenant = self.tenant_for("create")?;
        let now = self.now();
        let args_canonical = canonical_object(&req.args);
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
        self.cancellable
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .entry(req.tool.clone())
            .or_insert(req.cancellable);
        let key = req.idempotency_key.clone().filter(|k| !k.is_empty());
        let row = McpTaskRow {
            task_id: uuid::Uuid::new_v4().to_string(),
            caller: req.caller,
            tool: req.tool,
            operation: req.operation,
            arguments: req.args,
            idempotency_key: key.clone(),
            status: TaskStatus::Working,
            status_message: req.status_message,
            input_requests: None,
            input_responses: None,
            result: None,
            error: None,
            poll_interval_ms: poll_ms,
            expires_at_ms: now.saturating_add(ttl_ms),
            created_at_ms: now,
            updated_at_ms: now,
            caller_principal: req.caller_principal,
        };
        let created = self.insert(row, now, tenant.as_deref()).await?;
        match created {
            Created::Inserted(row) => Ok(row.to_created()),
            Created::Existing(existing) => {
                if canonical_object(&existing.arguments) != args_canonical {
                    let key = key.unwrap_or_default();
                    return Err(TaskError::invalid_params(format!(
                        "Idempotency key {key:?} was already used with different arguments"
                    )));
                }
                Ok(existing.to_created())
            }
        }
    }

    async fn get(&self, caller: &str, task_id: &str) -> Result<Option<TaskRecord>, TaskError> {
        let now = self.now();
        Ok(self
            .load(task_id)
            .await?
            .filter(|row| row.caller == caller && !row.expired(now))
            .map(|row| row.to_record()))
    }

    async fn update(
        &self,
        caller: &str,
        task_id: &str,
        input_responses: &Map<String, Value>,
    ) -> Result<TaskRecord, TaskError> {
        let now = self.now();
        let (caller, id, responses) = (
            caller.to_owned(),
            task_id.to_owned(),
            input_responses.clone(),
        );
        let row = self
            .transition(task_id, move |row| {
                if row.caller != caller || row.expired(now) {
                    return Err(unknown(&id));
                }
                let pending = match row.input_requests.as_ref() {
                    Some(pending)
                        if row.status == TaskStatus::InputRequired && !pending.is_empty() =>
                    {
                        pending
                    }
                    _ => {
                        return Err(TaskError::invalid_params(format!(
                            "Task {id:?} is not awaiting input (status: {})",
                            row.status.as_str()
                        )))
                    }
                };
                if let Some(key) = pending.keys().find(|key| !responses.contains_key(*key)) {
                    return Err(TaskError::invalid_params(format!(
                        "Task {id:?} requires input response for {key:?}"
                    )));
                }
                if let Some(key) = responses.keys().find(|key| !pending.contains_key(*key)) {
                    return Err(TaskError::invalid_params(format!(
                        "Task {id:?} did not request input {key:?}"
                    )));
                }
                row.input_responses = Some(responses);
                row.input_requests = None;
                row.status = TaskStatus::Working;
                row.updated_at_ms = now;
                Ok(Transition::Write(Some(McpTaskAction::Resume)))
            })
            .await?;
        row.map(|row| row.to_record())
            .ok_or_else(|| unknown(task_id))
    }

    async fn cancel(&self, caller: &str, task_id: &str) -> Result<TaskRecord, TaskError> {
        let now = self.now();
        let (caller, id) = (caller.to_owned(), task_id.to_owned());
        let cancellable = self.cancellable.clone();
        let row = self
            .transition(task_id, move |row| {
                if row.caller != caller || row.expired(now) {
                    return Err(unknown(&id));
                }
                if row.status == TaskStatus::Cancelled {
                    return Ok(Transition::Unchanged);
                }
                let allowed = cancellable
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner)
                    .get(&row.tool)
                    .copied()
                    .unwrap_or(true);
                if !allowed {
                    return Err(TaskError::invalid_params(format!(
                        "Task {id:?} cannot be cancelled"
                    )));
                }
                if matches!(row.status, TaskStatus::Completed | TaskStatus::Failed) {
                    return Err(TaskError::invalid_params(format!(
                        "Task {id:?} is already in terminal state {:?}",
                        row.status.as_str()
                    )));
                }
                row.status = TaskStatus::Cancelled;
                row.input_requests = None;
                row.updated_at_ms = now;
                Ok(Transition::Write(Some(McpTaskAction::Cancel)))
            })
            .await?;
        row.map(|row| row.to_record())
            .ok_or_else(|| unknown(task_id))
    }
}

/// What runs a task's tool call for the `@mcpTasks("work")` worker: the
/// call's outcome, as `tools/call` would have answered it, or a JSON-RPC
/// error. [`McpTaskProgress`] reports progress and asks for input, and
/// says when the task was cancelled.
#[async_trait]
pub trait McpTaskRunner: Send + Sync {
    /// Runs `task`, whose `input_responses` hold the answers of a resume,
    /// as `caller`: the principal its call was made as, with the
    /// permissions it runs with, never more than the call held.
    async fn run(
        &self,
        task: &McpTaskRow,
        caller: &TaskCaller,
        progress: &McpTaskProgress,
    ) -> Result<McpTaskOutcome, TaskErrorPayload>;
}

/// The runner of a server whose implementation supplies none: each task
/// it starts fails, saying so.
#[derive(Clone, Copy, Debug, Default)]
pub struct NoMcpTaskRunner;

#[async_trait]
impl McpTaskRunner for NoMcpTaskRunner {
    async fn run(
        &self,
        task: &McpTaskRow,
        _caller: &TaskCaller,
        _progress: &McpTaskProgress,
    ) -> Result<McpTaskOutcome, TaskErrorPayload> {
        Err(TaskErrorPayload {
            code: INTERNAL_ERROR,
            message: format!(
                "the server runs no task of {}: its implementation supplies no task runner",
                task.tool
            ),
            data: None,
        })
    }
}

/// What a run of a task came to.
#[derive(Clone, Debug, PartialEq)]
pub enum McpTaskOutcome {
    /// The tool's result, as `tools/call` answers it: its `content`, and
    /// its `structuredContent` and `isError` when it has them.
    Completed(Map<String, Value>),
    /// The task waits for the client's answers to these requests, which a
    /// `tasks/update` sends and a resume runs it with.
    InputRequired {
        input_requests: Map<String, Value>,
        status_message: Option<String>,
    },
}

/// A running task's link back to its row: its progress, and whether a
/// client cancelled it.
pub struct McpTaskProgress {
    tasks: SqlTaskSet,
    task_id: String,
    /// The tenant the task runs in (#1269), which a report made from a
    /// task the runner spawned still names.
    tenant: Option<crate::tenancy::TenantContext>,
}

impl McpTaskProgress {
    /// What `fut` gives, run in the task's tenant.
    async fn in_tenant<F: std::future::Future>(&self, fut: F) -> F::Output {
        match &self.tenant {
            Some(tenant) => crate::tenancy::scope_tenant(tenant.clone(), fut).await,
            None => fut.await,
        }
    }

    /// Sets the task's `statusMessage`.
    pub async fn report(&self, status_message: impl Into<String>) -> Result<(), TaskError> {
        self.in_tenant(self.tasks.set_progress(&self.task_id, status_message))
            .await
            .map(|_| ())
    }

    /// Whether the task was cancelled, or expired, since it started: a
    /// runner stops when it is.
    pub async fn cancelled(&self) -> Result<bool, TaskError> {
        let now = self.tasks.now();
        Ok(self
            .in_tenant(self.tasks.load(&self.task_id))
            .await?
            .is_none_or(|row| row.status == TaskStatus::Cancelled || row.expired(now)))
    }
}

/// The handler of the `@queue() @mcpTasks("work")` queue's messages, which
/// a generated worker runs in the runtime's claim loop: `start` and
/// `resume` run the task's tool call through the runner and record its
/// outcome, `cancel` leaves the cancelled task as it is, and `prune`
/// deletes the expired tasks. A task that has ended, or expired, runs
/// nothing; one whose run is cancelled keeps its cancellation. A runner's
/// error fails the task, and an error of the store's fails the message,
/// which the queue retries.
///
/// A message of a `@tenantScoped` queue is handled in its tenant, which
/// the worker loop restores from the claim (#923), so the task is read,
/// run and recorded there (#1269); on a tenant's table a message of no
/// tenant fails, as any call of none does.
#[derive(Clone)]
pub struct McpTaskWorker {
    tasks: SqlTaskSet,
    runner: Arc<dyn McpTaskRunner>,
    holds: Option<Arc<dyn McpTaskPermissions>>,
    prune_limit: usize,
    check_interval: std::time::Duration,
}

/// How often a running task is looked at for a cancellation by default.
pub const DEFAULT_TASK_CHECK_INTERVAL: std::time::Duration = std::time::Duration::from_secs(1);

/// The permissions a task's subject holds now, which the worker narrows a
/// task's recorded permissions to: a role revoked since the call takes its
/// permissions from the task too.
#[async_trait]
pub trait McpTaskPermissions: Send + Sync {
    /// The permissions `subject` holds now; `None` when it cannot tell,
    /// and the task runs with the permissions its call held. It is asked
    /// in the task's tenant ([`crate::tenancy::current_tenant`]), where
    /// the task has one (#1269). An error fails the task with it, and
    /// nothing runs.
    async fn current(&self, subject: &str) -> Result<Option<Vec<String>>, crate::BoxError>;

    /// Whether the subject is a guest now (#1360), who reads less than a
    /// member. A task whose caller was one asks nothing.
    async fn guest(&self, _subject: &str) -> Result<bool, crate::BoxError> {
        Ok(false)
    }
}

/// The permissions a task's subject holds now by the identity runtime's
/// store (D50): those of the roles the user holds (#1106), which a
/// generated server that signs its users in with the identity runtime
/// narrows each task to. A user gone is an error, so their task does not
/// run.
///
/// A task of a tenant (#1269) is narrowed to the roles its user holds in
/// that tenant, as a request at the tenant's host is. A tenant that is
/// gone, and a user who is no longer its member, are errors too: the task
/// fails with the reason and runs nothing.
///
/// The permissions of a user an external issuer signs in (#1323) are their
/// token's, which the store does not hold: their task runs with the ones
/// its call held, once the user is neither gone, disabled nor waiting for
/// approval, and still a member of the task's tenant.
#[cfg(feature = "identity")]
#[derive(Clone)]
pub struct IdentityTaskPermissions {
    store: Arc<dyn crate::identity::Store>,
}

#[cfg(feature = "identity")]
impl IdentityTaskPermissions {
    /// The permissions `store`'s users hold.
    pub fn new(store: Arc<dyn crate::identity::Store>) -> Self {
        Self { store }
    }
}

#[cfg(feature = "identity")]
impl std::fmt::Debug for IdentityTaskPermissions {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("IdentityTaskPermissions")
            .finish_non_exhaustive()
    }
}

#[cfg(feature = "identity")]
#[async_trait]
impl McpTaskPermissions for IdentityTaskPermissions {
    async fn current(&self, subject: &str) -> Result<Option<Vec<String>>, crate::BoxError> {
        let external = self.store.has_external_identities();
        if external {
            let user = self
                .store
                .find_credential(subject)
                .await
                .map_err(|err| format!("the user {subject}: {err}"))?
                .user;
            if user.disabled {
                return Err(format!("the user {subject} is disabled").into());
            }
            if user.pending {
                return Err(format!("the user {subject} waits for approval").into());
            }
        }
        let roles = match crate::tenancy::current_tenant() {
            // The task's tenant, as authentication resolves a request's
            // caller in one: its membership, then its roles there.
            Some(tenant) if self.store.has_tenancy() => {
                let tenant = tenant.tenant_id();
                let found = self
                    .store
                    .resolve_tenant_by_key(tenant)
                    .await
                    .map_err(|err| format!("the task's tenant {tenant}: {err}"))?;
                if found.is_none() {
                    return Err(format!("the task's tenant {tenant} is gone").into());
                }
                if self.store.has_tenant_members()
                    && !self
                        .store
                        .is_tenant_member(tenant, subject)
                        .await
                        .map_err(|err| format!("the membership of {subject}: {err}"))?
                {
                    return Err(format!(
                        "{subject} is no longer a member of the task's tenant {tenant}"
                    )
                    .into());
                }
                if external {
                    return Ok(None);
                }
                self.store
                    .user_roles_in_tenant(tenant, subject)
                    .await
                    .map_err(|err| format!("the roles of {subject}: {err}"))?
            }
            _ if external => return Ok(None),
            _ => self
                .store
                .user_roles(subject)
                .await
                .map_err(|err| format!("the roles of {subject}: {err}"))?,
        };
        let mut permissions: Vec<String> = Vec::new();
        for role in roles {
            for permission in role.permissions {
                if !permissions.contains(&permission) {
                    permissions.push(permission);
                }
            }
        }
        Ok(Some(permissions))
    }

    async fn guest(&self, subject: &str) -> Result<bool, crate::BoxError> {
        let tenant = crate::tenancy::current_tenant();
        let tenant = tenant.as_ref().filter(|_| self.store.has_tenancy());
        let standing = self
            .store
            .standing(tenant.map(|tenant| tenant.tenant_id()), subject)
            .await
            .map_err(|err| format!("whether {subject} is a guest: {err}"))?;
        Ok(standing.guest)
    }
}

/// The permissions a task runs with: those of `recorded` that `current`
/// covers, and those of `current` that `recorded` covers, as a route's
/// permissions are checked. Never more than either.
pub fn narrow_task_permissions(recorded: &[String], current: &[String]) -> Vec<String> {
    let mut out: Vec<String> = Vec::new();
    for p in recorded {
        if crate::auth::has_any_permission(current, std::slice::from_ref(p)) && !out.contains(p) {
            out.push(p.clone());
        }
    }
    for p in current {
        if crate::auth::has_any_permission(recorded, std::slice::from_ref(p)) && !out.contains(p) {
            out.push(p.clone());
        }
    }
    out
}

impl std::fmt::Debug for McpTaskWorker {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("McpTaskWorker").finish_non_exhaustive()
    }
}

/// A message of the `@mcpTasks("work")` queue, as its descriptor reads it.
#[derive(Clone, Debug, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct McpTaskWork {
    pub task_id: String,
    pub action: String,
}

impl McpTaskWorker {
    /// The worker of `tasks` that runs each task through `runner`.
    pub fn new(tasks: SqlTaskSet, runner: Arc<dyn McpTaskRunner>) -> Self {
        Self {
            tasks,
            runner,
            holds: None,
            prune_limit: 500,
            check_interval: DEFAULT_TASK_CHECK_INTERVAL,
        }
    }

    /// The worker that looks at a running task every `interval`, and stops
    /// its run once it is cancelled, expired or gone, recording nothing.
    #[must_use]
    pub fn with_check_interval(mut self, interval: std::time::Duration) -> Self {
        self.check_interval = interval;
        self
    }

    /// The worker that narrows each task's permissions to those its
    /// subject holds now ([`narrow_task_permissions`]).
    #[must_use]
    pub fn with_current_permissions(mut self, holds: Arc<dyn McpTaskPermissions>) -> Self {
        self.holds = Some(holds);
        self
    }

    /// The tasks it records into.
    pub fn tasks(&self) -> &SqlTaskSet {
        &self.tasks
    }

    /// Handles one message: `Ok` completes it, an error fails it.
    pub async fn handle(&self, work: McpTaskWork) -> Result<(), crate::BoxError> {
        let Some(action) = McpTaskAction::parse(&work.action) else {
            return Err(format!("mcp task work: unknown action {:?}", work.action).into());
        };
        match action {
            McpTaskAction::Prune => {
                self.tasks.prune(self.prune_limit).await.map_err(boxed)?;
                Ok(())
            }
            McpTaskAction::Cancel => Ok(()),
            McpTaskAction::Start | McpTaskAction::Resume => self.run(&work.task_id).await,
        }
    }

    async fn run(&self, task_id: &str) -> Result<(), crate::BoxError> {
        let now = self.tasks.now();
        let Some(task) = self.tasks.load(task_id).await.map_err(boxed)? else {
            return Ok(());
        };
        if task.status != TaskStatus::Working || task.expired(now) {
            return Ok(());
        }
        // A task runs as its call was made, with no more permissions than
        // the call held; a row that records no principal does not run.
        let Some(recorded) = task.caller_principal.clone() else {
            let error = TaskErrorPayload {
                code: INTERNAL_ERROR,
                message: "the task records no caller principal, so it does not run".to_owned(),
                data: None,
            };
            self.tasks.fail(task_id, error, None).await.map_err(boxed)?;
            return Ok(());
        };
        let mut caller = recorded;
        if let (Some(holds), false) = (&self.holds, caller.subject.is_empty()) {
            let current = match holds.current(&caller.subject).await {
                Ok(current) if !caller.guest => holds.guest(&caller.subject).await.map(|guest| {
                    caller.guest = guest;
                    current
                }),
                held => held,
            };
            match current {
                Ok(Some(current)) => {
                    caller.permissions = narrow_task_permissions(&caller.permissions, &current);
                }
                Ok(None) => {}
                // A subject that cannot be looked up, a user gone among
                // them, runs nothing.
                Err(err) => {
                    let error = TaskErrorPayload {
                        code: INTERNAL_ERROR,
                        message: format!(
                            "the permissions the task's caller holds now could not be read, so it does not run: {err}"
                        ),
                        data: None,
                    };
                    self.tasks.fail(task_id, error, None).await.map_err(boxed)?;
                    return Ok(());
                }
            }
        }
        let progress = McpTaskProgress {
            tasks: self.tasks.clone(),
            task_id: task_id.to_owned(),
            tenant: crate::tenancy::current_tenant(),
        };
        // The run stops once the task is cancelled, expires or is gone, and
        // what it would have answered is not recorded.
        let run = self.runner.run(&task, &caller, &progress);
        let ended = async {
            loop {
                tokio::time::sleep(self.check_interval).await;
                match self.tasks.load(task_id).await {
                    Ok(Some(row))
                        if row.status == TaskStatus::Working && !row.expired(self.tasks.now()) => {}
                    Ok(_) => break,
                    Err(_) => {}
                }
            }
        };
        let outcome = tokio::select! {
            outcome = run => outcome,
            () = ended => return Ok(()),
        };
        match outcome {
            Ok(McpTaskOutcome::Completed(result)) => {
                self.tasks
                    .complete(task_id, result, None)
                    .await
                    .map_err(boxed)?;
            }
            Ok(McpTaskOutcome::InputRequired {
                input_requests,
                status_message,
            }) => {
                self.tasks
                    .set_input_required(task_id, input_requests, status_message)
                    .await
                    .map_err(boxed)?;
            }
            Err(error) => {
                self.tasks.fail(task_id, error, None).await.map_err(boxed)?;
            }
        }
        Ok(())
    }
}

fn boxed(err: TaskError) -> crate::BoxError {
    err.message.into()
}
