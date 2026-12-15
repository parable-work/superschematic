import { tmpdir } from 'node:os';
import { join } from 'node:path';
import {
  AgentSession,
  createAgentSession,
  DefaultResourceLoader,
  SessionManager,
  SettingsManager,
  type ExtensionAPI,
  type ExtensionFactory,
  type FileEntry,
  type SessionEntry,
  type SessionMessageEntry,
  type ToolDefinition,
} from '@earendil-works/pi-coding-agent';
import { type AgentToolResult, type ThinkingLevel } from '@earendil-works/pi-agent-core';
import {
  createAssistantMessageEventStream,
  getCurrentTools,
  validateToolArguments,
  type AssistantMessage,
  type AssistantMessageEventStream,
  type ImageContent,
  type JsonObject,
  type Model,
  type TextContent,
  type ThinkingContent,
  type ToolCall,
  type ToolResultMessage,
  type TranscriptContext,
  type Usage,
} from '@earendil-works/pi-ai';
import type { AgentToolSurface, AgentVfsCodeModeConfig, AgentVfsConfig, PaymentAuthorization, RunCheckpoint, SteeringDirective, SuspendedToolCall } from '../agents.js';
import type { McpTool, McpToolSet } from '../mcp.js';
import type {
  VfsArtifactSummary,
  VfsCodeExecutor,
  VfsMode,
  VfsScriptMeta,
  VfsScriptRecord,
  VfsScriptsConfig,
  VfsScriptStore,
  VfsSession,
  VfsSessionMetrics,
  VfsSkillDoc,
  VfsTsCompiler,
  VfsVirtualCommand,
} from '../vfs/index.js';
import { isToolAllowed } from './tool-pattern.js';
import { useCredential } from './credentials.js';
import type { ModelContentBlock, ModelMessage, ModelToolCall } from './model.js';
import type { SearchResult } from './search.js';
import type { AgentInstanceOptions, AgentInstanceResult, BrokeredFetchResponse, SandboxToolContext, SandboxToolHandler } from './agent-runner.js';

/*
Pi-backed sandbox agent runner (D158 / D159 / D183).

Runs inside the sandbox container alongside Node/Bun APIs while keeping every
superschematic security boundary outside the container:
- Zero LLM API keys inside the container: model requests route over SSE
  POST <endpoint>/turn authenticated only by AGENT_RUN_TOKEN (grant_...).
- Server-pinned instructions, untrusted-data framing, budget metering, kill
  switches, and transcript recording remain authoritative in agents.ts.
- App MCP tools are discovered dynamically via POST <endpoint>/mcp (tools/list
  + tools/call), preserving Grant reach scoping and AutonomyPolicy.
- Local/builtin sandbox tools (bash, read, write, edit, grep, find, ls,
  browser, fetch, and custom options.tools) are fail-closed gated before and
  recorded after execution via POST <endpoint>/gate.
- On 428 approval_required when suspendOnApproval is enabled, persists a Pi
  SessionManager checkpoint + deferred tool calls via POST <endpoint>/suspend
  and exits cleanly with outcome: 'waiting'; when the approval is decided, a
  fresh container restores the SessionManager tree, executes deferred calls,
  and continues seamlessly.
*/

const ALL_BUILTIN_TOOLS = ['read', 'bash', 'edit', 'write', 'grep', 'find', 'ls', 'powershell'] as const;
const CODING_BUILTIN_TOOLS = ['read', 'bash', 'edit', 'write', 'grep', 'find', 'ls'] as const;
const READONLY_BUILTIN_TOOLS = ['read', 'grep', 'find', 'ls'] as const;
const BROWSER_BUILTIN_TOOLS = ['read', 'ls'] as const;
const LOCAL_UNTRUSTED_TOOLS = new Set(['browser', 'playwright', 'fetch', 'web_fetch', 'web_search', 'places_search', 'http_fetch', 'http_request']);
const DEFAULT_HYBRID_DIRECT_TOOLS = [
  'propose_approval',
  'request_action',
  'message_user',
  'report_to_coordinator',
  'browser',
  'await_subagents',
] as const;

/** VFS workspace configuration for `toolSurface: 'vfs' | 'hybrid'` inside `runPiAgentInstance`. */
export interface PiRunnerVfsOptions {
  readonly mode?: VfsMode;
  readonly maxInlineChars?: number;
  readonly maxTmpBytes?: number;
  readonly maxOutputChars?: number;
  readonly checklist?: boolean;
  readonly hybridDirectTools?: readonly string[];
  readonly commands?: readonly VfsVirtualCommand[];
  readonly skills?: readonly VfsSkillDoc[];
  readonly contextApp?: Readonly<Record<string, unknown>>;
  readonly enableFetchText?: boolean;
  /** Enable TypeScript Code Mode (defaults to server `boot.vfs.codeMode`). */
  readonly codeMode?: boolean | AgentVfsCodeModeConfig;
  /** Optional custom `VfsCodeExecutor` override (defaults to QuickJS-WASM via `./vfs-codemode`). */
  readonly codeExecutor?: VfsCodeExecutor;
  /** Optional custom `VfsTsCompiler` override (defaults to built-in portable stripper). */
  readonly tsCompiler?: VfsTsCompiler;
  /** Optional explicit durable `/scripts/` store configuration (defaults to MCP-backed `script_*` tools when available). */
  readonly scripts?: VfsScriptsConfig;
}

/** Result returned by `runPiAgentInstance`, including optional VFS telemetry when VFS/hybrid mode is active. */
export interface PiAgentRunResult extends AgentInstanceResult {
  readonly vfsMetrics?: VfsSessionMetrics;
}

/** Options for runPiAgentInstance. */
export interface PiAgentInstanceOptions extends AgentInstanceOptions {
  /** Working directory for Pi local coding tools; defaults to process.cwd(). */
  readonly cwd?: string;
  /** Isolated agent state directory for Pi resource discovery; defaults to an isolated temp path. */
  readonly agentDir?: string;
  /** Additional Pi extension factories to bind in this session. */
  readonly extensions?: readonly ExtensionFactory[];
  /** Optional descriptions and JSON schemas for local custom tools supplied via options.tools. */
  readonly toolSchemas?: Readonly<Record<string, { readonly description?: string; readonly inputSchema: Record<string, unknown> }>>;
  /** Whether Pi built-in coding tools may activate when allowed by definition/env; defaults to opt-in via profile/tools/flag. */
  readonly enableBuiltinTools?: boolean;
  /** Thinking level hint for Pi session setup; defaults to 'medium'. */
  readonly thinkingLevel?: ThinkingLevel;
  /** Fallback initial task when GET /task is unavailable (e.g., minimal mocks). */
  readonly task?: string;
  /**
   * Durably suspend and exit cleanly (outcome: 'waiting') on 428 approval_required via POST /suspend,
   * allowing the dispatcher to resume in a fresh container once decided.
   * Defaults to AGENT_SUSPEND_ON_APPROVAL or server GET /task setting.
   */
  readonly suspendOnApproval?: boolean;
  /**
   * Optional inline polling grace window (ms) before durably suspending on 428 when suspendOnApproval is true;
   * defaults to 0 (suspend immediately on 428).
   */
  readonly suspendAfterMs?: number;
  /**
   * Poll interval (ms) for GET /steer live mid-run steering directives; defaults to 500ms.
   * Set to 0 to disable background polling (directives still drain after tool calls and turns).
   */
  readonly steerPollMs?: number;
  /** Optional hook exporting Playwright BrowserContext storageState before warm/cold suspend. */
  readonly exportBrowserState?: () => Promise<unknown>;
  /** Optional hook restoring decrypted Playwright storageState on cold boot resume. */
  readonly restoreBrowserState?: (state: unknown) => Promise<void>;
  /** Poll interval (ms) for GET /steer while warm-held awaiting user reply/approval; defaults to 2000ms. */
  readonly warmPollIntervalMs?: number;
  /** Override tool surface (`'mcp'`, `'vfs'`, or `'hybrid'`); defaults to server `GET /task` `toolSurface` or `'mcp'`. */
  readonly toolSurface?: AgentToolSurface;
  /** Direct interactive/lifecycle tools kept bound as Pi tools in `'hybrid'` mode; defaults to `DEFAULT_HYBRID_DIRECT_TOOLS`. */
  readonly hybridDirectTools?: readonly string[];
  /** Optional VFS workspace overrides (`mode`, `maxInlineChars`, `maxTmpBytes`, `maxOutputChars`, `checklist`, `commands`, `skills`, `contextApp`, `enableFetchText`). */
  readonly vfs?: PiRunnerVfsOptions;
  /** Opt in to isolated Node.js script execution (`run_script` + VFS `node`) on `'readonly'` or `'coding'` profiles; defaults to server `GET /task` `enableNodeScript` or `false`. */
  readonly enableNodeScript?: boolean;
  /** Optional Node.js binary path for isolated script execution; defaults to `'node'`. */
  readonly nodeBinary?: string;
}

/** Alias for `PiAgentInstanceOptions`. */
export type PiRunnerOptions = PiAgentInstanceOptions;

interface TaskBootInfo {
  readonly runId?: string;
  readonly agent?: string;
  readonly task: string;
  readonly hasTaskInTranscript: boolean;
  readonly untrustedTask: boolean;
  readonly toolSurface: AgentToolSurface;
  readonly targets: readonly { readonly table: string; readonly key: string; readonly title?: string }[];
  readonly channel?: string;
  readonly timezone?: string;
  readonly limits?: Readonly<Record<string, unknown>>;
  readonly vfs?: AgentVfsConfig;
  readonly turnsUsed: number;
  readonly recordedToolCallIds: readonly string[];
  readonly maxTurns: number;
  readonly warmHoldSeconds: number;
  readonly hasBrowserState: boolean;
  readonly allowedTools: readonly string[] | null;
  readonly capabilityProfile: string | null;
  readonly enableInternet: boolean;
  readonly enableNodeScript: boolean;
  readonly credentialBroker: boolean;
  readonly model: string;
  readonly suspendOnApproval: boolean;
  readonly checkpoint: RunCheckpoint | null;
  readonly pendingSteering: readonly SteeringDirective[];
  readonly latestSteeringSeq: number;
  readonly authorizedPayments: readonly PaymentAuthorization[];
  readonly credentials: readonly { readonly ref: string; readonly site?: string; readonly header?: string; readonly selector?: string }[];
}

interface DiscoveredMcpTool {
  readonly name: string;
  readonly title?: string;
  readonly description?: string;
  readonly inputSchema: Record<string, unknown>;
  readonly outputSchema?: Record<string, unknown>;
  readonly annotations?: McpTool['annotations'];
  readonly _meta?: Readonly<Record<string, unknown>>;
  readonly untrusted: boolean;
}

interface CompactionReport {
  readonly summary: string;
  readonly firstKeptEntryId?: string;
  readonly tokensBefore?: number;
}

interface SuspendTrigger {
  readonly approvalId: string;
  readonly actionId?: string;
  readonly waitingFor?: 'approval' | 'action' | 'reply' | 'subagents';
  readonly replyThreadId?: string;
  readonly replyMessageId?: string;
  readonly subagentRunIds?: readonly string[];
  readonly timeoutSeconds?: number;
  readonly followUpAfterSeconds?: number;
  readonly toolCallId: string;
  readonly toolName: string;
  readonly input: JsonObject;
  readonly source: 'mcp' | 'local';
  readonly completedResult?: ToolResultMessage;
}

const sleep = (ms: number) => new Promise(resolve => setTimeout(resolve, ms));

function asJsonObject(value: unknown): JsonObject {
  return value && typeof value === 'object' && !Array.isArray(value) ? ({ ...(value as JsonObject) } as JsonObject) : {};
}

function emptyUsage(): Usage {
  return {
    input: 0,
    output: 0,
    cacheRead: 0,
    cacheWrite: 0,
    totalTokens: 0,
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
  };
}

function mapUsage(raw: {
  readonly inputTokens?: number;
  readonly outputTokens?: number;
  readonly cacheReadTokens?: number;
  readonly cacheWriteTokens?: number;
  readonly amount?: { readonly value?: string };
} | undefined): Usage {
  const input = Number(raw?.inputTokens ?? 0);
  const output = Number(raw?.outputTokens ?? 0);
  const cacheRead = Number(raw?.cacheReadTokens ?? 0);
  const cacheWrite = Number(raw?.cacheWriteTokens ?? 0);
  const billed = Number(raw?.amount?.value ?? 0);
  return {
    input,
    output,
    cacheRead,
    cacheWrite,
    totalTokens: input + output + cacheRead + cacheWrite,
    cost: {
      input: 0,
      output: 0,
      cacheRead: 0,
      cacheWrite: 0,
      total: Number.isFinite(billed) ? billed : 0,
      ...(raw?.amount?.value !== undefined ? { totalFromProvider: true } : {}),
    },
  };
}

function mapStopReason(stop: string | undefined, toolCalls: readonly unknown[]): 'stop' | 'length' | 'toolUse' {
  if (toolCalls.length > 0 || stop === 'toolUse') return 'toolUse';
  if (stop === 'maxTokens') return 'length';
  return 'stop';
}

function joinContentText(content: string | readonly (TextContent | ImageContent | { readonly type: string; readonly text?: string })[]): string {
  if (typeof content === 'string') return content;
  return content
    .filter((block): block is TextContent => block.type === 'text' && typeof block.text === 'string')
    .map(block => block.text)
    .join('\n');
}

function toModelToolContent(content: string | readonly (TextContent | ImageContent | { readonly type: string; readonly text?: string; readonly data?: string; readonly mimeType?: string })[]): string | readonly ModelContentBlock[] {
  if (typeof content === 'string') return content;
  const hasImage = content.some(b => b.type === 'image' && typeof (b as ImageContent).data === 'string' && typeof (b as ImageContent).mimeType === 'string');
  if (!hasImage) return joinContentText(content);
  const blocks: ModelContentBlock[] = [];
  for (const part of content) {
    if (part.type === 'text' && typeof part.text === 'string') {
      blocks.push({ type: 'text', text: part.text });
    } else if (part.type === 'image' && typeof (part as ImageContent).data === 'string' && typeof (part as ImageContent).mimeType === 'string') {
      blocks.push({
        type: 'image',
        mediaType: (part as ImageContent).mimeType,
        dataBase64: (part as ImageContent).data,
      });
    }
  }
  return blocks.length > 0 ? blocks : '';
}

function localResultToPiContent(result: unknown): (TextContent | ImageContent)[] {
  if (result && typeof result === 'object' && !Array.isArray(result) && Array.isArray((result as { contentBlocks?: unknown }).contentBlocks)) {
    const rawBlocks = (result as { contentBlocks: unknown[] }).contentBlocks;
    const converted: (TextContent | ImageContent)[] = [];
    for (const b of rawBlocks) {
      if (!b || typeof b !== 'object') continue;
      const rec = b as Record<string, unknown>;
      if (rec.type === 'text' && typeof rec.text === 'string') {
        converted.push({ type: 'text', text: rec.text });
      } else if (rec.type === 'image' && typeof rec.mediaType === 'string' && typeof rec.dataBase64 === 'string') {
        converted.push({ type: 'image', mimeType: rec.mediaType, data: rec.dataBase64 });
      }
    }
    if (converted.length > 0) return converted;
  }
  return [{ type: 'text', text: JSON.stringify(result) }];
}

function parseRpcBody(text: string): unknown {
  const data = text
    .split(/\r?\n/u)
    .filter(line => line.startsWith('data:'))
    .map(line => line.slice(5).trim())
    .join('');
  return JSON.parse(data || text);
}

async function readProblemDetail(response: Response, fallbackPrefix: string): Promise<string> {
  const text = await response.text().catch(() => '');
  try {
    const parsed = JSON.parse(text) as { detail?: string; message?: string; title?: string };
    const detail = parsed.detail || parsed.message || parsed.title;
    if (detail) return `${fallbackPrefix}: ${detail}`;
  } catch {
    // Response is not JSON.
  }
  return text ? `${fallbackPrefix}: ${text.slice(0, 500)}` : fallbackPrefix;
}

function safeJsonParse<T>(raw: string | undefined): T | undefined {
  if (!raw) return undefined;
  try {
    return JSON.parse(raw) as T;
  } catch {
    return undefined;
  }
}

async function fetchTaskBoot(
  call: typeof fetch,
  endpoint: string,
  token: string,
  env: Readonly<Record<string, string | undefined>>,
  options: PiAgentInstanceOptions
): Promise<TaskBootInfo> {
  const envCredentials = safeJsonParse<TaskBootInfo['credentials']>(env.AGENT_CREDENTIALS) ?? [];
  const envAllowedTools = safeJsonParse<string[]>(env.AGENT_TOOLS) ?? null;
  const envMaxTurnsRaw = env.AGENT_MAX_TURNS !== undefined ? Number(env.AGENT_MAX_TURNS) : NaN;
  const fallbackMaxTurns = options.maxTurns ?? (Number.isFinite(envMaxTurnsRaw) && envMaxTurnsRaw > 0 ? Math.floor(envMaxTurnsRaw) : 50);
  const fallbackTask = options.task ?? env.AGENT_TASK ?? 'Complete your assigned task.';
  const envSuspend =
    env.AGENT_SUSPEND_ON_APPROVAL === '1' || env.AGENT_SUSPEND_ON_APPROVAL === 'true'
      ? true
      : env.AGENT_SUSPEND_ON_APPROVAL === '0' || env.AGENT_SUSPEND_ON_APPROVAL === 'false'
        ? false
        : undefined;

  const envEnableInternet =
    env.AGENT_ENABLE_INTERNET === '1' || env.AGENT_ENABLE_INTERNET === 'true'
      ? true
      : env.AGENT_ENABLE_INTERNET === '0' || env.AGENT_ENABLE_INTERNET === 'false'
        ? false
        : undefined;
  const envEnableNodeScript =
    env.AGENT_ENABLE_NODE_SCRIPT === '1' || env.AGENT_ENABLE_NODE_SCRIPT === 'true'
      ? true
      : env.AGENT_ENABLE_NODE_SCRIPT === '0' || env.AGENT_ENABLE_NODE_SCRIPT === 'false'
        ? false
        : undefined;
  const envBroker = env.AGENT_CREDENTIAL_BROKER === '1' || env.AGENT_CREDENTIAL_BROKER === 'true';
  const parseToolSurface = (raw: unknown): AgentToolSurface | undefined => {
    if (typeof raw !== 'string') return undefined;
    const norm = raw.trim().toLowerCase();
    return norm === 'mcp' || norm === 'vfs' || norm === 'hybrid' ? norm : undefined;
  };
  const envToolSurface = parseToolSurface(env.AGENT_TOOL_SURFACE);

  const res = await call(`${endpoint}/task`, {
    method: 'GET',
    headers: { authorization: `Bearer ${token}`, accept: 'application/json' },
  });
  if (res.status === 404 || res.status === 405) {
    return {
      ...(env.AGENT_RUN_ID ? { runId: env.AGENT_RUN_ID } : {}),
      ...(env.AGENT_NAME ? { agent: env.AGENT_NAME } : {}),
      task: fallbackTask,
      hasTaskInTranscript: false,
      untrustedTask: false,
      toolSurface: options.toolSurface ?? envToolSurface ?? 'mcp',
      targets: [],
      turnsUsed: 0,
      recordedToolCallIds: [],
      maxTurns: fallbackMaxTurns,
      warmHoldSeconds: 0,
      hasBrowserState: false,
      allowedTools: envAllowedTools,
      capabilityProfile: env.AGENT_CAPABILITY_PROFILE ?? null,
      enableInternet: envEnableInternet ?? true,
      enableNodeScript: options.enableNodeScript ?? envEnableNodeScript ?? false,
      credentialBroker: envBroker,
      model: env.AGENT_MODEL ?? 'superschematic-model',
      suspendOnApproval: options.suspendOnApproval ?? envSuspend ?? false,
      checkpoint: null,
      pendingSteering: [],
      latestSteeringSeq: 0,
      authorizedPayments: [],
      credentials: envCredentials,
    };
  }
  if (!res.ok) {
    throw new Error(await readProblemDetail(res, `GET /task failed with ${res.status}`));
  }
  const data = (await res.json()) as {
    runId?: string;
    agent?: string;
    task?: string;
    hasTaskInTranscript?: boolean;
    untrustedTask?: boolean;
    toolSurface?: string;
    targets?: { table?: string; key?: string; title?: string }[];
    channel?: string;
    timezone?: string;
    vfs?: AgentVfsConfig;
    turnsUsed?: number;
    recordedToolCallIds?: string[];
    maxTurns?: number;
    warmHoldSeconds?: number;
    hasBrowserState?: boolean;
    limits?: Record<string, unknown> & { warmHoldSeconds?: number; maxTurns?: number };
    allowedTools?: string[] | null;
    capabilityProfile?: string | null;
    enableInternet?: boolean;
    enableNodeScript?: boolean;
    credentialBroker?: boolean;
    model?: string;
    suspendOnApproval?: boolean;
    checkpoint?: RunCheckpoint | null;
    pendingSteering?: SteeringDirective[];
    latestSteeringSeq?: number;
    authorizedPayments?: PaymentAuthorization[];
    credentials?: TaskBootInfo['credentials'];
  };
  const rawWarmHold = data.limits?.warmHoldSeconds ?? data.warmHoldSeconds;
  const warmHoldSeconds = typeof rawWarmHold === 'number' && Number.isFinite(rawWarmHold) && rawWarmHold > 0 ? Math.floor(rawWarmHold) : 0;
  const parsedTargets = Array.isArray(data.targets)
    ? data.targets
        .filter((t): t is { table: string; key: string; title?: string } => Boolean(t && typeof t.table === 'string' && typeof t.key === 'string'))
        .map(t => ({
          table: t.table,
          key: t.key,
          ...(typeof t.title === 'string' && t.title ? { title: t.title } : {}),
        }))
    : [];
  return {
    ...(typeof data.runId === 'string' && data.runId ? { runId: data.runId } : env.AGENT_RUN_ID ? { runId: env.AGENT_RUN_ID } : {}),
    ...(typeof data.agent === 'string' && data.agent ? { agent: data.agent } : env.AGENT_NAME ? { agent: env.AGENT_NAME } : {}),
    task: typeof data.task === 'string' && data.task.length > 0 ? data.task : fallbackTask,
    hasTaskInTranscript: Boolean(data.hasTaskInTranscript),
    untrustedTask: Boolean(data.untrustedTask),
    toolSurface: options.toolSurface ?? parseToolSurface(data.toolSurface) ?? envToolSurface ?? 'mcp',
    targets: parsedTargets,
    ...(typeof data.channel === 'string' && data.channel ? { channel: data.channel } : {}),
    ...(typeof data.timezone === 'string' && data.timezone ? { timezone: data.timezone } : {}),
    ...(data.limits && typeof data.limits === 'object' ? { limits: data.limits } : {}),
    ...(data.vfs && typeof data.vfs === 'object' ? { vfs: data.vfs } : {}),
    turnsUsed: typeof data.turnsUsed === 'number' && data.turnsUsed >= 0 ? Math.floor(data.turnsUsed) : 0,
    recordedToolCallIds: Array.isArray(data.recordedToolCallIds) ? data.recordedToolCallIds.map(String) : [],
    maxTurns: options.maxTurns ?? (typeof data.maxTurns === 'number' && data.maxTurns > 0 ? Math.floor(data.maxTurns) : fallbackMaxTurns),
    warmHoldSeconds,
    hasBrowserState: Boolean(data.hasBrowserState),
    allowedTools: Array.isArray(data.allowedTools) ? data.allowedTools.map(String) : envAllowedTools,
    capabilityProfile: data.capabilityProfile ?? env.AGENT_CAPABILITY_PROFILE ?? null,
    enableInternet: typeof data.enableInternet === 'boolean' ? data.enableInternet : (envEnableInternet ?? true),
    enableNodeScript:
      options.enableNodeScript ??
      (typeof data.enableNodeScript === 'boolean' ? data.enableNodeScript : (envEnableNodeScript ?? false)),
    credentialBroker: typeof data.credentialBroker === 'boolean' ? data.credentialBroker : envBroker,
    model: data.model ?? env.AGENT_MODEL ?? 'superschematic-model',
    suspendOnApproval: options.suspendOnApproval ?? envSuspend ?? Boolean(data.suspendOnApproval),
    checkpoint: data.checkpoint && typeof data.checkpoint === 'object' ? data.checkpoint : null,
    pendingSteering: Array.isArray(data.pendingSteering) ? data.pendingSteering : [],
    latestSteeringSeq: typeof data.latestSteeringSeq === 'number' ? data.latestSteeringSeq : 0,
    authorizedPayments: Array.isArray(data.authorizedPayments) ? data.authorizedPayments : [],
    credentials: Array.isArray(data.credentials) ? data.credentials : envCredentials,
  };
}

async function discoverMcpTools(call: typeof fetch, endpoint: string, token: string): Promise<DiscoveredMcpTool[]> {
  const res = await call(`${endpoint}/mcp`, {
    method: 'POST',
    headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
    body: JSON.stringify({ jsonrpc: '2.0', id: 'list-tools', method: 'tools/list', params: {} }),
  });
  if (res.status === 404 || res.status === 405) return [];
  if (!res.ok) {
    throw new Error(await readProblemDetail(res, `MCP tools/list failed with ${res.status}`));
  }
  const rpc = parseRpcBody(await res.text()) as {
    result?: {
      tools?: {
        name: string;
        title?: string;
        description?: string;
        inputSchema?: Record<string, unknown>;
        outputSchema?: Record<string, unknown>;
        annotations?: McpTool['annotations'];
        _meta?: Record<string, unknown>;
      }[];
    };
    error?: { message?: string };
  };
  if (rpc.error) throw new Error(rpc.error.message ?? 'MCP tools/list returned error');
  return (rpc.result?.tools ?? []).map(t => ({
    name: t.name,
    ...(t.title ? { title: t.title } : {}),
    ...(t.description ? { description: t.description } : {}),
    inputSchema: t.inputSchema ?? { type: 'object', properties: {} },
    ...(t.outputSchema ? { outputSchema: t.outputSchema } : {}),
    ...(t.annotations ? { annotations: t.annotations } : {}),
    ...(t._meta ? { _meta: t._meta } : {}),
    untrusted: Boolean(t._meta?.untrusted),
  }));
}

function selectBuiltinTools(
  boot: TaskBootInfo,
  env: Readonly<Record<string, string | undefined>>,
  options: PiAgentInstanceOptions,
  customToolNames: ReadonlySet<string>
): string[] {
  if (options.enableBuiltinTools === false || env.AGENT_ENABLE_BUILTIN_TOOLS === '0') return [];
  const profile = (boot.capabilityProfile ?? '').toLowerCase();
  if (profile === 'mcp-only' || profile === 'credentialed') return [];
  if (profile === 'readonly') {
    const base = boot.allowedTools !== null ? READONLY_BUILTIN_TOOLS.filter(name => isToolAllowed(boot.allowedTools, name)) : READONLY_BUILTIN_TOOLS;
    return base.filter(name => !customToolNames.has(name));
  }
  if (profile === 'browser') {
    const base = boot.allowedTools !== null ? BROWSER_BUILTIN_TOOLS.filter(name => isToolAllowed(boot.allowedTools, name)) : BROWSER_BUILTIN_TOOLS;
    return base.filter(name => !customToolNames.has(name));
  }
  if (profile === 'coding' || options.enableBuiltinTools === true || env.AGENT_ENABLE_BUILTIN_TOOLS === '1') {
    const base = boot.allowedTools !== null ? CODING_BUILTIN_TOOLS.filter(name => isToolAllowed(boot.allowedTools, name)) : CODING_BUILTIN_TOOLS;
    return base.filter(name => !customToolNames.has(name));
  }
  if (boot.allowedTools !== null) {
    // Only opt in explicit literal builtin names when no coding profile/flag is set (don't let `*` enable bash).
    return CODING_BUILTIN_TOOLS.filter(name => boot.allowedTools!.includes(name) && isToolAllowed(boot.allowedTools, name) && !customToolNames.has(name));
  }
  return [];
}

function summarizeForCompaction(messages: readonly unknown[]): string {
  const lines: string[] = [];
  for (const raw of messages) {
    if (!raw || typeof raw !== 'object') continue;
    const msg = raw as { role?: string; content?: unknown; toolName?: string };
    const text =
      typeof msg.content === 'string'
        ? msg.content
        : Array.isArray(msg.content)
          ? msg.content
              .map(part => (part && typeof part === 'object' && 'text' in part ? String((part as { text?: unknown }).text ?? '') : ''))
              .filter(Boolean)
              .join(' ')
          : '';
    if (!text) continue;
    const label = msg.toolName ? `tool(${msg.toolName})` : String(msg.role ?? 'entry');
    lines.push(`${label}: ${text.replace(/\s+/gu, ' ').slice(0, 240)}`);
    if (lines.length >= 25) break;
  }
  return lines.length > 0 ? `Earlier context summary:\n${lines.join('\n')}` : 'Earlier context was compacted.';
}

/**
 * Extracts a clean SessionManager checkpoint snapshot and list of uncompleted tool calls
 * from the active branch, omitting aborted/suspended placeholder tool results.
 */
function buildCheckpointPayload(
  sessionManager: SessionManager,
  completedIds: ReadonlySet<string>,
  mcpNames: ReadonlySet<string>,
  triggerToolCallId: string,
  extraCompletedResult?: ToolResultMessage
): {
  readonly sessionEntries: FileEntry[];
  readonly pendingToolCalls: SuspendedToolCall[];
  readonly assistantEntryId?: string;
  readonly keptToolResults: readonly ToolResultMessage[];
} {
  const header = sessionManager.getHeader();
  const branch = sessionManager.getBranch();
  let lastAssistantIdx = -1;
  // Find the real assistant turn that issued the suspended tool call, ignoring any synthetic aborted failure message appended on abort.
  for (let i = branch.length - 1; i >= 0; i--) {
    const entry = branch[i]!;
    if (
      entry.type === 'message' &&
      entry.message.role === 'assistant' &&
      entry.message.content.some(b => b.type === 'toolCall' && b.id === triggerToolCallId)
    ) {
      lastAssistantIdx = i;
      break;
    }
  }
  if (lastAssistantIdx < 0) {
    for (let i = branch.length - 1; i >= 0; i--) {
      const entry = branch[i]!;
      if (
        entry.type === 'message' &&
        entry.message.role === 'assistant' &&
        entry.message.stopReason !== 'aborted' &&
        entry.message.stopReason !== 'error'
      ) {
        lastAssistantIdx = i;
        break;
      }
    }
  }
  if (lastAssistantIdx < 0) {
    return { sessionEntries: header ? [header, ...branch] : [...branch], pendingToolCalls: [], keptToolResults: [] };
  }
  const assistantEntry = branch[lastAssistantIdx] as SessionMessageEntry;
  const head = branch.slice(0, lastAssistantIdx + 1);
  const keptPost: SessionEntry[] = [];
  const keptToolResults: ToolResultMessage[] = [];
  const keptResultIds = new Set<string>();
  let prevId = assistantEntry.id;
  for (let i = lastAssistantIdx + 1; i < branch.length; i++) {
    const entry = branch[i]!;
    if (entry.type === 'message' && entry.message.role === 'toolResult' && completedIds.has(entry.message.toolCallId)) {
      keptPost.push({ ...entry, parentId: prevId });
      keptToolResults.push(entry.message as ToolResultMessage);
      keptResultIds.add(entry.message.toolCallId);
      prevId = entry.id;
    }
  }
  if (extraCompletedResult && completedIds.has(extraCompletedResult.toolCallId) && !keptResultIds.has(extraCompletedResult.toolCallId)) {
    const id = `action-res-${extraCompletedResult.toolCallId}`;
    keptPost.push({
      type: 'message',
      id,
      parentId: prevId,
      timestamp: new Date(extraCompletedResult.timestamp).toISOString(),
      message: extraCompletedResult,
    });
    keptToolResults.push(extraCompletedResult);
    keptResultIds.add(extraCompletedResult.toolCallId);
    prevId = id;
  }
  const assistantMsg = assistantEntry.message as AssistantMessage;
  const pendingToolCalls: SuspendedToolCall[] = [];
  for (const block of assistantMsg.content) {
    if (block.type === 'toolCall' && !completedIds.has(block.id)) {
      pendingToolCalls.push({
        id: block.id,
        name: block.name,
        arguments: asJsonObject(block.arguments),
        source: mcpNames.has(block.name) ? 'mcp' : 'local',
      });
    }
  }
  const sessionEntries: FileEntry[] = header ? [header, ...head, ...keptPost] : [...head, ...keptPost];
  return { sessionEntries, pendingToolCalls, assistantEntryId: assistantEntry.id, keptToolResults };
}

/** Runs an agent inside its sandbox using the Pi SDK with superschematic security & turn control outside the container. */
export async function runPiAgentInstance(options: PiAgentInstanceOptions): Promise<PiAgentRunResult> {
  const env = options.env;
  const endpoint = (env.AGENT_ENDPOINT ?? '').replace(/\/+$/u, '');
  const token = env.AGENT_RUN_TOKEN ?? '';
  if (!endpoint || !token) throw new Error('runPiAgentInstance: AGENT_ENDPOINT and AGENT_RUN_TOKEN are the instance\'s');
  const call = options.fetch ?? globalThis.fetch;

  const post = async (path: string, body: unknown, extraHeaders?: Readonly<Record<string, string>>, signal?: AbortSignal): Promise<Response> =>
    call(`${endpoint}/${path}`, {
      method: 'POST',
      headers: {
        authorization: `Bearer ${token}`,
        'content-type': 'application/json',
        accept: 'application/json, text/event-stream',
        ...(extraHeaders ?? {}),
      },
      body: JSON.stringify(body),
      ...(signal ? { signal } : {}),
    });

  const boot = await fetchTaskBoot(call, endpoint, token, env, options);
  const discoveredMcp = await discoverMcpTools(call, endpoint, token);
  const discoveredMcpByName = new Map(discoveredMcp.map(t => [t.name, t]));
  const customTools: Record<string, SandboxToolHandler> = options.tools ?? {};
  const customToolNames = new Set(Object.keys(customTools));
  const selectedBuiltins = new Set(selectBuiltinTools(boot, env, options, customToolNames));

  const effectiveToolSurface: AgentToolSurface = options.toolSurface ?? boot.toolSurface ?? 'mcp';
  const vfsOpts: PiRunnerVfsOptions = {
    ...(boot.vfs ?? {}),
    ...(options.vfs ?? {}),
    ...(options.hybridDirectTools ? { hybridDirectTools: options.hybridDirectTools } : {}),
  };
  const hybridDirectAllowlist = new Set<string>(vfsOpts.hybridDirectTools ?? DEFAULT_HYBRID_DIRECT_TOOLS);
  const allowedDiscoveredMcp = discoveredMcp.filter(t => !customToolNames.has(t.name) && isToolAllowed(boot.allowedTools, t.name));
  const directMcpTools: readonly DiscoveredMcpTool[] =
    effectiveToolSurface === 'vfs'
      ? []
      : effectiveToolSurface === 'hybrid'
        ? allowedDiscoveredMcp.filter(t => hybridDirectAllowlist.has(t.name))
        : discoveredMcp;
  const vfsMcpTools: readonly DiscoveredMcpTool[] =
    effectiveToolSurface === 'vfs'
      ? allowedDiscoveredMcp
      : effectiveToolSurface === 'hybrid'
        ? allowedDiscoveredMcp.filter(t => !hybridDirectAllowlist.has(t.name))
        : [];
  const mcpToolNames = new Set(directMcpTools.map(t => t.name).filter(name => !customToolNames.has(name)));

  const runtimeCredentials = [...boot.credentials];
  const mergeRuntimeCredentials = (
    incoming: readonly { readonly ref: string; readonly site?: string; readonly header?: string; readonly selector?: string }[] | undefined
  ): void => {
    if (!Array.isArray(incoming)) return;
    for (const item of incoming) {
      if (!item?.ref) continue;
      if (!runtimeCredentials.some(c => c.ref === item.ref)) runtimeCredentials.push(item);
    }
  };
  const mergeAuthorizedPayments = (payments: readonly PaymentAuthorization[] | undefined): void => {
    if (!Array.isArray(payments)) return;
    for (const p of payments) {
      if (p?.paymentCardRef) {
        mergeRuntimeCredentials([{ ref: p.paymentCardRef, site: p.allowedOrigin }]);
      }
    }
  };
  mergeAuthorizedPayments(boot.authorizedPayments);

  const ctx: SandboxToolContext = {
    get credentials() {
      return runtimeCredentials;
    },
    enableInternet: boot.enableInternet,
    async useCredential(ref, target, runner) {
      if (!options.credentials && target.kind !== 'fill') {
        throw new Error('the instance has no credential provider; use brokeredFetch (POST /credential-fetch) for credentialed HTTP requests');
      }
      const hashIdx = ref.lastIndexOf('#');
      const baseRef = hashIdx > 0 ? ref.slice(0, hashIdx) : ref;
      if (options.credentials) {
        if (!runtimeCredentials.some(c => c.ref === ref || c.ref === baseRef)) throw new Error(`the run holds no credential ${ref}`);
        return useCredential({
          provider: options.credentials.provider,
          providerName: options.credentials.name,
          ref,
          target,
          runner,
          record: async use => {
            await post('credential', { ref: use.ref, provider: use.provider, target: use.target, usedAt: use.usedAt.toISOString() });
          },
        });
      }
      if (target.kind !== 'fill') {
        throw new Error('the instance has no credential provider; use brokeredFetch (POST /credential-fetch) for credentialed HTTP requests');
      }
      if (!runtimeCredentials.some(c => c.ref === ref || c.ref === baseRef) && !target.field) {
        throw new Error(`the run holds no credential ${ref}`);
      }
      const response = await post('credential-fill', {
        ref,
        site: target.site,
        selector: target.selector,
        ...(target.frameSelector ? { frameSelector: target.frameSelector } : {}),
        ...(target.field ? { field: target.field } : {}),
      });
      if (!response.ok) throw new Error(await readProblemDetail(response, `credential-fill failed (${response.status})`));
      const payload = (await response.json()) as { ref?: string; provider?: string; value?: string };
      if (typeof payload.value !== 'string') throw new Error('credential-fill returned no value');
      await runner.fill(target.selector, payload.value, target.frameSelector ? { frameSelector: target.frameSelector } : undefined);
      return {
        ref,
        provider: payload.provider ?? 'broker',
        target,
        usedAt: new Date(),
      };
    },
    async brokeredFetch(request) {
      const response = await post('credential-fetch', request);
      if (!response.ok) throw new Error(await readProblemDetail(response, `credential-fetch failed (${response.status})`));
      return (await response.json()) as BrokeredFetchResponse;
    },
  };

  let rpcId = 0;
  const callMcp = async (
    name: string,
    args: unknown,
    signal?: AbortSignal
  ): Promise<{ text: string; untrusted: boolean; problem?: { status?: number; title?: string; code?: string; approval?: string; detail?: string } }> => {
    const response = await post('mcp', { jsonrpc: '2.0', id: ++rpcId, method: 'tools/call', params: { name, arguments: args ?? {} } }, undefined, signal);
    if (response.status === 401) return { text: 'the run has ended', untrusted: false, problem: { status: 401, title: 'unauthorized', code: 'unauthorized' } };
    const body = parseRpcBody(await response.text()) as {
      result?: { content?: { text?: string }[]; isError?: boolean; structuredContent?: Record<string, unknown> };
      error?: { message?: string };
    };
    if (body.error) return { text: body.error.message ?? 'tool error', untrusted: false, problem: { status: 400, title: 'error', detail: body.error.message ?? 'tool error' } };
    const text = body.result?.content?.map(c => c.text ?? '').join('') ?? '';
    const structured = body.result?.structuredContent;
    if (!body.result?.isError) {
      const parsed = safeJsonParse<{ untrusted?: boolean }>(text);
      return { text, untrusted: Boolean(structured?.untrusted || parsed?.untrusted) };
    }
    let problem: { status?: number; title?: string; code?: string; approval?: string; detail?: string } =
      (structured as { status?: number; title?: string; code?: string; approval?: string; detail?: string } | undefined) ?? {};
    const parsedErr = safeJsonParse<{ status?: number; title?: string; code?: string; approval?: string; detail?: string }>(text);
    if (parsedErr) problem = { ...parsedErr, ...problem };
    return { text, untrusted: false, problem };
  };

  const normalizedProfile = (boot.capabilityProfile ?? '').trim().toLowerCase();
  const nodeScriptProfileAllowed = normalizedProfile === 'readonly' || normalizedProfile === 'coding';
  const hasRawStaticCreds = Boolean(options.credentials && !boot.credentialBroker && boot.credentials.length > 0);
  const effectiveEnableNodeScript = Boolean(boot.enableNodeScript) && nodeScriptProfileAllowed && !hasRawStaticCreds;
  const nodeScriptMod = effectiveEnableNodeScript ? await import('./node-script.js') : null;

  let vfsSession: VfsSession | null = null;
  let vfsWorkspacePrompt: string | undefined;
  const BROWSER_INLINE_MAX_CHARS = 12_000;
  const HISTORY_MAX_BYTES = 512 * 1024;
  const utf8Encoder = new TextEncoder();
  let browserScratchSeq = 0;
  let historyLogLines: string[] = [];
  let historyLogBytes = 0;
  let historyWriteChain: Promise<void> = Promise.resolve();

  const writeVfsScratchFile = async (rawPath: string, content: string): Promise<string | null> => {
    if (!vfsSession) return null;
    const path = rawPath.startsWith('/tmp/') ? rawPath : `/tmp/${rawPath.replace(/^\/+/u, '')}`;
    const bytes = utf8Encoder.encode(content).byteLength;
    try {
      await vfsSession.restoreTmpSnapshot([{ path, content, bytes }]);
      return path;
    } catch {
      return null;
    }
  };

  const appendVfsHistory = (entry: Readonly<Record<string, unknown>>): void => {
    if (!vfsSession) return;
    const line = JSON.stringify({ at: new Date().toISOString(), ...entry });
    const lineBytes = utf8Encoder.encode(line).byteLength + 1;
    historyLogLines.push(line);
    historyLogBytes += lineBytes;
    while (historyLogLines.length > 1 && historyLogBytes > HISTORY_MAX_BYTES) {
      const removed = historyLogLines.shift()!;
      historyLogBytes -= utf8Encoder.encode(removed).byteLength + 1;
    }
    const body = `${historyLogLines.join('\n')}\n`;
    historyWriteChain = historyWriteChain.then(() => writeVfsScratchFile('/tmp/history.jsonl', body).then(() => undefined));
  };

  const flushVfsHistory = async (): Promise<void> => {
    await historyWriteChain.catch(() => undefined);
  };

  const persistBrowserResultToVfs = async (
    params: Record<string, unknown>,
    result: unknown
  ): Promise<{ readonly result: unknown; readonly savedTo?: string }> => {
    if (!vfsSession || !result || typeof result !== 'object' || Array.isArray(result)) {
      return { result };
    }
    const rec = result as Record<string, unknown>;
    const action = typeof params.action === 'string' ? params.action.trim().toLowerCase() : 'call';
    const seq = String(++browserScratchSeq).padStart(3, '0');
    const url = typeof rec.url === 'string' ? rec.url : typeof params.url === 'string' ? params.url : '';

    if (action === 'snapshot' && typeof rec.tree === 'string') {
      const header = `# browser snapshot (${url})\n# title: ${String(rec.title ?? '')}\n\n`;
      const savedTo = await writeVfsScratchFile(`/tmp/browser/${seq}-snapshot.txt`, `${header}${rec.tree}\n`);
      if (savedTo && rec.tree.length > BROWSER_INLINE_MAX_CHARS) {
        const preview = `${rec.tree.slice(0, BROWSER_INLINE_MAX_CHARS)}\n... (truncated ${rec.tree.length - BROWSER_INLINE_MAX_CHARS} chars; full snapshot saved to ${savedTo} — use bash grep/awk/head to inspect)`;
        return {
          savedTo,
          result: {
            url: rec.url,
            title: rec.title,
            tree: preview,
            count: rec.count,
            truncated: true,
            savedTo,
            untrusted: true,
          },
        };
      }
      return {
        ...(savedTo ? { savedTo } : {}),
        result: savedTo ? { ...rec, savedTo } : rec,
      };
    }

    if (action === 'extract_text' && typeof rec.text === 'string') {
      const header = `# browser extract_text (${url})\n\n`;
      const savedTo = await writeVfsScratchFile(`/tmp/browser/${seq}-extract_text.txt`, `${header}${rec.text}\n`);
      if (savedTo && rec.text.length > BROWSER_INLINE_MAX_CHARS) {
        const preview = `${rec.text.slice(0, BROWSER_INLINE_MAX_CHARS)}\n... (truncated ${rec.text.length - BROWSER_INLINE_MAX_CHARS} chars; full text saved to ${savedTo} — use bash grep/awk/head to inspect)`;
        return {
          savedTo,
          result: {
            url: rec.url,
            text: preview,
            truncated: true,
            savedTo,
            untrusted: true,
          },
        };
      }
      return {
        ...(savedTo ? { savedTo } : {}),
        result: savedTo ? { ...rec, savedTo } : rec,
      };
    }

    if (action === 'screenshot' && Array.isArray(rec.contentBlocks)) {
      const textMeta = rec.contentBlocks.find(
        (b): b is { type: 'text'; text: string } => Boolean(b && typeof b === 'object' && (b as { type?: unknown }).type === 'text')
      );
      const savedTo = await writeVfsScratchFile(
        `/tmp/browser/${seq}-screenshot.json`,
        `${textMeta?.text ?? JSON.stringify({ url })}\n`
      );
      return { ...(savedTo ? { savedTo } : {}), result };
    }

    return { result };
  };

  type GatePreResult =
    | { readonly allowed: true; readonly untrusted: boolean }
    | { readonly allowed: false; readonly suspended: true; readonly approvalId: string; readonly reason: string }
    | { readonly allowed: false; readonly suspended?: false; readonly reason: string; readonly status: number };

  const gatePre = async (
    name: string,
    args: unknown,
    toolCallId: string,
    signal?: AbortSignal,
    opts?: { readonly failFastOn428?: boolean }
  ): Promise<GatePreResult> => {
    const suspendAt = Date.now() + (options.suspendAfterMs ?? 0);
    const waitUntil = Date.now() + (options.approvalWaitMs ?? 60_000);
    for (;;) {
      if (signal?.aborted) return { allowed: false, reason: 'tool call aborted', status: 499 };
      const response = await post('gate', { tool: name, input: args ?? {}, phase: 'pre', toolCallId }, undefined, signal);
      const text = await response.text().catch(() => '');
      const parsed = safeJsonParse<{ allowed?: boolean; status?: number; code?: string; detail?: string; approval?: string; untrusted?: boolean }>(text) ?? {};
      if (response.status === 428) {
        if (opts?.failFastOn428 || (boot.suspendOnApproval && Date.now() >= suspendAt)) {
          return {
            allowed: false,
            suspended: true,
            approvalId: String(parsed.approval ?? ''),
            reason: parsed.detail ?? 'suspended awaiting approval',
          };
        }
        if (Date.now() > waitUntil) {
          return { allowed: false, reason: parsed.detail ?? `approval timed out (${parsed.code ?? 'approval_required'})`, status: 428 };
        }
        const pollInterval = options.pollMs ?? 1000;
        const waitMs = boot.suspendOnApproval ? Math.min(pollInterval, Math.max(1, suspendAt - Date.now())) : pollInterval;
        await sleep(waitMs);
        continue;
      }
      // Fail closed: local tools require explicit HTTP 200 and allowed === true from /gate.
      if (!response.ok || parsed.allowed !== true) {
        return {
          allowed: false,
          reason: parsed.detail ?? parsed.code ?? `blocked by gate (${response.status})`,
          status: response.status,
        };
      }
      return { allowed: true, untrusted: Boolean(parsed.untrusted || LOCAL_UNTRUSTED_TOOLS.has(name)) };
    }
  };

  let vfsLocalCallSeq = 0;
  const pendingVfsGatePosts = new Set<Promise<void>>();
  const queueVfsGatePost = (payload: Record<string, unknown>): void => {
    const p = post('gate', payload)
      .then(() => undefined)
      .catch(() => undefined);
    pendingVfsGatePosts.add(p);
    void p.finally(() => pendingVfsGatePosts.delete(p));
  };
  const flushVfsGatePosts = async (): Promise<void> => {
    while (pendingVfsGatePosts.size > 0) {
      await Promise.all([...pendingVfsGatePosts]);
    }
  };
  const sanitizeLocalResultForVfs = (result: unknown): unknown => {
    if (!result || typeof result !== 'object' || Array.isArray(result)) return result;
    const rec = result as Record<string, unknown>;
    if (!Array.isArray(rec.contentBlocks)) return result;
    return {
      ...rec,
      contentBlocks: rec.contentBlocks.map(block => {
        if (
          block &&
          typeof block === 'object' &&
          (block as { type?: unknown }).type === 'image' &&
          typeof (block as { data?: unknown }).data === 'string'
        ) {
          const img = block as { type: 'image'; data: string; mimeType?: string };
          return {
            type: 'image',
            ...(img.mimeType ? { mimeType: img.mimeType } : {}),
            bytes: Math.floor((img.data.length * 3) / 4),
            omittedInScript: true,
          };
        }
        return block;
      }),
    };
  };

  if (effectiveToolSurface === 'vfs' || effectiveToolSurface === 'hybrid') {
    const vfsMod = await import('../vfs/index.js');
    const vfsToolName: 'bash' | 'vfs_bash' = selectedBuiltins.has('bash') || customToolNames.has('bash') ? 'vfs_bash' : 'bash';
    const vfsToolsAsMcp: McpTool[] = vfsMcpTools.map(t => ({
      name: t.name,
      ...(t.title ? { title: t.title } : {}),
      ...(t.description ? { description: t.description } : {}),
      inputSchema: t.inputSchema,
      ...(t.outputSchema ? { outputSchema: t.outputSchema } : {}),
      ...(t.annotations ? { annotations: t.annotations } : {}),
      ...(t._meta ? { _meta: t._meta } : t.untrusted ? { _meta: { untrusted: true } } : {}),
    }));
    const vfsToolSet: McpToolSet = {
      list: () => vfsToolsAsMcp,
      call: async (name, args) => {
        const answer = await callMcp(name, args);
        if (answer.problem) {
          const p = answer.problem;
          return {
            problem: {
              type: 'about:blank',
              title: p.title ?? p.code ?? 'error',
              status: typeof p.status === 'number' ? p.status : 500,
              detail: p.detail ?? (answer.text || p.code || 'MCP tool call failed'),
              ...(p.code ? { code: p.code } : {}),
              ...(p.approval ? { approval: p.approval } : {}),
            },
          };
        }
        const parsed = safeJsonParse<unknown>(answer.text);
        const value = parsed !== undefined ? parsed : answer.text;
        if (answer.untrusted) {
          if (value && typeof value === 'object' && !Array.isArray(value)) {
            return { result: { untrusted: true, ...(value as Record<string, unknown>) } };
          }
          return { result: { untrusted: true, content: value } };
        }
        return { result: value };
      },
    };

    const callerCommands = vfsOpts.commands ?? [];
    const callerCommandNames = new Set(callerCommands.map(c => c.name));
    const vfsCommands: VfsVirtualCommand[] = [];
    if (
      discoveredMcpByName.has('web_search') &&
      isToolAllowed(boot.allowedTools, 'web_search') &&
      boot.enableInternet !== false &&
      !callerCommandNames.has('web-search')
    ) {
      vfsCommands.push(
        vfsMod.createWebSearchCommand({
          enableInternet: boot.enableInternet,
          provider: {
            search: async query => {
              const ans = await callMcp('web_search', {
                query: query.query,
                ...(query.limit !== undefined ? { limit: query.limit } : {}),
                ...(query.recencyDays !== undefined ? { recencyDays: query.recencyDays } : {}),
                ...(query.includeDomains ? { includeDomains: [...query.includeDomains] } : {}),
                ...(query.excludeDomains ? { excludeDomains: [...query.excludeDomains] } : {}),
              });
              if (ans.problem) {
                throw new Error(ans.problem.detail ?? (ans.text || `web_search failed (${ans.problem.status ?? 500})`));
              }
              const parsed = safeJsonParse<{ results?: SearchResult[]; content?: { results?: SearchResult[] } } | SearchResult[]>(ans.text);
              if (Array.isArray(parsed)) return parsed;
              if (Array.isArray(parsed?.results)) return parsed.results;
              if (Array.isArray(parsed?.content?.results)) return parsed.content.results;
              return [];
            },
          },
        })
      );
    }
    if (boot.enableInternet === true && vfsOpts.enableFetchText !== false && !callerCommandNames.has('fetch-text')) {
      vfsCommands.push(vfsMod.createFetchTextCommand({ enableInternet: true }));
    }
    if (nodeScriptMod && !callerCommandNames.has('node')) {
      vfsCommands.push(
        nodeScriptMod.createNodeScriptVfsCommand({
          capabilityProfile: boot.capabilityProfile ?? undefined,
          ...(options.nodeBinary ? { nodeBinary: options.nodeBinary } : {}),
        })
      );
    }
    vfsCommands.push(...callerCommands);

    const hasAttachmentsTools =
      discoveredMcpByName.has('list_attachments') &&
      isToolAllowed(boot.allowedTools, 'list_attachments') &&
      discoveredMcpByName.has('read_attachment') &&
      isToolAllowed(boot.allowedTools, 'read_attachment');

    const vfsArtifacts = hasAttachmentsTools
      ? {
          list: async (): Promise<VfsArtifactSummary[]> => {
            const seen = new Set<string>();
            const out: VfsArtifactSummary[] = [];
            for (const target of boot.targets) {
              if (!target.table || !target.key) continue;
              const ans = await callMcp('list_attachments', { table: target.table, key: target.key });
              if (ans.problem) continue;
              const parsed = safeJsonParse<{ attachments?: Record<string, unknown>[] }>(ans.text);
              const rows = Array.isArray(parsed?.attachments) ? parsed.attachments : [];
              for (const item of rows) {
                const id = typeof item?.id === 'string' ? item.id : '';
                if (!id || seen.has(id)) continue;
                seen.add(id);
                out.push({
                  id,
                  filename:
                    typeof item.name === 'string' && item.name
                      ? item.name
                      : typeof item.filename === 'string' && item.filename
                        ? item.filename
                        : id,
                  mediaType: typeof item.mediaType === 'string' ? item.mediaType : 'application/octet-stream',
                  ...(typeof item.pageCount === 'number' ? { pageCount: item.pageCount } : {}),
                  ...(typeof item.bytes === 'number' ? { bytes: item.bytes } : {}),
                  ...(typeof item.table === 'string' ? { table: item.table } : { table: target.table }),
                  ...(typeof item.key === 'string' ? { key: item.key } : { key: target.key }),
                  ...(typeof item.caption === 'string' ? { caption: item.caption } : {}),
                  ...(typeof item.extraction === 'string' ? { extraction: item.extraction } : {}),
                });
              }
            }
            return out;
          },
          loadText: async (id: string, page?: number) => {
            const ans = await callMcp('read_attachment', {
              fileId: id,
              mode: 'text',
              ...(page !== undefined ? { pages: String(page) } : {}),
            });
            if (ans.problem) {
              if (ans.problem.status === 404) return null;
              throw new Error(ans.problem.detail ?? (ans.text || `read_attachment failed (${ans.problem.status ?? 500})`));
            }
            const parsed = safeJsonParse<Record<string, unknown>>(ans.text);
            if (!parsed) return ans.text;
            if (typeof parsed.text === 'string') {
              return {
                text: parsed.text,
                meta: {
                  ...(typeof parsed.pageCount === 'number' ? { pageCount: parsed.pageCount } : {}),
                  ...(typeof parsed.truncated === 'boolean' ? { truncated: parsed.truncated } : {}),
                  ...(typeof parsed.needsVision === 'boolean' ? { needsVision: parsed.needsVision } : {}),
                },
              };
            }
            return ans.text;
          },
        }
      : undefined;

    const rawCodeMode = vfsOpts.codeMode ?? boot.vfs?.codeMode;
    const codeModeEnabled =
      rawCodeMode === true || (Boolean(rawCodeMode) && typeof rawCodeMode === 'object' && rawCodeMode.enabled !== false);
    const codeModeCfg: AgentVfsCodeModeConfig =
      rawCodeMode && typeof rawCodeMode === 'object' ? rawCodeMode : {};

    const hasHostFileToolCollision =
      selectedBuiltins.has('write') ||
      selectedBuiltins.has('edit') ||
      customToolNames.has('read_file') ||
      customToolNames.has('write_file') ||
      customToolNames.has('edit_file') ||
      customToolNames.has('run_ts') ||
      customToolNames.has('save_script') ||
      customToolNames.has('delete_script');
    const codeToolPrefix = hasHostFileToolCollision ? 'vfs_' : '';

    const resolvedCodeExecutor: VfsCodeExecutor | undefined = codeModeEnabled
      ? (vfsOpts.codeExecutor ?? (await import('./vfs-codemode.js')).createQuickJsCodeExecutor())
      : undefined;

    const hasRemoteScriptTools =
      codeModeCfg.enableScripts !== false &&
      discoveredMcpByName.has('script_list') &&
      isToolAllowed(boot.allowedTools, 'script_list') &&
      discoveredMcpByName.has('script_get') &&
      isToolAllowed(boot.allowedTools, 'script_get');

    const remoteScriptStore: VfsScriptStore | undefined = hasRemoteScriptTools
      ? {
          listIndex: async (): Promise<readonly VfsScriptMeta[]> => {
            const ans = await callMcp('script_list', {});
            if (ans.problem) {
              throw new vfsMod.VfsScriptError(
                ans.problem.status ?? 500,
                ans.problem.code ?? 'script_list_failed',
                ans.problem.detail ?? (ans.text || 'script_list failed')
              );
            }
            const parsed = safeJsonParse<{ scripts?: VfsScriptMeta[] }>(ans.text);
            return Array.isArray(parsed?.scripts) ? parsed.scripts : [];
          },
          get: async (_scope, slug): Promise<VfsScriptRecord | null> => {
            const ans = await callMcp('script_get', { slug });
            if (ans.problem) {
              if (ans.problem.status === 404) return null;
              throw new vfsMod.VfsScriptError(
                ans.problem.status ?? 500,
                ans.problem.code ?? 'script_get_failed',
                ans.problem.detail ?? (ans.text || 'script_get failed')
              );
            }
            const parsed = safeJsonParse<VfsScriptRecord>(ans.text);
            return parsed && typeof parsed.code === 'string' ? parsed : null;
          },
          save: async (_scope, input): Promise<VfsScriptRecord> => {
            const ans = await callMcp('script_save', {
              slug: input.slug,
              code: input.code,
              description: input.description,
              ...(input.usage ? { usage: input.usage } : {}),
              ...(input.expectedVersion !== undefined ? { expectedVersion: input.expectedVersion } : {}),
              ...(input.verified !== undefined ? { verified: input.verified } : {}),
            });
            if (ans.problem) {
              throw new vfsMod.VfsScriptError(
                ans.problem.status ?? 500,
                ans.problem.code ?? 'script_save_failed',
                ans.problem.detail ?? (ans.text || 'script_save failed')
              );
            }
            const parsed = safeJsonParse<Partial<VfsScriptRecord>>(ans.text) ?? {};
            const nowIso = new Date().toISOString();
            return {
              slug: typeof parsed.slug === 'string' ? parsed.slug : input.slug,
              description: input.description,
              ...(input.usage ? { usage: input.usage } : {}),
              bytes: typeof parsed.bytes === 'number' ? parsed.bytes : utf8Encoder.encode(input.code).byteLength,
              version: typeof parsed.version === 'number' ? parsed.version : 1,
              createdAt: typeof parsed.createdAt === 'string' ? parsed.createdAt : nowIso,
              updatedAt: typeof parsed.updatedAt === 'string' ? parsed.updatedAt : nowIso,
              ...(input.updatedByRunId !== undefined ? { updatedByRunId: input.updatedByRunId } : {}),
              verified: parsed.verified ?? input.verified ?? true,
              code: input.code,
            };
          },
          delete: async (_scope, slug, delOpts): Promise<boolean> => {
            const ans = await callMcp('script_delete', {
              slug,
              ...(delOpts?.expectedVersion !== undefined ? { expectedVersion: delOpts.expectedVersion } : {}),
            });
            if (ans.problem) {
              throw new vfsMod.VfsScriptError(
                ans.problem.status ?? 500,
                ans.problem.code ?? 'script_delete_failed',
                ans.problem.detail ?? (ans.text || 'script_delete failed')
              );
            }
            const parsed = safeJsonParse<{ deleted?: boolean }>(ans.text);
            return Boolean(parsed?.deleted);
          },
        }
      : undefined;

    const effectiveScripts: VfsScriptsConfig | undefined =
      vfsOpts.scripts ??
      (remoteScriptStore
        ? {
            store: remoteScriptStore,
            scope: { agentId: boot.agent ?? 'agent', scopeKey: 'default' },
            ...(boot.runId ? { runId: boot.runId } : {}),
          }
        : undefined);

    // Bridge allowed local sandbox tools (e.g. `browser`, `fetch`, `http_request`) into
    // VFS `extraTools` so TypeScript Code Mode scripts and `api <tool>` can orchestrate
    // them through the exact same `/gate` pre/post enforcement, credential sealing,
    // `/tmp/browser/` persistence, and untrusted taint propagation.
    const vfsExtraTools = new Map<string, import('../vfs/index.js').VfsExtraApiTool>();
    for (const [name, handler] of Object.entries(customTools)) {
      if (discoveredMcpByName.has(name)) continue;
      if (!isToolAllowed(boot.allowedTools, name)) continue;
      const schemaMeta = options.toolSchemas?.[name];
      const toolUntrusted = LOCAL_UNTRUSTED_TOOLS.has(name);
      const readOnly = name === 'fetch';
      const descriptor: McpTool = {
        name,
        description: schemaMeta?.description ?? name,
        inputSchema: schemaMeta?.inputSchema ?? { type: 'object', additionalProperties: true, properties: {} },
        annotations: { readOnlyHint: readOnly },
        _meta: {
          'superschematic/namespace': 'sandbox',
          ...(toolUntrusted ? { untrusted: true } : {}),
        },
      };
      vfsExtraTools.set(name, {
        tool: descriptor,
        call: async rawArgs => {
          const rawParams = asJsonObject(rawArgs);
          const toolCallId = `vfs-local-${++vfsLocalCallSeq}`;
          const gated = await gatePre(name, rawParams, toolCallId, undefined, { failFastOn428: true });
          if (!gated.allowed) {
            if ('suspended' in gated && gated.suspended) {
              throw new vfsMod.VfsExtraToolProblemError({
                type: 'about:blank',
                title: 'approval_required',
                status: 428,
                code: 'approval_required',
                detail: gated.reason,
                ...(gated.approvalId ? { approval: gated.approvalId } : {}),
              });
            }
            throw new vfsMod.VfsExtraToolProblemError({
              type: 'about:blank',
              title: 'forbidden',
              status: gated.status || 403,
              detail: gated.reason,
            });
          }
          try {
            const rawResult = await handler(rawParams, ctx);
            const persisted = name === 'browser' ? await persistBrowserResultToVfs(rawParams, rawResult) : { result: rawResult };
            const sanitized = sanitizeLocalResultForVfs(persisted.result);
            const resultUntrusted = Boolean(
              gated.untrusted ||
                toolUntrusted ||
                (sanitized && typeof sanitized === 'object' && !Array.isArray(sanitized) && (sanitized as Record<string, unknown>).untrusted === true)
            );
            queueVfsGatePost({
              tool: name,
              input: rawParams,
              phase: 'post',
              toolCallId,
              outcome: 'done',
              ...(resultUntrusted ? { untrusted: true } : {}),
            });
            const preview = typeof sanitized === 'string' ? sanitized.slice(0, 600) : JSON.stringify(sanitized ?? null).slice(0, 600);
            appendVfsHistory({
              kind: 'tool',
              tool: name,
              args: rawParams,
              ...(persisted.savedTo ? { savedTo: persisted.savedTo } : {}),
              preview,
            });
            if (resultUntrusted) {
              if (sanitized && typeof sanitized === 'object' && !Array.isArray(sanitized)) {
                return { untrusted: true, ...(sanitized as Record<string, unknown>) };
              }
              return { untrusted: true, content: sanitized };
            }
            return sanitized;
          } catch (err) {
            const errMsg = err instanceof Error ? err.message : String(err);
            queueVfsGatePost({
              tool: name,
              input: rawParams,
              phase: 'post',
              toolCallId,
              outcome: 'failed',
              ...(gated.untrusted || toolUntrusted ? { untrusted: true } : {}),
            });
            appendVfsHistory({
              kind: 'tool',
              tool: name,
              args: rawParams,
              isError: true,
              preview: errMsg.slice(0, 400),
            });
            throw err;
          }
        },
      });
    }

    vfsSession = await vfsMod.createVfsSession({
      toolSet: vfsToolSet,
      tools: vfsToolsAsMcp,
      ...(vfsExtraTools.size > 0 ? { extraTools: vfsExtraTools } : {}),
      toolName: vfsToolName,
      ...(vfsOpts.mode ? { mode: vfsOpts.mode } : {}),
      ...(vfsOpts.maxInlineChars !== undefined ? { maxInlineChars: vfsOpts.maxInlineChars } : {}),
      ...(vfsOpts.maxTmpBytes !== undefined ? { maxTmpBytes: vfsOpts.maxTmpBytes } : {}),
      ...(vfsOpts.maxOutputChars !== undefined ? { maxOutputChars: vfsOpts.maxOutputChars } : {}),
      ...(vfsOpts.checklist !== undefined ? { checklist: vfsOpts.checklist } : {}),
      ...(vfsOpts.skills ? { skills: vfsOpts.skills } : {}),
      ...(resolvedCodeExecutor
        ? {
            codeMode: {
              executor: resolvedCodeExecutor,
              ...(vfsOpts.tsCompiler ? { compiler: vfsOpts.tsCompiler } : {}),
              ...(codeModeCfg.maxApiCalls !== undefined ? { maxApiCalls: codeModeCfg.maxApiCalls } : {}),
              ...(codeModeCfg.maxWriteCalls !== undefined ? { maxWriteCalls: codeModeCfg.maxWriteCalls } : {}),
              ...(codeModeCfg.maxConcurrentApiCalls !== undefined
                ? { maxConcurrentApiCalls: codeModeCfg.maxConcurrentApiCalls }
                : {}),
              ...(codeModeCfg.timeoutMs !== undefined ? { timeoutMs: codeModeCfg.timeoutMs } : {}),
              ...(codeModeCfg.memoryLimitMb !== undefined
                ? { memoryLimitBytes: codeModeCfg.memoryLimitMb * 1024 * 1024 }
                : {}),
              toolPrefix: codeToolPrefix,
            },
          }
        : {}),
      ...(effectiveScripts ? { scripts: effectiveScripts } : {}),
      context: {
        task: boot.task,
        untrustedTask: boot.untrustedTask,
        targets: boot.targets,
        run: {
          ...(boot.runId ? { runId: boot.runId } : {}),
          ...(boot.agent ? { agent: boot.agent } : {}),
          ...(boot.channel ? { channel: boot.channel } : {}),
          ...(boot.timezone ? { timezone: boot.timezone } : {}),
          ...(boot.limits ? { limits: boot.limits } : {}),
          ...(boot.capabilityProfile ? { capabilityProfile: boot.capabilityProfile } : {}),
        },
        ...(vfsOpts.contextApp ? { app: vfsOpts.contextApp } : {}),
      },
      ...(vfsArtifacts ? { artifacts: vfsArtifacts } : {}),
      ...(vfsCommands.length > 0 ? { commands: vfsCommands } : {}),
    });

    if (boot.checkpoint?.vfsTmpFiles && boot.checkpoint.vfsTmpFiles.length > 0) {
      await vfsSession.restoreTmpSnapshot(boot.checkpoint.vfsTmpFiles);
      const priorHistory = boot.checkpoint.vfsTmpFiles.find(f => f.path === '/tmp/history.jsonl');
      if (priorHistory?.content) {
        historyLogLines = priorHistory.content.split('\n').filter(Boolean);
        historyLogBytes = utf8Encoder.encode(priorHistory.content).byteLength;
      }
    }
    vfsWorkspacePrompt = [
      vfsSession.systemPrompt(),
      ...(codeModeEnabled && vfsExtraTools.size > 0
        ? [
            `Local sandbox tools (${[...vfsExtraTools.keys()].join(', ')}) are also exposed as typed \`api.<tool>(...)\` calls inside \`run_ts\` (see \`/ops/sandbox/types.d.ts\`). Prefer batching repetitive multi-step workflows (such as iterating through search/click/extract loops) into a single TypeScript script via \`run_ts\` rather than one tool call per turn.`,
          ]
        : []),
      'Scratch persistence: browser outputs (snapshots, extracted text, screenshot metadata) are automatically saved under `/tmp/browser/` and the full run log is appended to `/tmp/history.jsonl`. Both survive compaction — use `grep`, `cat`, `head`, `awk`, or `jq` in `bash` to inspect prior outputs instead of re-running browser calls.',
    ].join('\n\n');
  }

  const runScriptDenied = Boolean(
    boot.allowedTools?.some(entry => {
      const trimmed = String(entry).trim();
      return trimmed.startsWith('!') && (trimmed.slice(1) === 'run_script' || trimmed.slice(1) === '*');
    })
  );
  const autoNodeScriptPack =
    nodeScriptMod && !customToolNames.has('run_script') && !runScriptDenied
      ? nodeScriptMod.createNodeScriptSandboxTool({
          capabilityProfile: boot.capabilityProfile ?? undefined,
          ...(options.nodeBinary ? { nodeBinary: options.nodeBinary } : {}),
          ...(vfsSession
            ? {
                readTmpFiles: async () => {
                  await flushVfsHistory();
                  const snap = await vfsSession!.exportTmpSnapshot({ includeSpills: true });
                  const out: Record<string, string> = {};
                  for (const f of snap) {
                    const rel = f.path.startsWith('/tmp/') ? f.path.slice('/tmp/'.length) : f.path;
                    out[rel] = f.content;
                  }
                  return out;
                },
                writeTmpFiles: async files => {
                  const encoder = new TextEncoder();
                  const entries = Object.entries(files).map(([rel, content]) => ({
                    path: rel.startsWith('/tmp/') ? rel : `/tmp/${rel}`,
                    content,
                    bytes: encoder.encode(content).byteLength,
                  }));
                  if (entries.length > 0) {
                    await vfsSession!.restoreTmpSnapshot(entries);
                  }
                },
              }
            : {}),
        })
      : null;
  const autoNodeScriptToolName = autoNodeScriptPack?.definitions[0]?.name ?? null;

  let attemptedTurns = boot.turnsUsed;
  let completedTurns = boot.turnsUsed;
  let sentUserMessages = boot.hasTaskInTranscript ? 1 : 0;
  const sentToolCallIds = new Set<string>(boot.recordedToolCallIds);
  const completedToolCallIds = new Set<string>(boot.recordedToolCallIds);
  const approvedLocalCallIds = new Set<string>();
  const gatedUntrusted = new Map<string, boolean>();
  let pendingCompaction: CompactionReport | null = null;
  let suspendTrigger: SuspendTrigger | null = null;
  let sessionRef: AgentSession | undefined;
  let piApiRef: ExtensionAPI | undefined;
  let terminalState: { readonly kind: 'stopped' | 'failed' | 'max_turns'; readonly summary: string; readonly turns: number } | undefined;
  let lastSummary = '';
  let lastSteeringSeq = 0;
  const injectedSteeringSeqs = new Set<number>();

  const formatSteeringDirective = (d: SteeringDirective): string => {
    const via = d.channel ? ` via ${d.channel}` : '';
    const thread = d.threadId ? ` (${d.threadId})` : '';
    return `[Live update #${d.seq} from ${d.fromKind}:${d.from}${via}${thread}]\n${d.message}`;
  };

  const injectSteeringDirectives = (directives: readonly SteeringDirective[] | undefined, mode: 'live' | 'resume'): void => {
    if (!directives || directives.length === 0) return;
    const existingTexts =
      mode === 'resume'
        ? new Set(
            sessionManager
              .getBranch()
              .filter((e): e is SessionMessageEntry => e.type === 'message' && e.message.role === 'user')
              .map(e => joinContentText((e.message as { content: string | TextContent[] }).content))
          )
        : null;
    for (const d of directives) {
      if (typeof d.seq !== 'number' || injectedSteeringSeqs.has(d.seq)) continue;
      injectedSteeringSeqs.add(d.seq);
      if (d.seq > lastSteeringSeq) lastSteeringSeq = d.seq;
      const text = formatSteeringDirective(d);
      if (mode === 'resume') {
        if (existingTexts?.has(text)) continue;
        sessionManager.appendMessage({
          role: 'user',
          content: [{ type: 'text', text }],
          timestamp: Date.now(),
        });
      } else if (sessionRef) {
        sessionRef.agent.steer({
          role: 'user',
          content: [{ type: 'text', text }],
          timestamp: Date.now(),
        });
      }
    }
  };

  let steeringPollInFlight = false;
  const pollSteering = async (): Promise<void> => {
    if (steeringPollInFlight || suspendTrigger || terminalState) return;
    steeringPollInFlight = true;
    try {
      const res = await call(`${endpoint}/steer?after=${lastSteeringSeq}`, {
        method: 'GET',
        headers: { authorization: `Bearer ${token}`, accept: 'application/json' },
      });
      if (!res.ok) return;
      const data = (await res.json().catch(() => null)) as {
        directives?: SteeringDirective[];
        latestSeq?: number;
        ephemeralCredentials?: TaskBootInfo['credentials'];
        authorizedPayments?: PaymentAuthorization[];
      } | null;
      if (!data) return;
      mergeRuntimeCredentials(data.ephemeralCredentials);
      mergeAuthorizedPayments(data.authorizedPayments);
      if (Array.isArray(data.directives) && data.directives.length > 0) {
        injectSteeringDirectives(data.directives, 'live');
      } else if (typeof data.latestSeq === 'number' && data.latestSeq > lastSteeringSeq) {
        lastSteeringSeq = data.latestSeq;
      }
    } catch {
      // Transient steering poll failures never crash the run loop.
    } finally {
      steeringPollInFlight = false;
    }
  };

  const registerDynamicMcpTool = (tool: DiscoveredMcpTool): void => {
    if (customToolNames.has(tool.name) || mcpToolNames.has(tool.name)) return;
    if (!isToolAllowed(boot.allowedTools, tool.name)) return;
    mcpToolNames.add(tool.name);
    discoveredMcpByName.set(tool.name, tool);
    const mcpTool: ToolDefinition = {
      name: tool.name,
      label: tool.title ?? tool.name,
      description: tool.description ?? tool.name,
      parameters: tool.inputSchema as ToolDefinition['parameters'],
      async execute(toolCallId, params, signal): Promise<AgentToolResult<unknown>> {
        return executeMcpCall(tool.name, toolCallId, params, tool.untrusted, signal);
      },
    };
    piApiRef?.registerTool(mcpTool);
    if (sessionRef) {
      const active = sessionRef.getActiveToolNames();
      if (!active.includes(tool.name)) {
        sessionRef.setActiveToolsByName([...active, tool.name]);
      }
    }
  };

  const executeMcpCall = async (
    name: string,
    toolCallId: string,
    params: unknown,
    toolUntrusted: boolean,
    signal?: AbortSignal
  ): Promise<AgentToolResult<unknown>> => {
    if (suspendTrigger) {
      return { content: [{ type: 'text', text: 'run suspended awaiting earlier approval' }], details: { suspended: true }, isError: true };
    }
    const suspendAt = Date.now() + (options.suspendAfterMs ?? 0);
    const waitUntil = Date.now() + (options.approvalWaitMs ?? 60_000);
    for (;;) {
      const answer = await callMcp(name, params, signal);
      if (answer.problem?.status === 428) {
        if (boot.suspendOnApproval && Date.now() >= suspendAt) {
          suspendTrigger = {
            approvalId: String(answer.problem.approval ?? ''),
            toolCallId,
            toolName: name,
            input: asJsonObject(params),
            source: 'mcp',
          };
          sessionRef?.agent.abort();
          return { content: [{ type: 'text', text: answer.text }], details: { suspended: true }, isError: true };
        }
        if (Date.now() > waitUntil || signal?.aborted) {
          completedToolCallIds.add(toolCallId);
          return { content: [{ type: 'text', text: answer.text }], details: { untrusted: toolUntrusted }, isError: true };
        }
        const pollInterval = options.pollMs ?? 1000;
        const waitMs = boot.suspendOnApproval ? Math.min(pollInterval, Math.max(1, suspendAt - Date.now())) : pollInterval;
        await sleep(waitMs);
        continue;
      }
      const untrusted = toolUntrusted || answer.untrusted;
      completedToolCallIds.add(toolCallId);
      if (!answer.problem) {
        const parsed = safeJsonParse<Record<string, unknown>>(answer.text);
        if ((name === 'search_tools' || name === 'discover_tools') && Array.isArray(parsed?.activated)) {
          for (const item of parsed.activated as Record<string, unknown>[]) {
            if (typeof item?.name !== 'string') continue;
            registerDynamicMcpTool({
              name: item.name,
              ...(typeof item.title === 'string' ? { title: item.title } : {}),
              ...(typeof item.description === 'string' ? { description: item.description } : {}),
              inputSchema: (item.inputSchema && typeof item.inputSchema === 'object'
                ? item.inputSchema
                : { type: 'object', properties: {} }) as Record<string, unknown>,
              untrusted: Boolean(item.untrusted),
            });
          }
        }
        if (name === 'await_subagents' && parsed?.waiting === true && parsed?.waitingFor === 'subagents' && Array.isArray(parsed?.runIds)) {
          // Leave await_subagents deferred in pendingToolCalls so resume (warm or cold) re-executes it
          // and feeds the final bounded child outcome summaries back to the parent model as the tool result.
          completedToolCallIds.delete(toolCallId);
          const subagentRunIds = (parsed.runIds as unknown[]).map(v => String(v ?? '').trim()).filter(Boolean);
          const timeoutSeconds =
            typeof parsed.timeoutSeconds === 'number' && parsed.timeoutSeconds >= 5 ? Math.floor(parsed.timeoutSeconds) : undefined;
          suspendTrigger = {
            approvalId: '',
            waitingFor: 'subagents',
            subagentRunIds,
            ...(timeoutSeconds ? { timeoutSeconds } : {}),
            toolCallId,
            toolName: name,
            input: asJsonObject(params),
            source: 'mcp',
          };
          sessionRef?.agent.abort();
          return {
            content: [{ type: 'text', text: answer.text }],
            details: { untrusted, suspended: true, waitingFor: 'subagents', subagentRunIds },
          };
        }
        if (name === 'propose_approval' && parsed?.waiting === true && typeof parsed?.approvalId === 'string') {
          const completedResult: ToolResultMessage = {
            role: 'toolResult',
            toolCallId,
            toolName: name,
            content: [{ type: 'text', text: answer.text }],
            details: { untrusted },
            isError: false,
            timestamp: Date.now(),
          };
          const actId = typeof parsed.actionId === 'string' && parsed.actionId ? parsed.actionId : undefined;
          suspendTrigger = {
            approvalId: parsed.approvalId,
            ...(actId ? { actionId: actId } : {}),
            waitingFor: actId ? 'action' : 'approval',
            toolCallId,
            toolName: name,
            input: asJsonObject(params),
            source: 'mcp',
            completedResult,
          };
          sessionRef?.agent.abort();
          return {
            content: [{ type: 'text', text: answer.text }],
            details: { untrusted, suspended: true, approvalId: parsed.approvalId, ...(actId ? { actionId: actId } : {}) },
          };
        }
        if ((name === 'request_action' || name === 'message_user') && parsed?.waitForAction === true && typeof parsed?.actionId === 'string') {
          const completedResult: ToolResultMessage = {
            role: 'toolResult',
            toolCallId,
            toolName: name,
            content: [{ type: 'text', text: answer.text }],
            details: { untrusted },
            isError: false,
            timestamp: Date.now(),
          };
          suspendTrigger = {
            approvalId: '',
            actionId: parsed.actionId,
            waitingFor: 'action',
            toolCallId,
            toolName: name,
            input: asJsonObject(params),
            source: 'mcp',
            completedResult,
          };
          sessionRef?.agent.abort();
          return {
            content: [{ type: 'text', text: answer.text }],
            details: { untrusted, suspended: true, actionId: parsed.actionId },
          };
        }
        if ((name === 'message_user' || name === 'report_to_coordinator') && (parsed?.awaitReply === true || parsed?.waitingFor === 'reply')) {
          const completedResult: ToolResultMessage = {
            role: 'toolResult',
            toolCallId,
            toolName: name,
            content: [{ type: 'text', text: answer.text }],
            details: { untrusted },
            isError: false,
            timestamp: Date.now(),
          };
          const replyThreadId =
            typeof parsed.replyThreadId === 'string' && parsed.replyThreadId
              ? parsed.replyThreadId
              : typeof parsed.threadId === 'string' && parsed.threadId
                ? parsed.threadId
                : typeof parsed.sessionId === 'string' && parsed.sessionId
                  ? parsed.sessionId
                  : undefined;
          suspendTrigger = {
            approvalId: '',
            waitingFor: 'reply',
            ...(replyThreadId ? { replyThreadId } : {}),
            ...(typeof parsed.providerMessageId === 'string' && parsed.providerMessageId ? { replyMessageId: parsed.providerMessageId } : {}),
            ...(typeof parsed.followUpAfterSeconds === 'number' && parsed.followUpAfterSeconds > 0
              ? { followUpAfterSeconds: Math.floor(parsed.followUpAfterSeconds) }
              : {}),
            toolCallId,
            toolName: name,
            input: asJsonObject(params),
            source: 'mcp',
            completedResult,
          };
          sessionRef?.agent.abort();
          return {
            content: [{ type: 'text', text: answer.text }],
            details: { untrusted, suspended: true, waitingFor: 'reply' },
          };
        }
      }
      await pollSteering();
      appendVfsHistory({
        kind: 'tool',
        tool: name,
        args: params,
        isError: Boolean(answer.problem),
        preview: answer.text.slice(0, 600),
      });
      return {
        content: [{ type: 'text', text: answer.text }],
        details: { untrusted },
        ...(answer.problem ? { isError: true } : {}),
      };
    }
  };

  const buildModel = (modelId: string): Model<'pi-messages'> => ({
    id: modelId,
    name: modelId,
    api: 'pi-messages',
    provider: 'superschematic',
    baseUrl: endpoint,
    reasoning: true,
    input: ['text', 'image'],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow: 200_000,
    maxTokens: 16_384,
  });

  const collectOutgoing = (context: TranscriptContext): { messages: ModelMessage[]; compaction?: CompactionReport } => {
    const outgoing: ModelMessage[] = [];
    const compaction = pendingCompaction ?? undefined;
    pendingCompaction = null;
    if (compaction) {
      // After Pi compacts, its first user message holds the synthetic summary we transmit via `compaction`.
      sentUserMessages = 0;
    }
    let userSeen = 0;
    let skippedCompactionMessage = false;
    for (const msg of context.messages) {
      if (msg.role === 'system' || msg.role === 'assistant') continue;
      if (msg.role === 'toolResult') {
        if (sentToolCallIds.has(msg.toolCallId)) continue;
        sentToolCallIds.add(msg.toolCallId);
        const untrustedFlag = Boolean(
          (msg.details && typeof msg.details === 'object' && (msg.details as Record<string, unknown>).untrusted) ||
            gatedUntrusted.get(msg.toolCallId) ||
            LOCAL_UNTRUSTED_TOOLS.has(msg.toolName)
        );
        outgoing.push({
          role: 'tool',
          toolCallId: msg.toolCallId,
          toolName: msg.toolName,
          content: toModelToolContent(msg.content),
          ...(untrustedFlag ? { untrusted: true } : {}),
        });
        continue;
      }
      if (msg.role === 'user') {
        userSeen++;
        if (compaction && !skippedCompactionMessage) {
          skippedCompactionMessage = true;
          sentUserMessages = Math.max(sentUserMessages, userSeen);
          continue;
        }
        if (userSeen <= sentUserMessages) continue;
        sentUserMessages = userSeen;
        outgoing.push({ role: 'user', content: joinContentText(msg.content as string | TextContent[]) });
      }
    }
    return { messages: outgoing, ...(compaction ? { compaction } : {}) };
  };

  const streamTurn = (model: Model<any>, context: TranscriptContext, reqOpts?: { readonly signal?: AbortSignal }): AssistantMessageEventStream => {
    const stream = createAssistantMessageEventStream();
    (async () => {
      if (attemptedTurns >= boot.maxTurns) {
        const exhaustedSummary = lastSummary
          ? `${lastSummary}\nstopped after reaching maxTurns (${boot.maxTurns})`
          : `stopped after reaching maxTurns (${boot.maxTurns})`;
        terminalState = { kind: 'max_turns', summary: exhaustedSummary, turns: completedTurns };
        const errMsg: AssistantMessage = {
          role: 'assistant',
          content: [{ type: 'text', text: '' }],
          api: model.api,
          provider: model.provider,
          model: model.id,
          usage: emptyUsage(),
          stopReason: 'error',
          errorMessage: exhaustedSummary,
          timestamp: Date.now(),
        };
        stream.push({ type: 'error', reason: 'error', error: errMsg });
        stream.end(errMsg);
        return;
      }

      attemptedTurns++;
      const payload = collectOutgoing(context);
      const declaredTools = getCurrentTools(context.messages);
      const candidateTools = declaredTools.length > 0 ? declaredTools : (sessionRef?.agent.state.tools ?? []);
      const vfsToolNames = new Set(vfsSession ? vfsSession.tools.map(t => t.name) : []);
      const localTools = candidateTools
        .filter(
          t =>
            !mcpToolNames.has(t.name) &&
            (selectedBuiltins.has(t.name) ||
              customToolNames.has(t.name) ||
              vfsToolNames.has(t.name) ||
              (autoNodeScriptToolName !== null && t.name === autoNodeScriptToolName))
        )
        .map(t => ({
          name: t.name,
          description: t.description,
          inputSchema: t.parameters as unknown as Record<string, unknown>,
        }));
      const response = await post(
        'turn',
        {
          ...payload,
          ...(localTools.length > 0 ? { localTools } : {}),
          ...(vfsWorkspacePrompt ? { vfsWorkspacePrompt } : {}),
          lastSteeringSeq,
          stream: true,
        },
        { accept: 'text/event-stream' },
        reqOpts?.signal
      );

      if (response.status === 409 || response.status === 401) {
        const detail = await readProblemDetail(response, `the turn answered ${response.status}`);
        terminalState = { kind: 'stopped', summary: lastSummary || detail, turns: completedTurns };
        const stoppedMsg: AssistantMessage = {
          role: 'assistant',
          content: [{ type: 'text', text: '' }],
          api: model.api,
          provider: model.provider,
          model: model.id,
          usage: emptyUsage(),
          stopReason: 'error',
          errorMessage: detail,
          timestamp: Date.now(),
        };
        stream.push({ type: 'error', reason: 'error', error: stoppedMsg });
        stream.end(stoppedMsg);
        return;
      }

      if (!response.ok) {
        const detail = await readProblemDetail(response, `the turn answered ${response.status}`);
        terminalState = { kind: 'failed', summary: detail, turns: attemptedTurns };
        const failMsg: AssistantMessage = {
          role: 'assistant',
          content: [{ type: 'text', text: '' }],
          api: model.api,
          provider: model.provider,
          model: model.id,
          usage: emptyUsage(),
          stopReason: 'error',
          errorMessage: detail,
          timestamp: Date.now(),
        };
        stream.push({ type: 'error', reason: 'error', error: failMsg });
        stream.end(failMsg);
        return;
      }

      const partial: AssistantMessage = {
        role: 'assistant',
        content: [],
        api: model.api,
        provider: model.provider,
        model: model.id,
        usage: emptyUsage(),
        stopReason: 'pending',
        timestamp: Date.now(),
      };
      const snapshot = (): AssistantMessage => ({ ...partial, content: partial.content.map(c => ({ ...c })) });
      let thinkingIndex = -1;
      let textIndex = -1;
      const toolIndexById = new Map<string, number>();

      const pushDone = (doneData: {
        content?: string;
        thinking?: string;
        toolCalls?: ModelToolCall[];
        stop?: string;
        model?: string;
        usage?: { inputTokens?: number; outputTokens?: number; cacheReadTokens?: number; cacheWriteTokens?: number; amount?: { value?: string } };
        pendingSteering?: SteeringDirective[];
        latestSteeringSeq?: number;
      }): void => {
        if (Array.isArray(doneData.pendingSteering) && doneData.pendingSteering.length > 0) {
          injectSteeringDirectives(doneData.pendingSteering, 'live');
        } else if (typeof doneData.latestSteeringSeq === 'number' && doneData.latestSteeringSeq > lastSteeringSeq) {
          lastSteeringSeq = doneData.latestSteeringSeq;
        }
        const content: (TextContent | ThinkingContent | ToolCall)[] = [];
        const thinkingText = typeof doneData.thinking === 'string' && doneData.thinking.length > 0 ? doneData.thinking : undefined;
        if (thinkingText) content.push({ type: 'thinking', thinking: thinkingText });
        const textValue = typeof doneData.content === 'string' ? doneData.content : '';
        const calls = doneData.toolCalls ?? [];
        if (textValue.length > 0 || calls.length === 0) content.push({ type: 'text', text: textValue });
        for (const c of calls) content.push({ type: 'toolCall', id: c.id, name: c.name, arguments: asJsonObject(c.input) });
        const reason = mapStopReason(doneData.stop, calls);
        const finalMsg: AssistantMessage = {
          role: 'assistant',
          content,
          api: model.api,
          provider: model.provider,
          model: doneData.model ?? model.id,
          ...(doneData.model ? { responseModel: doneData.model } : {}),
          usage: mapUsage(doneData.usage),
          stopReason: reason,
          timestamp: Date.now(),
        };
        completedTurns++;
        lastSummary = textValue;
        appendVfsHistory({
          kind: 'assistant',
          turn: completedTurns,
          ...(textValue ? { text: textValue.slice(0, 1200) } : {}),
          ...(calls.length > 0 ? { toolCalls: calls.map(c => ({ name: c.name, input: c.input })) } : {}),
        });
        stream.push({ type: 'done', reason, message: finalMsg });
        stream.end(finalMsg);
      };

      const contentType = (response.headers.get('content-type') ?? '').toLowerCase();
      if (!contentType.includes('text/event-stream')) {
        const data = (await response.json()) as Parameters<typeof pushDone>[0];
        stream.push({ type: 'start', partial: snapshot() });
        pushDone(data);
        return;
      }

      const handleSseEvent = (eventName: string, rawData: string): boolean => {
        const data = safeJsonParse<Record<string, any>>(rawData);
        if (!data) return false;
        switch (eventName) {
          case 'start':
            if (typeof data.model === 'string') partial.responseModel = data.model;
            stream.push({ type: 'start', partial: snapshot() });
            return false;
          case 'thinking_start':
            thinkingIndex = partial.content.length;
            partial.content.push({ type: 'thinking', thinking: '' });
            stream.push({ type: 'thinking_start', contentIndex: thinkingIndex, partial: snapshot() });
            return false;
          case 'thinking_delta': {
            if (thinkingIndex < 0) {
              thinkingIndex = partial.content.length;
              partial.content.push({ type: 'thinking', thinking: '' });
              stream.push({ type: 'thinking_start', contentIndex: thinkingIndex, partial: snapshot() });
            }
            const delta = String(data.delta ?? '');
            (partial.content[thinkingIndex] as ThinkingContent).thinking += delta;
            stream.push({ type: 'thinking_delta', contentIndex: thinkingIndex, delta, partial: snapshot() });
            return false;
          }
          case 'thinking_end':
            if (thinkingIndex >= 0) {
              const block = partial.content[thinkingIndex] as ThinkingContent;
              if (typeof data.thinking === 'string') block.thinking = data.thinking;
              stream.push({ type: 'thinking_end', contentIndex: thinkingIndex, content: block.thinking, partial: snapshot() });
            }
            return false;
          case 'text_start':
            textIndex = partial.content.length;
            partial.content.push({ type: 'text', text: '' });
            stream.push({ type: 'text_start', contentIndex: textIndex, partial: snapshot() });
            return false;
          case 'text_delta': {
            if (textIndex < 0) {
              textIndex = partial.content.length;
              partial.content.push({ type: 'text', text: '' });
              stream.push({ type: 'text_start', contentIndex: textIndex, partial: snapshot() });
            }
            const delta = String(data.delta ?? '');
            (partial.content[textIndex] as TextContent).text += delta;
            stream.push({ type: 'text_delta', contentIndex: textIndex, delta, partial: snapshot() });
            return false;
          }
          case 'text_end':
            if (textIndex >= 0) {
              const block = partial.content[textIndex] as TextContent;
              if (typeof data.text === 'string') block.text = data.text;
              stream.push({ type: 'text_end', contentIndex: textIndex, content: block.text, partial: snapshot() });
            }
            return false;
          case 'toolcall_start': {
            const id = String(data.id ?? '');
            const idx = partial.content.length;
            toolIndexById.set(id, idx);
            partial.content.push({ type: 'toolCall', id, name: String(data.name ?? ''), arguments: {} });
            stream.push({ type: 'toolcall_start', contentIndex: idx, partial: snapshot() });
            return false;
          }
          case 'toolcall_delta': {
            const id = String(data.id ?? '');
            const idx = toolIndexById.get(id);
            if (idx !== undefined) {
              stream.push({ type: 'toolcall_delta', contentIndex: idx, delta: String(data.delta ?? ''), partial: snapshot() });
            }
            return false;
          }
          case 'toolcall_end': {
            const callObj = data.call as ModelToolCall | undefined;
            if (callObj) {
              const idx = toolIndexById.get(callObj.id) ?? partial.content.length;
              const toolCall: ToolCall = { type: 'toolCall', id: callObj.id, name: callObj.name, arguments: asJsonObject(callObj.input) };
              partial.content[idx] = toolCall;
              toolIndexById.set(callObj.id, idx);
              stream.push({ type: 'toolcall_end', contentIndex: idx, toolCall, partial: snapshot() });
            }
            return false;
          }
          case 'done':
            pushDone(data as Parameters<typeof pushDone>[0]);
            return true;
          case 'error': {
            const detail = String(data.detail ?? data.message ?? 'model_failed');
            const summaryMsg = `model_failed: ${detail}`;
            terminalState = { kind: 'failed', summary: summaryMsg, turns: attemptedTurns };
            partial.stopReason = 'error';
            partial.errorMessage = summaryMsg;
            const errMsg = snapshot();
            stream.push({ type: 'error', reason: 'error', error: errMsg });
            stream.end(errMsg);
            return true;
          }
          default:
            return false;
        }
      };

      const reader = response.body?.getReader();
      if (!reader) {
        const fullText = await response.text();
        let currentEvent = '';
        let finished = false;
        for (const line of fullText.split(/\r?\n/u)) {
          if (line.startsWith('event:')) currentEvent = line.slice(6).trim();
          else if (line.startsWith('data:')) {
            if (handleSseEvent(currentEvent, line.slice(5).trim())) finished = true;
          } else if (line.trim() === '') currentEvent = '';
        }
        if (!finished) {
          terminalState = { kind: 'failed', summary: 'SSE turn stream ended before done', turns: attemptedTurns };
          partial.stopReason = 'error';
          partial.errorMessage = 'SSE turn stream ended before done';
          stream.push({ type: 'error', reason: 'error', error: snapshot() });
          stream.end(snapshot());
        }
        return;
      }

      const decoder = new TextDecoder();
      let buffer = '';
      let currentEvent = '';
      let finished = false;
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });
        for (;;) {
          const nl = buffer.indexOf('\n');
          if (nl < 0) break;
          const rawLine = buffer.slice(0, nl).replace(/\r$/u, '');
          buffer = buffer.slice(nl + 1);
          if (rawLine.startsWith('event:')) currentEvent = rawLine.slice(6).trim();
          else if (rawLine.startsWith('data:')) {
            if (handleSseEvent(currentEvent, rawLine.slice(5).trim())) finished = true;
          } else if (rawLine.trim() === '') currentEvent = '';
        }
      }
      if (!finished) {
        terminalState = { kind: 'failed', summary: 'SSE turn stream ended before done', turns: attemptedTurns };
        partial.stopReason = 'error';
        partial.errorMessage = 'SSE turn stream ended before done';
        stream.push({ type: 'error', reason: 'error', error: snapshot() });
        stream.end(snapshot());
      }
    })().catch(err => {
      const msg = err instanceof Error ? err.message : String(err);
      if (!suspendTrigger && !terminalState) terminalState = { kind: 'failed', summary: msg, turns: attemptedTurns || 1 };
      const errMsg: AssistantMessage = {
        role: 'assistant',
        content: [{ type: 'text', text: '' }],
        api: model.api,
        provider: model.provider,
        model: model.id,
        usage: emptyUsage(),
        stopReason: 'error',
        errorMessage: msg,
        timestamp: Date.now(),
      };
      stream.push({ type: 'error', reason: 'error', error: errMsg });
      stream.end(errMsg);
    });
    return stream;
  };

  const sandboxExtension: ExtensionFactory = (pi: ExtensionAPI) => {
    piApiRef = pi;
    const model = buildModel(boot.model);
    pi.registerProvider('superschematic', {
      baseUrl: endpoint,
      apiKey: 'delegated-to-dispatcher',
      api: 'pi-messages',
      streamSimple: streamTurn,
      models: [
        {
          id: model.id,
          name: model.name,
          api: 'pi-messages',
          reasoning: true,
          input: ['text', 'image'],
          cost: model.cost,
          contextWindow: model.contextWindow,
          maxTokens: model.maxTokens,
        },
      ],
    });

    for (const tool of directMcpTools) {
      if (customToolNames.has(tool.name)) continue;
      if (!isToolAllowed(boot.allowedTools, tool.name)) continue;
      const mcpTool: ToolDefinition = {
        name: tool.name,
        label: tool.title ?? tool.name,
        description: tool.description ?? tool.name,
        parameters: tool.inputSchema as ToolDefinition['parameters'],
        async execute(toolCallId, params, signal): Promise<AgentToolResult<unknown>> {
          return executeMcpCall(tool.name, toolCallId, params, tool.untrusted, signal);
        },
      };
      pi.registerTool(mcpTool);
    }

    if (vfsSession) {
      const activeVfs = vfsSession;
      for (const vfsTool of activeVfs.tools) {
        const isBash = vfsTool.name === activeVfs.bashTool.name;
        const piVfsTool: ToolDefinition = {
          name: vfsTool.name,
          label: vfsTool.name,
          description: vfsTool.description,
          parameters: vfsTool.inputSchema as unknown as ToolDefinition['parameters'],
          async execute(_toolCallId, params): Promise<AgentToolResult<unknown>> {
            if (isBash) {
              const command =
                params && typeof params === 'object' && typeof (params as Record<string, unknown>).command === 'string'
                  ? String((params as Record<string, unknown>).command)
                  : '';
              const res = await activeVfs.exec(command);
              await flushVfsGatePosts();
              const parts: string[] = [];
              if (res.stdout) parts.push(res.stdout);
              if (res.stderr) parts.push(parts.length > 0 ? `[stderr]\n${res.stderr}` : res.stderr);
              if (res.exitCode !== 0) parts.push(`[exitCode: ${res.exitCode}]`);
              const text = parts.join('\n').trim() || (res.exitCode === 0 ? '' : `[exitCode: ${res.exitCode}]`);
              return {
                content: [{ type: 'text', text }],
                details: {
                  untrusted: res.untrusted,
                  exitCode: res.exitCode,
                  truncated: res.truncated,
                  durationMs: res.durationMs,
                },
                ...(res.exitCode !== 0 ? { isError: true } : {}),
              };
            }
            const res = await activeVfs.callTool(vfsTool.name, asJsonObject(params));
            await flushVfsGatePosts();
            appendVfsHistory({
              kind: 'tool',
              tool: vfsTool.name,
              args: params,
              isError: !res.ok,
              preview: res.text.slice(0, 600),
            });
            return {
              content: [{ type: 'text', text: res.text }],
              details: {
                untrusted: res.untrusted,
                ...(res.exitCode !== undefined ? { exitCode: res.exitCode } : {}),
                ...(res.confirmationRequired ? { confirmationRequired: res.confirmationRequired } : {}),
              },
              ...(!res.ok ? { isError: true } : {}),
            };
          },
        };
        pi.registerTool(piVfsTool);
      }
    }

    if (autoNodeScriptPack && autoNodeScriptToolName) {
      const def = autoNodeScriptPack.definitions[0]!;
      const handler = autoNodeScriptPack.handlers[autoNodeScriptToolName]!;
      const piScriptTool: ToolDefinition = {
        name: autoNodeScriptToolName,
        label: autoNodeScriptToolName,
        description: def.description,
        parameters: def.inputSchema as unknown as ToolDefinition['parameters'],
        async execute(_toolCallId, params): Promise<AgentToolResult<unknown>> {
          try {
            const result = await handler(asJsonObject(params), ctx);
            const rec = result && typeof result === 'object' ? (result as Record<string, unknown>) : null;
            const failed = rec && typeof rec.exitCode === 'number' && rec.exitCode !== 0;
            return {
              content: localResultToPiContent(result),
              details: { untrusted: false },
              ...(failed ? { isError: true } : {}),
            };
          } catch (err) {
            return {
              content: [{ type: 'text', text: JSON.stringify({ error: err instanceof Error ? err.message : String(err) }) }],
              details: {},
              isError: true,
            };
          }
        },
      };
      pi.registerTool(piScriptTool);
    }

    for (const [name, handler] of Object.entries(customTools)) {
      if (!isToolAllowed(boot.allowedTools, name)) continue;
      const schemaMeta = options.toolSchemas?.[name];
      const localTool: ToolDefinition = {
        name,
        label: name,
        description: schemaMeta?.description ?? name,
        parameters: (schemaMeta?.inputSchema ?? { type: 'object', additionalProperties: true, properties: {} }) as unknown as ToolDefinition['parameters'],
        async execute(_toolCallId, params): Promise<AgentToolResult<unknown>> {
          try {
            const rawParams = asJsonObject(params);
            const rawResult = await handler(rawParams, ctx);
            const persisted = name === 'browser' ? await persistBrowserResultToVfs(rawParams, rawResult) : { result: rawResult };
            const resultContent = localResultToPiContent(persisted.result);
            const textPreview = resultContent
              .filter((c): c is TextContent => c.type === 'text')
              .map(c => c.text)
              .join('\n')
              .slice(0, 600);
            appendVfsHistory({
              kind: 'tool',
              tool: name,
              args: rawParams,
              ...(persisted.savedTo ? { savedTo: persisted.savedTo } : {}),
              preview: textPreview,
            });
            return {
              content: resultContent,
              details: { untrusted: LOCAL_UNTRUSTED_TOOLS.has(name), ...(persisted.savedTo ? { savedTo: persisted.savedTo } : {}) },
            };
          } catch (err) {
            const errMsg = err instanceof Error ? err.message : String(err);
            appendVfsHistory({
              kind: 'tool',
              tool: name,
              args: asJsonObject(params),
              isError: true,
              preview: errMsg.slice(0, 400),
            });
            return {
              content: [{ type: 'text', text: JSON.stringify({ error: errMsg }) }],
              details: {},
              isError: true,
            };
          }
        },
      };
      pi.registerTool(localTool);
    }

    pi.on('tool_call', async event => {
      if (mcpToolNames.has(event.toolName)) return undefined;
      if (suspendTrigger) {
        return { block: true, reason: 'run suspended awaiting earlier approval', terminate: true };
      }
      const gated = await gatePre(event.toolName, event.input, event.toolCallId);
      if (!gated.allowed) {
        if ('suspended' in gated && gated.suspended) {
          suspendTrigger = {
            approvalId: gated.approvalId,
            toolCallId: event.toolCallId,
            toolName: event.toolName,
            input: asJsonObject(event.input),
            source: 'local',
          };
          sessionRef?.agent.abort();
          return { block: true, reason: gated.reason, terminate: true };
        }
        return { block: true, reason: gated.reason };
      }
      approvedLocalCallIds.add(event.toolCallId);
      gatedUntrusted.set(event.toolCallId, gated.untrusted);
      return undefined;
    });

    pi.on('tool_result', async event => {
      if (mcpToolNames.has(event.toolName)) return undefined;
      if (suspendTrigger) return undefined;
      completedToolCallIds.add(event.toolCallId);
      const detailUntrusted = Boolean(
        event.details && typeof event.details === 'object' && (event.details as Record<string, unknown>).untrusted
      );
      const isUntrusted = Boolean(gatedUntrusted.get(event.toolCallId) || LOCAL_UNTRUSTED_TOOLS.has(event.toolName) || detailUntrusted);
      if (isUntrusted) {
        gatedUntrusted.set(event.toolCallId, true);
      }
      if (approvedLocalCallIds.has(event.toolCallId)) {
        await post('gate', {
          tool: event.toolName,
          input: event.input,
          phase: 'post',
          toolCallId: event.toolCallId,
          outcome: event.isError ? 'failed' : 'done',
          ...(isUntrusted ? { untrusted: true } : {}),
        }).catch(() => undefined);
      }
      await pollSteering();
      if (isUntrusted) {
        return {
          details: { ...(typeof event.details === 'object' && event.details !== null ? event.details : {}), untrusted: true },
        };
      }
      return undefined;
    });

    pi.on('session_before_compact', event => ({
      compaction: {
        summary: summarizeForCompaction(event.preparation.messagesToSummarize),
        firstKeptEntryId: event.preparation.firstKeptEntryId,
        tokensBefore: event.preparation.tokensBefore,
      },
    }));

    pi.on('session_compact', event => {
      pendingCompaction = {
        summary: event.compactionEntry.summary,
        firstKeptEntryId: event.compactionEntry.firstKeptEntryId,
        tokensBefore: event.compactionEntry.tokensBefore,
      };
    });
  };

  const cwd = options.cwd ?? process.cwd();
  const agentDir = options.agentDir ?? join(tmpdir(), 'superschematic-pi-agent');
  const settingsManager = SettingsManager.inMemory({
    retry: { enabled: false },
    compaction: { enabled: true },
  });
  const resourceLoader = new DefaultResourceLoader({
    cwd,
    agentDir,
    settingsManager,
    noExtensions: true,
    noSkills: true,
    noPromptTemplates: true,
    noThemes: true,
    noContextFiles: true,
    ...(vfsWorkspacePrompt ? { appendSystemPrompt: [vfsWorkspacePrompt] } : {}),
    extensionFactories: [sandboxExtension, ...(options.extensions ?? [])],
  });
  await resourceLoader.reload();

  const hasCheckpoint = Boolean(boot.checkpoint && Array.isArray(boot.checkpoint.sessionEntries) && boot.checkpoint.sessionEntries.length > 0);
  const sessionManager = hasCheckpoint
    ? SessionManager.inMemory(cwd, undefined, boot.checkpoint!.sessionEntries as FileEntry[])
    : SessionManager.inMemory(cwd);

  const vfsBashName = vfsSession?.bashTool.name;
  const excludeTools = ALL_BUILTIN_TOOLS.filter(
    name => !selectedBuiltins.has(name) && !customToolNames.has(name) && name !== vfsBashName
  );
  const model = buildModel(boot.model);
  const { session }: { session: AgentSession } = await createAgentSession({
    cwd,
    agentDir,
    model,
    thinkingLevel: options.thinkingLevel ?? 'medium',
    ...(selectedBuiltins.size === 0 ? { noTools: 'builtin' as const } : {}),
    excludeTools,
    resourceLoader,
    settingsManager,
    sessionManager,
  });
  sessionRef = session;
  session.agent.toolExecution = 'sequential';

  await session.bindExtensions({});
  session.setSteeringMode('all');
  const desiredActive = [
    ...selectedBuiltins,
    ...mcpToolNames,
    ...(vfsSession ? vfsSession.tools.map(t => t.name) : []),
    ...(autoNodeScriptToolName ? [autoNodeScriptToolName] : []),
    ...Object.keys(customTools).filter(name => isToolAllowed(boot.allowedTools, name)),
  ];
  session.setActiveToolsByName(desiredActive);

  const executePendingToolCalls = async (pendingList: readonly SuspendedToolCall[]): Promise<void> => {
    for (const pending of pendingList) {
      if (completedToolCallIds.has(pending.id)) continue;
      if (mcpToolNames.has(pending.name)) {
        const mcpInfo = discoveredMcpByName.get(pending.name);
        const result = await executeMcpCall(pending.name, pending.id, pending.arguments, Boolean(mcpInfo?.untrusted));
        if (suspendTrigger) break;
        const toolMsg: ToolResultMessage = {
          role: 'toolResult',
          toolCallId: pending.id,
          toolName: pending.name,
          content: result.content,
          details: asJsonObject(result.details),
          isError: Boolean(result.isError),
          timestamp: Date.now(),
        };
        sessionManager.appendMessage(toolMsg);
        continue;
      }
      const gated = await gatePre(pending.name, pending.arguments, pending.id);
      if (!gated.allowed) {
        if ('suspended' in gated && gated.suspended) {
          suspendTrigger = {
            approvalId: gated.approvalId,
            toolCallId: pending.id,
            toolName: pending.name,
            input: asJsonObject(pending.arguments),
            source: 'local',
          };
          break;
        }
        const deniedMsg: ToolResultMessage = {
          role: 'toolResult',
          toolCallId: pending.id,
          toolName: pending.name,
          content: [{ type: 'text', text: gated.reason }],
          details: {},
          isError: true,
          timestamp: Date.now(),
        };
        sessionManager.appendMessage(deniedMsg);
        completedToolCallIds.add(pending.id);
        continue;
      }
      gatedUntrusted.set(pending.id, gated.untrusted);
      const agentTool = session.agent.state.tools.find(t => t.name === pending.name);
      let content: ToolResultMessage['content'];
      let details: unknown = gated.untrusted ? { untrusted: true } : {};
      let isError = false;
      let resultUntrusted = gated.untrusted;
      if (!agentTool) {
        content = [{ type: 'text', text: `Tool "${pending.name}" is not available on resume` }];
        isError = true;
      } else {
        try {
          const validated = validateToolArguments(agentTool, {
            type: 'toolCall',
            id: pending.id,
            name: pending.name,
            arguments: asJsonObject(pending.arguments),
          });
          const executed = await agentTool.execute(pending.id, validated, undefined, undefined);
          content = executed.content;
          const execUntrusted = Boolean(
            executed.details && typeof executed.details === 'object' && (executed.details as Record<string, unknown>).untrusted
          );
          resultUntrusted = Boolean(gated.untrusted || execUntrusted);
          if (resultUntrusted) {
            gatedUntrusted.set(pending.id, true);
          }
          details = resultUntrusted
            ? { ...(typeof executed.details === 'object' && executed.details !== null ? executed.details : {}), untrusted: true }
            : executed.details;
          isError = Boolean((executed as { isError?: boolean }).isError);
        } catch (err) {
          content = [{ type: 'text', text: err instanceof Error ? err.message : String(err) }];
          isError = true;
        }
      }
      await post('gate', {
        tool: pending.name,
        input: pending.arguments,
        phase: 'post',
        toolCallId: pending.id,
        outcome: isError ? 'failed' : 'done',
        ...(resultUntrusted ? { untrusted: true } : {}),
      }).catch(() => undefined);
      const resultMsg: ToolResultMessage = {
        role: 'toolResult',
        toolCallId: pending.id,
        toolName: pending.name,
        content,
        details: asJsonObject(details),
        isError,
        timestamp: Date.now(),
      };
      sessionManager.appendMessage(resultMsg);
      completedToolCallIds.add(pending.id);
    }
  };

  // On cold boot resume with saved encrypted browser state, fetch and restore before running tools.
  if (boot.hasBrowserState && options.restoreBrowserState) {
    const stateRes = await call(`${endpoint}/browser-state`, {
      method: 'GET',
      headers: { authorization: `Bearer ${token}`, accept: 'application/json' },
    }).catch(() => null);
    if (stateRes?.ok) {
      const statePayload = (await stateRes.json().catch(() => null)) as { storageState?: unknown } | null;
      if (statePayload && statePayload.storageState !== undefined) {
        await options.restoreBrowserState(statePayload.storageState);
      }
    }
  }

  const steerPollMs = options.steerPollMs ?? 500;
  const steerTimer = steerPollMs > 0 ? setInterval(() => void pollSteering(), steerPollMs) : undefined;
  const warmPollIntervalMs = Math.max(10, Math.floor(options.warmPollIntervalMs ?? 2000));
  let coldWaitResult: PiAgentRunResult | null = null;

  try {
    let firstPass = true;
    for (;;) {
      try {
        if (firstPass) {
          firstPass = false;
          if (hasCheckpoint) {
            for (const entry of sessionManager.getBranch()) {
              if (entry.type === 'message' && entry.message.role === 'toolResult') {
                completedToolCallIds.add(entry.message.toolCallId);
              }
            }
            sentUserMessages = session.agent.state.messages.filter(m => m.role === 'user').length;
            await executePendingToolCalls(boot.checkpoint!.pendingToolCalls);
            if (!suspendTrigger) {
              injectSteeringDirectives(boot.pendingSteering, 'resume');
              session.agent.state.messages = sessionManager.buildSessionContext().messages;
              await session.agent.continue();
            }
          } else {
            if (boot.pendingSteering.length > 0) {
              injectSteeringDirectives(boot.pendingSteering, 'live');
            }
            await session.prompt(boot.task);
          }
        } else {
          await session.agent.continue();
        }
      } catch (err) {
        if (!suspendTrigger && !terminalState) {
          const msg = err instanceof Error ? err.message : String(err);
          terminalState = { kind: 'failed', summary: msg, turns: attemptedTurns || 1 };
        }
      }

      if (!suspendTrigger || terminalState) break;

      const currentTrigger: SuspendTrigger = suspendTrigger;
      const snap = buildCheckpointPayload(
        sessionManager,
        completedToolCallIds,
        mcpToolNames,
        currentTrigger.toolCallId,
        currentTrigger.completedResult
      );
      const suspendMeta = {
        ...(currentTrigger.approvalId ? { approvalId: currentTrigger.approvalId } : {}),
        ...(currentTrigger.actionId ? { actionId: currentTrigger.actionId } : {}),
        ...(currentTrigger.waitingFor ? { waitingFor: currentTrigger.waitingFor } : {}),
        ...(currentTrigger.replyThreadId ? { replyThreadId: currentTrigger.replyThreadId } : {}),
        ...(currentTrigger.replyMessageId ? { replyMessageId: currentTrigger.replyMessageId } : {}),
        ...(currentTrigger.subagentRunIds ? { subagentRunIds: currentTrigger.subagentRunIds } : {}),
        ...(currentTrigger.timeoutSeconds ? { timeoutSeconds: currentTrigger.timeoutSeconds } : {}),
        ...(currentTrigger.followUpAfterSeconds ? { followUpAfterSeconds: currentTrigger.followUpAfterSeconds } : {}),
      };

      const initialBrowserState = options.exportBrowserState
        ? await options.exportBrowserState().catch(() => undefined)
        : undefined;
      await flushVfsHistory();
      const initialVfsTmpFiles = vfsSession ? await vfsSession.exportTmpSnapshot().catch(() => []) : undefined;
      const initialVfsMetrics = vfsSession ? vfsSession.metrics() : undefined;

      // Two-stage warm-hold -> cold-suspend lifecycle when warmHoldSeconds > 0.
      if (boot.warmHoldSeconds > 0) {
        const warmRes = await post('suspend', {
          mode: 'warm',
          ...suspendMeta,
          sessionEntries: snap.sessionEntries,
          pendingToolCalls: snap.pendingToolCalls,
          ...(initialBrowserState !== undefined ? { browserState: initialBrowserState } : {}),
          ...(initialVfsTmpFiles && initialVfsTmpFiles.length > 0 ? { vfsTmpFiles: initialVfsTmpFiles } : {}),
          ...(initialVfsMetrics ? { vfsMetrics: initialVfsMetrics } : {}),
          lastSteeringSeq,
        });
        if (warmRes.ok) {
          const warmData = (await warmRes.json().catch(() => ({}))) as { warmUntil?: string; wakePending?: boolean };
          const warmUntilMs = warmData.warmUntil ? new Date(warmData.warmUntil).getTime() : Date.now() + boot.warmHoldSeconds * 1000;
          let sigStop = false;
          const onSignal = () => {
            sigStop = true;
          };
          const proc = typeof process !== 'undefined' ? process : undefined;
          proc?.on?.('SIGTERM', onSignal);
          proc?.on?.('SIGINT', onSignal);
          let wokeWarm = Boolean(warmData.wakePending);
          let stoppedWarm = false;
          try {
            while (!wokeWarm && !stoppedWarm && !sigStop && Date.now() < warmUntilMs) {
              const remaining = warmUntilMs - Date.now();
              await sleep(Math.min(warmPollIntervalMs, Math.max(1, remaining)));
              if (sigStop) break;
              const steerRes = await call(`${endpoint}/steer?after=${lastSteeringSeq}`, {
                method: 'GET',
                headers: { authorization: `Bearer ${token}`, accept: 'application/json' },
              }).catch(() => null);
              if (!steerRes) continue;
              if (steerRes.status === 401) {
                stoppedWarm = true;
                break;
              }
              if (!steerRes.ok) continue;
              const steerData = (await steerRes.json().catch(() => null)) as {
                wake?: boolean;
                stopped?: boolean;
                ephemeralCredentials?: TaskBootInfo['credentials'];
                authorizedPayments?: PaymentAuthorization[];
              } | null;
              if (!steerData) continue;
              mergeRuntimeCredentials(steerData.ephemeralCredentials);
              mergeAuthorizedPayments(steerData.authorizedPayments);
              if (steerData.stopped) {
                stoppedWarm = true;
                break;
              }
              if (steerData.wake) {
                wokeWarm = true;
                break;
              }
            }
          } finally {
            proc?.off?.('SIGTERM', onSignal);
            proc?.off?.('SIGINT', onSignal);
          }

          if (stoppedWarm) {
            terminalState = { kind: 'stopped', summary: lastSummary || 'run stopped during warm-hold', turns: completedTurns };
            suspendTrigger = null;
            break;
          }

          if (wokeWarm) {
            const resumeRes = await post('resume-warm', { lastSteeringSeq });
            if (resumeRes.ok) {
              const resumeData = (await resumeRes.json().catch(() => ({}))) as {
                pendingSteering?: SteeringDirective[];
                latestSteeringSeq?: number;
                ephemeralCredentials?: TaskBootInfo['credentials'];
                authorizedPayments?: PaymentAuthorization[];
              };
              mergeRuntimeCredentials(resumeData.ephemeralCredentials);
              mergeAuthorizedPayments(resumeData.authorizedPayments);

              // Rewind the session branch to the clean assistant turn, append valid completed tool results,
              // execute any deferred tool calls now unblocked, and inject fresh steering directives.
              if (snap.assistantEntryId) {
                sessionManager.branch(snap.assistantEntryId);
                for (const toolMsg of snap.keptToolResults) {
                  sessionManager.appendMessage(toolMsg);
                }
              }
              const preInjectUserCount = sessionManager.buildSessionContext().messages.filter(m => m.role === 'user').length;
              sentUserMessages = preInjectUserCount;
              suspendTrigger = null;

              if (snap.pendingToolCalls.length > 0) {
                await executePendingToolCalls(snap.pendingToolCalls);
              }
              if (suspendTrigger) {
                // Another approval/wait triggered while re-executing deferred calls; loop back into warm/cold suspend.
                continue;
              }
              if (Array.isArray(resumeData.pendingSteering) && resumeData.pendingSteering.length > 0) {
                injectSteeringDirectives(resumeData.pendingSteering, 'resume');
              } else if (typeof resumeData.latestSteeringSeq === 'number' && resumeData.latestSteeringSeq > lastSteeringSeq) {
                lastSteeringSeq = resumeData.latestSteeringSeq;
              }
              session.agent.state.messages = sessionManager.buildSessionContext().messages;
              continue;
            }
            if (resumeRes.status === 401 || resumeRes.status === 409) {
              const detail = await readProblemDetail(resumeRes, `POST /resume-warm failed with ${resumeRes.status}`);
              terminalState = { kind: 'stopped', summary: lastSummary || detail, turns: completedTurns };
              suspendTrigger = null;
              break;
            }
          }
        }
      }

      // Cold suspend (either warmHoldSeconds === 0 or warm window elapsed / SIGTERM).
      const finalBrowserState = options.exportBrowserState
        ? await options.exportBrowserState().catch(() => initialBrowserState)
        : initialBrowserState;
      await flushVfsHistory();
      const finalVfsTmpFiles = vfsSession ? await vfsSession.exportTmpSnapshot().catch(() => initialVfsTmpFiles ?? []) : initialVfsTmpFiles;
      const finalVfsMetrics = vfsSession ? vfsSession.metrics() : initialVfsMetrics;
      const suspendRes = await post('suspend', {
        mode: 'cold',
        ...suspendMeta,
        sessionEntries: snap.sessionEntries,
        pendingToolCalls: snap.pendingToolCalls,
        ...(finalBrowserState !== undefined ? { browserState: finalBrowserState } : {}),
        ...(finalVfsTmpFiles && finalVfsTmpFiles.length > 0 ? { vfsTmpFiles: finalVfsTmpFiles } : {}),
        ...(finalVfsMetrics ? { vfsMetrics: finalVfsMetrics } : {}),
        lastSteeringSeq,
      });
      if (!suspendRes.ok) {
        const detail = await readProblemDetail(suspendRes, `POST /suspend failed with ${suspendRes.status}`);
        terminalState = { kind: 'failed', summary: detail, turns: completedTurns };
        suspendTrigger = null;
        break;
      }
      coldWaitResult = {
        outcome: 'waiting',
        turns: completedTurns,
        summary: '',
        ...(currentTrigger.approvalId ? { approvalId: currentTrigger.approvalId } : {}),
        ...(currentTrigger.actionId ? { actionId: currentTrigger.actionId } : {}),
        ...(finalVfsMetrics ? { vfsMetrics: finalVfsMetrics } : {}),
      };
      break;
    }
  } finally {
    if (steerTimer) clearInterval(steerTimer);
    await vfsSession?.close().catch(() => undefined);
    await session.dispose();
  }

  const finalVfsMetrics = vfsSession ? vfsSession.metrics() : undefined;

  if (coldWaitResult) {
    return coldWaitResult;
  }

  if (terminalState?.kind === 'stopped') {
    return { outcome: 'stopped', turns: terminalState.turns, summary: terminalState.summary, ...(finalVfsMetrics ? { vfsMetrics: finalVfsMetrics } : {}) };
  }
  if (terminalState?.kind === 'failed' || terminalState?.kind === 'max_turns') {
    await post('finish', { outcome: 'failed', summary: terminalState.summary, ...(finalVfsMetrics ? { vfsMetrics: finalVfsMetrics } : {}) }).catch(() => undefined);
    return { outcome: 'failed', turns: terminalState.turns, summary: terminalState.summary, ...(finalVfsMetrics ? { vfsMetrics: finalVfsMetrics } : {}) };
  }
  const errorMessage = session.agent.state.errorMessage;
  if (errorMessage) {
    await post('finish', { outcome: 'failed', summary: errorMessage, ...(finalVfsMetrics ? { vfsMetrics: finalVfsMetrics } : {}) }).catch(() => undefined);
    return { outcome: 'failed', turns: attemptedTurns || 1, summary: errorMessage, ...(finalVfsMetrics ? { vfsMetrics: finalVfsMetrics } : {}) };
  }
  const finalSummary = lastSummary || session.getLastAssistantText() || '';
  await post('finish', { outcome: 'done', summary: finalSummary, ...(finalVfsMetrics ? { vfsMetrics: finalVfsMetrics } : {}) });
  return { outcome: 'done', turns: completedTurns, summary: finalSummary, ...(finalVfsMetrics ? { vfsMetrics: finalVfsMetrics } : {}) };
}
