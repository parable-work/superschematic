//! Direct-route `@autonomy` gating, single-gating over `/api/mcp` (`McpGated`),
//! D194 grant-authenticator refusal of agent run tokens, `{ table, key }`
//! inbound messages, and `@notifier("channelTrust")` trust narrowing (#612, #622).

#![cfg(feature = "sqlite")]

use std::collections::{BTreeMap, HashMap};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::SystemTime;

use async_trait::async_trait;
use axum::body::Bytes;
use axum::extract::{Extension, Path as AxumPath};
use axum::response::IntoResponse;
use axum::routing::post;
use axum::{Json, Router};
use http::{Method, StatusCode};
use serde_json::{json, Value};
use superschematic_http_runtime::access::IssueGrant;
use superschematic_http_runtime::mcp::{EndpointOptions, Mount, MCP_PATH};
use superschematic_http_runtime::orm::agents::{AgentRunRequest, Agents, OperationClass};
use superschematic_http_runtime::orm::rowfeatures::RowRef;
use superschematic_http_runtime::orm::sqlite::{rusqlite, Database, Tables};
use superschematic_http_runtime::orm::store::{Store, StoreGrants};
use superschematic_http_runtime::orm::{Definition, Error as OrmError};
use superschematic_http_runtime::providers::{
    providers_from, ConfigValue, ProviderDefinition, ProviderInstance, ProvidersOptions,
    RuntimeInterface, SandboxCost, SandboxInstance, SandboxProvider, SandboxSpec, SandboxState,
    SandboxStatus,
};
use superschematic_http_runtime::queue::QueueDefinition;
use superschematic_http_runtime::{
    check_route_gate, handle, request_ids, Authenticator, BoxError, McpGated, OperationInfo,
    Principal, PrincipalKind, QueryValues, RouteAutonomy, RouteControls, RouteGate,
};

struct TempDir(PathBuf);

impl TempDir {
    fn new() -> Self {
        let path = std::env::temp_dir().join(format!(
            "superschematic-route-gate-{}-{}",
            std::process::id(),
            uuid::Uuid::new_v4().simple()
        ));
        std::fs::create_dir_all(&path).expect("create temp dir");
        Self(path)
    }

    fn path(&self) -> &Path {
        &self.0
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

#[derive(Clone, Default)]
struct CaptureSandbox {
    tokens: Arc<Mutex<Vec<String>>>,
}

impl CaptureSandbox {
    fn last_token(&self) -> String {
        self.tokens
            .lock()
            .unwrap()
            .last()
            .cloned()
            .expect("sandbox received AGENT_RUN_TOKEN")
    }
}

#[async_trait]
impl SandboxProvider for CaptureSandbox {
    async fn start(&self, spec: &SandboxSpec) -> Result<SandboxInstance, BoxError> {
        if let Some(secret) = spec.secrets.get("AGENT_RUN_TOKEN") {
            self.tokens.lock().unwrap().push(secret.reveal().to_owned());
        }
        let id = format!("sbx-{}", self.tokens.lock().unwrap().len());
        Ok(SandboxInstance {
            id,
            started_at: SystemTime::now(),
        })
    }

    async fn status(&self, id: &str) -> Result<SandboxStatus, BoxError> {
        Ok(SandboxStatus {
            id: id.to_owned(),
            state: SandboxState::Running,
            exit_code: None,
            detail: None,
        })
    }

    async fn cancel(&self, _id: &str) -> Result<(), BoxError> {
        Ok(())
    }

    async fn cost(&self, id: &str) -> Result<SandboxCost, BoxError> {
        Ok(SandboxCost {
            id: id.to_owned(),
            wall_seconds: 0.0,
            cpu_seconds: 0.0,
            amount: None,
        })
    }
}

struct ColSpec {
    name: &'static str,
    column: &'static str,
    key: bool,
    auto: bool,
    json: bool,
    boolean: bool,
    timestamp: bool,
    required: bool,
}

fn col(name: &'static str, column: &'static str) -> ColSpec {
    ColSpec {
        name,
        column,
        key: false,
        auto: false,
        json: false,
        boolean: false,
        timestamp: false,
        required: false,
    }
}

fn key_col(name: &'static str, column: &'static str, auto: bool) -> ColSpec {
    ColSpec {
        name,
        column,
        key: true,
        auto,
        json: false,
        boolean: false,
        timestamp: false,
        required: true,
    }
}

fn json_col(name: &'static str, column: &'static str) -> ColSpec {
    ColSpec {
        name,
        column,
        key: false,
        auto: false,
        json: true,
        boolean: false,
        timestamp: false,
        required: false,
    }
}

fn bool_col(name: &'static str, column: &'static str) -> ColSpec {
    ColSpec {
        name,
        column,
        key: false,
        auto: false,
        json: false,
        boolean: true,
        timestamp: false,
        required: false,
    }
}

fn time_col(name: &'static str, column: &'static str) -> ColSpec {
    ColSpec {
        name,
        column,
        key: false,
        auto: false,
        json: false,
        boolean: false,
        timestamp: true,
        required: false,
    }
}

fn table_json(name: &str, table: &str, cols: &[ColSpec], extra: Value) -> Value {
    let quoted_cols = cols
        .iter()
        .map(|c| format!("\"{}\"", c.column))
        .collect::<Vec<_>>()
        .join(", ");
    let col_defs: Vec<Value> = cols
        .iter()
        .map(|c| {
            json!({
                "name": c.name,
                "column": c.column,
                "field": c.name,
                "qualified": format!("{table}.{}", c.column),
                "key": c.key,
                "auto": c.auto,
                "json": c.json,
                "boolean": c.boolean,
                "timestamp": c.timestamp,
                "required": c.required,
                "filter": ["eq", "ne", "gt", "gte", "lt", "lte", "in", "isNull", "isNotNull"],
            })
        })
        .collect();
    let mut obj = json!({
        "name": name,
        "table": table,
        "key": "id",
        "columns": col_defs,
        "statements": {
            "columns": quoted_cols,
            "qualifiedColumns": cols.iter().map(|c| format!("{table}.\"{}\"", c.column)).collect::<Vec<_>>().join(", "),
            "getOne": format!("SELECT {quoted_cols} FROM {table} WHERE id = ?1"),
            "findOne": format!("SELECT %s FROM {table}%s%s LIMIT 1"),
            "findMany": format!("SELECT %s FROM {table}%s%s%s"),
            "count": format!("SELECT COUNT(*) FROM {table}%s"),
            "insert": format!("INSERT INTO {table} (%s) VALUES (%s) RETURNING %s"),
            "update": format!("UPDATE {table} SET %s WHERE id = ?%d"),
            "returning": format!(" RETURNING {quoted_cols}"),
            "updateMany": format!("UPDATE {table} SET %s%s"),
            "delete": format!("DELETE FROM {table} WHERE id = ?1"),
        }
    });
    if let (Some(map), Some(extra_map)) = (obj.as_object_mut(), extra.as_object()) {
        for (k, v) in extra_map {
            map.insert(k.clone(), v.clone());
        }
    }
    obj
}

#[path = "route_gate/run_auth.rs"]
mod run_auth;

fn definition_json() -> Value {
    json!({
        "dialect": "sqlite",
        "clauses": {
            "eq": "%s = ?%d",
            "ne": "%s != ?%d",
            "gt": "%s > ?%d",
            "gte": "%s >= ?%d",
            "lt": "%s < ?%d",
            "lte": "%s <= ?%d",
            "ilike": "%s LIKE ?%d ESCAPE '\\'",
            "in": "%s IN (%s)",
            "noneOf": "(%s IN (%s)) IS NOT TRUE",
            "isNull": "%s IS NULL",
            "isNotNull": "%s IS NOT NULL",
            "search": "%s LIKE ?%d ESCAPE '\\'",
            "exists": "EXISTS (%s)",
            "notExists": "NOT EXISTS (%s)",
            "set": "%s = ?%d",
            "setNull": "%s = NULL",
            "pageKey": "page_key.%s",
            "placeholder": "?%d",
            "default": "",
            "or": " OR ",
            "group": "(%s)",
            "where": " WHERE ",
            "and": " AND ",
            "orderBy": " ORDER BY ",
            "orderTerm": "%s %s",
            "limit": " LIMIT %d",
            "offset": " OFFSET %d",
            "changed": "(%s) IS DISTINCT FROM (%s)",
            "never": "FALSE",
            "null": "NULL"
        },
        "defaultLimit": 100,
        "tables": [
            table_json("Agent", "agent", &[
                key_col("id", "id", true),
                col("name", "name"),
                col("purpose", "purpose"),
                col("instructions", "instructions"),
                col("task", "task"),
                col("role", "role"),
                json_col("tools", "tools"),
                json_col("credentials", "credentials"),
                col("model", "model"),
                col("modelSlot", "model_slot"),
                col("sandboxSlot", "sandbox_slot"),
                col("image", "image"),
                json_col("command", "command"),
                json_col("limits", "limits"),
                bool_col("inbound", "inbound"),
                col("_version", "_version"),
            ], json!({ "agents": "definitions" })),
            table_json("AgentRun", "agent_run", &[
                key_col("id", "id", true),
                col("agent", "agent"),
                col("agentName", "agent_name"),
                col("definitionVersion", "definition_version"),
                col("trigger", "trigger"),
                col("triggerTable", "trigger_table"),
                col("triggerKey", "trigger_key"),
                json_col("event", "event"),
                json_col("input", "input"),
                col("requestedBy", "requested_by"),
                col("requestedByKind", "requested_by_kind"),
                col("actingForKind", "acting_for_kind"),
                col("actingFor", "acting_for"),
                col("actingForTable", "acting_for_table"),
                col("trust", "trust"),
                json_col("targets", "targets"),
                json_col("grants", "grants"),
                col("instance", "instance"),
                col("sandboxSlot", "sandbox_slot"),
                col("modelSlot", "model_slot"),
                col("status", "status"),
                col("outcome", "outcome"),
                col("detail", "detail"),
                col("attempts", "attempts"),
                col("turns", "turns"),
                col("reads", "reads"),
                col("writes", "writes"),
                col("messagesSent", "messages_sent"),
                col("approvals", "approvals"),
                col("untrusted", "untrusted"),
                col("inputTokens", "input_tokens"),
                col("outputTokens", "output_tokens"),
                col("cost", "cost"),
                json_col("credentialUses", "credential_uses"),
                json_col("untrustedCalls", "untrusted_calls"),
                json_col("transcript", "transcript"),
                col("transcriptObject", "transcript_object"),
                time_col("transcriptPrunedAt", "transcript_pruned_at"),
                time_col("createdAt", "created_at"),
                time_col("startedAt", "started_at"),
                time_col("endedAt", "ended_at"),
            ], json!({ "agents": "runs" })),
            table_json("AgentPolicy", "agent_policy", &[
                key_col("id", "id", true),
                col("agent", "agent"),
                col("operation", "operation"),
                col("operationClass", "operation_class"),
                col("mode", "mode"),
                col("permission", "permission"),
            ], json!({ "agents": "policies" })),
            table_json("AgentApproval", "agent_approval", &[
                key_col("id", "id", true),
                col("summary", "summary"),
                col("agent", "agent"),
                col("run", "run"),
                col("operation", "operation"),
                col("operationClass", "operation_class"),
                json_col("params", "params"),
                col("paramsHash", "params_hash"),
                col("permission", "permission"),
                col("state", "state"),
                time_col("requestedAt", "requested_at"),
                col("decidedBy", "decided_by"),
                time_col("decidedAt", "decided_at"),
                col("decidedVia", "decided_via"),
                time_col("usedAt", "used_at"),
                time_col("expiresAt", "expires_at"),
            ], json!({ "agents": "approvals" })),
            table_json("AgentControl", "agent_control", &[
                key_col("id", "id", true),
                col("agent", "agent"),
                bool_col("paused", "paused"),
                col("pausedReason", "paused_reason"),
                time_col("pausedAt", "paused_at"),
                col("pausedBy", "paused_by"),
                col("budgetLimit", "budget_limit"),
                col("warnAt", "warn_at"),
            ], json!({ "agents": "controls" })),
            table_json("AccessGrant", "access_grant", &[
                key_col("id", "id", true),
                col("holder", "holder"),
                col("holderKind", "holder_kind"),
                col("role", "role"),
                col("targetType", "target_type"),
                col("targetId", "target_id"),
                time_col("startsAt", "starts_at"),
                time_col("endsAt", "ends_at"),
                col("endsWhenField", "ends_when_field"),
                col("endsWhenState", "ends_when_state"),
                time_col("revokedAt", "revoked_at"),
                col("tokenHash", "token_hash"),
                time_col("createdAt", "created_at"),
            ], json!({ "access": "grants" })),
            table_json("UserRole", "user_role", &[
                key_col("id", "id", true),
                col("name", "name"),
                json_col("permissions", "permissions"),
                json_col("reaches", "reaches"),
            ], json!({ "access": "roles" })),
            table_json("ChannelTrust", "channel_trust", &[
                key_col("id", "id", true),
                col("channelKind", "channel_kind"),
                col("level", "level"),
                json_col("permissions", "permissions"),
            ], json!({ "notifier": "channelTrust" })),
            table_json("CustomInbound", "custom_inbound", &[
                key_col("id", "id", false),
                col("body", "body"),
                col("trust", "trust"),
                col("via", "via"),
            ], json!({})),
            table_json("Task", "task", &[
                key_col("id", "id", false),
                col("title", "title"),
            ], json!({})),
            table_json("Invoice", "invoice", &[
                key_col("id", "id", false),
                col("amount", "amount"),
            ], json!({})),
            table_json("Customer", "customer", &[
                key_col("id", "id", false),
                col("name", "name"),
            ], json!({ "party": { "title": "name" } })),
        ]
    })
}

fn test_definition() -> &'static Definition {
    let def = Definition::parse(&definition_json().to_string()).expect("parse test definition");
    Box::leak(Box::new(def))
}

fn requests_queue_def() -> QueueDefinition {
    let text = json!({
        "name": "AgentRunRequest",
        "table": "agent_run_request_queue",
        "retries": 3,
        "backoffSeconds": 10,
        "maxBackoffSeconds": 60,
        "leaseSeconds": 60,
        "retainSeconds": 0,
        "fields": [
            {"name": "step", "column": "step"},
            {"name": "agent", "column": "agent"},
            {"name": "trigger", "column": "trigger"},
            {"name": "subjectTable", "column": "subject_table"},
            {"name": "subjectKey", "column": "subject_key"},
            {"name": "targets", "column": "targets", "json": true},
            {"name": "event", "column": "event", "json": true},
            {"name": "input", "column": "input", "json": true},
            {"name": "requestedBy", "column": "requested_by", "json": true},
            {"name": "actingFor", "column": "acting_for", "json": true},
            {"name": "party", "column": "party", "json": true},
            {"name": "message", "column": "message", "json": true},
            {"name": "grant", "column": "grant"},
            {"name": "run", "column": "run"},
            {"name": "ask", "column": "ask", "json": true}
        ],
        "statements": {
            "insert": "INSERT INTO agent_run_request_queue",
            "dueIn": "now()",
            "expire": "UPDATE agent_run_request_queue SET state = 'dead' WHERE attempts > $1",
            "claim": "SELECT id FROM agent_run_request_queue LIMIT $1",
            "complete": "DELETE FROM agent_run_request_queue WHERE id = $1 AND claim_token = $2",
            "fail": "UPDATE agent_run_request_queue SET state = 'ready' WHERE id = $1 AND claim_token = $2",
            "extend": "UPDATE agent_run_request_queue SET updated_at = now() WHERE id = $1 AND claim_token = $2",
            "release": "UPDATE agent_run_request_queue SET state = 'ready' WHERE id = $1 AND claim_token = $2",
            "prune": "DELETE FROM agent_run_request_queue WHERE state = 'done'"
        },
        "sqliteStatements": {
            "insert": "INSERT INTO agent_run_request_queue",
            "dueIn": "strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (?1) || ' seconds')",
            "expire": "UPDATE agent_run_request_queue SET state = 'dead' WHERE attempts > ?1",
            "claim": "SELECT id, claim_token, attempts, step, agent, trigger, subject_table, subject_key, targets, event, input, requested_by, acting_for, party, message, grant, run, ask FROM agent_run_request_queue LIMIT ?1",
            "complete": "DELETE FROM agent_run_request_queue WHERE id = ?1 AND claim_token = ?2",
            "fail": "UPDATE agent_run_request_queue SET state = 'ready' WHERE id = ?1 AND claim_token = ?2",
            "extend": "UPDATE agent_run_request_queue SET updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now') WHERE id = ?1 AND claim_token = ?2",
            "release": "UPDATE agent_run_request_queue SET state = 'ready' WHERE id = ?1 AND claim_token = ?2",
            "prune": "DELETE FROM agent_run_request_queue WHERE state = 'done'",
            "due": "SELECT 1 FROM agent_run_request_queue WHERE state = 'ready' LIMIT 1"
        }
    });
    QueueDefinition::parse(&text.to_string()).expect("parse queue def")
}

const DDL: &str = r#"
CREATE TABLE agent (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    name TEXT NOT NULL,
    purpose TEXT,
    instructions TEXT,
    task TEXT,
    role TEXT NOT NULL,
    tools TEXT,
    credentials TEXT,
    model TEXT,
    model_slot TEXT,
    sandbox_slot TEXT,
    image TEXT,
    command TEXT,
    limits TEXT,
    inbound INTEGER NOT NULL DEFAULT 0,
    _version INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE agent_run (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    agent TEXT NOT NULL,
    agent_name TEXT NOT NULL,
    definition_version INTEGER NOT NULL DEFAULT 1,
    trigger TEXT NOT NULL,
    trigger_table TEXT,
    trigger_key TEXT,
    event TEXT,
    input TEXT,
    requested_by TEXT,
    requested_by_kind TEXT,
    acting_for_kind TEXT,
    acting_for TEXT,
    acting_for_table TEXT,
    trust TEXT,
    targets TEXT,
    grants TEXT,
    instance TEXT,
    sandbox_slot TEXT,
    model_slot TEXT,
    status TEXT NOT NULL DEFAULT 'queued',
    outcome TEXT,
    detail TEXT,
    attempts INTEGER NOT NULL DEFAULT 0,
    turns INTEGER NOT NULL DEFAULT 0,
    reads INTEGER NOT NULL DEFAULT 0,
    writes INTEGER NOT NULL DEFAULT 0,
    messages_sent INTEGER NOT NULL DEFAULT 0,
    approvals INTEGER NOT NULL DEFAULT 0,
    untrusted INTEGER NOT NULL DEFAULT 0,
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cost INTEGER NOT NULL DEFAULT 0,
    credential_uses TEXT,
    untrusted_calls TEXT,
    transcript TEXT,
    transcript_object TEXT,
    transcript_pruned_at TEXT,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    started_at TEXT,
    ended_at TEXT
);
CREATE TABLE agent_policy (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    agent TEXT,
    operation TEXT,
    operation_class TEXT,
    mode TEXT NOT NULL,
    permission TEXT
);
CREATE TABLE agent_approval (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    summary TEXT NOT NULL,
    agent TEXT NOT NULL,
    run TEXT,
    operation TEXT NOT NULL,
    operation_class TEXT NOT NULL,
    params TEXT NOT NULL,
    params_hash TEXT NOT NULL,
    permission TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending',
    requested_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    decided_by TEXT,
    decided_at TEXT,
    decided_via TEXT,
    used_at TEXT,
    expires_at TEXT
);
CREATE TABLE agent_control (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    agent TEXT,
    paused INTEGER NOT NULL DEFAULT 0,
    paused_reason TEXT,
    paused_at TEXT,
    paused_by TEXT,
    budget_limit INTEGER,
    warn_at INTEGER
);
CREATE TABLE access_grant (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    holder TEXT NOT NULL,
    holder_kind TEXT NOT NULL,
    role TEXT NOT NULL,
    target_type TEXT NOT NULL,
    target_id TEXT NOT NULL,
    starts_at TEXT NOT NULL,
    ends_at TEXT,
    ends_when_field TEXT,
    ends_when_state TEXT,
    revoked_at TEXT,
    token_hash TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE TABLE user_role (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    name TEXT NOT NULL,
    permissions TEXT,
    reaches TEXT
);
CREATE TABLE channel_trust (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    channel_kind TEXT NOT NULL,
    level TEXT NOT NULL,
    permissions TEXT
);
CREATE TABLE custom_inbound (
    id TEXT PRIMARY KEY,
    body TEXT NOT NULL,
    trust TEXT NOT NULL,
    via TEXT NOT NULL
);
CREATE TABLE task (
    id TEXT PRIMARY KEY,
    title TEXT NOT NULL
);
CREATE TABLE invoice (
    id TEXT PRIMARY KEY,
    amount INTEGER NOT NULL
);
CREATE TABLE customer (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL
);
CREATE TABLE agent_run_request_queue (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    state TEXT NOT NULL DEFAULT 'ready',
    due_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    attempts INTEGER NOT NULL DEFAULT 0,
    claim_token TEXT,
    claim_expires_at TEXT,
    last_error TEXT,
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    step TEXT,
    agent TEXT,
    trigger TEXT,
    subject_table TEXT,
    subject_key TEXT,
    targets TEXT,
    event TEXT,
    input TEXT,
    requested_by TEXT,
    acting_for TEXT,
    party TEXT,
    message TEXT,
    grant TEXT,
    run TEXT,
    ask TEXT
);
"#;

fn setup_agents() -> (TempDir, Arc<Database>, Store, Agents, CaptureSandbox) {
    let dir = TempDir::new();
    let path = dir.path().join("agents.sqlite");
    rusqlite::Connection::open(&path)
        .and_then(|conn| conn.execute_batch(DDL))
        .expect("apply sqlite ddl");
    let db = Arc::new(Database::open(&path).expect("open sqlite db"));
    let tables = Tables::new(Arc::clone(&db), || Ok(test_definition()));
    let store = Store::from(tables);
    let sandbox = CaptureSandbox::default();
    let sandboxed = sandbox.clone();
    let providers = providers_from(ProvidersOptions {
        slots: BTreeMap::from([("sandbox".to_owned(), "sandbox".to_owned())]),
        config: BTreeMap::from([(
            "sandbox".to_owned(),
            ConfigValue::Text("capture".to_owned()),
        )]),
        definitions: vec![ProviderDefinition::new(
            "capture",
            RuntimeInterface::Sandbox,
            move |_, _| Ok(ProviderInstance::Sandbox(Arc::new(sandboxed.clone()))),
        )],
        manifests: BTreeMap::new(),
    })
    .expect("build providers");
    let agents = Agents::new(
        store.clone(),
        requests_queue_def(),
        "http://127.0.0.1/api/agents",
    )
    .expect("create agents")
    .with_providers(Arc::new(providers));
    (dir, db, store, agents, sandbox)
}

const PAY_INVOICE: OperationInfo = OperationInfo {
    namespace: "invoices",
    name: "payInvoice",
    method: "POST",
    path: "/api/invoices/{id}/pay",
    requires_auth: true,
    permissions: &["invoices.pay"],
    require_ownership: false,
    manual: false,
    rate_limit: None,
    body_limit: None,
    service: None,
};

const OPERATIONS: &[OperationInfo] = &[PAY_INVOICE];

fn approve_pending(db: &Database) -> String {
    db.write(|conn| -> Result<String, OrmError> {
        let id: String = conn
            .query_row(
                "SELECT id FROM agent_approval WHERE state = 'pending' ORDER BY rowid DESC LIMIT 1",
                [],
                |row| row.get(0),
            )
            .map_err(|e| OrmError::Database(e.to_string()))?;
        conn.execute(
            "UPDATE agent_approval SET state = 'approved', decided_by = 'user-1', decided_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now') WHERE id = ?1",
            [&id],
        )
        .map_err(|e| OrmError::Database(e.to_string()))?;
        conn.execute("UPDATE agent_run SET status = 'running'", [])
            .map_err(|e| OrmError::Database(e.to_string()))?;
        Ok(id)
    })
    .expect("approve pending approval")
}

#[tokio::test]
async fn direct_route_autonomy_gating_and_single_gate_over_mcp() {
    let (_dir, db, store, agents, sandbox) = setup_agents();

    db.write(|conn| -> Result<(), OrmError> {
        conn.execute(
            "INSERT INTO user_role (id, name, permissions, reaches) VALUES ('role-1', 'worker', '[\"invoices.pay\",\"invoices.read\"]', '[]')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO agent (id, name, role, sandbox_slot, inbound, _version) VALUES ('agent-1', 'payer', 'worker', 'sandbox', 0, 1)",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO agent_control (id, paused) VALUES ('ctrl-global', 0)",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO invoice (id, amount) VALUES ('inv-1', 50), ('inv-2', 75), ('inv-9', 99)",
            [],
        )
        .unwrap();
        Ok(())
    })
    .unwrap();

    agents
        .handle(AgentRunRequest {
            step: Some("start".to_owned()),
            agent: Some("payer".to_owned()),
            trigger: Some("principal".to_owned()),
            subject_table: Some("Invoice".to_owned()),
            subject_key: Some("inv-1".to_owned()),
            targets: Some(vec![
                RowRef::new("Invoice", "inv-1"),
                RowRef::new("Invoice", "inv-2"),
                RowRef::new("Invoice", "inv-9"),
            ]),
            ..AgentRunRequest::default()
        })
        .await
        .expect("start agent run");

    let token = sandbox.last_token();

    // D194: plain StoreGrants must refuse agent run tokens directly (401 / None).
    let store_grants = StoreGrants::new(store.clone()).expect("store grants");
    let raw_req = http::Request::builder()
        .method(Method::POST)
        .uri("/api/invoices/inv-1/pay")
        .header("authorization", format!("Bearer {token}"))
        .body(())
        .unwrap();
    let (parts, ()) = raw_req.into_parts();
    let d194 = store_grants
        .authenticate(&parts)
        .await
        .expect_err("D194: plain StoreGrants must refuse agent run tokens");
    assert_eq!(d194.status, 401);

    // Build generated-router-equivalent direct route handler wired with agents.authenticator + agents.route_gate.
    let auth: Arc<dyn Authenticator> =
        Arc::new(agents.authenticator(None).expect("agent authenticator"));
    let route_gate: Arc<dyn RouteGate> = agents.route_gate();
    let handler_calls = Arc::new(AtomicUsize::new(0));

    let calls_ref = Arc::clone(&handler_calls);
    let gate_ref = Arc::clone(&route_gate);
    let pay_handler = post(
        move |AxumPath(id): AxumPath<String>,
              Extension(principal): Extension<Principal>,
              mcp_gated: Option<Extension<McpGated>>,
              body: Bytes| {
            let calls_ref = Arc::clone(&calls_ref);
            let gate_ref = Arc::clone(&gate_ref);
            async move {
                let decoded: Value = serde_json::from_slice(&body).unwrap_or_else(|_| json!({}));
                let mut path_params = HashMap::new();
                path_params.insert("id".to_owned(), id.clone());
                let query = QueryValues::new(Vec::new());
                if let Some(refused) = check_route_gate(
                    Some(&gate_ref),
                    mcp_gated.is_some(),
                    Some(&principal),
                    RouteAutonomy {
                        operation: "invoices.payInvoice",
                        method: "POST",
                        class: Some("moneyMovement"),
                        mode: None,
                    },
                    &path_params,
                    &query,
                    Some(&decoded),
                    None,
                )
                .await
                {
                    return refused;
                }
                calls_ref.fetch_add(1, Ordering::SeqCst);
                Json(json!({ "data": { "paid": id, "amount": decoded["amount"] }, "meta": {} }))
                    .into_response()
            }
        },
    );

    let api_router = Router::new()
        .route(
            "/api/invoices/{id}/pay",
            RouteControls::under(false)
                .authorize(Arc::clone(&auth), &["invoices.pay"])
                .apply(pay_handler),
        )
        .layer(axum::middleware::from_fn(request_ids));

    // Mount /api/mcp with CallGate = agents.mcp_gate() over api_router.
    let tools = json!([{
        "name": "pay_invoice",
        "title": "Pay invoice",
        "description": "Pays an invoice.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "id": { "type": "string" },
                "amount": { "type": "number" }
            },
            "required": ["id", "amount"]
        },
        "annotations": { "readOnlyHint": false },
        "_meta": { "invocationPolicy": "auto" },
        "operation": "invoices.payInvoice",
        "autonomy": { "class": "moneyMovement" },
        "arguments": [
            { "key": "id", "in": "path", "name": "id" },
            { "key": "amount", "in": "body", "name": "amount" }
        ]
    }])
    .to_string();

    let mcp_router = Mount {
        api: "billing-api",
        version: "1.0.0",
        requires_auth: true,
        tools: &tools,
        operations: OPERATIONS,
        routes: api_router.clone(),
        checks: None,
        manual_routes: false,
        authenticator: Some(Arc::clone(&auth)),
        service_authenticator: None,
        transport: false,
    }
    .router(&EndpointOptions::default().with_call_gate(agents.mcp_gate()))
    .expect("mount mcp router");

    let send_direct = |path: &str, body: Value| {
        let router = api_router.clone();
        let token = token.clone();
        let path = path.to_owned();
        async move {
            let req = http::Request::builder()
                .method(Method::POST)
                .uri(path)
                .header("authorization", format!("Bearer {token}"))
                .header("content-type", "application/json")
                .body(Bytes::from(body.to_string()))
                .unwrap();
            let resp = handle(&router, req).await;
            let status = resp.status();
            let json: Value = serde_json::from_slice(resp.body()).unwrap_or(Value::Null);
            (status, json)
        }
    };

    // 1. Direct call with moneyMovement -> 428 approval_required.
    let (status, body) = send_direct("/api/invoices/inv-1/pay", json!({ "amount": 50 })).await;
    assert_eq!(status, StatusCode::PRECONDITION_REQUIRED, "body={body}");
    assert_eq!(body["code"], "approval_required");
    assert_eq!(handler_calls.load(Ordering::SeqCst), 0);

    // 2. Approve and retry with exact same params -> 200 OK.
    approve_pending(&db);
    let (status, body) = send_direct("/api/invoices/inv-1/pay", json!({ "amount": 50 })).await;
    assert_eq!(status, StatusCode::OK, "body={body}");
    assert_eq!(handler_calls.load(Ordering::SeqCst), 1);

    // 3. Direct call with changed body param -> 428 approval_required again.
    let (status, body) = send_direct("/api/invoices/inv-1/pay", json!({ "amount": 75 })).await;
    assert_eq!(status, StatusCode::PRECONDITION_REQUIRED, "body={body}");
    assert_eq!(body["code"], "approval_required");
    assert_eq!(handler_calls.load(Ordering::SeqCst), 1);

    // 4. Approve for inv-1/75, then call with changed path param inv-2/75 -> 428 again.
    approve_pending(&db);
    let (status, body) = send_direct("/api/invoices/inv-2/pay", json!({ "amount": 75 })).await;
    assert_eq!(status, StatusCode::PRECONDITION_REQUIRED, "body={body}");
    assert_eq!(body["code"], "approval_required");
    assert_eq!(handler_calls.load(Ordering::SeqCst), 1);

    // Clear inv-1/75 approval and reset run status before testing MCP.
    db.write(|conn| -> Result<(), OrmError> {
        conn.execute("DELETE FROM agent_approval", []).unwrap();
        conn.execute("UPDATE agent_run SET status = 'running'", [])
            .unwrap();
        Ok(())
    })
    .unwrap();

    // 5. Over /api/mcp: CallGate gates once; once approved, McpGated prevents route_gate
    // from double-gating the single-use approval.
    let send_mcp = |id_num: i64, args: Value| {
        let router = mcp_router.clone();
        let token = token.clone();
        async move {
            let rpc = json!({
                "jsonrpc": "2.0",
                "id": id_num,
                "method": "tools/call",
                "params": {
                    "name": "pay_invoice",
                    "arguments": args
                }
            });
            let req = http::Request::builder()
                .method(Method::POST)
                .uri(MCP_PATH)
                .header("authorization", format!("Bearer {token}"))
                .header("content-type", "application/json")
                .header("accept", "application/json, text/event-stream")
                .body(Bytes::from(rpc.to_string()))
                .unwrap();
            let resp = handle(&router, req).await;
            let status = resp.status();
            let raw = std::str::from_utf8(resp.body()).unwrap().to_owned();
            let payload = raw
                .lines()
                .find_map(|line| line.strip_prefix("data: "))
                .unwrap_or(&raw);
            let json: Value = serde_json::from_str(payload).unwrap_or(Value::Null);
            (status, json)
        }
    };

    let (status, rpc1) = send_mcp(1, json!({ "id": "inv-9", "amount": 99 })).await;
    assert_eq!(status, StatusCode::OK, "rpc1={rpc1}");
    assert_eq!(rpc1["result"]["isError"], Value::Bool(true), "rpc1={rpc1}");
    let err_text = rpc1["result"]["content"][0]["text"].as_str().unwrap_or("");
    assert!(
        err_text.contains("approval_required"),
        "expected approval_required in MCP error, got: {err_text}"
    );
    assert_eq!(handler_calls.load(Ordering::SeqCst), 1);

    // Approve that single approval -> MCP call must succeed without double-gating!
    approve_pending(&db);
    let (status, rpc2) = send_mcp(2, json!({ "id": "inv-9", "amount": 99 })).await;
    assert_eq!(status, StatusCode::OK, "rpc2={rpc2}");
    assert_ne!(
        rpc2["result"]["isError"],
        Value::Bool(true),
        "MCP call should succeed on single approval without double-gating: {rpc2}"
    );
    assert_eq!(handler_calls.load(Ordering::SeqCst), 2);
}

#[tokio::test]
async fn inbound_table_key_message_and_channel_trust_narrowing() {
    let (_dir, db, _store, agents, sandbox) = setup_agents();

    db.write(|conn| -> Result<(), OrmError> {
        conn.execute(
            "INSERT INTO agent_control (id, paused) VALUES ('ctrl-global', 0)",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO user_role (id, name, permissions, reaches) VALUES ('role-1', 'worker', '[\"tasks.write\",\"tasks.read\"]', '[]')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO agent (id, name, role, sandbox_slot, inbound, _version) VALUES ('agent-in', 'concierge', 'worker', 'sandbox', 1, 1)",
            [],
        )
        .unwrap();
        conn.execute("INSERT INTO customer (id, name) VALUES ('party-1', 'Alice')", [])
            .unwrap();
        conn.execute("INSERT INTO task (id, title) VALUES ('task-1', 'Check pump')", [])
            .unwrap();
        conn.execute(
            "INSERT INTO custom_inbound (id, body, trust, via) VALUES ('cmsg-1', 'Please update task 1', 'verified', 'email')",
            [],
        )
        .unwrap();
        conn.execute(
            "INSERT INTO channel_trust (id, channel_kind, level, permissions) VALUES ('ct-email', 'email', 'low', '[]')",
            [],
        )
        .unwrap();
        Ok(())
    })
    .unwrap();

    // Issue a real party grant on Task:task-1.
    let issued = db
        .write(|conn| -> Result<_, OrmError> {
            let repos = superschematic_http_runtime::orm::sqlite::Repositories::new(
                conn,
                test_definition(),
            )?;
            superschematic_http_runtime::access::sqlite::issue_grant(
                &repos,
                &IssueGrant {
                    holder: "party-1".to_owned(),
                    holder_kind: PrincipalKind::Party,
                    role: "worker".to_owned(),
                    target_type: "Task".to_owned(),
                    target_id: "task-1".to_owned(),
                    starts_at: None,
                    ends_at: None,
                    ends_when: None,
                },
            )
        })
        .expect("issue party grant");
    let grant_id = issued.grant["id"].as_str().unwrap().to_owned();

    // Start inbound run using { table, key } message ref.
    agents
        .handle(AgentRunRequest {
            step: Some("start".to_owned()),
            trigger: Some("inbound".to_owned()),
            party: Some(RowRef::new("Customer", "party-1")),
            grant: Some(grant_id),
            message: Some(json!({ "table": "CustomInbound", "key": "cmsg-1" })),
            ..AgentRunRequest::default()
        })
        .await
        .expect("start inbound run");

    let token = sandbox.last_token();

    // Verify stored run row: trust, input.inboundText, input.channel, targets.
    let (trust, input_str, targets_str): (String, String, String) = db
        .read(|conn| -> Result<(String, String, String), OrmError> {
            conn.query_row(
                "SELECT trust, input, targets FROM agent_run ORDER BY rowid DESC LIMIT 1",
                [],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
            )
            .map_err(|e| OrmError::Database(e.to_string()))
        })
        .expect("read created run");
    assert_eq!(trust, "verified");
    let input: Value = serde_json::from_str(&input_str).unwrap();
    assert_eq!(input["inboundText"], "Please update task 1");
    assert_eq!(input["channel"], "email");
    let targets: Value = serde_json::from_str(&targets_str).unwrap();
    let targets_arr = targets.as_array().unwrap();
    assert!(
        targets_arr
            .iter()
            .any(|t| t["table"] == "CustomInbound" && t["key"] == "cmsg-1"),
        "targets missing CustomInbound:cmsg-1: {targets}"
    );
    assert!(
        targets_arr
            .iter()
            .any(|t| t["table"] == "Task" && t["key"] == "task-1"),
        "targets missing Task:task-1: {targets}"
    );

    // 1. With ChannelTrust(email) = "low": principal trust degrades to "entered"
    // and InternalWrite requires approval (428).
    let p_low = agents
        .principal_of(&token)
        .await
        .expect("principal_of low")
        .expect("principal present");
    assert_eq!(
        p_low.claims.get("trust").and_then(Value::as_str),
        Some("entered")
    );
    let outcome_low = agents
        .gate(
            &p_low,
            "tasks.update",
            &json!({ "id": "task-1" }),
            Some(OperationClass::InternalWrite),
            None,
        )
        .await
        .expect("gate low");
    assert!(!outcome_low.runs(), "low channel trust must narrow to ask");
    assert_eq!(
        outcome_low.problem().unwrap()["code"],
        Value::String("approval_required".to_owned())
    );

    // 2. With ChannelTrust(email) = "standard": verified trust is preserved and InternalWrite runs.
    db.write(|conn| -> Result<(), OrmError> {
        conn.execute(
            "UPDATE channel_trust SET level = 'standard' WHERE channel_kind = 'email'",
            [],
        )
        .unwrap();
        conn.execute("DELETE FROM agent_approval", []).unwrap();
        conn.execute("UPDATE agent_run SET status = 'running'", [])
            .unwrap();
        Ok(())
    })
    .unwrap();

    let p_std = agents
        .principal_of(&token)
        .await
        .expect("principal_of standard")
        .expect("principal present");
    assert_eq!(
        p_std.claims.get("trust").and_then(Value::as_str),
        Some("verified")
    );
    let outcome_std = agents
        .gate(
            &p_std,
            "tasks.update",
            &json!({ "id": "task-1" }),
            Some(OperationClass::InternalWrite),
            None,
        )
        .await
        .expect("gate standard");
    assert!(
        outcome_std.runs(),
        "standard channel trust should preserve verified trust"
    );

    // 3. With ChannelTrust row deleted: missing row degrades to "entered" and asks (428).
    db.write(|conn| -> Result<(), OrmError> {
        conn.execute("DELETE FROM channel_trust WHERE channel_kind = 'email'", [])
            .unwrap();
        Ok(())
    })
    .unwrap();

    let p_missing = agents
        .principal_of(&token)
        .await
        .expect("principal_of missing")
        .expect("principal present");
    assert_eq!(
        p_missing.claims.get("trust").and_then(Value::as_str),
        Some("entered")
    );
    let outcome_missing = agents
        .gate(
            &p_missing,
            "tasks.update",
            &json!({ "id": "task-1" }),
            Some(OperationClass::InternalWrite),
            None,
        )
        .await
        .expect("gate missing");
    assert!(
        !outcome_missing.runs(),
        "missing channel trust row must narrow to ask"
    );
    assert_eq!(
        outcome_missing.problem().unwrap()["code"],
        Value::String("approval_required".to_owned())
    );
}
