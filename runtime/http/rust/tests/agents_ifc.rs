//! End-to-end SQLite integration tests for `@agents` information-flow control
//! (IFC) and egress confidentiality lattices (#924).

#![cfg(all(feature = "server", feature = "sqlite"))]

use std::collections::{BTreeMap, BTreeSet};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

use async_trait::async_trait;
use serde_json::{json, Map, Value};
use superschematic_http_runtime::ifc::{
    ApproverCandidate, ClassificationPolicy, ConfidentialityLabel, IfcMode, ReaderSet,
    ReaderSetSnapshot, SourceRef, TableClassification,
};
use superschematic_http_runtime::orm::agents::{
    permissions, AgentRunRequest, Agents, CheckEgressInput, IfcAccessLogEntry, IfcConfig,
    ObserveRowOptions, OperationClass, PrepareNewRowOptions, PrincipalRef,
};
use superschematic_http_runtime::orm::rowfeatures::RowRef;
use superschematic_http_runtime::orm::sqlite::{rusqlite, Database, Tables};
use superschematic_http_runtime::orm::store::Store;
use superschematic_http_runtime::orm::{Definition, Values};
use superschematic_http_runtime::providers::{
    providers_from, ConfigValue, ModelCompletion, ModelProvider, ModelStop, ModelTurn, ModelUsage,
    ProviderDefinition, ProviderInstance, ProvidersOptions, RuntimeInterface, SandboxCost,
    SandboxInstance, SandboxProvider, SandboxSpec, SandboxState, SandboxStatus,
};
use superschematic_http_runtime::queue::QueueDefinition;
use superschematic_http_runtime::{BoxError, Principal, PrincipalKind};

struct TempDir(PathBuf);

impl TempDir {
    fn new() -> Self {
        let path = std::env::temp_dir().join(format!(
            "superschematic-agents-ifc-{}-{}",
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
    specs: Arc<Mutex<Vec<SandboxSpec>>>,
}

impl CaptureSandbox {
    fn count(&self) -> usize {
        self.specs.lock().unwrap().len()
    }
}

#[async_trait]
impl SandboxProvider for CaptureSandbox {
    async fn start(&self, spec: &SandboxSpec) -> Result<SandboxInstance, BoxError> {
        let mut specs = self.specs.lock().unwrap();
        specs.push(spec.clone());
        Ok(SandboxInstance {
            id: format!("sbx-{}", specs.len()),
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

#[derive(Clone, Default)]
struct StubModel;

#[async_trait]
impl ModelProvider for StubModel {
    async fn complete(&self, _turn: &ModelTurn) -> Result<ModelCompletion, BoxError> {
        Ok(ModelCompletion {
            content: "ok".to_owned(),
            tool_calls: Vec::new(),
            stop: ModelStop::End,
            usage: ModelUsage {
                input_tokens: 1,
                output_tokens: 1,
                cache_read_tokens: None,
                cache_write_tokens: None,
                model: Some("stub".to_owned()),
                amount: None,
            },
            model: Some("stub".to_owned()),
            thinking: None,
            provider_state: None,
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

fn test_definition() -> &'static Definition {
    static DEF: std::sync::OnceLock<Definition> = std::sync::OnceLock::new();
    DEF.get_or_init(|| {
        let def_json = json!({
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
                col("ifcMode", "ifc_mode"),
                json_col("ifcMaxClearance", "ifc_max_clearance"),
                bool_col("allowUntrustedInternetWithConfidentialReads", "allow_untrusted_internet_with_confidential_reads"),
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
                json_col("ifcFlowState", "ifc_flow_state"),
                col("ifcEgressBlocks", "ifc_egress_blocks"),
                col("ifcDeclassifications", "ifc_declassifications"),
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
                json_col("ifcDeclassification", "ifc_declassification"),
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
            table_json("CandidateNote", "candidate_note", &[
                key_col("id", "id", false),
                col("body", "body"),
                col("audience", "audience"),
                json_col("audienceNamed", "audience_named"),
                json_col("effectiveAudience", "effective_audience"),
                col("ownerId", "owner_id"),
                col("classification", "classification"),
            ], json!({})),
        ]
    });
        Definition::parse(&def_json.to_string()).expect("parse test definition")
    })
}

fn requests_queue_def() -> QueueDefinition {
    let text = json!({
        "name": "AgentRunRequest",
        "table": "agent_run_request_queue",
        "retries": 1,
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
    ifc_mode TEXT,
    ifc_max_clearance TEXT,
    allow_untrusted_internet_with_confidential_reads INTEGER NOT NULL DEFAULT 0,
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
    ifc_flow_state TEXT,
    ifc_egress_blocks INTEGER NOT NULL DEFAULT 0,
    ifc_declassifications INTEGER NOT NULL DEFAULT 0,
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cost INTEGER NOT NULL DEFAULT 0,
    credential_uses TEXT,
    untrusted_calls TEXT,
    transcript TEXT,
    transcript_object TEXT,
    transcript_pruned_at TEXT,
    created_at TEXT,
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
    summary TEXT,
    agent TEXT NOT NULL,
    run TEXT NOT NULL,
    operation TEXT NOT NULL,
    operation_class TEXT NOT NULL,
    params TEXT,
    params_hash TEXT NOT NULL,
    permission TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'pending',
    ifc_declassification TEXT,
    requested_at TEXT,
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
    starts_at TEXT,
    ends_at TEXT,
    ends_when_field TEXT,
    ends_when_state TEXT,
    revoked_at TEXT,
    token_hash TEXT NOT NULL,
    created_at TEXT
);
CREATE TABLE user_role (
    id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
    name TEXT NOT NULL UNIQUE,
    permissions TEXT NOT NULL DEFAULT '[]',
    reaches TEXT NOT NULL DEFAULT '[]'
);
CREATE TABLE candidate_note (
    id TEXT PRIMARY KEY,
    body TEXT,
    audience TEXT,
    audience_named TEXT,
    effective_audience TEXT,
    owner_id TEXT,
    classification TEXT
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

struct Harness {
    _dir: TempDir,
    db_path: PathBuf,
    def: &'static Definition,
    sandbox: CaptureSandbox,
    access_logs: Arc<Mutex<Vec<IfcAccessLogEntry>>>,
    agents: Agents,
}

impl Harness {
    fn new(ifc_config: IfcConfig) -> Self {
        let dir = TempDir::new();
        let db_path = dir.path().join("ifc.sqlite");
        {
            let conn = rusqlite::Connection::open(&db_path).expect("open sqlite");
            conn.execute_batch(DDL).expect("init ddl");
            conn.execute(
                "INSERT INTO user_role (id, name, permissions, reaches) VALUES ('role-1', 'recruiter', '[\"*\"]', '[]')",
                [],
            )
            .expect("seed role");
            conn.execute(
                "INSERT INTO agent_control (id, agent, paused) VALUES ('ctrl-all', NULL, 0)",
                [],
            )
            .expect("seed global control");
        }
        let def = test_definition();
        let access_logs = Arc::new(Mutex::new(Vec::new()));
        let logs_ref = access_logs.clone();
        let mut cfg = ifc_config;
        cfg.on_access_log = Some(Arc::new(move |entry| {
            logs_ref.lock().unwrap().push(entry);
        }));
        let sandbox = CaptureSandbox::default();
        let agents = Self::build_agents(&db_path, def, sandbox.clone(), cfg);
        Self {
            _dir: dir,
            db_path,
            def,
            sandbox,
            access_logs,
            agents,
        }
    }

    fn build_agents(
        db_path: &Path,
        _def: &'static Definition,
        sandbox: CaptureSandbox,
        cfg: IfcConfig,
    ) -> Agents {
        let db = Arc::new(Database::open(db_path).expect("open db"));
        let tables = Tables::new(db, || Ok(test_definition()));
        let store = Store::from(tables);
        let sbx_clone = sandbox.clone();
        let providers = Arc::new(
            providers_from(ProvidersOptions {
                slots: BTreeMap::from([
                    ("sandbox".to_owned(), "sandbox".to_owned()),
                    ("model".to_owned(), "model".to_owned()),
                ]),
                config: BTreeMap::from([
                    (
                        "sandbox".to_owned(),
                        ConfigValue::Text("capture".to_owned()),
                    ),
                    ("model".to_owned(), ConfigValue::Text("stub".to_owned())),
                ]),
                definitions: vec![
                    ProviderDefinition::new("capture", RuntimeInterface::Sandbox, move |_, _| {
                        Ok(ProviderInstance::Sandbox(Arc::new(sbx_clone.clone())))
                    }),
                    ProviderDefinition::new("stub", RuntimeInterface::Model, move |_, _| {
                        Ok(ProviderInstance::Model(Arc::new(StubModel)))
                    }),
                ],
                manifests: BTreeMap::new(),
            })
            .expect("providers"),
        );
        Agents::new(store, requests_queue_def(), "http://127.0.0.1:9999/agents")
            .expect("agents new")
            .with_providers(providers)
            .with_ifc(cfg)
            .expect("with_ifc")
    }

    fn seed_agent(
        &self,
        id: &str,
        name: &str,
        ifc_mode: &str,
        max_clearance: Option<&str>,
        allow_internet: bool,
        limits: Option<&str>,
    ) {
        let conn = rusqlite::Connection::open(&self.db_path).expect("open sqlite");
        conn.execute(
            "INSERT INTO agent (id, name, role, sandbox_slot, model_slot, ifc_mode, ifc_max_clearance, allow_untrusted_internet_with_confidential_reads, limits) VALUES (?1, ?2, 'recruiter', 'sandbox', 'model', ?3, ?4, ?5, ?6)",
            rusqlite::params![id, name, ifc_mode, max_clearance, i64::from(allow_internet), limits],
        )
        .expect("insert agent");
    }

    fn seed_run(&self, run_id: &str, agent_id: &str, agent_name: &str) -> Principal {
        let conn = rusqlite::Connection::open(&self.db_path).expect("open sqlite");
        conn.execute(
            "INSERT INTO agent_run (id, agent, agent_name, definition_version, trigger, status) VALUES (?1, ?2, ?3, 1, 'principal', 'running')",
            rusqlite::params![run_id, agent_id, agent_name],
        )
        .expect("insert run");
        let mut p =
            Principal::new(run_id.to_owned(), vec!["*".to_owned()]).of_kind(PrincipalKind::Agent);
        p.claims.insert("run".to_owned(), json!(run_id));
        p.claims.insert("agent".to_owned(), json!(agent_id));
        p
    }

    fn run_counters(&self, run_id: &str) -> (i64, i64) {
        let conn = rusqlite::Connection::open(&self.db_path).expect("open sqlite");
        conn.query_row(
            "SELECT ifc_egress_blocks, ifc_declassifications FROM agent_run WHERE id = ?1",
            [run_id],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .expect("query counters")
    }
}

fn default_ifc_config() -> IfcConfig {
    let mut tables = BTreeMap::new();
    tables.insert(
        "CandidateNote".to_owned(),
        TableClassification {
            policy: "personnel".to_owned(),
            field: Some("classification".to_owned()),
            level: None,
            monotonic: true,
            override_permission: None,
        },
    );
    IfcConfig {
        policies: vec![ClassificationPolicy {
            name: "personnel".to_owned(),
            levels: vec![
                "none".to_owned(),
                "internal".to_owned(),
                "confidential".to_owned(),
            ],
        }],
        tables,
        ..IfcConfig::default()
    }
}

fn val_map(v: Value) -> Values {
    match v {
        Value::Object(m) => m,
        _ => Map::new(),
    }
}

#[tokio::test]
async fn enforce_mode_blocks_widening_and_allows_same_or_narrower() {
    let h = Harness::new(default_ifc_config());
    h.seed_agent("agent-1", "recruiter", "enforce", None, false, None);
    let run_principal = h.seed_run("run-1", "agent-1", "recruiter");

    // Read Alice's private confidential note.
    let alice_note = val_map(json!({
        "id": "note-1",
        "audience": "private",
        "ownerId": "alice",
        "classification": "confidential",
    }));
    let snap = h
        .agents
        .observe_row(
            &run_principal,
            "CandidateNote",
            &alice_note,
            ObserveRowOptions::default(),
        )
        .await
        .expect("observe alice note");
    assert_eq!(
        snap.readers,
        ReaderSetSnapshot::Only {
            principals: vec!["alice".to_owned()]
        }
    );
    assert_eq!(snap.clearances.get("personnel"), Some(&2));

    // Attempting to write to an `everyone` row is blocked (403 egress_widens_readers).
    let public_row = val_map(json!({
        "id": "note-pub",
        "audience": "everyone",
        "classification": "none",
    }));
    let blocked = h
        .agents
        .check_egress(
            &run_principal,
            CheckEgressInput {
                operation: "CandidateNote.createOne".to_owned(),
                operation_class: OperationClass::InternalWrite,
                params: json!({ "body": "leaked" }),
                destination: None,
                destination_table: Some("CandidateNote".to_owned()),
                destination_row: Some(public_row),
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("check egress");
    assert!(!blocked.allowed);
    assert_eq!(blocked.status, 403);
    assert_eq!(blocked.code.as_deref(), Some("egress_widens_readers"));

    // Calling message_party (external egress) is also blocked (403).
    let msg_blocked = h
        .agents
        .check_egress(
            &run_principal,
            CheckEgressInput {
                operation: "message_party".to_owned(),
                operation_class: OperationClass::MessageParty,
                params: json!({ "body": "hi external" }),
                destination: None,
                destination_table: None,
                destination_row: None,
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("check message_party egress");
    assert!(!msg_blocked.allowed);
    assert_eq!(msg_blocked.status, 403);
    assert_eq!(msg_blocked.code.as_deref(), Some("egress_widens_readers"));

    // Writing another Alice private row with `internal` classification is blocked (downgrade).
    let downgrade_row = val_map(json!({
        "id": "note-2",
        "audience": "private",
        "ownerId": "alice",
        "classification": "internal",
    }));
    let downgrade = h
        .agents
        .check_egress(
            &run_principal,
            CheckEgressInput {
                operation: "CandidateNote.createOne".to_owned(),
                operation_class: OperationClass::InternalWrite,
                params: json!({ "body": "summary" }),
                destination: None,
                destination_table: Some("CandidateNote".to_owned()),
                destination_row: Some(downgrade_row),
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("check downgrade");
    assert!(!downgrade.allowed);
    assert_eq!(downgrade.status, 403);
    assert_eq!(downgrade.code.as_deref(), Some("classification_downgrade"));

    // Writing another Alice private `confidential` row succeeds.
    let same_row = val_map(json!({
        "id": "note-3",
        "audience": "private",
        "ownerId": "alice",
        "classification": "confidential",
    }));
    let allowed = h
        .agents
        .check_egress(
            &run_principal,
            CheckEgressInput {
                operation: "CandidateNote.createOne".to_owned(),
                operation_class: OperationClass::InternalWrite,
                params: json!({ "body": "summary for alice" }),
                destination: None,
                destination_table: Some("CandidateNote".to_owned()),
                destination_row: Some(same_row),
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("check same-label write");
    assert!(allowed.allowed);

    let (blocks, declass) = h.run_counters("run-1");
    assert_eq!(blocks, 3);
    assert_eq!(declass, 0);
    assert_eq!(h.access_logs.lock().unwrap().len(), 3);
}

#[tokio::test]
async fn ask_declassify_routes_to_authorized_approvers_and_binds_payload_hash() {
    let mut cfg = default_ifc_config();
    cfg.approver_candidates = Some(Arc::new(|_, _| {
        Ok(vec![
            ApproverCandidate {
                principal: "alice".to_owned(),
                clearances: BTreeMap::from([("personnel".to_owned(), 2)]),
            },
            ApproverCandidate {
                principal: "bob".to_owned(),
                clearances: BTreeMap::from([("personnel".to_owned(), 2)]),
            },
        ])
    }));
    cfg.principal_clearances = Some(Arc::new(|p| {
        if p.subject == "alice" {
            Ok(BTreeMap::from([("personnel".to_owned(), 2)]))
        } else {
            Ok(BTreeMap::from([("personnel".to_owned(), 0)]))
        }
    }));
    let h = Harness::new(cfg);
    h.seed_agent("agent-2", "recruiter", "ask-declassify", None, false, None);
    let run_principal = h.seed_run("run-2", "agent-2", "recruiter");

    // Observe Alice's private confidential note.
    let alice_note = val_map(json!({
        "id": "note-a",
        "audience": "private",
        "ownerId": "alice",
        "classification": "confidential",
    }));
    h.agents
        .observe_row(
            &run_principal,
            "CandidateNote",
            &alice_note,
            ObserveRowOptions::default(),
        )
        .await
        .expect("observe");

    // Egress to external message_party holds behind 428 approval_required routed strictly to Alice.
    let payload = json!({ "party": { "table": "Vendor", "key": "v1" }, "channel": "email", "body": "Approved offer summary." });
    let pending = h
        .agents
        .check_egress(
            &run_principal,
            CheckEgressInput {
                operation: "message_party".to_owned(),
                operation_class: OperationClass::MessageParty,
                params: payload.clone(),
                destination: None,
                destination_table: None,
                destination_row: None,
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("check ask-declassify");
    assert!(!pending.allowed);
    assert_eq!(pending.status, 428);
    assert_eq!(pending.code.as_deref(), Some("approval_required"));
    let approval_id = pending.approval.clone().expect("approval id");
    let meta = pending.declassification.expect("declassification metadata");
    assert_eq!(meta.eligible_approvers, vec!["alice".to_owned()]);
    assert!(!meta.empty_reader_set);

    // Bob (even with agents.approve) is refused when attempting to approve Alice's data.
    let bob = Principal::new("bob".to_owned(), vec![permissions::APPROVE.to_owned()])
        .of_kind(PrincipalKind::User);
    let bob_err = h
        .agents
        .approve(&bob, &approval_id, Some("ui"))
        .await
        .expect_err("bob must be refused");
    assert_eq!(bob_err.status, 403);

    // Alice approves!
    let alice = Principal::new("alice".to_owned(), vec![permissions::APPROVE.to_owned()])
        .of_kind(PrincipalKind::User);
    h.agents
        .approve(&alice, &approval_id, Some("ui"))
        .await
        .expect("alice approves");

    // Mutating a single character of the payload invalidates/supersedes the approval!
    let mutated_payload = json!({ "party": { "table": "Vendor", "key": "v1" }, "channel": "email", "body": "Approved offer summary!" });
    let mutated = h
        .agents
        .check_egress(
            &run_principal,
            CheckEgressInput {
                operation: "message_party".to_owned(),
                operation_class: OperationClass::MessageParty,
                params: mutated_payload.clone(),
                destination: None,
                destination_table: None,
                destination_row: None,
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("mutated check");
    assert!(!mutated.allowed);
    assert_eq!(mutated.status, 428);
    let new_approval_id = mutated.approval.expect("new approval id");
    assert_ne!(new_approval_id, approval_id);

    // Approve the new payload and verify exact replay succeeds and increments ifcDeclassifications.
    h.agents
        .approve(&alice, &new_approval_id, Some("ui"))
        .await
        .expect("alice approves mutated");
    let replay = h
        .agents
        .check_egress(
            &run_principal,
            CheckEgressInput {
                operation: "message_party".to_owned(),
                operation_class: OperationClass::MessageParty,
                params: mutated_payload,
                destination: None,
                destination_table: None,
                destination_row: None,
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("exact replay");
    assert!(replay.allowed);
    let (_, declass) = h.run_counters("run-2");
    assert_eq!(declass, 1);
}

#[tokio::test]
async fn narrowing_widening_empty_intersection_and_admin_declassify() {
    let h = Harness::new(default_ifc_config());
    h.seed_agent("agent-3", "analyst", "enforce", None, false, None);
    let run_ab = h.seed_run("run-ab", "agent-3", "analyst");

    // Read {alice, bob} -> writing {alice} succeeds (narrowing); writing {alice, bob, carol} blocked.
    h.agents
        .observe_read(
            &run_ab,
            &ConfidentialityLabel::restricted(
                "default".to_owned(),
                ["alice".to_owned(), "bob".to_owned()],
            ),
            Some(SourceRef {
                table: "Doc".to_owned(),
                key: "d1".to_owned(),
                field: None,
                kind: Some("row".to_owned()),
            }),
        )
        .await
        .expect("observe ab");

    let narrow = h
        .agents
        .check_egress(
            &run_ab,
            CheckEgressInput {
                operation: "Doc.createOne".to_owned(),
                operation_class: OperationClass::InternalWrite,
                params: json!({}),
                destination: Some(ConfidentialityLabel::restricted_to(
                    "default".to_owned(),
                    "alice".to_owned(),
                )),
                destination_table: None,
                destination_row: None,
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("narrow");
    assert!(narrow.allowed);

    let widen = h
        .agents
        .check_egress(
            &run_ab,
            CheckEgressInput {
                operation: "Doc.createOne".to_owned(),
                operation_class: OperationClass::InternalWrite,
                params: json!({}),
                destination: Some(ConfidentialityLabel::restricted(
                    "default".to_owned(),
                    ["alice".to_owned(), "bob".to_owned(), "carol".to_owned()],
                )),
                destination_table: None,
                destination_row: None,
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("widen");
    assert!(!widen.allowed);
    assert_eq!(widen.status, 403);
    assert_eq!(widen.code.as_deref(), Some("egress_widens_readers"));

    // Empty intersection: {alice} join {bob} = Only({}).
    h.seed_agent(
        "agent-empty",
        "synthesizer",
        "ask-declassify",
        None,
        false,
        None,
    );
    let run_empty = h.seed_run("run-empty", "agent-empty", "synthesizer");
    h.agents
        .observe_read(
            &run_empty,
            &ConfidentialityLabel::restricted_to("default".to_owned(), "alice".to_owned()),
            None,
        )
        .await
        .expect("observe alice");
    let snap = h
        .agents
        .observe_read(
            &run_empty,
            &ConfidentialityLabel::restricted_to("default".to_owned(), "bob".to_owned()),
            None,
        )
        .await
        .expect("observe bob");
    assert_eq!(
        snap.readers,
        ReaderSetSnapshot::Only {
            principals: Vec::new()
        }
    );

    let blocked_empty = h
        .agents
        .check_egress(
            &run_empty,
            CheckEgressInput {
                operation: "Doc.createOne".to_owned(),
                operation_class: OperationClass::InternalWrite,
                params: json!({ "title": "merged" }),
                destination: Some(ConfidentialityLabel::restricted_to(
                    "default".to_owned(),
                    "alice".to_owned(),
                )),
                destination_table: None,
                destination_row: None,
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("empty intersection egress");
    assert!(!blocked_empty.allowed);
    assert_eq!(blocked_empty.status, 428);
    let approval_id = blocked_empty.approval.expect("approval");
    let meta = blocked_empty.declassification.expect("meta");
    assert!(meta.empty_reader_set);
    assert!(meta.eligible_approvers.is_empty());

    // Normal approver (without agents.ifcAdmin) is refused.
    let alice = Principal::new("alice".to_owned(), vec![permissions::APPROVE.to_owned()])
        .of_kind(PrincipalKind::User);
    assert!(h
        .agents
        .approve(&alice, &approval_id, Some("ui"))
        .await
        .is_err());

    // Admin with agents.ifcAdmin can decide.
    let admin = Principal::new(
        "sec-admin".to_owned(),
        vec![permissions::IFC_ADMIN.to_owned()],
    )
    .of_kind(PrincipalKind::User);
    h.agents
        .approve(&admin, &approval_id, Some("ui"))
        .await
        .expect("ifc admin approves");
}

#[tokio::test]
async fn multi_turn_persistence_monotonicity_fresh_teams_and_new_row_hardening() {
    let team_members = Arc::new(Mutex::new(vec!["alice".to_owned(), "bob".to_owned()]));
    let fail_team_lookup = Arc::new(Mutex::new(false));

    let members_ref = team_members.clone();
    let fail_ref = fail_team_lookup.clone();
    let make_cfg = move || {
        let m = members_ref.clone();
        let f = fail_ref.clone();
        let mut cfg = default_ifc_config();
        cfg.expand_teams = Some(Arc::new(move |ids: &[String]| {
            if *f.lock().unwrap() {
                return Err("team store unreachable".to_owned());
            }
            let mut out = BTreeSet::new();
            for id in ids {
                if id == "team:eng" {
                    for member in m.lock().unwrap().iter() {
                        out.insert(member.clone());
                    }
                } else {
                    out.insert(id.clone());
                }
            }
            Ok(out.into_iter().collect())
        }));
        cfg
    };

    let h = Harness::new(make_cfg());
    h.seed_agent("agent-4", "worker", "enforce", None, false, None);
    let run_principal = h.seed_run("run-4", "agent-4", "worker");

    // Turn 1: observe row restricted to team:eng ({alice, bob}) with internal classification.
    let row = val_map(json!({
        "id": "n1",
        "effectiveAudience": ["team:eng"],
        "classification": "internal",
    }));
    h.agents
        .observe_row(
            &run_principal,
            "CandidateNote",
            &row,
            ObserveRowOptions::default(),
        )
        .await
        .expect("turn 1 observe");

    // Simulate sandbox/replica restart: construct a brand-new Agents instance over the same DB.
    let restarted = Harness::build_agents(&h.db_path, h.def, CaptureSandbox::default(), make_cfg());

    // Even if we now observe a public row, FlowState remains monotonically restricted to {alice, bob}.
    let pub_row = val_map(json!({
        "id": "n-pub",
        "audience": "everyone",
        "classification": "none",
    }));
    let snap = restarted
        .observe_row(
            &run_principal,
            "CandidateNote",
            &pub_row,
            ObserveRowOptions::default(),
        )
        .await
        .expect("monotonic public read");
    assert_eq!(
        snap.readers,
        ReaderSetSnapshot::Only {
            principals: vec!["alice".to_owned(), "bob".to_owned()]
        }
    );
    assert_eq!(snap.clearances.get("personnel"), Some(&1));

    // Mid-run team membership change: carol joins team:eng.
    // Fresh @teamMembers expansion at egress time detects carol and blocks widening!
    team_members.lock().unwrap().push("carol".to_owned());
    let dest_row = val_map(json!({
        "id": "n2",
        "effectiveAudience": ["team:eng"],
        "classification": "internal",
    }));
    let widened_by_team = restarted
        .check_egress(
            &run_principal,
            CheckEgressInput {
                operation: "CandidateNote.createOne".to_owned(),
                operation_class: OperationClass::InternalWrite,
                params: json!({}),
                destination: None,
                destination_table: Some("CandidateNote".to_owned()),
                destination_row: Some(dest_row),
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("check egress after team expansion");
    assert!(!widened_by_team.allowed);
    assert_eq!(
        widened_by_team.code.as_deref(),
        Some("egress_widens_readers")
    );

    // Fail-closed when team expansion fails.
    *fail_team_lookup.lock().unwrap() = true;
    let err = restarted
        .observe_row(
            &run_principal,
            "CandidateNote",
            &row,
            ObserveRowOptions::default(),
        )
        .await
        .expect_err("must fail closed when team expansion errors");
    assert_eq!(err.status, 403);
    assert_eq!(err.code, "team_expansion_failed");
    *fail_team_lookup.lock().unwrap() = false;

    // New-row hardening: prepare_new_row defaults audience and classification to FlowState.
    let prepared = restarted
        .prepare_new_row(
            &run_principal,
            "CandidateNote",
            &val_map(json!({ "body": "derived note" })),
            PrepareNewRowOptions {
                has_audience: true,
                owner_field: None,
                auto_restrict: true,
            },
        )
        .await
        .expect("prepare new row");
    assert_eq!(prepared.get("audience"), Some(&json!("named")));
    assert_eq!(
        prepared.get("effectiveAudience"),
        Some(&json!(["alice", "bob"]))
    );
    assert_eq!(prepared.get("classification"), Some(&json!("internal")));

    // Explicit `audience: "everyone"` on a new row is refused.
    let err_everyone = restarted
        .prepare_new_row(
            &run_principal,
            "CandidateNote",
            &val_map(json!({ "body": "leak", "audience": "everyone" })),
            PrepareNewRowOptions {
                has_audience: true,
                owner_field: None,
                auto_restrict: true,
            },
        )
        .await
        .expect_err("must refuse everyone on tainted new row");
    assert_eq!(err_everyone.code, "egress_widens_readers");
}

#[tokio::test]
async fn sandbox_internet_refusal_and_audited_opt_in_and_audit_only_mode() {
    let h = Harness::new(default_ifc_config());
    // Refused: enableInternet=true with maxClearance=confidential and no opt-in.
    h.seed_agent(
        "agent-net-refused",
        "net-refused",
        "enforce",
        Some(r#"{"personnel":"confidential"}"#),
        false,
        Some(r#"{"enableInternet":true}"#),
    );
    let req_refused = AgentRunRequest {
        step: Some("start".to_owned()),
        agent: Some("net-refused".to_owned()),
        trigger: Some("principal".to_owned()),
        subject_table: Some("CandidateNote".to_owned()),
        subject_key: Some("note-1".to_owned()),
        targets: Some(vec![RowRef::new("CandidateNote", "note-1")]),
        requested_by: Some(PrincipalRef::user("alice")),
        acting_for: Some(PrincipalRef::user("alice")),
        ..AgentRunRequest::default()
    };
    let _ = h.agents.handle(req_refused).await;
    assert_eq!(
        h.sandbox.count(),
        0,
        "sandbox must NOT start when enableInternet=true with confidential clearance and no opt-in"
    );

    // Allowed & audited when allowUntrustedInternetWithConfidentialReads=true.
    h.seed_agent(
        "agent-net-optin",
        "net-optin",
        "enforce",
        Some(r#"{"personnel":"confidential"}"#),
        true,
        Some(r#"{"enableInternet":true}"#),
    );
    let req_optin = AgentRunRequest {
        step: Some("start".to_owned()),
        agent: Some("net-optin".to_owned()),
        trigger: Some("principal".to_owned()),
        subject_table: Some("CandidateNote".to_owned()),
        subject_key: Some("note-1".to_owned()),
        targets: Some(vec![RowRef::new("CandidateNote", "note-1")]),
        requested_by: Some(PrincipalRef::user("alice")),
        acting_for: Some(PrincipalRef::user("alice")),
        ..AgentRunRequest::default()
    };
    h.agents
        .handle(req_optin)
        .await
        .expect("opted-in sandbox starts");
    assert_eq!(h.sandbox.count(), 1);
    let has_audit_opt_in = h
        .access_logs
        .lock()
        .unwrap()
        .iter()
        .any(|e| e.kind == "ifcAudit" && e.operation == "sandbox.enableInternet");
    assert!(has_audit_opt_in, "audited opt-in must emit ifcAudit log");

    // audit-only mode logs violation without blocking.
    h.seed_agent("agent-audit", "auditor", "audit-only", None, false, None);
    let run_audit = h.seed_run("run-audit", "agent-audit", "auditor");
    h.agents
        .observe_read(
            &run_audit,
            &ConfidentialityLabel::restricted_to("default".to_owned(), "alice".to_owned()),
            None,
        )
        .await
        .expect("observe");
    let audit_res = h
        .agents
        .check_egress(
            &run_audit,
            CheckEgressInput {
                operation: "message_party".to_owned(),
                operation_class: OperationClass::MessageParty,
                params: json!({ "body": "audited" }),
                destination: None,
                destination_table: None,
                destination_row: None,
                owner_field: None,
                summary: None,
            },
        )
        .await
        .expect("audit-only check");
    assert!(audit_res.allowed);
    assert!(audit_res.audited_error.is_some());
    assert_eq!(audit_res.mode, IfcMode::AuditOnly);
    let _ = Duration::from_secs(0);
    assert_eq!(
        h.agents.flow_state_of("run-audit").await.unwrap().readers,
        ReaderSetSnapshot::Only {
            principals: vec!["alice".to_owned()]
        }
    );
    let _ = ReaderSet::<String>::everyone();
}
