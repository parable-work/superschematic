//! ACP (Agent Client Protocol) JSON-RPC 2.0 stdio bridge runner (#930).
//!
//! Drives any ACP-compliant agent subprocess over stdio while wiring the
//! generated API's `POST /api/mcp` endpoint and scoped run grant bearer token,
//! enforcing strict process-group containment (`setsid` + `killpg` on Unix),
//! bounded stdout/stderr capture, credential redaction, and synthetic
//! cancelled tool-result history repair.

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use std::collections::{BTreeMap, HashMap};
use std::io::{BufRead, BufReader, Read, Write};
use std::process::{Command, Stdio};
use std::sync::{
    atomic::{AtomicBool, Ordering},
    mpsc, Arc, Mutex,
};
use std::thread;
use std::time::{Duration, Instant, SystemTime};

use super::SecretValue;

/// Supported ACP wire protocol version negotiated during `initialize` (#930).
pub const ACP_PROTOCOL_VERSION: u32 = 1;

/// Default maximum bytes captured across stdout/stderr when unspecified.
pub const DEFAULT_ACP_MAX_OUTPUT_BYTES: usize = 1024 * 1024;

/// Configuration for [`run_acp_session`] (#930).
#[derive(Clone)]
pub struct AcpRunnerConfig {
    /// Subprocess command and arguments.
    pub command: Vec<String>,
    /// Generated API MCP endpoint URL (`POST /api/mcp`).
    pub mcp_endpoint_url: String,
    /// Run's scoped grant bearer token; never logged or persisted in transcripts.
    pub bearer_token: SecretValue,
    /// Strict byte cap on captured stdout and stderr.
    pub max_output_bytes: usize,
    /// Optional inactivity timeout in seconds.
    pub idle_shutdown_seconds: Option<u64>,
    /// Optional hard wall-clock timeout in seconds.
    pub wall_seconds: Option<u64>,
    /// Working directory for the ACP subprocess.
    pub cwd: Option<String>,
    /// Non-secret environment variables for the subprocess.
    pub env: BTreeMap<String, String>,
    /// Expected ACP protocol version (defaults to [`ACP_PROTOCOL_VERSION`]).
    pub protocol_version: u32,
    /// Additional secret strings to redact from transcript entries and stderr.
    pub redact_secrets: Vec<String>,
    /// Grace window after `session/cancel` before SIGKILLing the process group.
    pub cancel_grace: Duration,
}

impl Default for AcpRunnerConfig {
    fn default() -> Self {
        Self {
            command: Vec::new(),
            mcp_endpoint_url: String::new(),
            bearer_token: SecretValue::new(""),
            max_output_bytes: DEFAULT_ACP_MAX_OUTPUT_BYTES,
            idle_shutdown_seconds: None,
            wall_seconds: None,
            cwd: None,
            env: BTreeMap::new(),
            protocol_version: ACP_PROTOCOL_VERSION,
            redact_secrets: Vec::new(),
            cancel_grace: Duration::from_millis(500),
        }
    }
}

/// Redacted transcript entry recorded from an ACP session (#930).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AcpTranscriptEntry {
    pub kind: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub role: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub content: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tool_call_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tool_name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub input: Option<Value>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub cancelled: bool,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub synthetic: bool,
    pub at: String,
}

/// Classification of how an ACP session ended (#930).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum AcpSessionOutcome {
    Done,
    Cancelled,
    Idle,
    Timeout,
    Failed,
    OutputCapped,
}

/// Result of running an ACP prompt session (#930).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AcpSessionResult {
    pub session_id: String,
    pub outcome: AcpSessionOutcome,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub stop_reason: Option<String>,
    pub final_text: String,
    pub transcript: Vec<AcpTranscriptEntry>,
    pub stderr: String,
    pub stdout_bytes: usize,
    pub stderr_bytes: usize,
    pub truncated: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub exit_code: Option<i32>,
}

/// Fail-closed error returned by [`run_acp_session`] (#930).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct AcpRunnerError {
    pub code: &'static str,
    pub message: String,
}

impl std::fmt::Display for AcpRunnerError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for AcpRunnerError {}

/// Cancellation handle shared with [`run_acp_session`].
#[derive(Clone, Default)]
pub struct AcpCancelHandle {
    cancelled: Arc<AtomicBool>,
}

impl AcpCancelHandle {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn cancel(&self) {
        self.cancelled.store(true, Ordering::SeqCst);
    }

    pub fn is_cancelled(&self) -> bool {
        self.cancelled.load(Ordering::SeqCst)
    }
}

/// Kills the entire process group rooted at `pid` (#930).
pub fn kill_process_group(pid: u32) {
    if pid == 0 {
        return;
    }
    #[cfg(unix)]
    {
        if let Ok(pgid) = i32::try_from(pid) {
            // SAFETY: killpg sends SIGKILL to the session/process group established via setsid().
            let rc = unsafe { libc::killpg(pgid, libc::SIGKILL) };
            if rc != 0 {
                // SAFETY: fallback to direct PID kill if process group already dissolved.
                unsafe {
                    libc::kill(pgid, libc::SIGKILL);
                }
            }
        }
    }
    #[cfg(windows)]
    {
        let _ = Command::new("taskkill")
            .args(["/PID", &pid.to_string(), "/T", "/F"])
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .status();
    }
}

fn redact_acp_text(text: &str, secrets: &[String]) -> String {
    let mut out = text.to_owned();
    for secret in secrets {
        if !secret.is_empty() {
            out = out.replace(secret, "[redacted]");
        }
    }
    // Redact Bearer tokens and grant_ tokens defensively.
    let mut words = Vec::new();
    let mut skip_next = false;
    for token in out.split(' ') {
        if skip_next {
            words.push("[redacted]");
            skip_next = false;
            continue;
        }
        if token.eq_ignore_ascii_case("bearer") {
            words.push("[redacted]");
            skip_next = true;
            continue;
        }
        if token.starts_with("grant_") && token.len() >= 14 {
            words.push("[redacted]");
            continue;
        }
        words.push(token);
    }
    words.join(" ")
}

fn redact_acp_value(val: &Value, secrets: &[String]) -> Value {
    match val {
        Value::String(s) => Value::String(redact_acp_text(s, secrets)),
        Value::Array(items) => {
            Value::Array(items.iter().map(|v| redact_acp_value(v, secrets)).collect())
        }
        Value::Object(map) => Value::Object(
            map.iter()
                .map(|(k, v)| (k.clone(), redact_acp_value(v, secrets)))
                .collect(),
        ),
        other => other.clone(),
    }
}

fn now_iso() -> String {
    super::time::text(SystemTime::now())
}

#[derive(Debug)]
enum ReaderEvent {
    Rpc(Value),
    OutputCapped(String),
    Eof,
}

fn validate_and_spawn_acp(
    config: &AcpRunnerConfig,
) -> Result<(std::process::Child, u32, Vec<String>, u32), AcpRunnerError> {
    let Some((program, args)) = config.command.split_first() else {
        return Err(AcpRunnerError {
            code: "invalid_config",
            message: "AcpRunnerConfig.command must specify a program to run".into(),
        });
    };
    if program.trim().is_empty() {
        return Err(AcpRunnerError {
            code: "invalid_config",
            message: "AcpRunnerConfig.command[0] must be non-empty".into(),
        });
    }
    if config.mcp_endpoint_url.trim().is_empty() {
        return Err(AcpRunnerError {
            code: "invalid_config",
            message: "AcpRunnerConfig.mcp_endpoint_url is required".into(),
        });
    }
    if config.max_output_bytes == 0 {
        return Err(AcpRunnerError {
            code: "invalid_config",
            message: "AcpRunnerConfig.max_output_bytes must be positive".into(),
        });
    }

    let expected_protocol = if config.protocol_version == 0 {
        ACP_PROTOCOL_VERSION
    } else {
        config.protocol_version
    };
    let token = config.bearer_token.reveal().to_owned();
    let mut secrets = Vec::with_capacity(config.redact_secrets.len() + 1);
    if !token.is_empty() {
        secrets.push(token);
    }
    for s in &config.redact_secrets {
        if !s.is_empty() {
            secrets.push(s.clone());
        }
    }

    let mut cmd = Command::new(program);
    cmd.args(args)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    if let Some(cwd) = &config.cwd {
        cmd.current_dir(cwd);
    }
    cmd.env_clear();
    if let Ok(path) = std::env::var("PATH") {
        cmd.env("PATH", path);
    }
    for (k, v) in &config.env {
        cmd.env(k, v);
    }

    // Hard process-group containment: setsid() makes child leader of a new
    // session & process group (PGID == child PID). Setup failure is a hard error.
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        // SAFETY: setsid() is async-signal-safe per POSIX.
        unsafe {
            cmd.pre_exec(|| {
                if libc::setsid() == -1 {
                    return Err(std::io::Error::last_os_error());
                }
                Ok(())
            });
        }
    }

    let child = cmd.spawn().map_err(|err| AcpRunnerError {
        code: "containment_failed",
        message: format!("failed to spawn ACP subprocess with process-group containment: {err}"),
    })?;
    let pid = child.id();
    if pid == 0 {
        return Err(AcpRunnerError {
            code: "containment_failed",
            message: "ACP subprocess did not establish a valid PID".into(),
        });
    }
    Ok((child, pid, secrets, expected_protocol))
}

/// Runs an ACP-compliant agent subprocess over JSON-RPC 2.0 stdio with strict
/// process-group containment, bounded output capture, credential redaction,
/// and synthetic cancelled tool-result history repair (#930).
pub fn run_acp_session(
    config: &AcpRunnerConfig,
    prompt: &str,
    cancel: Option<AcpCancelHandle>,
) -> Result<AcpSessionResult, AcpRunnerError> {
    let (mut child, pid, secrets, expected_protocol) = validate_and_spawn_acp(config)?;
    let token = config.bearer_token.reveal().to_owned();

    // Guard guarantees process-group kill on every exit path.
    struct ProcessGroupGuard(u32);
    impl Drop for ProcessGroupGuard {
        fn drop(&mut self) {
            kill_process_group(self.0);
        }
    }
    let _pg_guard = ProcessGroupGuard(pid);

    let mut stdin = child.stdin.take().ok_or_else(|| AcpRunnerError {
        code: "containment_failed",
        message: "ACP subprocess stdin unavailable".into(),
    })?;
    let stdout = child.stdout.take().ok_or_else(|| AcpRunnerError {
        code: "containment_failed",
        message: "ACP subprocess stdout unavailable".into(),
    })?;
    let stderr = child.stderr.take().ok_or_else(|| AcpRunnerError {
        code: "containment_failed",
        message: "ACP subprocess stderr unavailable".into(),
    })?;

    let max_bytes = config.max_output_bytes;
    let stderr_exceeded = Arc::new(AtomicBool::new(false));
    let stderr_exceeded_bg = Arc::clone(&stderr_exceeded);
    let secrets_stderr = secrets.clone();
    let stderr_handle = thread::spawn(move || -> (String, usize) {
        let mut buf = Vec::new();
        let mut limited = stderr.take((max_bytes + 1) as u64);
        let _ = limited.read_to_end(&mut buf);
        if buf.len() > max_bytes {
            stderr_exceeded_bg.store(true, Ordering::SeqCst);
            kill_process_group(pid);
            return (
                "[stderr truncated: exceeded maxOutputBytes]".into(),
                buf.len(),
            );
        }
        let len = buf.len();
        let text = String::from_utf8_lossy(&buf);
        (redact_acp_text(&text, &secrets_stderr), len)
    });

    let stdout_bytes = Arc::new(Mutex::new(0usize));
    let stdout_bytes_bg = Arc::clone(&stdout_bytes);
    let (tx, rx) = mpsc::channel::<ReaderEvent>();
    let stdout_handle = thread::spawn(move || {
        let mut reader = BufReader::new(stdout);
        let mut line = String::new();
        loop {
            line.clear();
            match reader.read_line(&mut line) {
                Ok(0) => {
                    let _ = tx.send(ReaderEvent::Eof);
                    return;
                }
                Ok(n) => {
                    let total = {
                        let mut guard = stdout_bytes_bg
                            .lock()
                            .unwrap_or_else(std::sync::PoisonError::into_inner);
                        *guard += n;
                        *guard
                    };
                    if total > max_bytes {
                        kill_process_group(pid);
                        let _ = tx.send(ReaderEvent::OutputCapped(
                            "ACP subprocess stdout exceeded maxOutputBytes".into(),
                        ));
                        return;
                    }
                    let trimmed = line.trim();
                    if trimmed.is_empty() {
                        continue;
                    }
                    if let Ok(val) = serde_json::from_str::<Value>(trimmed) {
                        if tx.send(ReaderEvent::Rpc(val)).is_err() {
                            return;
                        }
                    }
                }
                Err(_) => {
                    let _ = tx.send(ReaderEvent::Eof);
                    return;
                }
            }
        }
    });

    let mut transcript: Vec<AcpTranscriptEntry> = Vec::new();
    let mut in_flight_tools: HashMap<String, String> = HashMap::new();
    let mut assistant_chunks: Vec<String> = Vec::new();
    let mut next_id: u64 = 0;
    let mut session_id = String::new();
    let mut outcome = AcpSessionOutcome::Done;
    let mut stop_reason: Option<String> = None;
    let mut final_text = String::new();
    let mut cancel_detail = String::new();
    let mut stdout_exceeded = false;

    let started = Instant::now();
    let mut last_activity = Instant::now();

    let push_entry = |transcript: &mut Vec<AcpTranscriptEntry>, mut entry: AcpTranscriptEntry| {
        entry.content = entry.content.map(|c| redact_acp_text(&c, &secrets));
        entry.input = entry.input.map(|v| redact_acp_value(&v, &secrets));
        if entry.at.is_empty() {
            entry.at = now_iso();
        }
        transcript.push(entry);
    };

    let write_msg = |stdin: &mut std::process::ChildStdin, msg: &Value| -> Result<(), String> {
        let raw = serde_json::to_string(msg).map_err(|e| e.to_string())?;
        stdin
            .write_all(raw.as_bytes())
            .and_then(|_| stdin.write_all(b"\n"))
            .and_then(|_| stdin.flush())
            .map_err(|e| e.to_string())
    };

    let mut send_and_wait = |stdin: &mut std::process::ChildStdin,
                             method: &str,
                             params: Value,
                             transcript: &mut Vec<AcpTranscriptEntry>,
                             in_flight_tools: &mut HashMap<String, String>,
                             assistant_chunks: &mut Vec<String>,
                             session_id: &str|
     -> Result<Value, (AcpSessionOutcome, String)> {
        next_id += 1;
        let id = next_id;
        let req = json!({
            "jsonrpc": "2.0",
            "id": id,
            "method": method,
            "params": params,
        });
        write_msg(stdin, &req).map_err(|e| (AcpSessionOutcome::Failed, e))?;

        loop {
            if stderr_exceeded.load(Ordering::SeqCst) {
                return Err((
                    AcpSessionOutcome::OutputCapped,
                    "ACP subprocess stderr exceeded maxOutputBytes".into(),
                ));
            }
            if cancel.as_ref().is_some_and(AcpCancelHandle::is_cancelled) {
                if !session_id.is_empty() {
                    let _ = write_msg(
                        stdin,
                        &json!({
                            "jsonrpc": "2.0",
                            "method": "session/cancel",
                            "params": { "sessionId": session_id, "reason": "ACP session cancelled by caller" }
                        }),
                    );
                }
                return Err((
                    AcpSessionOutcome::Cancelled,
                    "ACP session cancelled by caller".into(),
                ));
            }
            if let Some(wall) = config.wall_seconds {
                if started.elapsed() >= Duration::from_secs(wall) {
                    return Err((
                        AcpSessionOutcome::Timeout,
                        format!("ACP session exceeded wallSeconds ({wall}s)"),
                    ));
                }
            }
            if let Some(idle) = config.idle_shutdown_seconds {
                if last_activity.elapsed() >= Duration::from_secs(idle) {
                    return Err((
                        AcpSessionOutcome::Idle,
                        format!("ACP session idle for {idle}s"),
                    ));
                }
            }

            match rx.recv_timeout(Duration::from_millis(25)) {
                Ok(ReaderEvent::Rpc(msg)) => {
                    last_activity = Instant::now();
                    if msg.get("id").and_then(Value::as_u64) == Some(id) {
                        return Ok(msg);
                    }
                    if let Some(notif_method) = msg.get("method").and_then(Value::as_str) {
                        let params = msg.get("params").cloned().unwrap_or_else(|| json!({}));
                        handle_notification(
                            notif_method,
                            &params,
                            transcript,
                            in_flight_tools,
                            assistant_chunks,
                            &secrets,
                        );
                    }
                }
                Ok(ReaderEvent::OutputCapped(reason)) => {
                    stdout_exceeded = true;
                    return Err((AcpSessionOutcome::OutputCapped, reason));
                }
                Ok(ReaderEvent::Eof) | Err(mpsc::RecvTimeoutError::Disconnected) => {
                    return Err((
                        AcpSessionOutcome::Failed,
                        format!("ACP subprocess exited before responding to {method}"),
                    ));
                }
                Err(mpsc::RecvTimeoutError::Timeout) => {}
            }
        }
    };

    // 1. Handshake with explicit protocol version (fail closed).
    match send_and_wait(
        &mut stdin,
        "initialize",
        json!({
            "protocolVersion": expected_protocol,
            "clientInfo": { "name": "superschematic-acp", "version": "1" },
            "clientCapabilities": { "fs": false, "terminal": false }
        }),
        &mut transcript,
        &mut in_flight_tools,
        &mut assistant_chunks,
        &session_id,
    ) {
        Ok(res) => {
            if let Some(err) = res.get("error") {
                let msg = err
                    .get("message")
                    .and_then(Value::as_str)
                    .unwrap_or("unknown error");
                return Err(AcpRunnerError {
                    code: "rpc_error",
                    message: format!("ACP initialize failed: {}", redact_acp_text(msg, &secrets)),
                });
            }
            let negotiated = res
                .get("result")
                .and_then(|r| r.get("protocolVersion"))
                .and_then(Value::as_u64);
            if negotiated != Some(u64::from(expected_protocol)) {
                return Err(AcpRunnerError {
                    code: "protocol_mismatch",
                    message: format!(
                        "ACP protocolVersion mismatch: client requested {expected_protocol}, agent returned {negotiated:?}"
                    ),
                });
            }
        }
        Err((out, reason)) => {
            outcome = out;
            cancel_detail = reason.clone();
            push_entry(
                &mut transcript,
                AcpTranscriptEntry {
                    kind: if matches!(out, AcpSessionOutcome::Failed) {
                        "error".into()
                    } else {
                        "cancelled".into()
                    },
                    role: None,
                    content: Some(reason),
                    tool_call_id: None,
                    tool_name: None,
                    input: None,
                    cancelled: false,
                    synthetic: false,
                    at: now_iso(),
                },
            );
        }
    }

    // 2. Open ACP session pointing at POST /api/mcp.
    if outcome == AcpSessionOutcome::Done {
        let cwd = config.cwd.clone().unwrap_or_else(|| {
            std::env::current_dir()
                .map(|p| p.display().to_string())
                .unwrap_or_else(|_| ".".into())
        });
        match send_and_wait(
            &mut stdin,
            "session/new",
            json!({
                "cwd": cwd,
                "mcpServers": [{
                    "name": "superschematic",
                    "type": "http",
                    "url": config.mcp_endpoint_url,
                    "headers": [{ "name": "Authorization", "value": format!("Bearer {token}") }]
                }]
            }),
            &mut transcript,
            &mut in_flight_tools,
            &mut assistant_chunks,
            &session_id,
        ) {
            Ok(res) => {
                if let Some(err) = res.get("error") {
                    let msg = err
                        .get("message")
                        .and_then(Value::as_str)
                        .unwrap_or("unknown error");
                    return Err(AcpRunnerError {
                        code: "rpc_error",
                        message: format!(
                            "ACP session/new failed: {}",
                            redact_acp_text(msg, &secrets)
                        ),
                    });
                }
                let Some(sid) = res
                    .get("result")
                    .and_then(|r| r.get("sessionId"))
                    .and_then(Value::as_str)
                    .filter(|s| !s.is_empty())
                else {
                    return Err(AcpRunnerError {
                        code: "rpc_error",
                        message: "ACP session/new failed: missing sessionId".into(),
                    });
                };
                session_id = sid.to_owned();
            }
            Err((out, reason)) => {
                outcome = out;
                cancel_detail = reason.clone();
                push_entry(
                    &mut transcript,
                    AcpTranscriptEntry {
                        kind: "error".into(),
                        role: None,
                        content: Some(reason),
                        tool_call_id: None,
                        tool_name: None,
                        input: None,
                        cancelled: false,
                        synthetic: false,
                        at: now_iso(),
                    },
                );
            }
        }
    }

    // 3. Execute session/prompt.
    if outcome == AcpSessionOutcome::Done {
        push_entry(
            &mut transcript,
            AcpTranscriptEntry {
                kind: "prompt".into(),
                role: Some("user".into()),
                content: Some(prompt.to_owned()),
                tool_call_id: None,
                tool_name: None,
                input: None,
                cancelled: false,
                synthetic: false,
                at: now_iso(),
            },
        );
        match send_and_wait(
            &mut stdin,
            "session/prompt",
            json!({
                "sessionId": session_id,
                "prompt": [{ "type": "text", "text": prompt }]
            }),
            &mut transcript,
            &mut in_flight_tools,
            &mut assistant_chunks,
            &session_id,
        ) {
            Ok(res) => {
                if let Some(err) = res.get("error") {
                    outcome = AcpSessionOutcome::Failed;
                    let msg = err
                        .get("message")
                        .and_then(Value::as_str)
                        .unwrap_or("ACP session/prompt failed");
                    push_entry(
                        &mut transcript,
                        AcpTranscriptEntry {
                            kind: "error".into(),
                            role: None,
                            content: Some(msg.to_owned()),
                            tool_call_id: None,
                            tool_name: None,
                            input: None,
                            cancelled: false,
                            synthetic: false,
                            at: now_iso(),
                        },
                    );
                } else {
                    let sr = res
                        .get("result")
                        .and_then(|r| r.get("stopReason"))
                        .and_then(Value::as_str)
                        .unwrap_or("end_turn")
                        .to_owned();
                    stop_reason = Some(sr.clone());
                    if let Some(txt) = res
                        .get("result")
                        .and_then(|r| r.get("text"))
                        .and_then(Value::as_str)
                        .filter(|s| !s.is_empty())
                    {
                        final_text = redact_acp_text(txt, &secrets);
                        if assistant_chunks.is_empty() {
                            push_entry(
                                &mut transcript,
                                AcpTranscriptEntry {
                                    kind: "assistant".into(),
                                    role: Some("assistant".into()),
                                    content: Some(txt.to_owned()),
                                    tool_call_id: None,
                                    tool_name: None,
                                    input: None,
                                    cancelled: false,
                                    synthetic: false,
                                    at: now_iso(),
                                },
                            );
                        }
                    }
                    if sr == "cancelled" {
                        outcome = AcpSessionOutcome::Cancelled;
                    }
                }
            }
            Err((out, reason)) => {
                outcome = out;
                cancel_detail = reason.clone();
                push_entry(
                    &mut transcript,
                    AcpTranscriptEntry {
                        kind: if matches!(
                            out,
                            AcpSessionOutcome::Cancelled
                                | AcpSessionOutcome::Idle
                                | AcpSessionOutcome::Timeout
                        ) {
                            "cancelled".into()
                        } else {
                            "error".into()
                        },
                        role: None,
                        content: Some(reason),
                        tool_call_id: None,
                        tool_name: None,
                        input: None,
                        cancelled: false,
                        synthetic: false,
                        at: now_iso(),
                    },
                );
            }
        }
    }

    drop(stdin);
    if outcome == AcpSessionOutcome::Cancelled {
        let deadline = Instant::now() + config.cancel_grace.min(Duration::from_millis(250));
        while Instant::now() < deadline {
            if matches!(child.try_wait(), Ok(Some(_))) {
                break;
            }
            thread::sleep(Duration::from_millis(15));
        }
    }
    kill_process_group(pid);
    let exit_code = child.wait().ok().and_then(|s| s.code());
    let _ = stdout_handle.join();
    let (stderr_text, stderr_bytes) = stderr_handle.join().unwrap_or_default();

    // Emit synthetic cancelled toolResult frames for any in-flight tool calls (#930).
    if !in_flight_tools.is_empty() {
        let reason = if cancel_detail.is_empty() {
            format!("session ended ({outcome:?})")
        } else {
            cancel_detail
        };
        let mut remaining: Vec<(String, String)> = in_flight_tools.into_iter().collect();
        remaining.sort_by(|a, b| a.0.cmp(&b.0));
        for (tool_call_id, tool_name) in remaining {
            push_entry(
                &mut transcript,
                AcpTranscriptEntry {
                    kind: "toolResult".into(),
                    role: Some("tool".into()),
                    content: Some(format!("Tool call cancelled: {reason}")),
                    tool_call_id: Some(tool_call_id),
                    tool_name: Some(tool_name),
                    input: None,
                    cancelled: true,
                    synthetic: true,
                    at: now_iso(),
                },
            );
        }
    }

    let truncated = stdout_exceeded || stderr_exceeded.load(Ordering::SeqCst);
    if truncated {
        outcome = AcpSessionOutcome::OutputCapped;
    }
    if final_text.is_empty() {
        final_text = assistant_chunks.join("");
    }
    let total_stdout = *stdout_bytes
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner);

    Ok(AcpSessionResult {
        session_id,
        outcome,
        stop_reason,
        final_text,
        transcript,
        stderr: stderr_text,
        stdout_bytes: total_stdout,
        stderr_bytes,
        truncated,
        exit_code,
    })
}

fn handle_notification(
    method: &str,
    params: &Value,
    transcript: &mut Vec<AcpTranscriptEntry>,
    in_flight_tools: &mut HashMap<String, String>,
    assistant_chunks: &mut Vec<String>,
    secrets: &[String],
) {
    let at = now_iso();
    let push = |transcript: &mut Vec<AcpTranscriptEntry>, mut entry: AcpTranscriptEntry| {
        entry.content = entry.content.map(|c| redact_acp_text(&c, secrets));
        entry.input = entry.input.map(|v| redact_acp_value(&v, secrets));
        transcript.push(entry);
    };
    let str_of = |obj: &Value, keys: &[&str]| -> Option<String> {
        for k in keys {
            if let Some(s) = obj.get(*k).and_then(Value::as_str) {
                if !s.is_empty() {
                    return Some(s.to_owned());
                }
            }
        }
        None
    };

    if method == "session/update" {
        let upd = params.get("update").unwrap_or(params);
        let kind = str_of(upd, &["kind", "type"]).unwrap_or_default();
        match kind.as_str() {
            "tool_call" | "toolCall" => {
                let call_id = str_of(upd, &["toolCallId", "id"])
                    .unwrap_or_else(|| format!("call-{}", transcript.len() + 1));
                let name = str_of(upd, &["toolName", "name"]).unwrap_or_else(|| "tool".into());
                in_flight_tools.insert(call_id.clone(), name.clone());
                let input = upd
                    .get("input")
                    .or_else(|| upd.get("arguments"))
                    .cloned()
                    .unwrap_or_else(|| json!({}));
                push(
                    transcript,
                    AcpTranscriptEntry {
                        kind: "toolCall".into(),
                        role: Some("assistant".into()),
                        content: None,
                        tool_call_id: Some(call_id),
                        tool_name: Some(name),
                        input: Some(input),
                        cancelled: false,
                        synthetic: false,
                        at,
                    },
                );
            }
            "tool_result" | "toolResult" => {
                let call_id = str_of(upd, &["toolCallId", "id"]).unwrap_or_default();
                let fallback = in_flight_tools.remove(&call_id);
                let name = str_of(upd, &["toolName", "name"])
                    .or(fallback)
                    .unwrap_or_else(|| "tool".into());
                let content = upd
                    .get("content")
                    .or_else(|| upd.get("result"))
                    .map(|v| match v {
                        Value::String(s) => s.clone(),
                        other => other.to_string(),
                    })
                    .unwrap_or_default();
                push(
                    transcript,
                    AcpTranscriptEntry {
                        kind: "toolResult".into(),
                        role: Some("tool".into()),
                        content: Some(content),
                        tool_call_id: (!call_id.is_empty()).then_some(call_id),
                        tool_name: Some(name),
                        input: None,
                        cancelled: false,
                        synthetic: false,
                        at,
                    },
                );
            }
            "agent_message_chunk" | "assistant" => {
                if let Some(text) = str_of(upd, &["text", "content"]) {
                    assistant_chunks.push(redact_acp_text(&text, secrets));
                    push(
                        transcript,
                        AcpTranscriptEntry {
                            kind: "assistant".into(),
                            role: Some("assistant".into()),
                            content: Some(text),
                            tool_call_id: None,
                            tool_name: None,
                            input: None,
                            cancelled: false,
                            synthetic: false,
                            at,
                        },
                    );
                }
            }
            _ => {
                let text = str_of(upd, &["message", "text"]).unwrap_or_else(|| upd.to_string());
                push(
                    transcript,
                    AcpTranscriptEntry {
                        kind: "progress".into(),
                        role: None,
                        content: Some(text),
                        tool_call_id: None,
                        tool_name: None,
                        input: None,
                        cancelled: false,
                        synthetic: false,
                        at,
                    },
                );
            }
        }
    } else if method == "tool/call" {
        let call_id = str_of(params, &["toolCallId", "id"])
            .unwrap_or_else(|| format!("call-{}", transcript.len() + 1));
        let name = str_of(params, &["name", "toolName"]).unwrap_or_else(|| "tool".into());
        in_flight_tools.insert(call_id.clone(), name.clone());
        let input = params
            .get("arguments")
            .or_else(|| params.get("input"))
            .cloned()
            .unwrap_or_else(|| json!({}));
        push(
            transcript,
            AcpTranscriptEntry {
                kind: "toolCall".into(),
                role: Some("assistant".into()),
                content: None,
                tool_call_id: Some(call_id),
                tool_name: Some(name),
                input: Some(input),
                cancelled: false,
                synthetic: false,
                at,
            },
        );
    } else if method == "tool/result" {
        let call_id = str_of(params, &["toolCallId", "id"]).unwrap_or_default();
        let fallback = in_flight_tools.remove(&call_id);
        let name = str_of(params, &["name", "toolName"])
            .or(fallback)
            .unwrap_or_else(|| "tool".into());
        let content = params
            .get("content")
            .or_else(|| params.get("result"))
            .map(|v| match v {
                Value::String(s) => s.clone(),
                other => other.to_string(),
            })
            .unwrap_or_default();
        push(
            transcript,
            AcpTranscriptEntry {
                kind: "toolResult".into(),
                role: Some("tool".into()),
                content: Some(content),
                tool_call_id: (!call_id.is_empty()).then_some(call_id),
                tool_name: Some(name),
                input: None,
                cancelled: false,
                synthetic: false,
                at,
            },
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sh_available() -> bool {
        Command::new("sh").arg("-c").arg("true").status().is_ok()
    }

    #[test]
    fn acp_handshake_tool_notifications_redaction_and_protocol_mismatch() {
        if !sh_available() {
            return;
        }
        let secret = "grant_rust_acp_secret_987654";
        let script = r#"
while IFS= read -r line; do
  case "$line" in
    *'"initialize"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      if [ "$FAKE_MODE" = "bad-proto" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":99}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      fi
      ;;
    *'"session/new"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"rust-acp-1"}}\n' "$id"
      ;;
    *'"session/prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
      printf 'leaked=%s\n' "$TEST_SECRET" >&2
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"kind":"tool_call","toolCallId":"tc-r1","toolName":"lookup","input":{"tok":"%s"}}}}\n' "$TEST_SECRET"
      if [ "$FAKE_MODE" = "hang" ]; then
        sleep 30 &
        echo $! > "$PID_FILE"
        sleep 30
      fi
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"kind":"tool_result","toolCallId":"tc-r1","toolName":"lookup","content":"ok %s"}}}\n' "$TEST_SECRET"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","text":"rust-ok"}}\n' "$id"
      exit 0
      ;;
  esac
done
"#;
        // 1. Happy path + redaction.
        let mut env = BTreeMap::new();
        env.insert("TEST_SECRET".into(), secret.into());
        let cfg = AcpRunnerConfig {
            command: vec!["sh".into(), "-c".into(), script.into()],
            mcp_endpoint_url: "http://127.0.0.1:9/api/mcp".into(),
            bearer_token: SecretValue::new(secret),
            max_output_bytes: 64 * 1024,
            env: env.clone(),
            ..AcpRunnerConfig::default()
        };
        let res = run_acp_session(&cfg, "check", None).unwrap();
        assert_eq!(res.outcome, AcpSessionOutcome::Done);
        assert_eq!(res.final_text, "rust-ok");
        let serialized = serde_json::to_string(&res).unwrap();
        assert!(!serialized.contains(secret), "secret leaked: {serialized}");
        assert!(res.stderr.contains("[redacted]"));

        // 2. Protocol mismatch fails closed.
        let mut bad_env = env.clone();
        bad_env.insert("FAKE_MODE".into(), "bad-proto".into());
        let bad_cfg = AcpRunnerConfig {
            env: bad_env,
            ..cfg.clone()
        };
        let err = run_acp_session(&bad_cfg, "check", None).unwrap_err();
        assert_eq!(err.code, "protocol_mismatch");

        // 3. Cancel mid-tool-call emits synthetic toolResult and kills grandchild process group.
        let pid_path =
            std::env::temp_dir().join(format!("rust-acp-pid-{}.txt", std::process::id()));
        let _ = std::fs::remove_file(&pid_path);
        let mut hang_env = env;
        hang_env.insert("FAKE_MODE".into(), "hang".into());
        hang_env.insert("PID_FILE".into(), pid_path.display().to_string());
        let hang_cfg = AcpRunnerConfig {
            env: hang_env,
            cancel_grace: Duration::from_millis(100),
            ..cfg
        };
        let handle = AcpCancelHandle::new();
        let handle_bg = handle.clone();
        let pid_path_bg = pid_path.clone();
        thread::spawn(move || {
            for _ in 0..40 {
                if pid_path_bg.exists() {
                    thread::sleep(Duration::from_millis(50));
                    break;
                }
                thread::sleep(Duration::from_millis(25));
            }
            handle_bg.cancel();
        });
        let cancel_res = run_acp_session(&hang_cfg, "hang", Some(handle)).unwrap();
        assert_eq!(cancel_res.outcome, AcpSessionOutcome::Cancelled);
        assert!(
            cancel_res.transcript.iter().any(|e| {
                e.kind == "toolResult"
                    && e.tool_call_id.as_deref() == Some("tc-r1")
                    && e.cancelled
                    && e.synthetic
            }),
            "missing synthetic cancelled toolResult: {:?}",
            cancel_res.transcript
        );
        #[cfg(unix)]
        if let Ok(raw) = std::fs::read_to_string(&pid_path) {
            if let Ok(gpid) = raw.trim().parse::<i32>() {
                // The kill takes effect asynchronously, and a zombie awaiting
                // its reaper (state Z in /proc, where there is one) runs
                // nothing, so poll until the grandchild is gone. Read /proc
                // before signalling: a zombie reaped between the two checks
                // then reads as gone, not as a live process whose stat
                // vanished. Assert on the poll's own answer rather than a
                // fresh check, which could race the reaper the same way.
                let running = |pid: i32| {
                    let zombie = std::fs::read_to_string(format!("/proc/{pid}/stat"))
                        .ok()
                        .and_then(|stat| {
                            let at = stat.rfind(')')?;
                            stat[at..].chars().nth(2)
                        })
                        == Some('Z');
                    // SAFETY: signal 0 checks process liveness without delivering a signal.
                    !zombie && unsafe { libc::kill(pid, 0) } == 0
                };
                let deadline = Instant::now() + Duration::from_secs(3);
                let gone = loop {
                    if !running(gpid) {
                        break true;
                    }
                    if Instant::now() >= deadline {
                        break false;
                    }
                    thread::sleep(Duration::from_millis(25));
                };
                assert!(gone, "grandchild pid {gpid} survived process-group kill");
            }
        }
        let _ = std::fs::remove_file(&pid_path);
    }
}
