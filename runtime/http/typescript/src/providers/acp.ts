import { spawn, spawnSync, type ChildProcessByStdio } from 'node:child_process';
import { Readable, type Writable } from 'node:stream';
import { redactTokens } from '../agents.js';
import { readCapped } from '../read-capped.js';
import type { Revealable } from '../secret.js';

/*
ACP (Agent Client Protocol) JSON-RPC 2.0 stdio bridge runner (#930).

Drives any ACP-compliant agent subprocess (`claude-code-acp`, `goose acp`,
custom Rust/TS agents) inside a sandbox, pointing its MCP server configuration
at the generated API's `POST /api/mcp` endpoint with the run's scoped grant
token while keeping every superschematic security boundary intact:
- Explicit protocol version negotiation on `initialize` (fail-closed).
- Scoped bearer token delivered via Revealable<string> and redacted from all
  transcript entries, notifications, errors, and stderr captures.
- Strict process-group containment (`detached: true` + `process.kill(-pid, 'SIGKILL')`
  on Unix; `taskkill /T /F` on Windows), treating containment setup failure as
  a hard error and reaping the entire process tree on every exit path.
- Strictly bounded stdout and stderr capture (`maxOutputBytes`, reusing
  `readCapped` from `../read-capped.js`).
- Clean cancellation forwarding (`session/cancel`) that emits synthetic
  cancelled `toolResult` frames for any in-flight tool calls so resumable
  session histories stay structurally valid.
*/

/** Supported ACP wire protocol version negotiated during `initialize` (#930). */
export const ACP_PROTOCOL_VERSION = 1;

/** Default maximum bytes captured across stdout/stderr when unspecified. */
export const DEFAULT_ACP_MAX_OUTPUT_BYTES = 1024 * 1024; // 1 MiB

/** ACP bridge adapter configuration (#930). */
export interface AcpRunnerConfig {
  /** Subprocess command and arguments, e.g. ["claude-code-acp"] or ["goose", "acp"]. */
  readonly command: readonly string[];
  /** Generated API MCP endpoint URL (POST /api/mcp). */
  readonly mcpEndpointUrl: string;
  /** Run's scoped grant bearer token; never logged or written to transcripts. */
  readonly bearerToken: Revealable<string>;
  /** Strict byte cap on captured stdout/stderr; exceeding terminates the subprocess. */
  readonly maxOutputBytes: number;
  /** Optional inactivity timeout in seconds before triggering graceful cancellation. */
  readonly idleShutdownSeconds?: number;
  /** Optional hard wall-clock timeout in seconds for the session. */
  readonly wallSeconds?: number;
  /** Working directory for the ACP subprocess; defaults to process.cwd(). */
  readonly cwd?: string;
  /** Non-secret environment variables passed to the ACP subprocess. */
  readonly env?: Readonly<Record<string, string>>;
  /** Expected ACP protocol version; defaults to ACP_PROTOCOL_VERSION (1). */
  readonly protocolVersion?: number;
  /** Additional secret strings to redact from transcript entries and stderr. */
  readonly redactSecrets?: readonly string[];
  /** Additional redaction regexes applied to transcript entries and stderr. */
  readonly redactPatterns?: readonly RegExp[];
  /** Grace period (ms) after sending `session/cancel` before SIGKILLing the process group. */
  readonly cancelGraceMs?: number;
  /** Streaming callback invoked for every redacted transcript entry. */
  readonly onTranscriptEntry?: (entry: AcpTranscriptEntry) => void | Promise<void>;
  /** Optional hook invoked on raw JSON-RPC notifications (after redaction). */
  readonly onNotification?: (method: string, params: Readonly<Record<string, unknown>>) => void;
}

/** Redacted transcript entry emitted from an ACP session into AgentRun transcripts (#930). */
export interface AcpTranscriptEntry {
  readonly kind: 'prompt' | 'assistant' | 'progress' | 'toolCall' | 'toolResult' | 'error' | 'cancelled';
  readonly role?: 'user' | 'assistant' | 'tool';
  readonly content?: string;
  readonly toolCallId?: string;
  readonly toolName?: string;
  readonly input?: unknown;
  readonly cancelled?: boolean;
  readonly synthetic?: boolean;
  readonly at: string;
}

export type AcpSessionOutcome = 'done' | 'cancelled' | 'idle' | 'timeout' | 'failed' | 'output_capped';

/** Result of running a single ACP prompt turn or session (#930). */
export interface AcpSessionResult {
  readonly sessionId: string;
  readonly outcome: AcpSessionOutcome;
  readonly stopReason?: string;
  readonly finalText: string;
  readonly transcript: readonly AcpTranscriptEntry[];
  readonly stderr: string;
  readonly stdoutBytes: number;
  readonly stderrBytes: number;
  readonly truncated: boolean;
  readonly exitCode: number | null;
}

/** Error raised by the ACP bridge runner when containment, protocol negotiation, or transport fails. */
export class AcpRunnerError extends Error {
  readonly code: 'containment_failed' | 'protocol_mismatch' | 'invalid_config' | 'rpc_error' | 'output_capped';
  constructor(
    code: 'containment_failed' | 'protocol_mismatch' | 'invalid_config' | 'rpc_error' | 'output_capped',
    message: string
  ) {
    super(message);
    this.name = 'AcpRunnerError';
    this.code = code;
  }
}

interface JsonRpcResponse {
  readonly jsonrpc?: string;
  readonly id?: number | string | null;
  readonly method?: string;
  readonly params?: Record<string, unknown>;
  readonly result?: Record<string, unknown>;
  readonly error?: { readonly code?: number; readonly message?: string; readonly data?: unknown };
}

/** Redacts secret values recursively across strings and JSON-compatible values. */
function redactValue(value: unknown, secrets: readonly string[], patterns: readonly RegExp[]): unknown {
  if (typeof value === 'string') return redactTokens(value, secrets, patterns);
  if (Array.isArray(value)) return value.map(item => redactValue(item, secrets, patterns));
  if (value && typeof value === 'object') {
    const out: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(value as Record<string, unknown>)) {
      out[k] = redactValue(v, secrets, patterns);
    }
    return out;
  }
  return value;
}

/**
 * Kills the entire process group of `pid`. On Unix, `spawn(..., { detached: true })`
 * places the child into a new process group with PGID == pid, so `process.kill(-pid, signal)`
 * kills the child and every descendant/grandchild process.
 */
export function killProcessGroup(pid: number, signal: NodeJS.Signals = 'SIGKILL'): void {
  if (!Number.isInteger(pid) || pid <= 0) return;
  if (process.platform === 'win32') {
    spawnSync('taskkill', ['/PID', String(pid), '/T', '/F'], { stdio: 'ignore' });
    return;
  }
  try {
    process.kill(-pid, signal);
  } catch (err) {
    const code = (err as NodeJS.ErrnoException).code;
    if (code !== 'ESRCH') {
      try {
        process.kill(pid, signal);
      } catch {
        // Process already exited.
      }
    }
  }
}

/**
 * Runs an ACP-compliant agent subprocess for one or more prompts with full
 * process-group containment, bounded stdout/stderr capture, credential
 * redaction, and synthetic cancelled tool-result history repair (#930).
 */
export async function runAcpSession(
  config: AcpRunnerConfig,
  prompt: string,
  options?: { readonly signal?: AbortSignal }
): Promise<AcpSessionResult> {
  const [program, ...args] = config.command;
  if (!program) {
    throw new AcpRunnerError('invalid_config', 'AcpRunnerConfig.command must specify a program to run');
  }
  if (!config.mcpEndpointUrl || !config.mcpEndpointUrl.trim()) {
    throw new AcpRunnerError('invalid_config', 'AcpRunnerConfig.mcpEndpointUrl is required');
  }
  const maxOutputBytes = config.maxOutputBytes;
  if (!Number.isFinite(maxOutputBytes) || maxOutputBytes <= 0) {
    throw new AcpRunnerError('invalid_config', 'AcpRunnerConfig.maxOutputBytes must be a positive number');
  }
  const expectedProtocol = config.protocolVersion ?? ACP_PROTOCOL_VERSION;
  const token = config.bearerToken.reveal();
  const secrets = [token, ...(config.redactSecrets ?? [])].filter(Boolean);
  const patterns = config.redactPatterns ?? [];
  const cancelGraceMs = config.cancelGraceMs ?? 2000;

  let child: ChildProcessByStdio<Writable, Readable, Readable>;
  try {
    // detached: true on Unix puts the child in its own process group (PGID == child.pid).
    child = spawn(program, args, {
      cwd: config.cwd,
      env: { PATH: process.env.PATH ?? '', ...(config.env ?? {}) },
      stdio: ['pipe', 'pipe', 'pipe'],
      detached: process.platform !== 'win32',
    });
  } catch (err) {
    throw new AcpRunnerError(
      'containment_failed',
      `failed to spawn ACP subprocess with process-group containment: ${err instanceof Error ? err.message : String(err)}`
    );
  }

  if (!child.pid || child.pid <= 0) {
    throw new AcpRunnerError('containment_failed', 'ACP subprocess did not establish a valid PID/process group');
  }
  const pgid = child.pid;

  let exitCode: number | null = null;
  let exited = false;
  const exitPromise = new Promise<void>(resolve => {
    child.once('exit', code => {
      exited = true;
      exitCode = code;
      resolve();
    });
    child.once('error', () => {
      exited = true;
      resolve();
    });
  });

  // Capture stderr through readCapped so unbounded stderr can never exhaust memory.
  let stderrExceeded = false;
  let stderrBytes = 0;
  let stderrText = '';
  const stderrWebStream = Readable.toWeb(child.stderr) as unknown as ReadableStream<Uint8Array>;
  const stderrPromise = readCapped(stderrWebStream, maxOutputBytes)
    .then(bytes => {
      if (bytes === undefined) {
        stderrExceeded = true;
        stderrBytes = maxOutputBytes + 1;
        stderrText = '[stderr truncated: exceeded maxOutputBytes]';
        triggerStop('output_capped', 'ACP subprocess stderr exceeded maxOutputBytes');
      } else {
        stderrBytes = bytes.byteLength;
        stderrText = redactTokens(new TextDecoder().decode(bytes), secrets, patterns);
      }
    })
    .catch(() => {
      // Stream aborted on forced kill.
    });

  const transcript: AcpTranscriptEntry[] = [];
  const inFlightToolCalls = new Map<string, string>();
  const assistantChunks: string[] = [];
  const pendingRpc = new Map<number, { resolve: (res: JsonRpcResponse) => void; reject: (err: Error) => void }>();

  let nextId = 0;
  let sessionId = '';
  let stdoutBytes = 0;
  let stdoutExceeded = false;
  let stopReason: string | undefined;
  let cancelOutcome: AcpSessionOutcome | undefined;
  let cancelDetail = '';
  let cancelSent = false;
  let idleTimer: ReturnType<typeof setTimeout> | undefined;
  let wallTimer: ReturnType<typeof setTimeout> | undefined;

  const pushEntry = async (entry: AcpTranscriptEntry): Promise<void> => {
    const redacted: AcpTranscriptEntry = {
      ...entry,
      ...(entry.content !== undefined ? { content: redactTokens(entry.content, secrets, patterns) } : {}),
      ...(entry.input !== undefined ? { input: redactValue(entry.input, secrets, patterns) } : {}),
    };
    transcript.push(redacted);
    if (config.onTranscriptEntry) {
      await config.onTranscriptEntry(redacted);
    }
  };

  const resetIdleTimer = (): void => {
    if (idleTimer !== undefined) clearTimeout(idleTimer);
    if (config.idleShutdownSeconds && config.idleShutdownSeconds > 0 && !cancelOutcome) {
      idleTimer = setTimeout(() => {
        triggerStop('idle', `ACP session idle for ${config.idleShutdownSeconds}s`);
      }, Math.max(10, Math.floor(config.idleShutdownSeconds * 1000)));
    }
  };

  const writeMessage = (payload: Record<string, unknown>): void => {
    if (exited || child.stdin.destroyed || !child.stdin.writable) return;
    child.stdin.write(`${JSON.stringify(payload)}\n`);
  };

  const sendRequest = (method: string, params: Record<string, unknown>): Promise<JsonRpcResponse> => {
    const id = ++nextId;
    return new Promise<JsonRpcResponse>((resolve, reject) => {
      if (exited) {
        reject(new Error(`ACP subprocess exited before ${method}`));
        return;
      }
      pendingRpc.set(id, { resolve, reject });
      writeMessage({ jsonrpc: '2.0', id, method, params });
    });
  };

  const triggerStop = (outcome: AcpSessionOutcome, reason: string): void => {
    if (cancelOutcome) return;
    cancelOutcome = outcome;
    cancelDetail = reason;
    if (sessionId && !cancelSent && !exited && outcome !== 'output_capped') {
      cancelSent = true;
      try {
        writeMessage({
          jsonrpc: '2.0',
          method: 'session/cancel',
          params: { sessionId, reason },
        });
      } catch {
        // Ignore broken pipe when child already exiting.
      }
    }
    const rejectErr = new Error(reason);
    for (const [, waiter] of pendingRpc) {
      waiter.reject(rejectErr);
    }
    pendingRpc.clear();
    if (outcome === 'output_capped') {
      killProcessGroup(pgid, 'SIGKILL');
    } else {
      const grace = setTimeout(() => {
        if (!exited) killProcessGroup(pgid, 'SIGKILL');
      }, cancelGraceMs);
      grace.unref?.();
    }
  };

  const onAbort = (): void => {
    triggerStop('cancelled', 'ACP session cancelled by caller');
  };
  if (options?.signal) {
    if (options.signal.aborted) {
      onAbort();
    } else {
      options.signal.addEventListener('abort', onAbort, { once: true });
    }
  }
  if (config.wallSeconds && config.wallSeconds > 0) {
    wallTimer = setTimeout(() => {
      triggerStop('timeout', `ACP session exceeded wallSeconds (${config.wallSeconds}s)`);
    }, Math.max(10, Math.floor(config.wallSeconds * 1000)));
  }

  // Stream stdout newline-delimited JSON-RPC frames with strict byte cap.
  let lineBuffer = '';
  const handleLine = async (line: string): Promise<void> => {
    const trimmed = line.trim();
    if (!trimmed) return;
    let msg: JsonRpcResponse;
    try {
      msg = JSON.parse(trimmed) as JsonRpcResponse;
    } catch {
      return;
    }
    resetIdleTimer();
    if (msg.id !== undefined && msg.id !== null && typeof msg.id === 'number' && pendingRpc.has(msg.id)) {
      const waiter = pendingRpc.get(msg.id)!;
      pendingRpc.delete(msg.id);
      waiter.resolve(msg);
      return;
    }
    if (!msg.method) return;
    const params = (msg.params && typeof msg.params === 'object' ? msg.params : {}) as Record<string, unknown>;
    const redactedParams = redactValue(params, secrets, patterns) as Record<string, unknown>;
    config.onNotification?.(msg.method, redactedParams);

    const nowIso = new Date().toISOString();
    if (msg.method === 'session/update') {
      const update = (params.update && typeof params.update === 'object' ? params.update : params) as Record<string, unknown>;
      const kind = String(update.kind ?? update.type ?? '');
      if (kind === 'tool_call' || kind === 'toolCall') {
        const callId = String(update.toolCallId ?? update.id ?? `call-${transcript.length + 1}`);
        const name = String(update.toolName ?? update.name ?? 'tool');
        inFlightToolCalls.set(callId, name);
        await pushEntry({
          kind: 'toolCall',
          role: 'assistant',
          toolCallId: callId,
          toolName: name,
          input: update.input ?? update.arguments ?? {},
          at: nowIso,
        });
      } else if (kind === 'tool_result' || kind === 'toolResult') {
        const callId = String(update.toolCallId ?? update.id ?? '');
        const name = String(update.toolName ?? update.name ?? inFlightToolCalls.get(callId) ?? 'tool');
        if (callId) inFlightToolCalls.delete(callId);
        const text = typeof update.content === 'string' ? update.content : JSON.stringify(update.content ?? update.result ?? '');
        await pushEntry({
          kind: 'toolResult',
          role: 'tool',
          toolCallId: callId || undefined,
          toolName: name,
          content: text,
          at: nowIso,
        });
      } else if (kind === 'agent_message_chunk' || kind === 'assistant') {
        const text = typeof update.text === 'string' ? update.text : typeof update.content === 'string' ? update.content : '';
        if (text) {
          assistantChunks.push(redactTokens(text, secrets, patterns));
          await pushEntry({ kind: 'assistant', role: 'assistant', content: text, at: nowIso });
        }
      } else {
        const text = typeof update.message === 'string' ? update.message : typeof update.text === 'string' ? update.text : JSON.stringify(update);
        await pushEntry({ kind: 'progress', content: text, at: nowIso });
      }
    } else if (msg.method === 'tool/call') {
      const callId = String(params.toolCallId ?? params.id ?? `call-${transcript.length + 1}`);
      const name = String(params.name ?? params.toolName ?? 'tool');
      inFlightToolCalls.set(callId, name);
      await pushEntry({
        kind: 'toolCall',
        role: 'assistant',
        toolCallId: callId,
        toolName: name,
        input: params.arguments ?? params.input ?? {},
        at: nowIso,
      });
    } else if (msg.method === 'tool/result') {
      const callId = String(params.toolCallId ?? params.id ?? '');
      const name = String(params.name ?? params.toolName ?? inFlightToolCalls.get(callId) ?? 'tool');
      if (callId) inFlightToolCalls.delete(callId);
      const text = typeof params.content === 'string' ? params.content : JSON.stringify(params.content ?? params.result ?? '');
      await pushEntry({
        kind: 'toolResult',
        role: 'tool',
        toolCallId: callId || undefined,
        toolName: name,
        content: text,
        at: nowIso,
      });
    }
  };

  let lineQueue = Promise.resolve();
  child.stdout.on('data', (chunk: Buffer) => {
    stdoutBytes += chunk.byteLength;
    if (stdoutBytes > maxOutputBytes) {
      stdoutExceeded = true;
      triggerStop('output_capped', 'ACP subprocess stdout exceeded maxOutputBytes');
      return;
    }
    lineBuffer += chunk.toString('utf8');
    let idx: number;
    while ((idx = lineBuffer.indexOf('\n')) >= 0) {
      const line = lineBuffer.slice(0, idx);
      lineBuffer = lineBuffer.slice(idx + 1);
      lineQueue = lineQueue.then(() => handleLine(line)).catch(() => undefined);
    }
  });
  child.once('exit', () => {
    for (const [, waiter] of pendingRpc) {
      waiter.reject(new Error(`ACP subprocess exited unexpectedly (code ${String(exitCode)})`));
    }
    pendingRpc.clear();
  });

  let outcome: AcpSessionOutcome = 'done';
  let finalText = '';
  try {
    resetIdleTimer();
    if (cancelOutcome) {
      outcome = cancelOutcome;
    } else {
      // 1. Handshake with explicit protocol version (fail closed).
      const initRes = await sendRequest('initialize', {
        protocolVersion: expectedProtocol,
        clientInfo: { name: 'superschematic-acp', version: '1' },
        clientCapabilities: { fs: false, terminal: false },
      });
      if (initRes.error) {
        throw new AcpRunnerError(
          'rpc_error',
          `ACP initialize failed: ${redactTokens(initRes.error.message ?? 'unknown error', secrets, patterns)}`
        );
      }
      const negotiated = initRes.result?.protocolVersion;
      if (negotiated !== expectedProtocol) {
        throw new AcpRunnerError(
          'protocol_mismatch',
          `ACP protocolVersion mismatch: client requested ${expectedProtocol}, agent returned ${String(negotiated)}`
        );
      }

      // 2. Open ACP session pointing at the API's generated POST /api/mcp endpoint.
      const sessionRes = await sendRequest('session/new', {
        cwd: config.cwd ?? process.cwd(),
        mcpServers: [
          {
            name: 'superschematic',
            type: 'http',
            url: config.mcpEndpointUrl,
            headers: [{ name: 'Authorization', value: `Bearer ${token}` }],
          },
        ],
      });
      if (sessionRes.error || typeof sessionRes.result?.sessionId !== 'string' || !sessionRes.result.sessionId) {
        throw new AcpRunnerError(
          'rpc_error',
          `ACP session/new failed: ${redactTokens(sessionRes.error?.message ?? 'missing sessionId', secrets, patterns)}`
        );
      }
      sessionId = sessionRes.result.sessionId;

      // 3. Record redacted prompt and execute `session/prompt`.
      await pushEntry({ kind: 'prompt', role: 'user', content: prompt, at: new Date().toISOString() });
      const promptRes = await sendRequest('session/prompt', {
        sessionId,
        prompt: [{ type: 'text', text: prompt }],
      });
      await lineQueue;
      if (promptRes.error) {
        outcome = cancelOutcome ?? 'failed';
        await pushEntry({
          kind: 'error',
          content: promptRes.error.message ?? 'ACP session/prompt returned an error',
          at: new Date().toISOString(),
        });
      } else {
        stopReason = typeof promptRes.result?.stopReason === 'string' ? promptRes.result.stopReason : 'end_turn';
        const returnedText = typeof promptRes.result?.text === 'string' ? promptRes.result.text : '';
        if (returnedText) {
          finalText = redactTokens(returnedText, secrets, patterns);
          if (assistantChunks.length === 0) {
            await pushEntry({ kind: 'assistant', role: 'assistant', content: returnedText, at: new Date().toISOString() });
          }
        } else {
          finalText = assistantChunks.join('');
        }
        outcome = cancelOutcome ?? (stopReason === 'cancelled' ? 'cancelled' : 'done');
      }
    }
  } catch (err) {
    if (err instanceof AcpRunnerError) {
      throw err;
    }
    outcome = cancelOutcome ?? 'failed';
    await pushEntry({
      kind: outcome === 'cancelled' || outcome === 'idle' || outcome === 'timeout' ? 'cancelled' : 'error',
      content: err instanceof Error ? err.message : String(err),
      at: new Date().toISOString(),
    });
  } finally {
    if (idleTimer !== undefined) clearTimeout(idleTimer);
    if (wallTimer !== undefined) clearTimeout(wallTimer);
    options?.signal?.removeEventListener('abort', onAbort);

    // Wait briefly for graceful exit if cancel was sent, then always SIGKILL the process group.
    if (!exited && cancelSent && outcome !== 'output_capped') {
      await Promise.race([
        exitPromise,
        new Promise<void>(resolve => setTimeout(resolve, Math.min(cancelGraceMs, 500))),
      ]);
    }
    killProcessGroup(pgid, 'SIGKILL');
    await Promise.race([
      exitPromise,
      new Promise<void>(resolve => setTimeout(resolve, 1000)),
    ]);
    await lineQueue;
    await stderrPromise;
  }

  // Repair resumable session history: emit synthetic cancelled toolResult frames
  // for any tool call that was in-flight when cancellation/timeout/error occurred (#930).
  if (inFlightToolCalls.size > 0) {
    const reason = cancelDetail || `session ended (${outcome})`;
    const nowIso = new Date().toISOString();
    for (const [toolCallId, toolName] of inFlightToolCalls) {
      await pushEntry({
        kind: 'toolResult',
        role: 'tool',
        toolCallId,
        toolName,
        cancelled: true,
        synthetic: true,
        content: `Tool call cancelled: ${reason}`,
        at: nowIso,
      });
    }
    inFlightToolCalls.clear();
  }

  if (stderrExceeded || stdoutExceeded) {
    outcome = 'output_capped';
  }

  return {
    sessionId,
    outcome,
    ...(stopReason ? { stopReason } : {}),
    finalText: finalText || assistantChunks.join(''),
    transcript,
    stderr: stderrText,
    stdoutBytes,
    stderrBytes,
    truncated: stderrExceeded || stdoutExceeded,
    exitCode,
  };
}
