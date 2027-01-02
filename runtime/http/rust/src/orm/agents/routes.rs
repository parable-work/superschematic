//! The agent routes (D158): what a run's sandbox instance calls, under the
//! endpoint's path (`GET /task`, `POST /turn` (JSON or SSE), `POST /mcp`,
//! `POST /gate`, `POST /suspend`, `GET /steer`, `POST /credential`,
//! `POST /finish`), plus authenticated `/approvals/{id}/{approve|deny}`,
//! `/runs/{id}/steer`, and ephemeral secure UI links at `/a/{id}`.

use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use axum::body::{to_bytes, Body};
use axum::extract::{Request, State};
use axum::http::{header, Method, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::any;
use axum::Router;
use serde_json::{json, Map, Value};

use super::actions::{
    default_block_permission, evaluate_action_view_by, ActionRecord, EphemeralRefInfo,
    SealSecretInput, ACTION_CANCELLED, ACTION_EXPIRED, ACTION_OPEN, ACTION_SUBMITTED,
    EPHEMERAL_CREDENTIAL_PREFIX,
};
use super::activity::{ActivityQueryOptions, ProjectRunActivityResult};
use super::dispatcher::{
    at_text, number, obj, opt, string, Agents, PendingToolCall, RunCheckpoint,
};
use super::tools::{allowed, refusal_body};
use super::OperationClass;
use crate::auth::{
    bearer_token, person_of_request, Authenticator, Principal, PrincipalKind, RouteAutonomy,
    RouteGate,
};
use crate::civil::parse_rfc3339;
use crate::mcp::{serve, CallGate, Options, Problem, RouteTool, ServerInfo, MCP_MAX_BODY_BYTES};
use crate::orm::rfc3339_millis;
use crate::providers::{
    apply_injection, default_internet_for_profile, profile_allows_bash, InjectionRunner,
    InjectionTarget,
};
use crate::tenancy::{current_tenant, scope_tenant};
use crate::BoxError;

/// What [`Agents::routes`] serves from: the orchestration, and the
/// authenticator of an approval's decider or run steerer.
#[derive(Clone)]
pub struct AgentRoutes {
    agents: Agents,
    authenticate: Option<Arc<dyn Authenticator>>,
}

/// Options for [`Agents::action_routes`] serving ephemeral secure UI links (`/a/{id}`).
#[derive(Clone, Default)]
pub struct ActionRoutesOptions {
    pub authenticate: Option<Arc<dyn Authenticator>>,
    pub prefix: Option<String>,
    pub login_url: Option<String>,
}

#[derive(Clone)]
struct ActionRouteState {
    agents: Agents,
    authenticate: Option<Arc<dyn Authenticator>>,
    login_url: String,
}

fn json_response(status: u16, body: &Value) -> Response {
    let status = StatusCode::from_u16(status).unwrap_or(StatusCode::INTERNAL_SERVER_ERROR);
    (
        status,
        [(header::CONTENT_TYPE, "application/json")],
        body.to_string(),
    )
        .into_response()
}

fn refusal(status: u16, code: &str, detail: &str) -> Response {
    json_response(status, &refusal_body(status, code, detail))
}

fn turn_sse_response(status: u16, answer: &Value) -> Response {
    if status != 200 {
        return json_response(status, answer);
    }
    let mut out = String::new();
    let mut emit = |event: &str, payload: &Value| {
        out.push_str("event: ");
        out.push_str(event);
        out.push_str("\ndata: ");
        out.push_str(&payload.to_string());
        out.push_str("\n\n");
    };
    if let Some(thinking) = answer
        .get("thinking")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
    {
        emit("thinking_delta", &json!({ "delta": thinking }));
    }
    if let Some(content) = answer
        .get("content")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
    {
        emit("text_delta", &json!({ "delta": content }));
    }
    if let Some(calls) = answer.get("toolCalls").and_then(Value::as_array) {
        for call in calls {
            emit("tool_call", call);
        }
    }
    emit("done", answer);
    (
        StatusCode::OK,
        [
            (header::CONTENT_TYPE, "text/event-stream; charset=utf-8"),
            (header::CACHE_CONTROL, "no-cache"),
        ],
        out,
    )
        .into_response()
}

impl Agents {
    /// The agent routes, as a router the app merges into its own ahead of
    /// the API's: `GET <endpoint>/task`, `GET /steer`, `POST /turn`, `/mcp`,
    /// `/gate`, `/suspend`, `/credential`, `/finish`, and with `authenticate`,
    /// `/approvals/{id}/{approve|deny}` and `/runs/{id}/steer`.
    pub fn routes(&self, authenticate: Option<Arc<dyn Authenticator>>) -> Router {
        let base = self.base_path().trim_end_matches('/').to_owned();
        let state = Arc::new(AgentRoutes {
            agents: self.clone(),
            authenticate,
        });
        let mut router = Router::new();
        for rest in [
            "task",
            "steer",
            "turn",
            "mcp",
            "gate",
            "suspend",
            "credential",
            "credential-fill",
            "finish",
        ] {
            router = router.route(&format!("{base}/{rest}"), any(run_route));
        }
        router
            .route(
                &format!("{base}/approvals/{{id}}/{{decision}}"),
                any(approval_route),
            )
            .route(&format!("{base}/runs/{{id}}/steer"), any(steer_run_route))
            .route(
                &format!("{base}/runs/{{id}}/activity"),
                any(activity_run_route),
            )
            .route(
                &format!("{base}/runs/{{id}}/harness-issues"),
                any(harness_issues_run_route),
            )
            .with_state(state)
    }

    /// Mounts ephemeral mobile-friendly secure UI links at `GET <prefix>/{id}`,
    /// `POST <prefix>/{id}/submit`, and `POST <prefix>/{id}/cancel`.
    /// Default prefix is `/a`.
    pub fn action_routes(&self, options: ActionRoutesOptions) -> Router {
        let prefix = options
            .prefix
            .as_deref()
            .unwrap_or("/a")
            .trim_end_matches('/')
            .to_owned();
        let login_url = options.login_url.unwrap_or_else(|| "/login".to_owned());
        let state = Arc::new(ActionRouteState {
            agents: self.clone(),
            authenticate: options.authenticate,
            login_url,
        });
        Router::new()
            .route(&format!("{prefix}/{{id}}"), any(action_get_route))
            .route(&format!("{prefix}/{{id}}/submit"), any(action_submit_route))
            .route(&format!("{prefix}/{{id}}/cancel"), any(action_cancel_route))
            .with_state(state)
    }

    /// The call gate of a generated API's MCP endpoint (D158, D183): a call
    /// an agent run makes with its token is held to the run's autonomy by
    /// its tool's `@autonomy` (an internal write when it declares none);
    /// every other caller's runs.
    pub fn mcp_gate(&self) -> Arc<dyn CallGate> {
        Arc::new(McpGate {
            agents: self.clone(),
        })
    }

    /// The route gate of a generated API's HTTP routes (D158, D183, #622):
    /// a direct route call an agent run makes with its token is held to the
    /// run's autonomy policy by the route's `@autonomy` (read for GET/HEAD,
    /// internalWrite otherwise when undeclared); every other caller's runs.
    pub fn route_gate(&self) -> Arc<dyn RouteGate> {
        Arc::new(AgentRouteGate {
            agents: self.clone(),
        })
    }
}

/// Runs a route's work to its end in a task of its own: an instance that
/// is cancelled while its turn runs (a pause, a budget's cap) closes its
/// connection, and the work it asked for, which cancels it, must not stop
/// half done with it.
async fn detached<F>(work: F) -> Response
where
    F: std::future::Future<Output = Response> + Send + 'static,
{
    // The task's tenant (#923) is the request's, which a new task starts
    // without.
    let task = match current_tenant() {
        Some(tenant) => tokio::spawn(scope_tenant(tenant, work)),
        None => tokio::spawn(work),
    };
    match task.await {
        Ok(response) => response,
        Err(err) => refusal(500, "failed", &format!("the agent route failed: {err}")),
    }
}

async fn run_route(State(routes): State<Arc<AgentRoutes>>, request: Request) -> Response {
    detached(serve_run(routes, request)).await
}

async fn serve_run(routes: Arc<AgentRoutes>, request: Request) -> Response {
    let agents = &routes.agents;
    let rest = request
        .uri()
        .path()
        .rsplit('/')
        .next()
        .unwrap_or_default()
        .to_owned();
    let wants_get = matches!(rest.as_str(), "task" | "steer");
    if wants_get && request.method() != Method::GET {
        return refusal(405, "method_not_allowed", &format!("{rest} is a GET"));
    }
    if !wants_get && request.method() != Method::POST {
        return refusal(405, "method_not_allowed", &format!("{rest} is a POST"));
    }
    let token = bearer_token(request.headers())
        .unwrap_or_default()
        .to_owned();
    let (handler, principal) = match agents.for_run(&token).await {
        Ok(Some(resolved)) => resolved,
        Ok(None) => return refusal(401, "unauthorized", "no running run holds this token"),
        Err(err) => return refusal(err.status, &err.code, &err.message),
    };
    let agents = &handler;
    if rest == "task" {
        return serve_task(agents, &principal).await;
    }
    if rest == "steer" {
        let after = parse_after_query(request.uri().query());
        let wants_sse = request
            .headers()
            .get(header::ACCEPT)
            .and_then(|v| v.to_str().ok())
            .is_some_and(|a| a.contains("text/event-stream"))
            || request
                .uri()
                .query()
                .is_some_and(|q| q.split('&').any(|pair| pair == "stream=1"));
        return serve_steer_poll(agents, &principal, after, wants_sse).await;
    }
    let wants_sse = request
        .headers()
        .get(header::ACCEPT)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|a| a.contains("text/event-stream"));
    let (parts, body) = request.into_parts();
    let Ok(bytes) = to_bytes(body, MCP_MAX_BODY_BYTES + 1).await else {
        return refusal(400, "bad_request", "the request body could not be read");
    };
    if rest == "mcp" {
        let tools = match agents.mcp_tools(&principal).await {
            Ok(tools) => tools,
            Err(err) => return refusal(err.status, &err.code, &err.message),
        };
        let request = http::Request::from_parts(parts, bytes);
        let options =
            Options::new(ServerInfo::new("agent-run", "1")).with_caller(principal.subject.clone());
        return serve(&request, &tools, &options).await.map(Body::from);
    }
    let body: Value = serde_json::from_slice(&bytes).unwrap_or_else(|_| json!({}));
    match rest.as_str() {
        "turn" => {
            let stream = wants_sse || body.get("stream").and_then(Value::as_bool).unwrap_or(false);
            let (status, answer) = agents.turn(&principal, &body).await;
            if stream {
                turn_sse_response(status, &answer)
            } else {
                json_response(status, &answer)
            }
        }
        "gate" => serve_local_gate(agents, &principal, &body).await,
        "suspend" => serve_suspend(agents, &principal, &body).await,
        "credential-fill" => serve_credential_fill(agents, &principal, &body).await,
        _ => match recorded(agents, &principal, &rest, &body).await {
            Ok(()) => json_response(200, &json!({ "recorded": true })),
            Err(err) => refusal(err.status, &err.code, &err.message),
        },
    }
}

fn parse_after_query(query: Option<&str>) -> i64 {
    let Some(query) = query else {
        return 0;
    };
    for pair in query.split('&') {
        if let Some((k, v)) = pair.split_once('=') {
            if k == "after" {
                if let Ok(n) = v.parse::<i64>() {
                    return n;
                }
            }
        }
    }
    0
}

async fn serve_task(agents: &Agents, principal: &Principal) -> Response {
    let run = match agents.run_of(principal).await {
        Ok(r) => r,
        Err(err) => return refusal(err.status, &err.code, &err.message),
    };
    let definition = match agents.definition_row(&string(&run, "agent")).await {
        Ok(Some(d)) => d,
        Ok(None) => return refusal(404, "not_found", "the run's agent is gone"),
        Err(err) => return refusal(err.status, &err.code, &err.message),
    };
    let limits = definition
        .get("limits")
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default();
    let profile = limits
        .get("capabilityProfile")
        .and_then(Value::as_str)
        .filter(|s| !s.trim().is_empty())
        .unwrap_or("app-only");
    let enable_internet = limits
        .get("enableInternet")
        .and_then(Value::as_bool)
        .unwrap_or_else(|| default_internet_for_profile(profile));
    let mut out = json!({
        "runId": string(&run, "id"),
        "agent": string(&definition, "name"),
        "definitionVersion": number(&run, "definitionVersion"),
        "task": Agents::task_of(&run, &definition),
        "instructions": opt(&definition, "instructions").unwrap_or_default(),
        "untrusted": string(&run, "trigger") == "inbound",
        "capabilities": {
            "profile": profile,
            "enableInternet": enable_internet,
            "size": limits.get("sandboxSize").and_then(Value::as_str).unwrap_or_default(),
        },
        "steering": Agents::steering_of(&run),
    });
    if let Some(cp) = agents.read_checkpoint(&run).await {
        out["checkpoint"] = json!(cp);
    }
    json_response(200, &out)
}

async fn serve_steer_poll(
    agents: &Agents,
    principal: &Principal,
    after: i64,
    wants_sse: bool,
) -> Response {
    let run = match agents.run_of(principal).await {
        Ok(r) => r,
        Err(err) => return refusal(err.status, &err.code, &err.message),
    };
    let all = Agents::steering_of(&run);
    let mut latest = after;
    let mut messages = Vec::new();
    for m in all {
        if m.seq > latest {
            latest = m.seq;
        }
        if m.seq > after {
            messages.push(m);
        }
    }
    if wants_sse {
        return steer_sse_response(&messages, latest);
    }
    json_response(200, &json!({ "messages": messages, "latestSeq": latest }))
}

fn steer_sse_response(messages: &[super::SteeringMessage], latest: i64) -> Response {
    let mut out = String::new();
    for msg in messages {
        if let Ok(line) = serde_json::to_string(msg) {
            out.push_str("event: steer\ndata: ");
            out.push_str(&line);
            out.push_str("\n\n");
        }
    }
    out.push_str("event: sync\ndata: ");
    out.push_str(&json!({ "latestSeq": latest }).to_string());
    out.push_str("\n\n");
    Response::builder()
        .status(StatusCode::OK)
        .header(header::CONTENT_TYPE, "text/event-stream; charset=utf-8")
        .header(header::CACHE_CONTROL, "no-cache")
        .body(axum::body::Body::from(out))
        .unwrap_or_else(|_| {
            json_response(200, &json!({ "messages": messages, "latestSeq": latest }))
        })
}

pub(super) fn classify_local_tool(
    tool: &str,
    input: &Map<String, Value>,
) -> (OperationClass, bool) {
    let lower = tool.trim().to_ascii_lowercase();
    let uses_ephemeral = input
        .get("ref")
        .or_else(|| input.get("credentialRef"))
        .or_else(|| input.get("credential"))
        .and_then(Value::as_str)
        .is_some_and(|s| s.starts_with(super::actions::EPHEMERAL_CREDENTIAL_PREFIX));
    match lower.as_str() {
        "read" | "glob" | "grep" | "ls" | "find" | "view_file" => (OperationClass::Read, false),
        "fetch" | "web_fetch" | "web_search" | "http_fetch" => {
            if uses_ephemeral {
                return (OperationClass::MoneyMovement, true);
            }
            let method = input
                .get("method")
                .and_then(Value::as_str)
                .unwrap_or("GET")
                .trim()
                .to_ascii_uppercase();
            let class = if matches!(method.as_str(), "" | "GET" | "HEAD") {
                OperationClass::Read
            } else {
                OperationClass::InternalWrite
            };
            (class, true)
        }
        "http_request" => {
            let class = if uses_ephemeral {
                OperationClass::MoneyMovement
            } else {
                OperationClass::InternalWrite
            };
            (class, true)
        }
        "browser" | "playwright" | "web_browse" => {
            let action = input
                .get("action")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .trim()
                .to_ascii_lowercase();
            let class = if matches!(action.as_str(), "submit" | "checkout") {
                OperationClass::MoneyMovement
            } else if matches!(
                action.as_str(),
                "" | "navigate" | "extract_text" | "read" | "snapshot" | "screenshot" | "get_text"
            ) {
                OperationClass::Read
            } else {
                OperationClass::InternalWrite
            };
            (class, true)
        }
        _ if lower.starts_with("browser_") || lower.starts_with("playwright_") => {
            let suffix = lower.split_once('_').map(|(_, s)| s).unwrap_or_default();
            let class = if matches!(suffix, "submit" | "checkout") {
                OperationClass::MoneyMovement
            } else if matches!(
                suffix,
                "navigate" | "extract_text" | "read" | "snapshot" | "screenshot" | "get_text"
            ) {
                OperationClass::Read
            } else {
                OperationClass::InternalWrite
            };
            (class, true)
        }
        "credential_fetch" | "credential_use" => {
            let class = if uses_ephemeral {
                OperationClass::MoneyMovement
            } else {
                OperationClass::InternalWrite
            };
            (class, true)
        }
        _ => (OperationClass::InternalWrite, false),
    }
}

async fn serve_local_gate(agents: &Agents, principal: &Principal, body: &Value) -> Response {
    let run = match agents.run_of(principal).await {
        Ok(r) => r,
        Err(err) => return refusal(err.status, &err.code, &err.message),
    };
    let run_id = string(&run, "id");
    let definition = match agents.definition_row(&string(&run, "agent")).await {
        Ok(Some(d)) => d,
        Ok(None) => return refusal(404, "not_found", "the run's agent is gone"),
        Err(err) => return refusal(err.status, &err.code, &err.message),
    };
    let tool = body
        .get("tool")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .trim();
    if tool.is_empty() {
        return refusal(400, "invalid_request", "gate requires a tool name");
    }
    let input = body
        .get("input")
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default();
    let phase = body.get("phase").and_then(Value::as_str).unwrap_or("pre");
    if !allowed(&definition, tool) {
        let _ = agents
            .record(&run_id, tool, &input, "tool_not_allowed", &[])
            .await;
        return refusal(
            403,
            "tool_not_allowed",
            &format!(
                "tool {tool:?} is not allowed for agent {}",
                string(&definition, "name")
            ),
        );
    }
    let lower_tool = tool.to_ascii_lowercase();
    if matches!(lower_tool.as_str(), "bash" | "shell")
        && agents
            .action_secrets()
            .has_active_for_run(&run_id, agents.now())
            .await
            .unwrap_or(false)
    {
        let _ = agents
            .record(
                &run_id,
                tool,
                &input,
                "bash_locked_during_credential_step",
                &[],
            )
            .await;
        return refusal(
            403,
            "bash_locked_during_credential_step",
            "bash is disabled while an active one-shot ephemeral secret exists for this run",
        );
    }
    let (class, untrusted) = classify_local_tool(tool, &input);
    if phase == "post" {
        let mut counts = vec![(
            match class {
                OperationClass::Read => "reads",
                OperationClass::MessageParty => "messagesSent",
                OperationClass::InternalWrite
                | OperationClass::MoneyMovement
                | OperationClass::ExternalEgress => "writes",
            },
            1i64,
        )];
        if untrusted {
            counts.push(("untrusted", 1));
        }
        let call_id = body.get("toolCallId").and_then(Value::as_str);
        let outcome = body
            .get("outcome")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty())
            .unwrap_or("done");
        if !matches!(outcome, "done" | "ok") {
            counts.clear();
        }
        let _ = agents
            .record_call(
                &run_id, tool, &input, outcome, call_id, &counts, untrusted, true,
            )
            .await;
        return json_response(200, &json!({ "allowed": true, "untrusted": untrusted }));
    }
    match agents
        .gate(
            principal,
            tool,
            &Value::Object(input.clone()),
            Some(class),
            None,
        )
        .await
    {
        Ok(super::GateOutcome::Run { mode, .. }) => {
            if body.get("phase").and_then(Value::as_str) == Some("pre") {
                let call_id = body.get("toolCallId").and_then(Value::as_str);
                let _ = agents
                    .record_call(
                        &run_id,
                        tool,
                        &input,
                        "running",
                        call_id,
                        &[],
                        untrusted,
                        false,
                    )
                    .await;
            }
            json_response(
                200,
                &json!({ "allowed": true, "mode": mode.as_str(), "untrusted": untrusted }),
            )
        }
        Ok(refused @ super::GateOutcome::Refused { status, .. }) => {
            if let Some(problem) = refused.problem() {
                let code = problem
                    .get("code")
                    .and_then(Value::as_str)
                    .unwrap_or("refused");
                let _ = agents.record(&run_id, tool, &input, code, &[]).await;
                return json_response(status, &problem);
            }
            refusal(status, "refused", "tool call refused")
        }
        Err(err) => refusal(err.status, &err.code, &err.message),
    }
}

async fn serve_suspend(agents: &Agents, principal: &Principal, body: &Value) -> Response {
    let run = match agents.run_of(principal).await {
        Ok(r) => r,
        Err(err) => return refusal(err.status, &err.code, &err.message),
    };
    let run_id = string(&run, "id");
    let approval_id = body
        .get("approvalId")
        .and_then(Value::as_str)
        .map(str::to_owned);
    let action_id = body
        .get("actionId")
        .and_then(Value::as_str)
        .map(str::to_owned);
    if let Some(aid) = &approval_id {
        if let Ok(Some(app)) = agents
            .find_one(&agents.parts().approvals, json!({ "id": { "eq": aid } }))
            .await
        {
            let state = string(&app, "state");
            if state != "pending" {
                return json_response(
                    200,
                    &json!({ "suspended": false, "alreadyDecided": true, "state": state }),
                );
            }
        }
    }
    if let Some(act_id) = &action_id {
        if let Ok(Some(act)) = agents.action_store().get(act_id).await {
            if act.state != ACTION_OPEN {
                return json_response(
                    200,
                    &json!({ "suspended": false, "alreadyDecided": true, "state": act.state }),
                );
            }
        }
    }
    let pending_tool_calls: Vec<PendingToolCall> = body
        .get("pendingToolCalls")
        .and_then(|v| serde_json::from_value(v.clone()).ok())
        .unwrap_or_default();
    let session_entries: Vec<Value> = body
        .get("sessionEntries")
        .and_then(Value::as_array)
        .cloned()
        .unwrap_or_default();
    let cp = RunCheckpoint {
        version: 1,
        approval_id: approval_id.clone(),
        action_id: action_id.clone(),
        suspended: true,
        suspended_at: Some(rfc3339_millis(agents.now())),
        object: None,
        session_entries,
        pending_tool_calls,
    };
    if let Err(err) = agents.write_checkpoint(&run_id, cp).await {
        return refusal(err.status, &err.code, &err.message);
    }
    if string(&run, "status") == "running" {
        if let Err(err) = agents.move_run_status(&run_id, "waiting").await {
            return refusal(err.status, &err.code, &err.message);
        }
    }
    agents.suspend_lease_release(&run_id).await;
    json_response(
        200,
        &json!({ "suspended": true, "approvalId": approval_id, "actionId": action_id }),
    )
}

struct FillCaptureRunner {
    value: std::sync::Mutex<Option<String>>,
}

#[async_trait]
impl InjectionRunner for FillCaptureRunner {
    async fn fill(&self, _selector: &str, value: &str) -> Result<(), BoxError> {
        *self.value.lock().unwrap() = Some(value.to_owned());
        Ok(())
    }

    async fn set_header(&self, _name: &str, _value: &str) -> Result<(), BoxError> {
        Ok(())
    }
}

fn definition_allows_bash(definition: &Map<String, Value>) -> bool {
    let profile = definition
        .get("limits")
        .and_then(Value::as_object)
        .and_then(|l| l.get("capabilityProfile"))
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .unwrap_or("app-only");
    if profile_allows_bash(profile) {
        return true;
    }
    definition
        .get("tools")
        .and_then(Value::as_array)
        .is_some_and(|arr| arr.iter().any(|v| v.as_str() == Some("bash")))
        && allowed(definition, "bash")
}

fn parse_http_origin(raw: &str) -> Option<String> {
    let trimmed = raw.trim();
    let (scheme, rest) = trimmed.split_once("://")?;
    let scheme_lower = scheme.to_ascii_lowercase();
    if scheme_lower != "http" && scheme_lower != "https" {
        return None;
    }
    let host = rest.split(['/', '?', '#']).next()?.trim();
    if host.is_empty() {
        return None;
    }
    Some(format!("{scheme_lower}://{host}"))
}

async fn serve_credential_fill(agents: &Agents, principal: &Principal, body: &Value) -> Response {
    let run = match agents.run_of(principal).await {
        Ok(run) => run,
        Err(err) => return refusal(err.status, &err.code, &err.message),
    };
    let run_id = string(&run, "id");
    if !matches!(string(&run, "status").as_str(), "running" | "waiting") {
        return refusal(409, "run_ended", "the run has ended");
    }
    let definition = match agents.definition_row(&string(&run, "agent")).await {
        Ok(Some(def)) => def,
        Ok(None) => return refusal(404, "not_found", "the run's agent is gone"),
        Err(err) => return refusal(err.status, &err.code, &err.message),
    };
    let reference = body
        .get("ref")
        .and_then(Value::as_str)
        .map(str::trim)
        .unwrap_or_default();
    let site = body
        .get("site")
        .and_then(Value::as_str)
        .map(str::trim)
        .unwrap_or_default();
    let selector = body
        .get("selector")
        .and_then(Value::as_str)
        .map(str::trim)
        .unwrap_or_default();
    if definition_allows_bash(&definition) {
        let _ = agents
            .record(
                &run_id,
                "credential_fill",
                &obj(json!({ "ref": reference, "site": site, "selector": selector })),
                "bash_secret_wall",
                &[],
            )
            .await;
        return refusal(
            403,
            "bash_secret_wall",
            "credential-fill is forbidden for bash-capable agents; use a non-bash browser profile or an out-of-process browser sidecar",
        );
    }
    if reference.is_empty() || site.is_empty() || selector.is_empty() {
        return refusal(
            400,
            "invalid_request",
            "credential-fill requires ref, site, and selector",
        );
    }
    let Some(origin) = parse_http_origin(site) else {
        return refusal(
            400,
            "invalid_url",
            "site must be a valid absolute HTTP(S) URL or origin",
        );
    };
    if !reference.starts_with(EPHEMERAL_CREDENTIAL_PREFIX) {
        return refusal(
            501,
            "broker_not_configured",
            "credential-fill supports ephemeral:// one-shot secrets unless a credential broker is configured",
        );
    }
    let args = obj(json!({ "ref": reference, "site": origin, "selector": selector }));
    match agents
        .gate(
            principal,
            "credential_fill",
            &Value::Object(args.clone()),
            Some(OperationClass::InternalWrite),
            None,
        )
        .await
    {
        Ok(outcome) if outcome.runs() => {}
        Ok(outcome) => {
            if let Some(problem) = outcome.problem() {
                let status = problem.get("status").and_then(Value::as_u64).unwrap_or(403) as u16;
                return json_response(status, &problem);
            }
            return refusal(403, "forbidden", "credential-fill refused");
        }
        Err(err) => return refusal(err.status, &err.code, &err.message),
    }
    let target = InjectionTarget::Fill {
        site: origin.clone(),
        selector: selector.to_owned(),
        frame_selector: None,
        field: None,
        authorized_site_override: None,
    };
    let injection = match agents
        .action_secrets()
        .consume(reference, &run_id, &target, agents.now())
        .await
    {
        Ok(inj) => inj,
        Err(err) => {
            let _ = agents
                .record(
                    &run_id,
                    "credential_fill",
                    &args,
                    "ephemeral_credential_gone",
                    &[],
                )
                .await;
            return refusal(410, "ephemeral_credential_gone", &err.to_string());
        }
    };
    let capture = FillCaptureRunner {
        value: std::sync::Mutex::new(None),
    };
    if let Err(err) = apply_injection(injection, &capture).await {
        return refusal(502, "credential_failed", &err.to_string());
    }
    let Some(value) = capture.value.lock().unwrap().take() else {
        return refusal(
            502,
            "credential_failed",
            "credential provider returned no fill value",
        );
    };
    let target_json = json!({ "kind": "fill", "site": origin, "selector": selector });
    let _ = agents
        .append(
            &run_id,
            vec![json!({
                "kind": "credential",
                "ref": reference,
                "content": format!("used {reference} on {target_json} (fill)"),
            })],
        )
        .await;
    let _ = agents
        .record_call(
            &run_id,
            "credential_fill",
            &args,
            "done",
            body.get("toolCallId")
                .and_then(Value::as_str)
                .map(str::trim),
            &[("writes", 1), ("untrusted", 1)],
            true,
            false,
        )
        .await;
    let mut resp = json_response(
        200,
        &json!({ "ref": reference, "provider": "ephemeral", "value": value }),
    );
    resp.headers_mut().insert(
        header::CACHE_CONTROL,
        header::HeaderValue::from_static("no-store"),
    );
    resp
}

/// What the sandbox reports: a credential it used, its reference and
/// target, never its value; or the outcome of the run, kept for the watch
/// that ends it.
async fn recorded(
    agents: &Agents,
    principal: &Principal,
    rest: &str,
    body: &Value,
) -> Result<(), super::AgentsError> {
    let run = agents.run_of(principal).await?;
    let run_id = string(&run, "id");
    let text = |member: &str| {
        body.get(member)
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned()
    };
    if rest == "credential" {
        let used_at = Some(text("usedAt"))
            .filter(|at| !at.is_empty())
            .map_or_else(|| at_text(agents.now()), Value::String);
        let use_ = json!({
            "ref": text("ref"),
            "provider": text("provider"),
            "target": agents.redact(body.get("target").unwrap_or(&Value::Null)),
            "usedAt": used_at,
        });
        let mut client = agents.store().client().await?;
        let tx = client.transaction().await?;
        {
            let repositories = agents.sys_tx(tx.db(), None)?;
            let runs = repositories.table(&agents.parts().runs)?;
            let current = runs
                .find_one(
                    Some(&obj(json!({ "id": { "eq": run_id } }))),
                    &crate::orm::FindOptions::default(),
                )
                .await?
                .unwrap_or_default();
            let mut uses = current
                .get("credentialUses")
                .and_then(Value::as_array)
                .cloned()
                .unwrap_or_default();
            uses.push(use_.clone());
            runs.update_one(
                &json!(run_id),
                &obj(json!({ "credentialUses": uses })),
                &crate::orm::WriteOptions::default(),
            )
            .await?;
        }
        tx.commit().await?;
        agents
            .append(
                &run_id,
                vec![json!({
                    "kind": "credential",
                    "ref": use_["ref"],
                    "content": format!("used {} on {}", use_["ref"].as_str().unwrap_or_default(), use_["target"]),
                })],
            )
            .await?;
        return Ok(());
    }
    // finish: the outcome the instance reports, kept for the watch that ends
    // the run.
    let outcome = match text("outcome").as_str() {
        "failed" => "failed",
        _ => "done",
    };
    let summary = text("summary");
    let mut update = json!({ "outcome": outcome });
    if !summary.is_empty() {
        let detail: String = agents.redact_text(&summary).chars().take(2000).collect();
        update["detail"] = json!(detail);
    }
    agents.update(&agents.parts().runs, &run_id, update).await?;
    if !summary.is_empty() {
        agents
            .append(&run_id, vec![json!({ "kind": "note", "content": summary })])
            .await?;
    }
    Ok(())
}

async fn approval_route(State(routes): State<Arc<AgentRoutes>>, request: Request) -> Response {
    detached(serve_approval(routes, request)).await
}

async fn serve_approval(routes: Arc<AgentRoutes>, request: Request) -> Response {
    if request.method() != Method::POST {
        return refusal(405, "method_not_allowed", "a decision is a POST");
    }
    let path = request.uri().path().to_owned();
    let mut segments = path.rsplit('/');
    let decision = segments.next().unwrap_or_default().to_owned();
    let id = segments.next().unwrap_or_default().to_owned();
    if decision != "approve" && decision != "deny" {
        return refusal(404, "not_found", "no such route");
    }
    let (parts, _) = request.into_parts();
    let who = match &routes.authenticate {
        Some(authenticate) => person_of_request(authenticate.as_ref(), &parts)
            .await
            .ok()
            .flatten(),
        None => None,
    };
    let Some(who) = who else {
        return refusal(401, "unauthorized", "Authentication required");
    };
    let decided = if decision == "approve" {
        routes.agents.approve(&who, &id, Some("api")).await
    } else {
        routes.agents.deny(&who, &id, Some("api")).await
    };
    match decided {
        Ok(()) => json_response(
            200,
            &json!({ "state": if decision == "approve" { "approved" } else { "denied" } }),
        ),
        Err(err) => refusal(err.status, &err.code, &err.message),
    }
}

async fn steer_run_route(State(routes): State<Arc<AgentRoutes>>, request: Request) -> Response {
    detached(serve_steer_run(routes, request)).await
}

async fn serve_steer_run(routes: Arc<AgentRoutes>, request: Request) -> Response {
    if request.method() != Method::POST {
        return refusal(405, "method_not_allowed", "steering a run is a POST");
    }
    let path = request.uri().path().to_owned();
    let mut segments = path.rsplit('/');
    let _steer = segments.next();
    let run_id = segments.next().unwrap_or_default().to_owned();
    let (parts, body) = request.into_parts();
    let who = match &routes.authenticate {
        Some(authenticate) => person_of_request(authenticate.as_ref(), &parts)
            .await
            .ok()
            .flatten(),
        None => None,
    };
    let Some(who) = who else {
        return refusal(401, "unauthorized", "Authentication required");
    };
    let Ok(bytes) = to_bytes(body, 1024 * 1024).await else {
        return refusal(400, "bad_request", "could not read steering body");
    };
    let payload: Value = serde_json::from_slice(&bytes).unwrap_or_else(|_| json!({}));
    let message = payload
        .get("message")
        .and_then(Value::as_str)
        .unwrap_or_default();
    let channel = payload.get("channel").and_then(Value::as_str);
    let from = payload.get("from").and_then(Value::as_str);
    let thread_id = payload.get("threadId").and_then(Value::as_str);
    match routes
        .agents
        .steer(&who, &run_id, message, channel, from, thread_id)
        .await
    {
        Ok(saved) => json_response(200, &json!(saved)),
        Err(err) => refusal(err.status, &err.code, &err.message),
    }
}

fn parse_activity_query(query: Option<&str>) -> (ActivityQueryOptions, bool) {
    let mut opts = ActivityQueryOptions::default();
    let mut stream_param = false;
    let Some(query) = query else {
        return (opts, false);
    };
    for pair in query.split('&') {
        let (k, v) = pair.split_once('=').unwrap_or((pair, ""));
        match k {
            "includeSuppressed" => opts.include_suppressed = v == "true" || v == "1",
            "raw" => opts.raw = v == "true" || v == "1",
            "limit" => {
                if let Ok(n) = v.parse::<usize>() {
                    if n > 0 {
                        opts.limit = Some(n);
                    }
                }
            }
            "before" if !v.is_empty() => opts.before = Some(v.to_owned()),
            "stream" => stream_param = v == "1" || v == "true",
            _ => {}
        }
    }
    (opts, stream_param)
}

fn activity_sse_response(res: &ProjectRunActivityResult) -> Response {
    let mut out = String::new();
    for item in &res.items {
        if let Ok(line) = serde_json::to_string(item) {
            out.push_str("event: upsert\ndata: ");
            out.push_str(&line);
            out.push_str("\n\n");
        }
    }
    if let Ok(line) = serde_json::to_string(&res.live_state) {
        out.push_str("event: state\ndata: ");
        out.push_str(&line);
        out.push_str("\n\n");
    }
    (
        StatusCode::OK,
        [
            (header::CONTENT_TYPE, "text/event-stream; charset=utf-8"),
            (header::CACHE_CONTROL, "no-cache"),
        ],
        out,
    )
        .into_response()
}

async fn harness_issues_run_route(
    State(routes): State<Arc<AgentRoutes>>,
    request: Request,
) -> Response {
    detached(serve_harness_issues_run(routes, request)).await
}

async fn serve_harness_issues_run(routes: Arc<AgentRoutes>, request: Request) -> Response {
    if request.method() != Method::GET {
        return refusal(405, "method_not_allowed", "reading harness issues is a GET");
    }
    let path = request.uri().path().to_owned();
    let mut segments = path.rsplit('/');
    let _suffix = segments.next();
    let run_id = segments.next().unwrap_or_default().to_owned();
    let (parts, _) = request.into_parts();
    let who = match &routes.authenticate {
        Some(authenticate) => person_of_request(authenticate.as_ref(), &parts)
            .await
            .ok()
            .flatten(),
        None => None,
    };
    let Some(who) = who else {
        return refusal(401, "unauthorized", "Authentication required");
    };
    match routes.agents.harness_issues_for_viewer(&who, &run_id).await {
        Ok(issues) => json_response(200, &json!({ "runId": run_id, "issues": issues })),
        Err(err) => refusal(err.status, &err.code, &err.message),
    }
}

async fn activity_run_route(State(routes): State<Arc<AgentRoutes>>, request: Request) -> Response {
    detached(serve_activity_run(routes, request)).await
}

async fn serve_activity_run(routes: Arc<AgentRoutes>, request: Request) -> Response {
    if request.method() != Method::GET {
        return refusal(405, "method_not_allowed", "reading run activity is a GET");
    }
    let path = request.uri().path().to_owned();
    let mut segments = path.rsplit('/');
    let _activity = segments.next();
    let run_id = segments.next().unwrap_or_default().to_owned();
    let (opts, stream_param) = parse_activity_query(request.uri().query());
    let wants_sse = stream_param
        || request
            .headers()
            .get(header::ACCEPT)
            .and_then(|v| v.to_str().ok())
            .is_some_and(|a| a.contains("text/event-stream"));
    let (parts, _) = request.into_parts();
    let who = match &routes.authenticate {
        Some(authenticate) => person_of_request(authenticate.as_ref(), &parts)
            .await
            .ok()
            .flatten(),
        None => None,
    };
    let Some(who) = who else {
        return refusal(401, "unauthorized", "Authentication required");
    };
    match routes.agents.activity(&who, &run_id, opts).await {
        Ok(result) => {
            if wants_sse {
                activity_sse_response(&result)
            } else {
                json_response(200, &json!(result))
            }
        }
        Err(err) => refusal(err.status, &err.code, &err.message),
    }
}

// ---- Ephemeral dynamic secure UI routes (/a/{id}) ----

async fn action_get_route(
    State(state): State<Arc<ActionRouteState>>,
    request: Request,
) -> Response {
    detached(serve_action(state, request, "get")).await
}

async fn action_submit_route(
    State(state): State<Arc<ActionRouteState>>,
    request: Request,
) -> Response {
    detached(serve_action(state, request, "submit")).await
}

async fn action_cancel_route(
    State(state): State<Arc<ActionRouteState>>,
    request: Request,
) -> Response {
    detached(serve_action(state, request, "cancel")).await
}

async fn ensure_action_open(
    agents: &Agents,
    id: &str,
) -> Result<ActionRecord, (u16, &'static str, String)> {
    let rec = agents
        .action_store()
        .get(id)
        .await
        .map_err(|err| (500, "failed", agents.redact_text(&err.to_string())))?
        .ok_or_else(|| (404, "not_found", "no such action".to_owned()))?;
    if rec.state != ACTION_OPEN {
        return Err((
            410,
            "action_gone",
            format!("this ephemeral link is {} and no longer active", rec.state),
        ));
    }
    if let Some(exp) = parse_rfc3339(&rec.expires_at) {
        if exp <= agents.now() {
            let mut expired = rec;
            expired.state = ACTION_EXPIRED.to_owned();
            expired.expired_at = Some(rfc3339_millis(agents.now()));
            let _ = agents.action_store().save(expired).await;
            let _ = agents.action_secrets().wipe_action(id).await;
            return Err((
                410,
                "action_expired",
                "this ephemeral link has expired".to_owned(),
            ));
        }
    }
    Ok(rec)
}

async fn serve_action(state: Arc<ActionRouteState>, request: Request, kind: &str) -> Response {
    let expected_method = if kind == "get" {
        Method::GET
    } else {
        Method::POST
    };
    if request.method() != expected_method {
        return refusal(
            405,
            "method_not_allowed",
            "unsupported method for ephemeral action route",
        );
    }
    let uri = request.uri().to_string();
    let path = request.uri().path().to_owned();
    let id = if kind == "get" {
        path.rsplit('/').next().unwrap_or_default().to_owned()
    } else {
        let mut segs = path.rsplit('/');
        let _ = segs.next();
        segs.next().unwrap_or_default().to_owned()
    };
    let (parts, body) = request.into_parts();
    let who = match &state.authenticate {
        Some(auth) => person_of_request(auth.as_ref(), &parts)
            .await
            .ok()
            .flatten(),
        None => None,
    };
    let Some(who) = who else {
        return json_response(
            401,
            &json!({
                "type": "about:blank",
                "title": "unauthorized",
                "status": 401,
                "code": "unauthorized",
                "detail": "Sign in to open this ephemeral action link",
                "redirectTo": format!("{}?next={uri}", state.login_url),
            }),
        );
    };
    let rec = match ensure_action_open(&state.agents, &id).await {
        Ok(r) => r,
        Err((st, code, detail)) => return refusal(st, code, &detail),
    };
    match state.agents.can_see_target(&who, rec.target.as_ref()).await {
        Ok(true) => {}
        Ok(false) => return refusal(403, "forbidden", "you do not have access to this record"),
        Err(err) => return refusal(err.status, &err.code, &err.message),
    }
    if kind == "get" {
        let view = evaluate_action_view_by(&rec, &who, |held, need| {
            state.agents.holds_permission(held, need)
        });
        return json_response(200, &json!(view));
    }
    if kind == "cancel" {
        let mut updated = rec;
        updated.state = ACTION_CANCELLED.to_owned();
        updated.cancelled_at = Some(rfc3339_millis(state.agents.now()));
        updated.cancelled_by = Some(who.subject.clone());
        if let Err(err) = state.agents.action_store().save(updated.clone()).await {
            return refusal(500, "failed", &err.to_string());
        }
        let _ = state.agents.action_secrets().wipe_action(&id).await;
        let _ = state
            .agents
            .resume_after_action(&updated, "cancelled", &who.subject)
            .await;
        return json_response(200, &json!({ "id": id, "state": ACTION_CANCELLED }));
    }
    submit_action(&state, &who, rec, body).await
}

async fn submit_action(
    state: &ActionRouteState,
    who: &Principal,
    rec: ActionRecord,
    body: axum::body::Body,
) -> Response {
    let Ok(bytes) = to_bytes(body, 1024 * 1024).await else {
        return refusal(400, "invalid_body", "could not read submission body");
    };
    let parsed: Value = match serde_json::from_slice(&bytes) {
        Ok(v) => v,
        Err(_) => return refusal(400, "invalid_body", "submission body must be JSON"),
    };
    let submitted = parsed
        .get("values")
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default();
    let expires_at = parse_rfc3339(&rec.expires_at)
        .filter(|t| *t > state.agents.now())
        .unwrap_or_else(|| state.agents.now() + Duration::from_secs(900));

    let mut non_sealed: BTreeMap<String, Value> = BTreeMap::new();
    let mut sealed_refs: Vec<EphemeralRefInfo> = Vec::new();
    let mut approvals: BTreeMap<String, String> = BTreeMap::new();

    for block in &rec.spec.blocks {
        if let Err((status, code, detail)) = process_action_block(
            state,
            who,
            &rec,
            block,
            submitted.get(&block.id),
            expires_at,
            &mut non_sealed,
            &mut sealed_refs,
            &mut approvals,
        )
        .await
        {
            let _ = state.agents.action_secrets().wipe_action(&rec.id).await;
            return refusal(status, code, &detail);
        }
    }
    for (approval_id, decision) in &approvals {
        let res = if decision == "approved" {
            state.agents.approve(who, approval_id, Some("action")).await
        } else {
            state.agents.deny(who, approval_id, Some("action")).await
        };
        if let Err(err) = res {
            let _ = state.agents.action_secrets().wipe_action(&rec.id).await;
            return refusal(err.status, &err.code, &err.message);
        }
    }
    let mut updated = rec;
    updated.state = ACTION_SUBMITTED.to_owned();
    updated.values = non_sealed;
    updated.ephemeral_refs = sealed_refs.clone();
    updated.approval_decisions = approvals.clone();
    updated.submitted_at = Some(rfc3339_millis(state.agents.now()));
    updated.submitted_by = Some(who.subject.clone());
    if let Err(err) = state.agents.action_store().save(updated.clone()).await {
        let _ = state.agents.action_secrets().wipe_action(&updated.id).await;
        return refusal(500, "failed", &err.to_string());
    }
    let _ = state
        .agents
        .resume_after_action(&updated, "submitted", &who.subject)
        .await;
    json_response(
        200,
        &json!({
            "id": updated.id,
            "state": updated.state,
            "ephemeralRefs": sealed_refs,
            "approvals": approvals,
        }),
    )
}

#[allow(clippy::too_many_arguments)]
async fn process_action_block(
    state: &ActionRouteState,
    who: &Principal,
    rec: &ActionRecord,
    block: &super::actions::ActionBlock,
    val: Option<&Value>,
    expires_at: std::time::SystemTime,
    non_sealed: &mut BTreeMap<String, Value>,
    sealed_refs: &mut Vec<EphemeralRefInfo>,
    approvals: &mut BTreeMap<String, String>,
) -> Result<(), (u16, &'static str, String)> {
    if matches!(block.block_type.as_str(), "record_preview" | "diff_preview") {
        return Ok(());
    }
    let empty = val.is_none_or(|v| v.is_null() || v.as_str() == Some(""));
    if empty {
        if block.required {
            return Err((
                400,
                "missing_required_field",
                format!("block {:?} is required", block.id),
            ));
        }
        return Ok(());
    }
    if let Some(need) = default_block_permission(block) {
        if !state.agents.holds_permission(&who.permissions, need) {
            return Err((
                403,
                "forbidden",
                format!("block {:?} requires permission {need}", block.id),
            ));
        }
    }
    let val = val.unwrap();
    match block.block_type.as_str() {
        "approval" => {
            let raw = val.as_str().unwrap_or_default().trim().to_ascii_lowercase();
            let decision = match raw.as_str() {
                "approve" | "approved" => "approved",
                "deny" | "denied" => "denied",
                _ => {
                    return Err((
                        400,
                        "invalid_approval_decision",
                        format!("approval block {:?} must be approved or denied", block.id),
                    ));
                }
            };
            if let Some(aid) = &block.approval_id {
                approvals.insert(aid.clone(), decision.to_owned());
            }
            non_sealed.insert(block.id.clone(), json!(decision));
        }
        "sealed" => {
            let Some(secret_str) = val.as_str().filter(|s| !s.trim().is_empty()) else {
                return Err((
                    400,
                    "invalid_sealed_value",
                    format!("sealed block {:?} must be a non-empty string", block.id),
                ));
            };
            let info = state
                .agents
                .action_secrets()
                .seal(SealSecretInput {
                    run_id: rec.run_id.clone(),
                    action_id: rec.id.clone(),
                    block_id: block.id.clone(),
                    kind: block.kind.clone().unwrap_or_else(|| "secret".to_owned()),
                    value: secret_str.to_owned(),
                    site: block.site.clone(),
                    selector: block.selector.clone(),
                    header: block.header.clone(),
                    expires_at,
                })
                .await
                .map_err(|err| (500, "failed", err.to_string()))?;
            // Store ONLY the opaque ephemeral:// handle — NEVER plaintext!
            non_sealed.insert(block.id.clone(), json!(info.reference));
            sealed_refs.push(info);
        }
        _ => {
            non_sealed.insert(block.id.clone(), val.clone());
        }
    }
    Ok(())
}

struct McpGate {
    agents: Agents,
}

#[async_trait]
impl CallGate for McpGate {
    async fn check(
        &self,
        principal: Option<&Principal>,
        tool: &RouteTool,
        arguments: &Map<String, Value>,
    ) -> Result<Option<Problem>, BoxError> {
        let Some(principal) =
            principal.filter(|p| p.kind == PrincipalKind::Agent && p.claims.contains_key("run"))
        else {
            return Ok(None);
        };
        let autonomy = tool.autonomy.as_ref();
        let class = autonomy
            .and_then(|a| OperationClass::parse(&a.class))
            .unwrap_or(OperationClass::InternalWrite);
        let mode = autonomy
            .and_then(|a| a.mode.as_deref())
            .and_then(super::Autonomy::parse);
        let gated = self
            .agents
            .gate(
                principal,
                &tool.tool.name,
                &Value::Object(arguments.clone()),
                Some(class),
                mode,
            )
            .await?;
        Ok(gated.problem())
    }
}

struct AgentRouteGate {
    agents: Agents,
}

#[async_trait]
impl RouteGate for AgentRouteGate {
    async fn check(
        &self,
        principal: Option<&Principal>,
        route: RouteAutonomy,
        arguments: &Map<String, Value>,
    ) -> Result<Option<Value>, BoxError> {
        let Some(principal) =
            principal.filter(|p| p.kind == PrincipalKind::Agent && p.claims.contains_key("run"))
        else {
            return Ok(None);
        };
        let default_class = if route.method.eq_ignore_ascii_case("GET")
            || route.method.eq_ignore_ascii_case("HEAD")
        {
            OperationClass::Read
        } else {
            OperationClass::InternalWrite
        };
        let class = route
            .class
            .and_then(OperationClass::parse)
            .unwrap_or(default_class);
        let mode = route.mode.and_then(super::Autonomy::parse);
        let gated = self
            .agents
            .gate(
                principal,
                route.operation,
                &Value::Object(arguments.clone()),
                Some(class),
                mode,
            )
            .await?;
        Ok(gated.problem())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::providers::{profile_allows_bash, sandbox_size_preset};

    #[test]
    fn classify_local_tool_marks_web_and_browser_untrusted_and_payments_money_movement() {
        let map = |v: Value| v.as_object().cloned().unwrap_or_default();
        let (class, untrusted) = classify_local_tool("read", &map(json!({})));
        assert_eq!(class, OperationClass::Read);
        assert!(!untrusted);

        let (class, untrusted) =
            classify_local_tool("fetch", &map(json!({ "url": "https://example.com" })));
        assert_eq!(class, OperationClass::Read);
        assert!(untrusted);

        let (class, untrusted) = classify_local_tool("browser_navigate", &map(json!({})));
        assert_eq!(class, OperationClass::Read);
        assert!(untrusted);

        let (class, untrusted) = classify_local_tool("browser_click", &map(json!({})));
        assert_eq!(class, OperationClass::InternalWrite);
        assert!(untrusted);

        let (class, untrusted) = classify_local_tool(
            "browser",
            &map(json!({ "action": "submit", "selector": "#pay" })),
        );
        assert_eq!(class, OperationClass::MoneyMovement);
        assert!(untrusted);

        let (class, untrusted) = classify_local_tool(
            "browser",
            &map(
                json!({ "action": "fill_secret", "selector": "#cc", "ref": "ephemeral://a/card" }),
            ),
        );
        assert_eq!(class, OperationClass::InternalWrite);
        assert!(untrusted);

        let (class, untrusted) = classify_local_tool("bash", &map(json!({ "command": "ls" })));
        assert_eq!(class, OperationClass::InternalWrite);
        assert!(!untrusted);

        let (class, untrusted) = classify_local_tool(
            "credential_fetch",
            &map(json!({ "ref": "ephemeral://a/card" })),
        );
        assert_eq!(class, OperationClass::MoneyMovement);
        assert!(untrusted);
    }

    #[tokio::test]
    async fn turn_sse_response_emits_thinking_text_tool_call_and_done_events() {
        let body = json!({
            "thinking": "checking prices",
            "content": "Found two tickets.",
            "toolCalls": [{ "id": "tc-1", "name": "request_action", "input": { "title": "Pay" } }],
            "stop": "tool_use",
            "usage": { "inputTokens": 12, "outputTokens": 7, "model": "claude-sonnet-4-5" },
            "model": "claude-sonnet-4-5",
        });
        let resp = turn_sse_response(200, &body);
        assert_eq!(resp.status(), StatusCode::OK);
        assert_eq!(
            resp.headers()
                .get(header::CONTENT_TYPE)
                .and_then(|v| v.to_str().ok()),
            Some("text/event-stream; charset=utf-8")
        );
        let bytes = to_bytes(resp.into_body(), 1024 * 64).await.unwrap();
        let text = String::from_utf8(bytes.to_vec()).unwrap();
        assert!(text.contains("event: thinking_delta\n"));
        assert!(text.contains("event: text_delta\n"));
        assert!(text.contains("event: tool_call\n"));
        assert!(text.contains("event: done\n"));
        assert!(text.contains("\"model\":\"claude-sonnet-4-5\""));

        let steer_resp = steer_sse_response(
            &[super::super::SteeringMessage {
                seq: 3,
                at: "2026-11-28T20:00:00Z".to_owned(),
                from: "user-1".to_owned(),
                channel: Some("imessage".to_owned()),
                thread_id: Some("chat-1".to_owned()),
                message: "Pick 7:30 PM".to_owned(),
            }],
            3,
        );
        assert_eq!(steer_resp.status(), StatusCode::OK);
        let steer_bytes = to_bytes(steer_resp.into_body(), 1024 * 16).await.unwrap();
        let steer_text = String::from_utf8(steer_bytes.to_vec()).unwrap();
        assert!(steer_text.contains("event: steer\n"));
        assert!(steer_text.contains("Pick 7:30 PM"));
        assert!(steer_text.contains("event: sync\n"));
    }

    #[test]
    fn sandbox_profiles_and_sizes_match_spec() {
        let lite = sandbox_size_preset("lite").expect("lite preset");
        let std1 = sandbox_size_preset("standard-1").expect("standard-1 preset");
        assert!(std1.memory_mb > lite.memory_mb);
        assert!(sandbox_size_preset("unknown").is_none());

        assert!(!default_internet_for_profile("mcp-only"));
        assert!(default_internet_for_profile("browser"));
        assert!(default_internet_for_profile("credentialed"));
        assert!(default_internet_for_profile("full"));

        assert!(!profile_allows_bash("mcp-only"));
        assert!(!profile_allows_bash("credentialed"));
        assert!(profile_allows_bash("coding"));
        assert!(profile_allows_bash("code-dev"));
        assert!(profile_allows_bash("full"));
    }
}
