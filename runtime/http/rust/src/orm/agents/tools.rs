//! A run's tools (D158): the MCP tool set a run's principal is served, its
//! calls held to the run's autonomy, and the model turn the instance posts
//! its tool results to.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use serde_json::{json, Map, Value};

use super::super::inbound::{SendInput, SendOutcome};
use super::super::parties::{same_uuid, PartyRef};
use super::super::rowfeatures::RowRef;
use super::super::search_tables::search_mcp_tool;
use super::super::store::in_task_tenant;
use super::super::{AccessCaller, Error, FindOptions, Values, WriteOptions};
use super::actions::ActionSpec;
use super::dispatcher::{
    as_number, at_text, millis, millis_of, number, obj, opt, string, targets_of, AgentRunRequest,
    AgentTool, AgentToolContext, Agents, AgentsError, GateOutcome,
};
use super::lifecycle::{
    build_reply_guard_reminder, call_lifecycle_hooks, combine_stop_feedback,
    compute_usage_integrity, exact_count_or_none, fold_pricing_identity, fold_tri_state_count,
    is_harness_issue_category, is_hidden_lifecycle_hook_name, is_silent_turn,
    read_stored_tri_state_usage, HarnessIssueReport, LifecycleHookProvider, RunTriStateUsage,
    SilentTurnWarning, DEFAULT_HOOK_TIMEOUT_MS, DEFAULT_MAX_HOOK_RESULT_BYTES,
    DEFAULT_MAX_REPLY_REMINDERS, DEFAULT_REPLY_TOOL_NAMES, DEFAULT_STOP_MAX_REJECTIONS,
    HARNESS_ISSUE_CATEGORIES, HOOK_POST_COMPACT, HOOK_STOP, MAX_HARNESS_ISSUES_PER_RUN,
};
use super::memory::{
    find_broken_core_links, format_core_memory_message, hydrate_core_memory, validate_memory_slug,
    MemorySetInput, MEMORY_FENCE_CORE_UNAVAILABLE, MEMORY_FENCE_NONE,
};
use super::plane::{
    is_platform_tool_name, platform_permissions, require_plane2_caller, AgentPlane,
};
use super::recovery::{
    escape_semantic_text, recover_from_context_overflow, semantic_section,
    DEFAULT_MAX_CONTEXT_RECOVERIES_PER_TURN, DEFAULT_MAX_TOKEN_RECOVERIES_PER_TURN,
    DEFAULT_MIN_COMPACTION_BUDGET_BYTES, ERROR_REFLECTION_HINT, MAX_TOKENS_RECOVERY_MESSAGE,
};
use super::{is_tool_allowed, params_hash, Autonomy, OperationClass};
use crate::auth::{covers, Principal};
use crate::mcp::{canonical_json, CallOutcome, Tool, ToolError, ToolSet};
use crate::orm::routes::acting;
use crate::providers::{
    format_resource_signals_prompt, is_context_overflow_error, is_unsupported_image_error,
    strip_unsupported_images, AgentPacing, ModelCompletion, ModelContentBlock, ModelEffort,
    ModelMessage, ModelResourceSignals, ModelRole, ModelStop, ModelTool, ModelToolCall, ModelTurn,
};
use crate::BoxError;

/// What a tool of the run's set is.
#[derive(Clone)]
enum Kind {
    App(String),
    Search,
    MessageParty,
    AskPrincipal,
    ReportHarnessIssue,
    RequestAction,
    MemoryList,
    MemoryGet,
    MemorySet,
    MemoryPatch,
    MemoryDelete,
    Bridged {
        set: Arc<dyn ToolSet>,
        class: OperationClass,
        mode: Option<Autonomy>,
    },
    SearchTools,
}

struct Offered {
    tool: Tool,
    kind: Kind,
}

/// The MCP tool set a run's principal is served: the app's tools its
/// definition and role allow, search, `message_party`, `ask_principal`,
/// `request_action`, optional memory tools, any bridged generated API CRUD
/// tools, and lazy `search_tools`. `_`-prefixed lifecycle hooks are kept in
/// `hooks` and never exposed to the model (#941).
pub(super) struct RunTools {
    agents: Agents,
    principal: Principal,
    run: Values,
    definition: Values,
    /// Tools advertised in `tools/list` (curated subset when lazy discovery is active).
    listed: Vec<Tool>,
    /// All callable model-visible tools permitted for this run.
    offered: Vec<Offered>,
    /// Hidden `_`-prefixed lifecycle hooks callable exclusively by the dispatcher (#941).
    hooks: BTreeMap<String, AgentTool>,
    /// Outbound reply tool names that disarm `requireReply` (#941).
    reply_tools: BTreeSet<String>,
}

fn problem(status: u16, code: &str, detail: &str, approval: Option<&str>) -> CallOutcome {
    let mut problem = json!({ "type": "about:blank", "title": code, "status": status, "detail": detail, "code": code });
    if let Some(approval) = approval {
        problem["approval"] = json!(approval);
    }
    CallOutcome::Problem(problem)
}

pub(super) fn allowed(definition: &Values, name: &str) -> bool {
    match definition.get("tools").and_then(Value::as_array) {
        None => true,
        Some(list) => {
            let patterns: Vec<String> = list
                .iter()
                .filter_map(Value::as_str)
                .map(str::to_owned)
                .collect();
            is_tool_allowed(&patterns, name)
        }
    }
}

fn counter(class: OperationClass) -> &'static str {
    match class {
        OperationClass::Read => "reads",
        OperationClass::MessageParty => "messagesSent",
        OperationClass::InternalWrite
        | OperationClass::MoneyMovement
        | OperationClass::ExternalEgress => "writes",
    }
}

fn status_of(err: &AgentsError) -> u16 {
    err.status
}

fn tool_of(name: &str, description: &str, input_schema: Value, untrusted: bool) -> Tool {
    let mut meta = Map::new();
    if untrusted {
        meta.insert("untrusted".to_owned(), json!(true));
    }
    Tool {
        name: name.to_owned(),
        title: None,
        description: Some(description.to_owned()),
        input_schema,
        annotations: None,
        meta: (!meta.is_empty()).then_some(meta),
    }
}

impl Agents {
    /// The MCP tool set a run's principal is served.
    pub(super) async fn mcp_tools(&self, principal: &Principal) -> Result<RunTools, AgentsError> {
        if self.plane() == AgentPlane::Platform {
            require_plane2_caller(principal, platform_permissions::DEVELOP)
                .map_err(|e| AgentsError::new(e.status, e.code, e.message))?;
        }
        let run = self.run_of(principal).await?;
        let definition = self
            .definition_row(&string(&run, "agent"))
            .await?
            .unwrap_or_default();
        let mut offered = Vec::new();
        let mut hooks = BTreeMap::new();
        for (name, tool) in &self.inner.tools {
            // `_`-prefixed tools are hidden lifecycle hooks (#941), never model-visible.
            if is_hidden_lifecycle_hook_name(name) {
                hooks.insert(name.clone(), tool.clone());
                continue;
            }
            if !allowed(&definition, name) {
                continue;
            }
            if tool
                .permission
                .as_deref()
                .is_some_and(|need| !principal.permissions.iter().any(|p| covers(p, need)))
            {
                continue;
            }
            offered.push(Offered {
                tool: tool_of(
                    name,
                    &tool.description,
                    tool.input_schema.clone(),
                    tool.untrusted,
                ),
                kind: Kind::App(name.clone()),
            });
        }
        if self.inner.search.is_some() && allowed(&definition, "search") {
            if let Ok(tool) = serde_json::from_value::<Tool>(search_mcp_tool()) {
                offered.push(Offered {
                    tool,
                    kind: Kind::Search,
                });
            }
        }
        if self.inner.inbound.get().is_some() && allowed(&definition, "message_party") {
            offered.push(Offered {
                tool: tool_of(
                    "message_party",
                    "Sends a message to a party on a channel: the party the run acts for unless another is named. It is held for approval as the autonomy policy says.",
                    json!({
                        "type": "object",
                        "additionalProperties": false,
                        "required": ["channel", "body"],
                        "properties": {
                            "channel": { "type": "string" },
                            "body": { "type": "string", "minLength": 1 },
                            "subject": { "type": "string" },
                            "party": { "type": "object", "properties": { "table": { "type": "string" }, "key": { "type": "string" } } }
                        }
                    }),
                    false,
                ),
                kind: Kind::MessageParty,
            });
        }
        if allowed(&definition, "ask_principal") {
            offered.push(Offered {
                tool: tool_of(
                    "ask_principal",
                    "Asks a principal a question in a target row's thread; if nobody answers by the deadline, a follow-up row is made.",
                    json!({
                        "type": "object",
                        "additionalProperties": false,
                        "required": ["table", "key", "question"],
                        "properties": {
                            "table": { "type": "string" },
                            "key": { "type": "string" },
                            "question": { "type": "string", "minLength": 1 },
                            "principal": { "type": "string" },
                            "deadlineSeconds": { "type": "integer", "minimum": 1 }
                        }
                    }),
                    false,
                ),
                kind: Kind::AskPrincipal,
            });
        }
        if should_offer_harness_issue_tool(&run, &definition)
            && allowed(&definition, "report_harness_issue")
        {
            offered.push(Offered {
                tool: harness_issue_tool_definition(),
                kind: Kind::ReportHarnessIssue,
            });
        }
        if allowed(&definition, "request_action") {
            offered.push(Offered {
                tool: tool_of(
                    "request_action",
                    "Generates a short ephemeral secure UI link (/a/<id>) to collect structured input, approvals, and one-shot sealed secrets (card/OTP) from an authenticated user.",
                    json!({
                        "type": "object",
                        "additionalProperties": false,
                        "required": ["spec"],
                        "properties": {
                            "spec": { "type": "object" },
                            "ttlSeconds": { "type": "integer", "minimum": 30, "maximum": 86400 },
                            "waitForSubmission": { "type": "boolean" }
                        }
                    }),
                    false,
                ),
                kind: Kind::RequestAction,
            });
        }
        if self.inner.memory_store.is_some() {
            register_memory_tools_offered(&definition, &mut offered);
        }
        // Merge attached generated API MCP CRUD tools, filtered by per-agent allowlists.
        if let Some(bridge) = self.inner.mcp.get() {
            let bridged_set = bridge
                .tools_for(principal)
                .await
                .map_err(AgentsError::failed)?;
            let bridged_tools = bridged_set.list().await.map_err(AgentsError::failed)?;
            let existing: BTreeSet<String> = offered.iter().map(|o| o.tool.name.clone()).collect();
            for tool in bridged_tools {
                if is_hidden_lifecycle_hook_name(&tool.name)
                    || existing.contains(&tool.name)
                    || !allowed(&definition, &tool.name)
                {
                    continue;
                }
                let (class, mode) = tool
                    .meta
                    .as_ref()
                    .and_then(|m| m.get("autonomy"))
                    .and_then(Value::as_object)
                    .map(|auto| {
                        let class = auto
                            .get("class")
                            .and_then(Value::as_str)
                            .and_then(OperationClass::parse)
                            .unwrap_or(OperationClass::InternalWrite);
                        let mode = auto
                            .get("mode")
                            .and_then(Value::as_str)
                            .and_then(Autonomy::parse);
                        (class, mode)
                    })
                    .unwrap_or_else(|| {
                        let method = tool
                            .meta
                            .as_ref()
                            .and_then(|m| m.get("method"))
                            .and_then(Value::as_str)
                            .unwrap_or_default()
                            .to_ascii_uppercase();
                        let class = if matches!(method.as_str(), "GET" | "HEAD" | "OPTIONS") {
                            OperationClass::Read
                        } else {
                            OperationClass::InternalWrite
                        };
                        (class, None)
                    });
                offered.push(Offered {
                    tool,
                    kind: Kind::Bridged {
                        set: bridged_set.clone(),
                        class,
                        mode,
                    },
                });
            }
        }
        if self.plane() == AgentPlane::Product {
            offered.retain(|o| !is_platform_tool_name(&o.tool.name));
        }
        let threshold = self.inner.lazy_tool_threshold;
        let listed = if threshold > 0 && offered.len() > threshold {
            let search_tool = tool_of(
                "search_tools",
                "Searches the full catalog of allowed platform tools by keyword or area prefix and returns their full input schemas for immediate calling.",
                json!({
                    "type": "object",
                    "additionalProperties": false,
                    "properties": {
                        "query": { "type": "string" },
                        "limit": { "type": "integer", "minimum": 1, "maximum": 50 }
                    }
                }),
                false,
            );
            let mut core: Vec<Tool> = offered
                .iter()
                .filter(|o| {
                    matches!(
                        o.tool.name.as_str(),
                        "search"
                            | "message_party"
                            | "ask_principal"
                            | "report_harness_issue"
                            | "request_action"
                            | "memory_list"
                            | "memory_get"
                            | "memory_set"
                            | "memory_patch"
                            | "memory_delete"
                    )
                })
                .map(|o| o.tool.clone())
                .collect();
            core.push(search_tool.clone());
            offered.push(Offered {
                tool: search_tool,
                kind: Kind::SearchTools,
            });
            core
        } else {
            offered.iter().map(|o| o.tool.clone()).collect()
        };
        let reply_tools = reply_tool_names_of(&definition);
        Ok(RunTools {
            agents: self.clone(),
            principal: principal.clone(),
            run,
            definition,
            listed,
            offered,
            hooks,
            reply_tools,
        })
    }

    /// Records a call on the run: its counters, and the call in the
    /// transcript. Deduplicates consecutive identical `approval_required` polls.
    pub(super) async fn record(
        &self,
        run: &str,
        name: &str,
        args: &Map<String, Value>,
        outcome: &str,
        counts: &[(&str, i64)],
    ) -> Result<(), AgentsError> {
        self.record_call(run, name, args, outcome, None, counts, false)
            .await
    }

    /// `record` of a call the runner named by its id, `call_id`, which the
    /// call's transcript entry holds as its ref; `untrusted_call` adds the
    /// id to the run's untrustedCalls, so the completion that takes the
    /// call's result in marks it untrusted and counts it no second time
    /// (#1150).
    #[allow(clippy::too_many_arguments)]
    pub(super) async fn record_call(
        &self,
        run: &str,
        name: &str,
        args: &Map<String, Value>,
        outcome: &str,
        call_id: Option<&str>,
        counts: &[(&str, i64)],
        untrusted_call: bool,
    ) -> Result<(), AgentsError> {
        let call_id = call_id.filter(|c| !c.is_empty());
        let untrusted_call = untrusted_call.then_some(call_id).flatten();
        if !counts.is_empty() || untrusted_call.is_some() {
            let mut client = self.store().client().await?;
            let tx = client.transaction().await?;
            {
                let repositories = self.sys_tx(tx.db(), None)?;
                let runs = repositories.table(&self.parts().runs)?;
                let current = runs
                    .find_one(
                        Some(&obj(json!({ "id": { "eq": run } }))),
                        &FindOptions::default(),
                    )
                    .await?
                    .unwrap_or_default();
                let mut update = Values::new();
                for (field, by) in counts {
                    update.insert((*field).to_owned(), json!(number(&current, field) + by));
                }
                if let Some(call) = untrusted_call {
                    let mut calls = untrusted_calls_of(&current);
                    if calls.insert(call.to_owned()) {
                        update.insert("untrustedCalls".to_owned(), json!(calls));
                    }
                }
                if !update.is_empty() {
                    runs.update_one(&json!(run), &update, &WriteOptions::default())
                        .await?;
                }
            }
            tx.commit().await?;
        }
        if outcome == "approval_required" {
            if let Ok(Some(row)) = self.run_row(run).await {
                if let Some(last) = row
                    .get("transcript")
                    .and_then(Value::as_array)
                    .and_then(|arr| arr.last())
                {
                    if last.get("kind").and_then(Value::as_str) == Some("call")
                        && last.get("tool").and_then(Value::as_str) == Some(name)
                        && last.get("outcome").and_then(Value::as_str) == Some("approval_required")
                        && canonical_json(last.get("args").unwrap_or(&Value::Null))
                            == canonical_json(&Value::Object(args.clone()))
                    {
                        return Ok(());
                    }
                }
            }
        }
        let mut entry = json!({ "kind": "call", "tool": name, "args": args, "outcome": outcome });
        if let Some(call) = call_id {
            entry["ref"] = json!(call);
        }
        self.append(run, vec![entry]).await
    }

    /// The tools offered to the model from `set` plus the sandbox's own,
    /// filtering `_`-prefixed hidden lifecycle hooks (#941), and returning the
    /// names of tools whose results are untrusted.
    fn model_tools_from_set(
        &self,
        set: &RunTools,
        definition: &Values,
    ) -> (Vec<ModelTool>, BTreeSet<String>) {
        let mut untrusted = BTreeSet::new();
        let mut list = Vec::new();
        for tool in &set.listed {
            if is_hidden_lifecycle_hook_name(&tool.name) {
                continue;
            }
            if tool
                .meta
                .as_ref()
                .and_then(|m| m.get("untrusted"))
                .and_then(Value::as_bool)
                .unwrap_or(false)
            {
                untrusted.insert(tool.name.clone());
            }
            list.push(ModelTool {
                name: tool.name.clone(),
                description: tool
                    .description
                    .clone()
                    .unwrap_or_else(|| tool.name.clone()),
                input_schema: tool.input_schema.as_object().cloned().unwrap_or_default(),
            });
        }
        for tool in &self.inner.sandbox_tools {
            if is_hidden_lifecycle_hook_name(&tool.name) || !allowed(definition, &tool.name) {
                continue;
            }
            if tool.untrusted {
                untrusted.insert(tool.name.clone());
            }
            list.push(ModelTool {
                name: tool.name.clone(),
                description: tool.description.clone(),
                input_schema: tool.input_schema.as_object().cloned().unwrap_or_default(),
            });
        }
        (list, untrusted)
    }

    async fn set_run_input_fields(
        &self,
        run_id: &str,
        updates: &[(&str, Value)],
    ) -> Result<(), AgentsError> {
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        {
            let repositories = self.sys_tx(tx.db(), None)?;
            let runs = repositories.table(&self.parts().runs)?;
            let current = runs
                .find_one(
                    Some(&obj(json!({ "id": { "eq": run_id } }))),
                    &FindOptions::default(),
                )
                .await?
                .unwrap_or_default();
            let mut next_input = current
                .get("input")
                .and_then(Value::as_object)
                .cloned()
                .unwrap_or_default();
            for (k, v) in updates {
                next_input.insert((*k).to_owned(), v.clone());
            }
            runs.update_one(
                &json!(run_id),
                &obj(json!({ "input": Value::Object(next_input) })),
                &WriteOptions::default(),
            )
            .await?;
        }
        tx.commit().await?;
        Ok(())
    }

    async fn hydrate_run_core_memory(&self, run_id: &str, run: &Values) -> Option<ModelMessage> {
        let store = self.inner.memory_store.as_ref()?;
        let scope = self.memory_scope_of(run);
        let hydration = hydrate_core_memory(store.as_ref(), &scope).await;
        let fence = if hydration.status == "failed" {
            tracing::warn!(
                run_id,
                reason = hydration.reason.as_deref().unwrap_or("unknown"),
                "agent core memory hydration failed; omitting memory section and fencing core writes"
            );
            MEMORY_FENCE_CORE_UNAVAILABLE
        } else {
            MEMORY_FENCE_NONE
        };
        let _ = self
            .set_run_input_fields(
                run_id,
                &[
                    ("_memoryWriteFence", json!(fence)),
                    (
                        "_memoryHydration",
                        serde_json::to_value(&hydration).unwrap_or(Value::Null),
                    ),
                ],
            )
            .await;
        format_core_memory_message(&hydration, self.inner.memory_onboarding_nudge)
    }

    /// A turn the instance posts its tool results to (D158): the model
    /// provider completes it with the run's tools, runs in-loop self-healing
    /// recovery (#940), hidden lifecycle hooks & reply guard (#941), and
    /// fail-closed core memory hydration (#942), meters usage with tri-state
    /// accumulators, and writes the transcript.
    pub(super) async fn turn(&self, principal: &Principal, body: &Value) -> (u16, Value) {
        match self.turn_of(principal, body).await {
            Ok(answer) => answer,
            Err(err) => (
                err.status,
                refusal_body(err.status, &err.code, &self.redact_text(&err.message)),
            ),
        }
    }

    async fn turn_of(
        &self,
        principal: &Principal,
        body: &Value,
    ) -> Result<(u16, Value), AgentsError> {
        let run = self.run_of(principal).await?;
        let run_id = string(&run, "id");
        if !matches!(string(&run, "status").as_str(), "running" | "waiting") {
            return Ok((409, refusal_body(409, "run_ended", "the run has ended")));
        }
        let agent = string(&run, "agent");
        let stand = self.standing(&agent).await?;
        if let Some(reason) = &stand.paused {
            self.cancel(
                &run_id,
                Some("paused"),
                Some(&format!("the agent is paused ({reason})")),
            )
            .await?;
            return Ok((
                409,
                refusal_body(409, "agent_paused", "the agent is paused"),
            ));
        }
        if stand.agent_capped {
            self.set_paused(Some(&agent), true, Some("budget"), Some("budget"))
                .await?;
            return Ok((
                409,
                refusal_body(409, "agent_paused", "the agent reached its budget's cap"),
            ));
        }
        let definition = self.definition_row(&agent).await?.unwrap_or_default();
        let limits = TurnLimits::from_definition(&definition);
        if let Some(max) = limits.max_turns {
            if number(&run, "turns") >= max {
                return Ok((
                    409,
                    refusal_body(409, "max_turns", "the run took its turns"),
                ));
            }
        }

        let run_tools = self.mcp_tools(principal).await?;
        let registered_tool_names: BTreeSet<String> = run_tools
            .offered
            .iter()
            .map(|o| o.tool.name.clone())
            .collect();
        let mut hook_providers: Vec<Arc<dyn LifecycleHookProvider>> =
            self.inner.lifecycle_hooks.clone();
        if !run_tools.hooks.is_empty() {
            hook_providers.push(Arc::new(RunToolsHookAdapter {
                agents: self.clone(),
                principal: principal.clone(),
                run: run.clone(),
                hooks: run_tools.hooks.clone(),
            }));
        }
        let (tools, untrusted) = self.model_tools_from_set(&run_tools, &definition);
        let recorded: Vec<Value> = run
            .get("transcript")
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        let mut untrusted_calls = untrusted_calls_of(&run);
        let call_names_by_id = call_names_from_history(&recorded);

        let mut incoming = Vec::new();
        let mut has_explicit_compaction = false;
        if let Some(compaction) = body.get("compaction").filter(|v| !v.is_null()) {
            has_explicit_compaction = true;
            let prior_untrusted = recorded
                .iter()
                .any(|e| e.get("untrusted").and_then(Value::as_bool).unwrap_or(false));
            let summary_text = compaction
                .as_str()
                .or_else(|| compaction.get("summary").and_then(Value::as_str))
                .unwrap_or_default();
            let mut ce = json!({
                "kind": "compaction",
                "content": summary_text,
                "compaction": compaction,
            });
            if prior_untrusted {
                ce["untrusted"] = json!(true);
            }
            incoming.push(ce);
        }
        if has_explicit_compaction && !hook_providers.is_empty() {
            let payload = obj(json!({ "runId": run_id, "agent": string(&definition, "name") }));
            if let Some(post_text) = call_lifecycle_hooks(
                &hook_providers,
                HOOK_POST_COMPACT,
                &payload,
                Duration::from_millis(DEFAULT_HOOK_TIMEOUT_MS),
                DEFAULT_MAX_HOOK_RESULT_BYTES,
            )
            .await
            {
                let framed = semantic_section("post-compact-context", &post_text, true, None);
                incoming.push(json!({
                    "kind": "message",
                    "role": "user",
                    "content": framed,
                    "untrusted": true,
                }));
            }
        }
        let incoming_parsed = incoming_of(
            body,
            &untrusted_calls,
            &call_names_by_id,
            &registered_tool_names,
            &run_tools.reply_tools,
        );
        incoming.extend(incoming_parsed.entries);
        if !incoming.is_empty() {
            self.append(&run_id, incoming.clone()).await?;
        }
        // An untrusted result counts once: not again when the gate or the MCP
        // tool that ran its call counted it (#1150).
        let results: Vec<IncomingToolResult> = incoming
            .iter()
            .filter(|e| e["untrusted"] == json!(true) && e["role"] == json!("tool"))
            .map(|e| IncomingToolResult {
                call_id: e
                    .get("toolCallId")
                    .and_then(Value::as_str)
                    .map(str::to_owned),
                tool: e.get("tool").and_then(Value::as_str).map(str::to_owned),
            })
            .collect();
        let counted_before =
            untrusted_results_counted(&recorded, &untrusted_calls, &results, |tool| {
                untrusted.contains(tool) || super::routes::classify_local_tool(tool, &Map::new()).1
            });
        let outside = (results.len() - counted_before.len()) as i64;
        if outside > 0 {
            self.update(
                &self.parts().runs,
                &run_id,
                json!({ "untrusted": number(&run, "untrusted") + outside }),
            )
            .await?;
        }
        if incoming_parsed.disarmed_reply {
            let _ = self
                .set_run_input_fields(&run_id, &[("_replyAttempted", json!(true))])
                .await;
        }

        let core_memory_msg = self.hydrate_run_core_memory(&run_id, &run).await;

        let history: Vec<Value> = recorded
            .iter()
            .cloned()
            .chain(incoming.iter().map(|e| self.redact(e)))
            .collect();
        let any_history_untrusted = history
            .iter()
            .any(|e| e.get("untrusted").and_then(Value::as_bool).unwrap_or(false));
        let mut messages = messages_of(
            opt(&definition, "instructions"),
            core_memory_msg.clone(),
            &history,
        );
        if limits.error_reflection_hint && incoming_parsed.saw_tool_error {
            messages.push(message_of(
                ModelRole::User,
                ERROR_REFLECTION_HINT.to_owned(),
            ));
        }
        let turn_resources = self.resource_signals_of(&run, &limits);
        maybe_push_resource_signal(&mut messages, &limits, &turn_resources);

        let slot = self.model_slot_of(&definition)?;
        let provider = self.providers().model(&slot)?;
        let mut state = TurnLoopState {
            run_id: &run_id,
            agent: &agent,
            slot: &slot,
            definition: &definition,
            limits: &limits,
            resources: turn_resources,
            tools: &tools,
            untrusted: &untrusted,
            untrusted_calls: &mut untrusted_calls,
            hook_providers: &hook_providers,
            core_memory_msg: core_memory_msg.as_ref(),
            any_history_untrusted,
            incoming_disarmed_reply: incoming_parsed.disarmed_reply,
            messages,
            context_recoveries_used: 0,
            token_recoveries_used: 0,
            stop_rejections_used: 0,
            reply_reminders_used: 0,
            images_stripped: false,
        };
        self.execute_turn_loop(provider.as_ref(), &mut state).await
    }

    async fn execute_turn_loop(
        &self,
        provider: &dyn crate::providers::ModelProvider,
        st: &mut TurnLoopState<'_>,
    ) -> Result<(u16, Value), AgentsError> {
        loop {
            let turn = ModelTurn {
                model: opt(st.definition, "model"),
                messages: st.messages.clone(),
                tools: st.tools.to_vec(),
                max_tokens: st.limits.max_tokens,
                effort: st.limits.effort,
                resources: Some(st.resources.clone()),
            };
            let completion = match provider.complete(&turn).await {
                Ok(c) => c,
                Err(err) => {
                    let unsupported_img = is_unsupported_image_error(err.as_ref());
                    let context_overflow = is_context_overflow_error(err.as_ref());
                    let err_msg = err.to_string();
                    drop(err);
                    if self
                        .try_recover_turn_error(provider, st, unsupported_img, context_overflow)
                        .await?
                    {
                        continue;
                    }
                    let detail = self.redact_text(&err_msg);
                    let _ = self
                        .append(
                            st.run_id,
                            vec![json!({ "kind": "note", "content": format!("model_failed: {detail}") })],
                        )
                        .await;
                    let short: String = format!("model_failed: {detail}")
                        .chars()
                        .take(2000)
                        .collect();
                    let _ = self
                        .update(&self.parts().runs, st.run_id, json!({ "detail": short }))
                        .await;
                    return Ok((502, refusal_body(502, "model_failed", &detail)));
                }
            };

            // 3. stop == MaxTokens truncation recovery (#940).
            if completion.stop == ModelStop::MaxTokens {
                let dropped = completion.tool_calls.len();
                let mut safe = completion;
                safe.tool_calls.clear();
                let resp = self.commit_turn_completion(st, &safe).await?;
                if dropped > 0 {
                    let _ = self
                        .append(
                            st.run_id,
                            vec![json!({
                                "kind": "note",
                                "content": format!("maxTokens reached: discarded {dropped} partial tool call(s)"),
                            })],
                        )
                        .await;
                }
                if st.token_recoveries_used < st.limits.max_token_recoveries {
                    st.token_recoveries_used += 1;
                    let _ = self
                        .append(
                            st.run_id,
                            vec![json!({
                                "kind": "message",
                                "role": "user",
                                "content": MAX_TOKENS_RECOVERY_MESSAGE,
                            })],
                        )
                        .await;
                    st.messages
                        .push(message_of(ModelRole::Assistant, safe.content));
                    st.messages.push(message_of(
                        ModelRole::User,
                        MAX_TOKENS_RECOVERY_MESSAGE.to_owned(),
                    ));
                    continue;
                }
                return Ok((200, resp));
            }

            // 4. Hidden _Stop lifecycle hook + advisory requireReply guard (#941).
            if completion.stop == ModelStop::End
                && completion.tool_calls.is_empty()
                && self.handle_stop_guards(st, &completion).await?
            {
                continue;
            }

            let resp = self.commit_turn_completion(st, &completion).await?;
            return Ok((200, resp));
        }
    }

    async fn try_recover_turn_error(
        &self,
        provider: &dyn crate::providers::ModelProvider,
        st: &mut TurnLoopState<'_>,
        unsupported_img: bool,
        context_overflow: bool,
    ) -> Result<bool, AgentsError> {
        // 1. Unsupported-image graceful stripping (#940).
        if !st.images_stripped && unsupported_img {
            let (stripped_msgs, count) = strip_unsupported_images(&st.messages);
            if count > 0 {
                st.images_stripped = true;
                st.messages = stripped_msgs;
                let _ = self
                    .append(
                        st.run_id,
                        vec![json!({
                            "kind": "note",
                            "content": format!("stripped {count} unsupported image block(s) and retried turn"),
                        })],
                    )
                    .await;
                return Ok(true);
            }
        }
        // 2. Reactive context-overflow halving ladder (#940) + _PostCompact hook (#941).
        if context_overflow && st.context_recoveries_used < st.limits.max_context_recoveries {
            let remaining = st.limits.max_context_recoveries - st.context_recoveries_used;
            let model_opt = opt(st.definition, "model");
            let rec = recover_from_context_overflow(
                provider,
                model_opt.as_deref(),
                &st.messages,
                remaining,
                st.limits.min_compaction_budget,
            )
            .await;
            st.context_recoveries_used += rec.attempts.max(1);
            if rec.recovered {
                let comp_untrusted = rec.untrusted || st.any_history_untrusted;
                let mut new_entries = vec![json!({
                    "kind": "compaction",
                    "content": rec.summary,
                    "untrusted": comp_untrusted,
                    "compaction": {
                        "summary": rec.summary,
                        "reactive": true,
                        "attempt": rec.attempt,
                        "budgetBytes": rec.budget_bytes,
                        "rejectedBytes": rec.rejected_bytes,
                    },
                })];
                let mut next_messages = Vec::new();
                if let Some(instructions) = opt(st.definition, "instructions") {
                    next_messages.push(message_of(ModelRole::System, instructions));
                }
                if let Some(core_msg) = st.core_memory_msg {
                    next_messages.push(core_msg.clone());
                }
                let summary_body = if comp_untrusted {
                    semantic_section("compacted-summary", &rec.summary, true, None)
                } else {
                    rec.summary.clone()
                };
                let mut comp_msg = message_of(
                    ModelRole::User,
                    format!("[Compacted earlier conversation summary]\n{summary_body}"),
                );
                comp_msg.untrusted = comp_untrusted;
                next_messages.push(comp_msg);
                if !st.hook_providers.is_empty() {
                    let payload = obj(json!({
                        "runId": st.run_id,
                        "agent": string(st.definition, "name"),
                        "reactive": true,
                    }));
                    if let Some(post_text) = call_lifecycle_hooks(
                        st.hook_providers,
                        HOOK_POST_COMPACT,
                        &payload,
                        Duration::from_millis(DEFAULT_HOOK_TIMEOUT_MS),
                        DEFAULT_MAX_HOOK_RESULT_BYTES,
                    )
                    .await
                    {
                        let framed =
                            semantic_section("post-compact-context", &post_text, true, None);
                        new_entries.push(json!({
                            "kind": "message",
                            "role": "user",
                            "content": framed,
                            "untrusted": true,
                        }));
                        let mut post_msg = message_of(ModelRole::User, framed);
                        post_msg.untrusted = true;
                        next_messages.push(post_msg);
                    }
                }
                let _ = self.append(st.run_id, new_entries).await;
                st.messages = next_messages;
                return Ok(true);
            }
        }
        Ok(false)
    }

    async fn handle_stop_guards(
        &self,
        st: &mut TurnLoopState<'_>,
        completion: &ModelCompletion,
    ) -> Result<bool, AgentsError> {
        let latest_run = self.run_row(st.run_id).await.ok().flatten();
        let reply_attempted = st.incoming_disarmed_reply
            || latest_run
                .as_ref()
                .and_then(|r| r.get("input"))
                .and_then(Value::as_object)
                .and_then(|m| m.get("_replyAttempted"))
                .and_then(Value::as_bool)
                .unwrap_or(false);
        if st.stop_rejections_used < st.limits.stop_max_rejections {
            let hook_obj = if !st.hook_providers.is_empty() {
                let payload = obj(json!({
                    "runId": st.run_id,
                    "agent": string(st.definition, "name"),
                    "content": completion.content,
                    "replyAttempted": reply_attempted,
                }));
                call_lifecycle_hooks(
                    st.hook_providers,
                    HOOK_STOP,
                    &payload,
                    Duration::from_millis(DEFAULT_HOOK_TIMEOUT_MS),
                    DEFAULT_MAX_HOOK_RESULT_BYTES,
                )
                .await
            } else {
                None
            };
            let reply_rem = if st.limits.require_reply
                && !reply_attempted
                && st.reply_reminders_used < st.limits.max_reply_reminders
            {
                Some(build_reply_guard_reminder(&st.limits.reply_tool_names))
            } else {
                None
            };
            if let Some(combined) = combine_stop_feedback(hook_obj.as_deref(), reply_rem.as_deref())
            {
                st.stop_rejections_used += 1;
                if reply_rem.is_some() {
                    st.reply_reminders_used += 1;
                }
                let _ = self.commit_turn_completion(st, completion).await?;
                let _ = self
                    .append(
                        st.run_id,
                        vec![json!({
                            "kind": "message",
                            "role": "user",
                            "content": combined,
                            "untrusted": true,
                        })],
                    )
                    .await;
                st.messages
                    .push(message_of(ModelRole::Assistant, completion.content.clone()));
                let mut fb_msg = message_of(ModelRole::User, combined);
                fb_msg.untrusted = true;
                st.messages.push(fb_msg);
                return Ok(true);
            }
        }
        if is_silent_turn(
            reply_attempted,
            &completion.content,
            completion.usage.output_tokens,
        ) {
            let turn_num = latest_run.as_ref().map_or(1, |r| number(r, "turns") + 1);
            let agent_name = string(st.definition, "name");
            tracing::warn!(
                run_id = st.run_id,
                agent = agent_name.as_str(),
                output_tokens = completion.usage.output_tokens,
                turn = turn_num,
                "silent_turn_warning"
            );
            if let Some(cb) = &self.inner.on_silent_turn {
                cb(SilentTurnWarning {
                    run_id: st.run_id.to_owned(),
                    agent: agent_name,
                    output_tokens: completion.usage.output_tokens,
                    turn: turn_num,
                });
            }
            let _ = self
                .append(
                    st.run_id,
                    vec![json!({
                        "kind": "note",
                        "content": format!("silent_turn_warning: outputTokens={}", completion.usage.output_tokens),
                    })],
                )
                .await;
        }
        Ok(false)
    }

    async fn commit_turn_completion(
        &self,
        st: &mut TurnLoopState<'_>,
        completion: &ModelCompletion,
    ) -> Result<Value, AgentsError> {
        for call in &completion.tool_calls {
            if st.untrusted.contains(&call.name) {
                st.untrusted_calls.insert(call.id.clone());
            }
        }
        let answered_model = completion
            .model
            .clone()
            .or_else(|| completion.usage.model.clone())
            .or_else(|| opt(st.definition, "model"));
        let spent = (self.inner.cost_of)(&completion.usage);
        self.record_turn_usage(
            st.run_id,
            st.slot,
            answered_model.as_deref(),
            &completion.usage,
            spent,
            st.untrusted_calls,
        )
        .await?;
        self.finalize_turn_completion(st.run_id, st.agent, st.definition, completion, spent)
            .await
    }

    async fn record_turn_usage(
        &self,
        run_id: &str,
        slot: &str,
        answered_model: Option<&str>,
        usage: &crate::providers::ModelUsage,
        spent: i64,
        untrusted_calls: &BTreeSet<String>,
    ) -> Result<(), AgentsError> {
        let runs_table = self.inner.definition.table(&self.parts().runs).ok();
        let has_col =
            |name: &str| runs_table.is_some_and(|t| t.columns.iter().any(|c| c.name == name));
        let mut client = self.store().client().await?;
        let tx = client.transaction().await?;
        {
            let repositories = self.sys_tx(tx.db(), None)?;
            let runs = repositories.table(&self.parts().runs)?;
            let current = runs
                .find_one(
                    Some(&obj(json!({ "id": { "eq": run_id } }))),
                    &FindOptions::default(),
                )
                .await?
                .unwrap_or_default();
            let prev = read_stored_tri_state_usage(&current);
            let is_usage_bearing = usage.input_tokens > 0
                || usage.output_tokens > 0
                || usage.cache_read_tokens.is_some()
                || usage.cache_write_tokens.is_some();
            let next_cache_read = fold_tri_state_count(
                &prev.cache_read_tokens,
                usage.cache_read_tokens,
                is_usage_bearing,
            );
            let next_cache_write = fold_tri_state_count(
                &prev.cache_write_tokens,
                usage.cache_write_tokens,
                is_usage_bearing,
            );
            let next_pricing = fold_pricing_identity(
                &prev.pricing_identity,
                Some(slot),
                answered_model,
                is_usage_bearing,
            );
            let integrity =
                compute_usage_integrity(&next_cache_read, &next_cache_write, &next_pricing);
            let next_tri = RunTriStateUsage {
                cache_read_tokens: next_cache_read.clone(),
                cache_write_tokens: next_cache_write.clone(),
                pricing_identity: next_pricing.clone(),
                usage_integrity: integrity.to_owned(),
            };
            let mut next_input = current
                .get("input")
                .and_then(Value::as_object)
                .cloned()
                .unwrap_or_default();
            next_input.insert(
                "_usageTriState".to_owned(),
                serde_json::to_value(&next_tri).unwrap_or(Value::Null),
            );
            let mut update = obj(json!({
                "turns": number(&current, "turns") + 1,
                "inputTokens": number(&current, "inputTokens") + i64::try_from(usage.input_tokens).unwrap_or(0),
                "outputTokens": number(&current, "outputTokens") + i64::try_from(usage.output_tokens).unwrap_or(0),
                "cost": number(&current, "cost") + spent,
                "untrustedCalls": untrusted_calls.iter().collect::<Vec<_>>(),
                "modelSlot": slot,
                "input": Value::Object(next_input),
            }));
            if has_col("cacheReadTokens") {
                update.insert(
                    "cacheReadTokens".to_owned(),
                    exact_count_or_none(&next_cache_read).map_or(Value::Null, |v| json!(v)),
                );
            }
            if has_col("cacheWriteTokens") {
                update.insert(
                    "cacheWriteTokens".to_owned(),
                    exact_count_or_none(&next_cache_write).map_or(Value::Null, |v| json!(v)),
                );
            }
            if has_col("usageIntegrity") {
                update.insert("usageIntegrity".to_owned(), json!(integrity));
            }
            if has_col("pricingIdentity") {
                update.insert(
                    "pricingIdentity".to_owned(),
                    serde_json::to_value(&next_pricing).unwrap_or(Value::Null),
                );
            }
            runs.update_one(&json!(run_id), &update, &WriteOptions::default())
                .await?;
        }
        tx.commit().await?;
        Ok(())
    }

    async fn finalize_turn_completion(
        &self,
        run_id: &str,
        agent: &str,
        definition: &Values,
        completion: &crate::providers::ModelCompletion,
        spent: i64,
    ) -> Result<Value, AgentsError> {
        let answered_model = completion
            .model
            .clone()
            .or_else(|| completion.usage.model.clone())
            .or_else(|| opt(definition, "model"));
        let mut usage = completion.usage.clone();
        if usage.model.is_none() {
            usage.model = answered_model.clone();
        }
        let mut entry = json!({
            "kind": "completion",
            "role": "assistant",
            "content": completion.content,
            "toolCalls": completion.tool_calls,
            "usage": usage,
        });
        if let Some(model) = &answered_model {
            entry["model"] = json!(model);
        }
        if let Some(thinking) = &completion.thinking {
            entry["thinking"] = json!(thinking);
        }
        if let Some(state) = &completion.provider_state {
            entry["providerState"] = state.clone();
        }
        self.append(run_id, vec![entry]).await?;
        self.meter_usage(agent, spent).await?;
        let mut response = json!({
            "content": self.redact_text(&completion.content),
            "toolCalls": self.redact(&json!(completion.tool_calls)),
            "stop": completion.stop,
            "usage": usage,
        });
        if let Ok(Some(latest_run)) = self.run_row(run_id).await {
            let limits = TurnLimits::from_definition(definition);
            response["resources"] = json!(self.resource_signals_of(&latest_run, &limits));
        }
        if let Some(model) = answered_model {
            response["model"] = json!(model);
        }
        if let Some(thinking) = &completion.thinking {
            response["thinking"] = json!(self.redact_text(thinking));
        }
        Ok(response)
    }

    fn resource_signals_of(&self, run: &Values, limits: &TurnLimits) -> ModelResourceSignals {
        let start_ms = millis_of(run.get("startedAt")).or_else(|| millis_of(run.get("createdAt")));
        let elapsed_seconds = start_ms.map(|s| {
            let delta_ms = millis(self.now()).saturating_sub(s).max(0);
            u64::try_from(delta_ms / 1000).unwrap_or(0)
        });
        let max_seconds = limits.max_seconds;
        let remaining_seconds = match (elapsed_seconds, max_seconds) {
            (Some(e), Some(m)) => Some(m.saturating_sub(e)),
            _ => None,
        };
        let turns_used = u64::try_from(number(run, "turns").max(0)).unwrap_or(0);
        let max_turns = limits.max_turns.and_then(|m| u64::try_from(m).ok());
        let remaining_turns = max_turns.map(|m| m.saturating_sub(turns_used));
        let input_tokens = u64::try_from(number(run, "inputTokens").max(0)).unwrap_or(0);
        let output_tokens = u64::try_from(number(run, "outputTokens").max(0)).unwrap_or(0);
        ModelResourceSignals {
            elapsed_seconds,
            max_seconds,
            remaining_seconds,
            turns_used: Some(turns_used),
            max_turns,
            remaining_turns,
            input_tokens: Some(input_tokens),
            output_tokens: Some(output_tokens),
            pacing: limits.pacing,
        }
    }
}

struct TurnLimits {
    max_turns: Option<i64>,
    max_seconds: Option<u64>,
    max_tokens: Option<u32>,
    effort: Option<ModelEffort>,
    pacing: Option<AgentPacing>,
    resource_signal_prompt: Option<bool>,
    max_context_recoveries: usize,
    max_token_recoveries: usize,
    min_compaction_budget: usize,
    stop_max_rejections: usize,
    require_reply: bool,
    max_reply_reminders: usize,
    error_reflection_hint: bool,
    reply_tool_names: Vec<String>,
}

impl TurnLimits {
    fn from_definition(definition: &Values) -> Self {
        let limits = definition.get("limits").and_then(Value::as_object);
        let u_or = |k: &str, default: usize| -> usize {
            limits
                .and_then(|l| l.get(k))
                .and_then(Value::as_u64)
                .map_or(default, |v| v as usize)
        };
        let effort = opt(definition, "effort")
            .or_else(|| {
                limits
                    .and_then(|l| l.get("effort"))
                    .and_then(Value::as_str)
                    .map(str::to_owned)
            })
            .and_then(|s| ModelEffort::parse(&s));
        let pacing = opt(definition, "pacing")
            .or_else(|| {
                limits
                    .and_then(|l| l.get("pacing"))
                    .and_then(Value::as_str)
                    .map(str::to_owned)
            })
            .and_then(|s| AgentPacing::parse(&s));
        let max_seconds = limits
            .and_then(|l| l.get("maxSeconds").or_else(|| l.get("wallSeconds")))
            .and_then(Value::as_u64)
            .filter(|&v| v > 0);
        let max_tokens = limits
            .and_then(|l| l.get("maxTokens"))
            .and_then(Value::as_u64)
            .filter(|&v| v > 0)
            .and_then(|v| u32::try_from(v).ok());
        Self {
            max_turns: limits
                .and_then(|l| l.get("maxTurns"))
                .map(|v| as_number(Some(v))),
            max_seconds,
            max_tokens,
            effort,
            pacing,
            resource_signal_prompt: limits
                .and_then(|l| l.get("resourceSignalPrompt"))
                .and_then(Value::as_bool),
            max_context_recoveries: u_or(
                "maxContextRecoveriesPerTurn",
                DEFAULT_MAX_CONTEXT_RECOVERIES_PER_TURN,
            ),
            max_token_recoveries: u_or(
                "maxTokenRecoveriesPerTurn",
                DEFAULT_MAX_TOKEN_RECOVERIES_PER_TURN,
            ),
            min_compaction_budget: u_or(
                "minCompactionBudgetBytes",
                DEFAULT_MIN_COMPACTION_BUDGET_BYTES,
            ),
            stop_max_rejections: u_or("stopMaxRejections", DEFAULT_STOP_MAX_REJECTIONS),
            require_reply: limits
                .and_then(|l| l.get("requireReply"))
                .and_then(Value::as_bool)
                .unwrap_or(false),
            max_reply_reminders: u_or("maxReplyReminders", DEFAULT_MAX_REPLY_REMINDERS),
            error_reflection_hint: limits
                .and_then(|l| l.get("errorReflectionHint"))
                .and_then(Value::as_bool)
                .unwrap_or(false),
            reply_tool_names: reply_tool_list_of(definition),
        }
    }
}

struct TurnLoopState<'a> {
    run_id: &'a str,
    agent: &'a str,
    slot: &'a str,
    definition: &'a Values,
    limits: &'a TurnLimits,
    resources: ModelResourceSignals,
    tools: &'a [ModelTool],
    untrusted: &'a BTreeSet<String>,
    untrusted_calls: &'a mut BTreeSet<String>,
    hook_providers: &'a [Arc<dyn LifecycleHookProvider>],
    core_memory_msg: Option<&'a ModelMessage>,
    any_history_untrusted: bool,
    incoming_disarmed_reply: bool,
    messages: Vec<ModelMessage>,
    context_recoveries_used: usize,
    token_recoveries_used: usize,
    stop_rejections_used: usize,
    reply_reminders_used: usize,
    images_stripped: bool,
}

fn maybe_push_resource_signal(
    messages: &mut Vec<ModelMessage>,
    limits: &TurnLimits,
    resources: &ModelResourceSignals,
) {
    let should_inject = limits
        .resource_signal_prompt
        .unwrap_or_else(|| resources.pacing.is_some());
    if !should_inject {
        return;
    }
    let signal_text = format_resource_signals_prompt(resources);
    if !signal_text.is_empty() {
        messages.push(message_of(ModelRole::User, signal_text));
    }
}

fn reply_tool_list_of(definition: &Values) -> Vec<String> {
    if let Some(arr) = definition
        .get("limits")
        .and_then(Value::as_object)
        .and_then(|l| l.get("replyToolNames"))
        .and_then(Value::as_array)
    {
        let names: Vec<String> = arr
            .iter()
            .filter_map(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .collect();
        if !names.is_empty() {
            return names;
        }
    }
    DEFAULT_REPLY_TOOL_NAMES
        .iter()
        .map(|s| (*s).to_owned())
        .collect()
}

fn reply_tool_names_of(definition: &Values) -> BTreeSet<String> {
    reply_tool_list_of(definition).into_iter().collect()
}

/// The outcomes of a call entry whose counters the gate, a credential route
/// or an MCP tool moved: the call was allowed, or ran.
const COUNTED_CALL_OUTCOMES: [&str; 3] = ["allowed", "done", "ok"];

/// A tool result a completion takes in: its call's id and the tool the call
/// named.
#[derive(Debug, Clone, Default)]
pub(super) struct IncomingToolResult {
    pub(super) call_id: Option<String>,
    pub(super) tool: Option<String>,
}

/// Which of a completion's incoming untrusted tool results the run already
/// counted, by index in `incoming`, so each untrusted call counts once
/// (#1150). The gate and the credential routes count a call as they allow
/// or run it and record it under its id (ref): a record under the call's id
/// counted it when the call is among `untrusted_calls`, which the gate fills
/// for an untrusted call. An MCP tool counts the call it runs too, but its
/// record holds no call id: it counted the result of a call to it that the
/// completion which made the call issued, a record after that completion to
/// a result, in order, the results already taken in having had theirs.
/// `tool_untrusted` says whether a tool is untrusted of itself, as the MCP
/// tool that counted it was.
pub(super) fn untrusted_results_counted(
    recorded: &[Value],
    untrusted_calls: &BTreeSet<String>,
    incoming: &[IncomingToolResult],
    tool_untrusted: impl Fn(&str) -> bool,
) -> BTreeSet<usize> {
    let text = |e: &Value, key: &str| {
        e.get(key)
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned()
    };
    let counted_outcome = |e: &Value| COUNTED_CALL_OUTCOMES.contains(&text(e, "outcome").as_str());
    let mut counted = BTreeSet::new();
    let refs: BTreeSet<String> = recorded
        .iter()
        .filter(|e| text(e, "kind") == "call" && !text(e, "ref").is_empty() && counted_outcome(e))
        .map(|e| text(e, "ref"))
        .collect();
    let calls_of = |e: &Value| -> Vec<(String, String)> {
        e.get("toolCalls")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
            .map(|c| (text(c, "id"), text(c, "name")))
            .collect()
    };
    let mut left: BTreeMap<(usize, String), Vec<usize>> = BTreeMap::new();
    for (at, result) in incoming.iter().enumerate() {
        let Some(call_id) = result.call_id.as_deref().filter(|c| !c.is_empty()) else {
            continue;
        };
        if refs.contains(call_id) {
            if untrusted_calls.contains(call_id) {
                counted.insert(at);
            }
            continue;
        }
        let Some(tool) = result
            .tool
            .as_deref()
            .filter(|t| !t.is_empty() && tool_untrusted(t))
        else {
            continue;
        };
        let Some(issued) = recorded.iter().position(|e| {
            text(e, "kind") == "completion"
                && calls_of(e)
                    .iter()
                    .any(|(id, name)| id == call_id && name == tool)
        }) else {
            continue;
        };
        let records = left.entry((issued, tool.to_owned())).or_insert_with(|| {
            let calls: BTreeSet<String> = calls_of(&recorded[issued])
                .into_iter()
                .filter(|(_, name)| name == tool)
                .map(|(id, _)| id)
                .collect();
            let mut records: Vec<usize> = (issued + 1..recorded.len())
                .filter(|&i| {
                    let e = &recorded[i];
                    text(e, "kind") == "call"
                        && text(e, "ref").is_empty()
                        && text(e, "tool") == tool
                        && counted_outcome(e)
                })
                .collect();
            // The results of the completion's calls already taken in had a record each.
            for e in &recorded[issued + 1..] {
                if records.is_empty() {
                    break;
                }
                let id = text(e, "toolCallId");
                if text(e, "kind") == "message"
                    && text(e, "role") == "tool"
                    && calls.contains(&id)
                    && !refs.contains(&id)
                {
                    records.remove(0);
                }
            }
            records
        });
        if !records.is_empty() {
            records.remove(0);
            counted.insert(at);
        }
    }
    counted
}

fn untrusted_calls_of(run: &Values) -> BTreeSet<String> {
    run.get("untrustedCalls")
        .and_then(Value::as_array)
        .map(|items| {
            items
                .iter()
                .map(|i| match i {
                    Value::String(s) => s.clone(),
                    other => other.to_string(),
                })
                .collect()
        })
        .unwrap_or_default()
}

fn call_names_from_history(history: &[Value]) -> BTreeMap<String, String> {
    let mut map = BTreeMap::new();
    for entry in history {
        if entry.get("kind").and_then(Value::as_str) != Some("completion") {
            continue;
        }
        for call in entry
            .get("toolCalls")
            .and_then(Value::as_array)
            .into_iter()
            .flatten()
        {
            if let (Some(id), Some(name)) = (
                call.get("id").and_then(Value::as_str),
                call.get("name").and_then(Value::as_str),
            ) {
                map.insert(id.to_owned(), name.to_owned());
            }
        }
    }
    map
}

struct ParsedIncoming {
    entries: Vec<Value>,
    disarmed_reply: bool,
    saw_tool_error: bool,
}

fn tool_result_looks_like_error(content: &str) -> bool {
    let trimmed = content.trim();
    if trimmed.is_empty() {
        return false;
    }
    if let Ok(Value::Object(obj)) = serde_json::from_str::<Value>(trimmed) {
        if obj.get("isError").and_then(Value::as_bool).unwrap_or(false)
            || obj.get("error").is_some_and(|v| !v.is_null())
            || obj.get("status").and_then(Value::as_u64).unwrap_or(0) >= 400
        {
            return true;
        }
    }
    let lower = trimmed.to_ascii_lowercase();
    lower.starts_with("error") || lower.starts_with("failed")
}

/// The messages a runner posts with a turn, as transcript entries: its
/// tool results and user messages, each a tool result of a call marked
/// untrusted, and anything it sends as a user, marked untrusted: data.
fn incoming_of(
    body: &Value,
    untrusted_calls: &BTreeSet<String>,
    call_names_by_id: &BTreeMap<String, String>,
    registered_tools: &BTreeSet<String>,
    reply_tools: &BTreeSet<String>,
) -> ParsedIncoming {
    let mut entries = Vec::new();
    let mut disarmed_reply = false;
    let mut saw_tool_error = false;
    for message in body
        .get("messages")
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
    {
        let role = message
            .get("role")
            .and_then(Value::as_str)
            .unwrap_or_default();
        if role != "tool" && role != "user" {
            continue;
        }
        let content_str = message
            .get("content")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let mut entry = json!({
            "kind": "message",
            "role": role,
            "content": content_str,
        });
        if let Some(blocks) = message.get("blocks").and_then(Value::as_array) {
            if !blocks.is_empty() {
                entry["blocks"] = Value::Array(blocks.clone());
            }
        } else if let Some(blocks) = message.get("content").and_then(Value::as_array) {
            if !blocks.is_empty() {
                entry["blocks"] = Value::Array(blocks.clone());
            }
        }
        let call = message.get("toolCallId").and_then(Value::as_str);
        if let Some(call) = call {
            entry["toolCallId"] = json!(call);
        }
        let resolved_tool = message
            .get("toolName")
            .or_else(|| message.get("tool"))
            .and_then(Value::as_str)
            .map(str::to_owned)
            .or_else(|| call.and_then(|c| call_names_by_id.get(c).cloned()));
        if let Some(tool_name) = &resolved_tool {
            entry["tool"] = json!(tool_name);
        }
        if role == "tool" {
            if tool_result_looks_like_error(content_str) {
                saw_tool_error = true;
            } else if let Some(tool_name) = &resolved_tool {
                // Only real registered non-hook reply tools disarm requireReply (#941).
                if !is_hidden_lifecycle_hook_name(tool_name)
                    && registered_tools.contains(tool_name)
                    && reply_tools.contains(tool_name)
                {
                    disarmed_reply = true;
                }
            }
        }
        let explicit_untrusted = message
            .get("untrusted")
            .and_then(Value::as_bool)
            .unwrap_or(false);
        if call.is_some_and(|c| untrusted_calls.contains(c)) || role == "user" || explicit_untrusted
        {
            entry["untrusted"] = json!(true);
        }
        entries.push(entry);
    }
    ParsedIncoming {
        entries,
        disarmed_reply,
        saw_tool_error,
    }
}

/// A turn's messages: standing `definition.instructions` byte-for-byte verbatim (#940),
/// optional hydrated `<core-memory>` untrusted user message (#942), compaction replay
/// from the last `kind == "compaction"` entry preserving `untrusted` taint (#940),
/// and subsequent transcript entries with untrusted delimiter escaping.
fn messages_of(
    instructions: Option<String>,
    core_memory_msg: Option<ModelMessage>,
    history: &[Value],
) -> Vec<ModelMessage> {
    let mut messages = Vec::new();
    // Standing definition.instructions MUST stay byte-for-byte verbatim (#940).
    if let Some(instructions) = instructions {
        messages.push(message_of(ModelRole::System, instructions));
    }
    if let Some(core_msg) = core_memory_msg {
        messages.push(core_msg);
    }
    let last_compaction = history
        .iter()
        .rposition(|e| e.get("kind").and_then(Value::as_str) == Some("compaction"));
    let active = if let Some(idx) = last_compaction {
        let comp = &history[idx];
        let comp_untrusted = history[..=idx]
            .iter()
            .any(|e| e.get("untrusted").and_then(Value::as_bool).unwrap_or(false));
        let summary = comp
            .get("content")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .or_else(|| {
                comp.get("compaction").and_then(|c| {
                    c.as_str()
                        .or_else(|| c.get("summary").and_then(Value::as_str))
                })
            })
            .unwrap_or_default();
        if !summary.is_empty() {
            let body = if comp_untrusted {
                semantic_section("compacted-summary", summary, true, None)
            } else {
                summary.to_owned()
            };
            let mut m = message_of(
                ModelRole::User,
                format!("[Compacted earlier conversation summary]\n{body}"),
            );
            m.untrusted = comp_untrusted;
            messages.push(m);
        }
        &history[idx + 1..]
    } else {
        history
    };

    for entry in active {
        let untrusted = entry
            .get("untrusted")
            .and_then(Value::as_bool)
            .unwrap_or(false);
        let raw_content = entry
            .get("content")
            .and_then(Value::as_str)
            .unwrap_or_default();
        let blocks: Vec<ModelContentBlock> = entry
            .get("blocks")
            .and_then(Value::as_array)
            .map(|arr| {
                arr.iter()
                    .filter_map(|b| serde_json::from_value::<ModelContentBlock>(b.clone()).ok())
                    .collect()
            })
            .unwrap_or_default();
        let mut message = match entry.get("kind").and_then(Value::as_str) {
            Some("task") => {
                let text = if untrusted {
                    escape_semantic_text(raw_content)
                } else {
                    raw_content.to_owned()
                };
                message_of(ModelRole::User, text)
            }
            Some("message") => {
                let role = match entry.get("role").and_then(Value::as_str) {
                    Some("user") => ModelRole::User,
                    Some("assistant") => ModelRole::Assistant,
                    Some("system") => ModelRole::System,
                    _ => ModelRole::Tool,
                };
                let already_framed = raw_content.starts_with("<post-compact-context")
                    || raw_content.starts_with("<core-memory");
                let text = if untrusted && !already_framed {
                    escape_semantic_text(raw_content)
                } else {
                    raw_content.to_owned()
                };
                let mut m = message_of(role, text);
                m.blocks = blocks;
                m.tool_call_id = entry
                    .get("toolCallId")
                    .and_then(Value::as_str)
                    .map(str::to_owned);
                m.tool_name = entry.get("tool").and_then(Value::as_str).map(str::to_owned);
                m
            }
            Some("completion") => {
                let mut m = message_of(ModelRole::Assistant, raw_content.to_owned());
                m.tool_calls = entry
                    .get("toolCalls")
                    .and_then(Value::as_array)
                    .map(|calls| {
                        calls
                            .iter()
                            .filter_map(|c| serde_json::from_value::<ModelToolCall>(c.clone()).ok())
                            .collect()
                    })
                    .unwrap_or_default();
                m.provider_state = entry.get("providerState").filter(|s| !s.is_null()).cloned();
                messages.push(m);
                continue;
            }
            _ => continue,
        };
        message.untrusted = untrusted;
        messages.push(message);
    }
    messages
}

fn message_of(role: ModelRole, content: String) -> ModelMessage {
    ModelMessage {
        role,
        content,
        blocks: Vec::new(),
        tool_call_id: None,
        tool_name: None,
        tool_calls: Vec::new(),
        provider_state: None,
        untrusted: false,
    }
}

fn register_memory_tools_offered(definition: &Values, offered: &mut Vec<Offered>) {
    if allowed(definition, "memory_list") {
        let mut t = tool_of(
            "memory_list",
            "Lists available durable memory slugs (metadata only).",
            json!({ "type": "object", "properties": {} }),
            false,
        );
        t.annotations = Some(obj(json!({ "readOnlyHint": true })));
        offered.push(Offered {
            tool: t,
            kind: Kind::MemoryList,
        });
    }
    if allowed(definition, "memory_get") {
        let mut t = tool_of(
            "memory_get",
            "Reads a durable memory entry by slug, returning body and optimistic _version.",
            json!({
                "type": "object",
                "required": ["slug"],
                "properties": { "slug": { "type": "string" } }
            }),
            false,
        );
        t.annotations = Some(obj(json!({ "readOnlyHint": true })));
        offered.push(Offered {
            tool: t,
            kind: Kind::MemoryGet,
        });
    }
    if allowed(definition, "memory_set") {
        offered.push(Offered {
            tool: tool_of(
                "memory_set",
                "Creates or updates a durable memory entry with optional expectedVersion CAS.",
                json!({
                    "type": "object",
                    "required": ["slug", "body"],
                    "properties": {
                        "slug": { "type": "string" },
                        "body": { "type": "string" },
                        "tier": { "type": "string" },
                        "source": { "type": "string" },
                        "expectedVersion": { "type": "integer" }
                    }
                }),
                false,
            ),
            kind: Kind::MemorySet,
        });
    }
    if allowed(definition, "memory_patch") {
        offered.push(Offered {
            tool: tool_of(
                "memory_patch",
                "Applies a targeted substring replacement to an existing durable memory entry with CAS.",
                json!({
                    "type": "object",
                    "required": ["slug", "find", "replace"],
                    "properties": {
                        "slug": { "type": "string" },
                        "find": { "type": "string" },
                        "replace": { "type": "string" },
                        "source": { "type": "string" },
                        "expectedVersion": { "type": "integer" }
                    }
                }),
                false,
            ),
            kind: Kind::MemoryPatch,
        });
    }
    if allowed(definition, "memory_delete") {
        offered.push(Offered {
            tool: tool_of(
                "memory_delete",
                "Soft-deletes a durable memory entry (defaults to 'ask' autonomy unless overridden by policy).",
                json!({
                    "type": "object",
                    "required": ["slug"],
                    "properties": {
                        "slug": { "type": "string" },
                        "expectedVersion": { "type": "integer" }
                    }
                }),
                false,
            ),
            kind: Kind::MemoryDelete,
        });
    }
}

struct RunToolsHookAdapter {
    agents: Agents,
    principal: Principal,
    run: Values,
    hooks: BTreeMap<String, AgentTool>,
}

#[async_trait]
impl LifecycleHookProvider for RunToolsHookAdapter {
    async fn call_hook(
        &self,
        hook_name: &str,
        payload: &Map<String, Value>,
    ) -> Result<Option<String>, BoxError> {
        let Some(tool) = self.hooks.get(hook_name) else {
            return Ok(None);
        };
        let mut client = self.agents.store().client().await?;
        let tx = client.transaction().await?;
        let result = {
            let repositories =
                self.agents
                    .as_principal(tx.db(), &self.principal, run_channel(&self.run))?;
            let ctx = AgentToolContext {
                repositories: &repositories,
                principal: &self.principal,
                run: &self.run,
                args: payload,
            };
            tool.run.run(&ctx).await?
        };
        tx.commit().await?;
        Ok(extract_hook_text(&result))
    }
}

fn extract_hook_text(val: &Value) -> Option<String> {
    match val {
        Value::Null => None,
        Value::String(s) => (!s.trim().is_empty()).then(|| s.clone()),
        Value::Object(map) => {
            for k in ["text", "message", "objection", "content"] {
                if let Some(s) = map.get(k).and_then(Value::as_str) {
                    return (!s.trim().is_empty()).then(|| s.to_owned());
                }
            }
            let raw = serde_json::to_string(val).ok()?;
            (!raw.trim().is_empty()).then_some(raw)
        }
        other => {
            let raw = other.to_string();
            (!raw.trim().is_empty()).then_some(raw)
        }
    }
}

pub(super) fn refusal_body(status: u16, code: &str, detail: &str) -> Value {
    json!({ "type": "about:blank", "title": code, "status": status, "code": code, "detail": detail })
}

pub(super) fn run_channel(run: &Values) -> Option<&str> {
    run.get("input")
        .and_then(Value::as_object)
        .and_then(|input| input.get("channel"))
        .and_then(Value::as_str)
        .filter(|c| !c.is_empty())
}

impl RunTools {
    async fn call_app(
        &self,
        name: &str,
        args: &Map<String, Value>,
    ) -> Result<CallOutcome, AgentsError> {
        let agents = &self.agents;
        let run_id = string(&self.run, "id");
        let Some(tool) = agents.inner.tools.get(name).cloned() else {
            return Ok(problem(404, "not_found", &format!("no tool {name}"), None));
        };
        if matches!(
            tool.class,
            OperationClass::ExternalEgress | OperationClass::MessageParty
        ) {
            let egress = agents
                .check_egress(
                    &self.principal,
                    super::ifc::CheckEgressInput {
                        operation: name.to_owned(),
                        operation_class: tool.class,
                        params: Value::Object(args.clone()),
                        destination: None,
                        destination_table: None,
                        destination_row: None,
                        owner_field: None,
                        summary: None,
                    },
                )
                .await?;
            if !egress.allowed {
                let code = egress.code.as_deref().unwrap_or("forbidden");
                let detail = egress.detail.as_deref().unwrap_or("egress denied");
                agents.record(&run_id, name, args, code, &[]).await?;
                return Ok(problem(
                    egress.status,
                    code,
                    detail,
                    egress.approval.as_deref(),
                ));
            }
        }
        let gated = agents
            .gate(
                &self.principal,
                name,
                &Value::Object(args.clone()),
                Some(tool.class),
                tool.mode,
            )
            .await?;
        let mode = match &gated {
            GateOutcome::Run { mode, .. } => *mode,
            GateOutcome::Refused {
                status,
                code,
                detail,
                approval,
            } => {
                agents.record(&run_id, name, args, code, &[]).await?;
                return Ok(problem(*status, code, detail, approval.as_deref()));
            }
        };
        let ran: Result<Value, AgentsError> = async {
            let mut client = agents.store().client().await?;
            let tx = client.transaction().await?;
            let result = {
                let repositories =
                    agents.as_principal(tx.db(), &self.principal, run_channel(&self.run))?;
                let ctx = AgentToolContext {
                    repositories: &repositories,
                    principal: &self.principal,
                    run: &self.run,
                    args,
                };
                tool.run.run(&ctx).await.map_err(AgentsError::from)?
            };
            tx.commit().await?;
            Ok(result)
        }
        .await;
        match ran {
            Ok(result) => {
                let mut counts = vec![(counter(tool.class), 1)];
                if tool.untrusted {
                    counts.push(("untrusted", 1));
                }
                agents.record(&run_id, name, args, "done", &counts).await?;
                if mode == Autonomy::Tell {
                    let mut client = agents.store().client().await?;
                    let tx = client.transaction().await?;
                    agents
                        .raise_in(
                            tx.db(),
                            &agents.parts().runs,
                            &run_id,
                            "agent.acted",
                            json!({ "tool": name }),
                            None,
                        )
                        .await?;
                    tx.commit().await?;
                }
                Ok(CallOutcome::Result(if tool.untrusted {
                    json!({ "untrusted": true, "content": result })
                } else {
                    result
                }))
            }
            Err(err) => {
                let status = status_of(&err);
                agents
                    .record(&run_id, name, args, &format!("failed {status}"), &[])
                    .await?;
                let code = match status {
                    404 => "not_found",
                    403 => "forbidden",
                    _ => "failed",
                };
                Ok(problem(
                    status,
                    code,
                    &agents.redact_text(&err.message),
                    None,
                ))
            }
        }
    }

    async fn call_search(&self, args: &Map<String, Value>) -> Result<CallOutcome, AgentsError> {
        let agents = &self.agents;
        let run_id = string(&self.run, "id");
        let options = agents.inner.search.clone().unwrap_or_default();
        let answer = in_task_tenant!(agents.store(), |db, _tenant| {
            let mut repositories = db
                .repositories(agents.definition())?
                .acting(acting(Some(&self.principal)))
                .with_access(AccessCaller::of(Some(&self.principal)))
                .in_tenant_of_task();
            if let Some(keys) = agents.tables().keys() {
                repositories = repositories.with_keys(keys.as_ref());
            }
            repositories
                .call_search_tool(Some(&self.principal), args, &options)
                .await
        });
        match answer {
            Ok(result) => {
                agents
                    .record(&run_id, "search", args, "done", &[("reads", 1)])
                    .await?;
                Ok(CallOutcome::Result(
                    serde_json::to_value(result).unwrap_or(Value::Null),
                ))
            }
            Err(err) => {
                agents
                    .record(&run_id, "search", args, "refused", &[])
                    .await?;
                let status = match &err {
                    Error::Invalid(_) => 400,
                    _ => 500,
                };
                Ok(problem(
                    status,
                    if status == 400 {
                        "invalid_argument"
                    } else {
                        "failed"
                    },
                    &err.to_string(),
                    None,
                ))
            }
        }
    }

    async fn call_message_party(
        &self,
        args: &Map<String, Value>,
    ) -> Result<CallOutcome, AgentsError> {
        let agents = &self.agents;
        let run_id = string(&self.run, "id");
        let Some(inbound) = agents.inbound() else {
            return Ok(problem(404, "not_found", "no tool message_party", None));
        };
        let named = args.get("party").and_then(Value::as_object);
        let party =
            match named.and_then(|p| Some((p.get("table")?.as_str()?, p.get("key")?.as_str()?))) {
                Some((table, key)) => Some(PartyRef::new(table, key)),
                None => (string(&self.run, "actingForKind") == "party")
                    .then(|| {
                        opt(&self.run, "actingForTable")
                            .map(|t| PartyRef::new(t, string(&self.run, "actingFor")))
                    })
                    .flatten(),
            };
        let Some(party) = party else {
            return Ok(problem(
                400,
                "invalid_argument",
                "the run acts for no party; name one",
                None,
            ));
        };
        let channel = args
            .get("channel")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned();
        let body = args
            .get("body")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned();
        let subject = args
            .get("subject")
            .and_then(Value::as_str)
            .map(str::to_owned);
        let egress_params = Agents::send_params(&party, &channel, subject.as_deref(), &body);
        let ifc_egress = agents
            .check_egress(
                &self.principal,
                super::ifc::CheckEgressInput {
                    operation: "message_party".to_owned(),
                    operation_class: OperationClass::MessageParty,
                    params: egress_params,
                    destination: None,
                    destination_table: None,
                    destination_row: None,
                    owner_field: None,
                    summary: None,
                },
            )
            .await?;
        if !ifc_egress.allowed {
            let code = ifc_egress.code.as_deref().unwrap_or("forbidden");
            let detail = ifc_egress.detail.as_deref().unwrap_or("egress denied");
            agents
                .record(&run_id, "message_party", args, code, &[])
                .await?;
            return Ok(problem(
                ifc_egress.status,
                code,
                detail,
                ifc_egress.approval.as_deref(),
            ));
        }
        // The send's own approval hook is this run's policy (the
        // dispatcher's send approval), so the call is not gated twice.
        let mut input = SendInput::new(
            self.principal.clone(),
            party.clone(),
            channel.clone(),
            body.clone(),
        );
        input.subject = subject.clone();
        input.about = targets_of(&self.run);
        let sent: SendOutcome = match inbound.send(input).await {
            Ok(sent) => sent,
            Err(err) => {
                let err = AgentsError::from(err);
                agents
                    .record(&run_id, "message_party", args, "refused", &[])
                    .await?;
                return Ok(problem(403, "refused", &err.message, None));
            }
        };
        if sent.outcome == "awaitingApproval" {
            if let Some(message) = &sent.message {
                let hash = params_hash(
                    "send_message",
                    &Agents::send_params(&party, &channel, subject.as_deref(), &body),
                );
                let open = agents
                    .find_many(
                        &agents.parts().approvals,
                        json!({
                            "run": { "eq": run_id },
                            "operation": { "eq": "send_message" },
                            "paramsHash": { "eq": hash },
                            "state": { "eq": "pending" },
                        }),
                        &super::dispatcher::many(1),
                    )
                    .await?;
                if let Some(open) = open.first() {
                    agents
                        .update(
                            &agents.parts().approvals,
                            &string(open, "id"),
                            json!({ "holds": message }),
                        )
                        .await?;
                }
            }
        }
        let counts: &[(&str, i64)] = if sent.outcome == "sent" {
            &[("messagesSent", 1)]
        } else {
            &[]
        };
        agents
            .record(&run_id, "message_party", args, &sent.outcome, counts)
            .await?;
        Ok(match sent.outcome.as_str() {
            "refused" => problem(
                403,
                "refused",
                sent.detail.as_deref().unwrap_or("refused"),
                None,
            ),
            "failed" => problem(
                502,
                "failed",
                sent.detail.as_deref().unwrap_or("failed"),
                None,
            ),
            _ => CallOutcome::Result(serde_json::to_value(&sent).unwrap_or(Value::Null)),
        })
    }

    async fn call_ask_principal(
        &self,
        args: &Map<String, Value>,
    ) -> Result<CallOutcome, AgentsError> {
        let agents = &self.agents;
        let run_id = string(&self.run, "id");
        let text = |member: &str| {
            args.get(member)
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_owned()
        };
        let row = RowRef::new(text("table"), text("key"));
        let in_scope = targets_of(&self.run)
            .iter()
            .any(|t| t.table == row.table && (t.key == row.key || same_uuid(&t.key, &row.key)));
        if !in_scope {
            agents
                .record(&run_id, "ask_principal", args, "forbidden", &[])
                .await?;
            return Ok(problem(
                403,
                "forbidden",
                "a run asks only in the thread of one of its target rows",
                None,
            ));
        }
        let target_row = agents
            .find_one(&row.table, json!({ "id": { "eq": row.key } }))
            .await
            .ok()
            .flatten();
        let ifc_egress = agents
            .check_egress(
                &self.principal,
                super::ifc::CheckEgressInput {
                    operation: "ask_principal".to_owned(),
                    operation_class: OperationClass::InternalWrite,
                    params: Value::Object(args.clone()),
                    destination: None,
                    destination_table: target_row.as_ref().map(|_| row.table.clone()),
                    destination_row: target_row,
                    owner_field: None,
                    summary: None,
                },
            )
            .await?;
        if !ifc_egress.allowed {
            let code = ifc_egress.code.as_deref().unwrap_or("forbidden");
            let detail = ifc_egress.detail.as_deref().unwrap_or("egress denied");
            agents
                .record(&run_id, "ask_principal", args, code, &[])
                .await?;
            return Ok(problem(
                ifc_egress.status,
                code,
                detail,
                ifc_egress.approval.as_deref(),
            ));
        }
        // Posting in a thread is an internal write: an entered sender's run
        // asks first (D183).
        let gated = agents
            .gate(
                &self.principal,
                "ask_principal",
                &Value::Object(args.clone()),
                Some(OperationClass::InternalWrite),
                None,
            )
            .await?;
        if let GateOutcome::Refused {
            status,
            code,
            detail,
            approval,
        } = &gated
        {
            agents
                .record(&run_id, "ask_principal", args, code, &[])
                .await?;
            return Ok(problem(*status, code, detail, approval.as_deref()));
        }
        let question = text("question");
        let principal = args.get("principal").and_then(Value::as_str);
        let message = {
            let mut client = agents.store().client().await?;
            let tx = client.transaction().await?;
            let message = {
                let repositories =
                    agents.as_principal(tx.db(), &self.principal, run_channel(&self.run))?;
                agents
                    .thread()
                    .post(&repositories, &row, &question, principal)
                    .await
                    .map_err(AgentsError::from)?
            };
            tx.commit().await?;
            message
        };
        let delay = args
            .get("deadlineSeconds")
            .and_then(Value::as_u64)
            .unwrap_or(agents.inner.ask_seconds);
        let follow = AgentRunRequest {
            step: Some("followUp".to_owned()),
            run: Some(run_id.clone()),
            ask: Some(super::dispatcher::AskDeadline {
                table: row.table.clone(),
                key: row.key.clone(),
                message: message.clone(),
                question,
            }),
            ..AgentRunRequest::default()
        };
        {
            let mut client = agents.store().client().await?;
            let tx = client.transaction().await?;
            tx.db()
                .enqueue(agents.requests(), &follow, Duration::from_secs(delay))
                .await?;
            tx.commit().await?;
        }
        agents
            .record(
                &run_id,
                "ask_principal",
                args,
                "asked",
                &[("messagesSent", 1)],
            )
            .await?;
        Ok(CallOutcome::Result(
            json!({ "asked": true, "message": message, "deadlineSeconds": delay }),
        ))
    }

    async fn call_request_action(
        &self,
        args: &Map<String, Value>,
    ) -> Result<CallOutcome, AgentsError> {
        let run_id = string(&self.run, "id");
        let Some(raw_spec) = args.get("spec") else {
            return Ok(problem(
                400,
                "invalid_action_spec",
                "spec is required",
                None,
            ));
        };
        let spec: ActionSpec = match serde_json::from_value(raw_spec.clone()) {
            Ok(s) => s,
            Err(err) => {
                return Ok(problem(
                    400,
                    "invalid_action_spec",
                    &format!("spec is malformed: {err}"),
                    None,
                ));
            }
        };
        let ttl = args.get("ttlSeconds").and_then(Value::as_u64);
        let wait_for_submission = args
            .get("waitForSubmission")
            .and_then(Value::as_bool)
            .unwrap_or(false);
        match self.agents.request_action(&self.run, spec, ttl).await {
            Ok((rec, url)) => {
                let mut rec_args = Map::new();
                rec_args.insert("actionId".to_owned(), json!(rec.id));
                let _ = self
                    .agents
                    .record(
                        &run_id,
                        "request_action",
                        &rec_args,
                        "created",
                        &[("writes", 1)],
                    )
                    .await;
                Ok(CallOutcome::Result(json!({
                    "actionId": rec.id,
                    "url": url,
                    "state": rec.state,
                    "expiresAt": rec.expires_at,
                    "waitForSubmission": wait_for_submission,
                })))
            }
            Err(err) => Ok(problem(err.status, &err.code, &err.message, None)),
        }
    }

    async fn call_bridged(
        &self,
        name: &str,
        set: &Arc<dyn ToolSet>,
        class: OperationClass,
        mode: Option<Autonomy>,
        args: &Map<String, Value>,
    ) -> Result<CallOutcome, AgentsError> {
        let run_id = string(&self.run, "id");
        let gated = self
            .agents
            .gate(
                &self.principal,
                name,
                &Value::Object(args.clone()),
                Some(class),
                mode,
            )
            .await?;
        if let GateOutcome::Refused {
            status,
            code,
            detail,
            approval,
        } = &gated
        {
            self.agents.record(&run_id, name, args, code, &[]).await?;
            return Ok(problem(*status, code, detail, approval.as_deref()));
        }
        let outcome = set.call(name, args).await.map_err(AgentsError::failed)?;
        match &outcome {
            CallOutcome::Problem(p) => {
                let code = p.get("code").and_then(Value::as_str).unwrap_or("failed");
                self.agents.record(&run_id, name, args, code, &[]).await?;
            }
            _ => {
                self.agents
                    .record(&run_id, name, args, "done", &[(counter(class), 1)])
                    .await?;
            }
        }
        Ok(outcome)
    }

    async fn is_core_memory_fenced(&self, slug: &str) -> Result<bool, AgentsError> {
        if slug != "core" {
            return Ok(false);
        }
        let run_id = string(&self.run, "id");
        Ok(self
            .agents
            .run_row(&run_id)
            .await?
            .and_then(|cur| cur.get("input").cloned())
            .and_then(|v| v.as_object().cloned())
            .and_then(|m| {
                m.get("_memoryWriteFence")
                    .and_then(Value::as_str)
                    .map(str::to_owned)
            })
            .as_deref()
            == Some(MEMORY_FENCE_CORE_UNAVAILABLE))
    }

    async fn exec_memory_set(
        &self,
        store: &dyn super::memory::AgentMemoryStore,
        scope: &super::memory::MemoryScope,
        limits: super::memory::MemorySizeLimits,
        run_id: &str,
        args: &Map<String, Value>,
    ) -> Result<Result<Value, super::memory::MemoryError>, AgentsError> {
        let slug = match validate_memory_slug(
            args.get("slug").and_then(Value::as_str).unwrap_or_default(),
        ) {
            Ok(s) => s,
            Err(e) => return Ok(Err(e)),
        };
        if self.is_core_memory_fenced(&slug).await? {
            return Ok(Err(super::memory::MemoryError::new(
                409,
                "core_memory_unavailable",
                "core memory hydration failed for this run; overwriting core is fenced to prevent data loss",
            )));
        }
        let expected = args.get("expectedVersion").and_then(Value::as_i64);
        let src = args
            .get("source")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .unwrap_or_else(|| format!("run:{run_id}"));
        let res = store
            .set(
                scope,
                MemorySetInput {
                    slug,
                    body: args
                        .get("body")
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_owned(),
                    tier: args.get("tier").and_then(Value::as_str).map(str::to_owned),
                    source: Some(src),
                    updated_by_run_id: Some(run_id.to_owned()),
                    expected_version: expected,
                },
                limits,
            )
            .await
            .map(|rec| {
                json!({
                    "slug": rec.slug,
                    "tier": rec.tier,
                    "_version": rec.version,
                    "bytes": rec.body.len(),
                    "updatedAt": rec.updated_at,
                })
            });
        Ok(res)
    }

    async fn exec_memory_patch(
        &self,
        store: &dyn super::memory::AgentMemoryStore,
        scope: &super::memory::MemoryScope,
        limits: super::memory::MemorySizeLimits,
        run_id: &str,
        args: &Map<String, Value>,
    ) -> Result<Result<Value, super::memory::MemoryError>, AgentsError> {
        let slug = match validate_memory_slug(
            args.get("slug").and_then(Value::as_str).unwrap_or_default(),
        ) {
            Ok(s) => s,
            Err(e) => return Ok(Err(e)),
        };
        if self.is_core_memory_fenced(&slug).await? {
            return Ok(Err(super::memory::MemoryError::new(
                409,
                "core_memory_unavailable",
                "core memory hydration failed for this run; overwriting core is fenced to prevent data loss",
            )));
        }
        let cur = match store.get(scope, &slug).await {
            Ok(Some(c)) => c,
            Ok(None) => {
                return Ok(Err(super::memory::MemoryError::new(
                    404,
                    "memory_not_found",
                    format!("memory slug {slug:?} not found"),
                )));
            }
            Err(e) => return Ok(Err(e)),
        };
        let ev = args
            .get("expectedVersion")
            .and_then(Value::as_i64)
            .unwrap_or(cur.version);
        if ev != cur.version {
            return Ok(Err(super::memory::MemoryError::new(
                409,
                "version_conflict",
                format!(
                    "memory {slug:?} version conflict: expected _version={ev}, actual _version={}",
                    cur.version
                ),
            )));
        }
        let find = args.get("find").and_then(Value::as_str).unwrap_or_default();
        let replace = args
            .get("replace")
            .and_then(Value::as_str)
            .unwrap_or_default();
        if find.is_empty() || !cur.body.contains(find) {
            return Ok(Err(super::memory::MemoryError::new(
                422,
                "memory_patch_not_found",
                format!("substring not found in memory {slug:?}"),
            )));
        }
        let src = args
            .get("source")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .unwrap_or_else(|| format!("run:{run_id}"));
        let res = store
            .set(
                scope,
                MemorySetInput {
                    slug,
                    body: cur.body.replacen(find, replace, 1),
                    tier: Some(cur.tier),
                    source: Some(src),
                    updated_by_run_id: Some(run_id.to_owned()),
                    expected_version: Some(ev),
                },
                limits,
            )
            .await
            .map(|rec| {
                json!({
                    "slug": rec.slug,
                    "tier": rec.tier,
                    "_version": rec.version,
                    "bytes": rec.body.len(),
                    "updatedAt": rec.updated_at,
                })
            });
        Ok(res)
    }

    async fn exec_memory_delete(
        &self,
        store: &dyn super::memory::AgentMemoryStore,
        scope: &super::memory::MemoryScope,
        run_id: &str,
        args: &Map<String, Value>,
    ) -> Result<Result<Value, super::memory::MemoryError>, AgentsError> {
        let slug = match validate_memory_slug(
            args.get("slug").and_then(Value::as_str).unwrap_or_default(),
        ) {
            Ok(s) => s,
            Err(e) => return Ok(Err(e)),
        };
        if self.is_core_memory_fenced(&slug).await? {
            return Ok(Err(super::memory::MemoryError::new(
                409,
                "core_memory_unavailable",
                "core memory hydration failed for this run; overwriting core is fenced to prevent data loss",
            )));
        }
        let expected = args.get("expectedVersion").and_then(Value::as_i64);
        let deleted = match store.delete(scope, &slug, expected, Some(run_id)).await {
            Ok(d) => d,
            Err(e) => return Ok(Err(e)),
        };
        let mut res = json!({ "slug": slug, "deleted": deleted });
        if deleted && slug != "core" {
            if let Ok(Some(core)) = store.get(scope, "core").await {
                let warnings = find_broken_core_links(&core.body, &slug);
                if !warnings.is_empty() {
                    res["warnings"] = json!(warnings);
                }
            }
        }
        Ok(Ok(res))
    }

    async fn call_memory(
        &self,
        kind: &Kind,
        name: &str,
        args: &Map<String, Value>,
    ) -> Result<CallOutcome, AgentsError> {
        let Some(store) = self.agents.memory_store() else {
            return Ok(problem(404, "not_found", &format!("no tool {name}"), None));
        };
        let (class, mode) = match kind {
            Kind::MemoryList | Kind::MemoryGet => (OperationClass::Read, None),
            Kind::MemoryDelete => (OperationClass::InternalWrite, Some(Autonomy::Ask)),
            _ => (OperationClass::InternalWrite, None),
        };
        let run_id = string(&self.run, "id");
        let gated = self
            .agents
            .gate(
                &self.principal,
                name,
                &Value::Object(args.clone()),
                Some(class),
                mode,
            )
            .await?;
        if let GateOutcome::Refused {
            status,
            code,
            detail,
            approval,
        } = &gated
        {
            self.agents.record(&run_id, name, args, code, &[]).await?;
            return Ok(problem(*status, code, detail, approval.as_deref()));
        }
        let scope = self.agents.memory_scope_of(&self.run);
        let limits = self.agents.memory_limits_of(&self.definition);
        let outcome = match kind {
            Kind::MemoryList => store
                .list_index(&scope)
                .await
                .map(|entries| json!({ "entries": entries })),
            Kind::MemoryGet => match validate_memory_slug(
                args.get("slug").and_then(Value::as_str).unwrap_or_default(),
            ) {
                Ok(slug) => match store.get(&scope, &slug).await {
                    Ok(Some(rec)) => Ok(serde_json::to_value(rec).unwrap_or(Value::Null)),
                    Ok(None) => Err(super::memory::MemoryError::new(
                        404,
                        "memory_not_found",
                        format!("memory slug {slug:?} not found"),
                    )),
                    Err(e) => Err(e),
                },
                Err(e) => Err(e),
            },
            Kind::MemorySet => {
                self.exec_memory_set(store.as_ref(), &scope, limits, &run_id, args)
                    .await?
            }
            Kind::MemoryPatch => {
                self.exec_memory_patch(store.as_ref(), &scope, limits, &run_id, args)
                    .await?
            }
            Kind::MemoryDelete => {
                self.exec_memory_delete(store.as_ref(), &scope, &run_id, args)
                    .await?
            }
            _ => unreachable!(),
        };
        match outcome {
            Ok(val) => {
                self.agents
                    .record(&run_id, name, args, "done", &[(counter(class), 1)])
                    .await?;
                Ok(CallOutcome::Result(val))
            }
            Err(err) => {
                self.agents
                    .record(&run_id, name, args, &format!("failed {}", err.status), &[])
                    .await?;
                Ok(problem(
                    err.status,
                    &err.code,
                    &self.agents.redact_text(&err.message),
                    None,
                ))
            }
        }
    }

    fn call_search_tools(&self, args: &Map<String, Value>) -> CallOutcome {
        let query = args
            .get("query")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .trim()
            .to_ascii_lowercase();
        let limit = args
            .get("limit")
            .and_then(Value::as_u64)
            .unwrap_or(20)
            .clamp(1, 50) as usize;
        let matches: Vec<&Tool> = self
            .offered
            .iter()
            .filter(|o| o.tool.name != "search_tools")
            .filter(|o| {
                query.is_empty()
                    || o.tool.name.to_ascii_lowercase().contains(&query)
                    || o.tool
                        .description
                        .as_deref()
                        .unwrap_or_default()
                        .to_ascii_lowercase()
                        .contains(&query)
            })
            .take(limit)
            .map(|o| &o.tool)
            .collect();
        CallOutcome::Result(json!({
            "total": self.offered.len().saturating_sub(1),
            "matches": matches,
        }))
    }
}

#[async_trait]
impl ToolSet for RunTools {
    async fn list(&self) -> Result<Vec<Tool>, ToolError> {
        Ok(self.listed.clone())
    }

    async fn call(
        &self,
        name: &str,
        arguments: &Map<String, Value>,
    ) -> Result<CallOutcome, ToolError> {
        // `_`-prefixed hidden lifecycle hooks are never directly callable by the model (#941).
        if is_hidden_lifecycle_hook_name(name) {
            return Ok(problem(404, "not_found", &format!("no tool {name}"), None));
        }
        if self.agents.plane() == AgentPlane::Product && is_platform_tool_name(name) {
            return Ok(problem(
                403,
                "plane_escalation_forbidden",
                &format!("Plane 1 product agent cannot invoke Plane 2 tool {name}"),
                None,
            ));
        }
        let mut offered_hit = self.offered.iter().find(|o| o.tool.name == name);
        if offered_hit.is_none() && (name == "discover_tools" || name == "search_tools") {
            offered_hit = self
                .offered
                .iter()
                .find(|o| matches!(o.kind, Kind::SearchTools));
        }
        let Some(offered) = offered_hit else {
            return Ok(problem(404, "not_found", &format!("no tool {name}"), None));
        };
        let answer = match &offered.kind {
            Kind::App(tool) => self.call_app(tool, arguments).await,
            Kind::Search => self.call_search(arguments).await,
            Kind::MessageParty => self.call_message_party(arguments).await,
            Kind::AskPrincipal => self.call_ask_principal(arguments).await,
            Kind::ReportHarnessIssue => self.call_report_harness_issue(arguments).await,
            Kind::RequestAction => self.call_request_action(arguments).await,
            k @ (Kind::MemoryList
            | Kind::MemoryGet
            | Kind::MemorySet
            | Kind::MemoryPatch
            | Kind::MemoryDelete) => self.call_memory(k, name, arguments).await,
            Kind::Bridged { set, class, mode } => {
                self.call_bridged(name, set, *class, *mode, arguments).await
            }
            Kind::SearchTools => Ok(self.call_search_tools(arguments)),
        };
        let outcome = answer.map_err(|err| ToolError::Failed(Box::new(err)))?;
        if matches!(outcome, CallOutcome::Result(_)) && self.reply_tools.contains(name) {
            let run_id = string(&self.run, "id");
            let _ = self
                .agents
                .set_run_input_fields(&run_id, &[("_replyAttempted", json!(true))])
                .await;
        }
        Ok(outcome)
    }
}

impl RunTools {
    async fn call_report_harness_issue(
        &self,
        args: &Map<String, Value>,
    ) -> Result<CallOutcome, AgentsError> {
        let category = args
            .get("category")
            .and_then(Value::as_str)
            .map(str::trim)
            .unwrap_or_default();
        let raw_summary = args
            .get("summary")
            .and_then(Value::as_str)
            .map(str::trim)
            .unwrap_or_default();
        if !is_harness_issue_category(category) || raw_summary.is_empty() {
            return Ok(problem(
                400,
                "invalid_request",
                &format!(
                    "report_harness_issue requires category ({}) and a non-empty summary",
                    HARNESS_ISSUE_CATEGORIES.join(" | ")
                ),
                None,
            ));
        }
        let summary = self.agents.redact_text(&clip_chars(raw_summary, 500));
        let tool = args
            .get("tool")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(|s| self.agents.redact_text(&clip_chars(s, 128)));
        let evidence = args
            .get("evidence")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(|s| self.agents.redact_text(&clip_chars(s, 4000)));
        let run_id = string(&self.run, "id");
        let agent = opt(&self.definition, "name")
            .or_else(|| opt(&self.run, "agentName"))
            .unwrap_or_else(|| string(&self.run, "agent"));
        let latest = self
            .agents
            .run_row(&run_id)
            .await?
            .unwrap_or_else(|| self.run.clone());
        let mut issues = latest
            .get("input")
            .and_then(Value::as_object)
            .and_then(|m| m.get("_harnessIssues"))
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();
        if issues.len() >= MAX_HARNESS_ISSUES_PER_RUN {
            return Ok(problem(
                429,
                "harness_issue_limit",
                &format!(
                    "at most {MAX_HARNESS_ISSUES_PER_RUN} harness issues may be reported per run"
                ),
                None,
            ));
        }
        let report = HarnessIssueReport {
            id: format!("hi-{}", issues.len() + 1),
            run_id: run_id.clone(),
            agent,
            category: category.to_owned(),
            summary,
            tool,
            evidence,
            reported_at: at_text(self.agents.now())
                .as_str()
                .unwrap_or_default()
                .to_owned(),
        };
        issues.push(serde_json::to_value(&report).unwrap_or(Value::Null));
        let count = issues.len();
        self.agents
            .set_run_input_fields(&run_id, &[("_harnessIssues", Value::Array(issues))])
            .await?;
        let mut rec = json!({ "category": report.category, "summary": report.summary });
        if let Some(t) = &report.tool {
            rec["tool"] = json!(t);
        }
        let _ = self
            .agents
            .record(&run_id, "report_harness_issue", &obj(rec), "recorded", &[])
            .await;
        tracing::warn!(
            run_id = %report.run_id,
            agent = %report.agent,
            id = %report.id,
            category = %report.category,
            summary = %report.summary,
            "harness_issue_reported"
        );
        if let Some(cb) = &self.agents.inner.on_harness_issue {
            cb(report.clone());
        }
        Ok(CallOutcome::Result(json!({
            "recorded": true,
            "id": report.id,
            "category": report.category,
            "count": count,
        })))
    }
}

fn should_offer_harness_issue_tool(run: &Values, definition: &Values) -> bool {
    if let Some(flag) = definition
        .get("limits")
        .and_then(Value::as_object)
        .and_then(|l| l.get("reportHarnessIssues"))
        .and_then(Value::as_bool)
    {
        return flag;
    }
    let trigger = string(run, "trigger").to_ascii_lowercase();
    if matches!(
        trigger.as_str(),
        "route" | "schedule" | "assigned" | "inbound"
    ) {
        return true;
    }
    let mode = opt(run, "executionMode")
        .or_else(|| opt(definition, "executionMode"))
        .unwrap_or_default()
        .to_ascii_lowercase();
    mode == "remote-body"
}

fn harness_issue_tool_definition() -> Tool {
    tool_of(
        "report_harness_issue",
        "Reports a problem with the task, environment, credentials, limits, or tools (such as a missing file, a failing credential, or a tool that fails without a clear error) so operators can diagnose and improve the harness. Does not block on approval.",
        json!({
            "type": "object",
            "additionalProperties": false,
            "required": ["category", "summary"],
            "properties": {
                "category": { "type": "string", "enum": HARNESS_ISSUE_CATEGORIES },
                "summary": { "type": "string", "minLength": 1, "maxLength": 500 },
                "tool": { "type": "string", "maxLength": 128 },
                "evidence": { "type": "string", "maxLength": 4000 }
            }
        }),
        false,
    )
}

fn clip_chars(s: &str, max: usize) -> String {
    s.chars().take(max).collect()
}

#[cfg(test)]
mod untrusted_count_tests {
    use super::*;

    /// An MCP tool's records, which hold no call id, each counted one result
    /// of a call to it the completion before them made, in order; a gated
    /// call counted it when untrusted (#1150).
    #[test]
    fn untrusted_results_counted_pairs_records_with_results() {
        let recorded = vec![
            json!({ "kind": "completion", "toolCalls": [
                { "id": "c1", "name": "search" }, { "id": "c2", "name": "search" }, { "id": "c3", "name": "search" }
            ] }),
            json!({ "kind": "call", "tool": "search", "outcome": "done" }),
            json!({ "kind": "call", "tool": "search", "outcome": "done" }),
            json!({ "kind": "call", "tool": "search", "outcome": "failed 500" }),
            json!({ "kind": "message", "role": "tool", "toolCallId": "c1", "tool": "search" }),
            json!({ "kind": "call", "tool": "gated", "ref": "g1", "outcome": "allowed" }),
            json!({ "kind": "call", "tool": "gated", "ref": "g2", "outcome": "allowed" }),
        ];
        let result = |id: &str, tool: &str| IncomingToolResult {
            call_id: Some(id.to_owned()),
            tool: Some(tool.to_owned()),
        };
        let incoming = [
            result("c2", "search"),
            result("c3", "search"),
            result("g1", "gated"),
            result("g2", "gated"),
        ];
        let counted = untrusted_results_counted(
            &recorded,
            &BTreeSet::from(["g1".to_owned()]),
            &incoming,
            |tool| tool == "search",
        );
        // c1 had the first search record; c2 has the second; c3's call
        // failed, so nothing counted it. g1's gate counted it untrusted;
        // g2's did not.
        assert_eq!(counted, BTreeSet::from([0, 2]));
    }
}
