import type { ActingFor, GrantReach, Principal, PrincipalKind } from './auth.js';
import { canonicalJson } from './mcpconfirm.js';

/** Extension identifier for MCP Tasks (SEP-2663). */
export const MCP_TASKS_EXTENSION = 'io.modelcontextprotocol/tasks';

/** Metadata key binding related logs/messages to a background task. */
export const MCP_RELATED_TASK_KEY = 'io.modelcontextprotocol/related-task';

/** Default client polling interval in milliseconds. */
export const DEFAULT_MCP_TASK_POLL_INTERVAL_MS = 2000;

/** Default task retention TTL in milliseconds (24h). */
export const DEFAULT_MCP_TASK_TTL_MS = 24 * 60 * 60 * 1000;

/** Lifecycle state of a durable MCP task (SEP-2663). */
export type McpTaskStatus = 'working' | 'input_required' | 'completed' | 'failed' | 'cancelled';

/** Execution mode declared by `@mcp({ task: { mode } })`. */
export type McpTaskMode = 'optional' | 'required';

/** Per-tool task metadata emitted by the compiler into the router's MCP tool table. */
export interface McpTaskToolConfig {
  readonly mode: McpTaskMode;
  readonly pollIntervalMs?: number;
  readonly ttlSeconds?: number;
  readonly cancellable?: boolean;
}

/** JSON-RPC error object stored on a failed task. */
export interface McpTaskErrorPayload {
  readonly code: number;
  readonly message: string;
  readonly data?: unknown;
}

/** Immediate response returned by `tools/call` when deferred into a task (`resultType: "task"`). */
export interface McpCreateTaskResult {
  readonly resultType: 'task';
  readonly taskId: string;
  readonly status: 'working';
  readonly createdAt: string;
  readonly lastUpdatedAt: string;
  readonly pollIntervalMs?: number;
  readonly ttlMs?: number;
  readonly statusMessage?: string;
}

/** Task representation returned by `tasks/get`, `tasks/update`, and `tasks/cancel`. */
export interface McpTaskRecord {
  readonly taskId: string;
  readonly status: McpTaskStatus;
  readonly createdAt: string;
  readonly lastUpdatedAt: string;
  readonly pollIntervalMs?: number;
  readonly ttlMs?: number;
  readonly statusMessage?: string;
  readonly inputRequests?: Readonly<Record<string, Readonly<Record<string, unknown>>>>;
  readonly result?: Readonly<Record<string, unknown>>;
  readonly error?: McpTaskErrorPayload;
}

/** Request to create a durable MCP task from a validated `tools/call`. */
/**
 * The caller a durable task records (callerJson, #1106): the principal's
 * subject, null for none, the calling service's deployable, and what bounds
 * what the principal may do, its permissions as the call was granted them
 * (an API key's narrowed) and its kind, whom it acts for, its grants and
 * its teams. A task runs with no more than this.
 */
export interface McpTaskCaller {
  readonly subject: string | null;
  readonly deployable: string | null;
  readonly permissions: readonly string[];
  readonly kind?: PrincipalKind;
  readonly actingFor?: ActingFor;
  readonly grants?: readonly GrantReach[];
  readonly teams?: readonly string[];
  /** Whether the creator was a guest (#1360); a share link of its request is not recorded. */
  readonly guest?: boolean;
}

/** What a task records of principal and the calling service's deployable. */
export function mcpTaskCallerSnapshot(principal: Principal | null, deployable: string | null): McpTaskCaller {
  if (!principal) return { subject: null, deployable, permissions: [] };
  return {
    subject: principal.subject,
    deployable,
    permissions: [...principal.permissions],
    ...(principal.kind !== undefined ? { kind: principal.kind } : {}),
    ...(principal.actingFor !== undefined ? { actingFor: principal.actingFor } : {}),
    ...(principal.grants !== undefined ? { grants: principal.grants } : {}),
    ...(principal.teams !== undefined ? { teams: principal.teams } : {}),
    ...(principal.guest ? { guest: true } : {}),
  };
}

export interface McpTaskCreateRequest {
  readonly caller: string;
  /** The caller's principal as the call had it; a durable set records it, and its worker runs the task with no more. */
  readonly callerPrincipal?: McpTaskCaller;
  readonly tool: string;
  readonly operation?: string;
  readonly args: Readonly<Record<string, unknown>>;
  readonly idempotencyKey?: string;
  readonly pollIntervalMs?: number;
  readonly ttlMs?: number;
  readonly cancellable?: boolean;
  readonly statusMessage?: string;
}

/** Error thrown by a task backend that maps cleanly to a JSON-RPC error code. */
export class McpTaskError extends Error {
  constructor(
    public readonly code: number,
    message: string,
    public readonly data?: unknown
  ) {
    super(message);
    this.name = 'McpTaskError';
  }
}

/** Task backend wired into `serveMcp` / `mountMcp` for SEP-2663 (`tasks/*`). */
export interface McpTaskSet {
  create(req: McpTaskCreateRequest): Promise<McpCreateTaskResult>;
  get(caller: string, taskId: string): Promise<McpTaskRecord | undefined>;
  update(caller: string, taskId: string, inputResponses: Readonly<Record<string, unknown>>): Promise<McpTaskRecord>;
  cancel(caller: string, taskId: string): Promise<McpTaskRecord>;
}

/** Builds the `_meta` correlation entry for a task. */
export function relatedTaskMeta(taskId: string): Readonly<Record<string, unknown>> {
  return { [MCP_RELATED_TASK_KEY]: { taskId } };
}

interface StoredTask {
  taskId: string;
  caller: string;
  tool: string;
  operation?: string;
  argsCanonical: string;
  idempotencyKey?: string;
  status: McpTaskStatus;
  createdAtMs: number;
  lastUpdatedAtMs: number;
  expiresAtMs: number;
  pollIntervalMs: number;
  ttlMs: number;
  cancellable: boolean;
  statusMessage?: string;
  inputRequests?: Readonly<Record<string, Readonly<Record<string, unknown>>>>;
  inputResponses?: Readonly<Record<string, unknown>>;
  result?: Readonly<Record<string, unknown>>;
  error?: McpTaskErrorPayload;
}

export interface MemoryMcpTaskStoreOptions {
  readonly now?: () => number;
  readonly idGenerator?: () => string;
  /** Optional callback invoked when `tasks/update` supplies input responses. */
  readonly onUpdate?: (task: McpTaskRecord, inputResponses: Readonly<Record<string, unknown>>) => void | Promise<void>;
  /** Optional callback invoked when `tasks/cancel` cancels a running task. */
  readonly onCancel?: (task: McpTaskRecord) => void | Promise<void>;
}

const INVALID_PARAMS = -32602;

/**
 * In-memory implementation of `McpTaskSet` enforcing caller isolation, TTL
 * expiration, idempotency deduplication, and SEP-2663 state transitions.
 */
export class MemoryMcpTaskStore implements McpTaskSet {
  private readonly tasks = new Map<string, StoredTask>();
  private readonly idempotencyIndex = new Map<string, string>();
  private readonly now: () => number;
  private readonly nextId: () => string;
  private readonly onUpdate?: MemoryMcpTaskStoreOptions['onUpdate'];
  private readonly onCancel?: MemoryMcpTaskStoreOptions['onCancel'];

  constructor(options: MemoryMcpTaskStoreOptions = {}) {
    this.now = options.now ?? (() => Date.now());
    this.nextId = options.idGenerator ?? (() => `tsk_${crypto.randomUUID().replace(/-/g, '')}`);
    this.onUpdate = options.onUpdate;
    this.onCancel = options.onCancel;
  }

  async create(req: McpTaskCreateRequest): Promise<McpCreateTaskResult> {
    const nowMs = this.now();
    this.pruneExpired(nowMs);
    const argsCanonical = canonicalJson(req.args);
    if (req.idempotencyKey) {
      const dedupeKey = `${req.caller}\u0000${req.tool}\u0000${req.idempotencyKey}`;
      const existingId = this.idempotencyIndex.get(dedupeKey);
      if (existingId) {
        const existing = this.tasks.get(existingId);
        if (existing && existing.expiresAtMs > nowMs) {
          if (existing.argsCanonical !== argsCanonical) {
            throw new McpTaskError(INVALID_PARAMS, `Idempotency key ${JSON.stringify(req.idempotencyKey)} was already used with different arguments`);
          }
          return {
            resultType: 'task',
            taskId: existing.taskId,
            status: 'working',
            createdAt: new Date(existing.createdAtMs).toISOString(),
            lastUpdatedAt: new Date(existing.lastUpdatedAtMs).toISOString(),
            pollIntervalMs: existing.pollIntervalMs,
            ttlMs: existing.ttlMs,
            ...(existing.statusMessage ? { statusMessage: existing.statusMessage } : {}),
          };
        }
      }
    }

    const taskId = this.nextId();
    const pollIntervalMs = req.pollIntervalMs ?? DEFAULT_MCP_TASK_POLL_INTERVAL_MS;
    const ttlMs = req.ttlMs ?? DEFAULT_MCP_TASK_TTL_MS;
    const stored: StoredTask = {
      taskId,
      caller: req.caller,
      tool: req.tool,
      operation: req.operation,
      argsCanonical,
      idempotencyKey: req.idempotencyKey,
      status: 'working',
      createdAtMs: nowMs,
      lastUpdatedAtMs: nowMs,
      expiresAtMs: nowMs + ttlMs,
      pollIntervalMs,
      ttlMs,
      cancellable: req.cancellable ?? true,
      statusMessage: req.statusMessage,
    };
    this.tasks.set(taskId, stored);
    if (req.idempotencyKey) {
      this.idempotencyIndex.set(`${req.caller}\u0000${req.tool}\u0000${req.idempotencyKey}`, taskId);
    }
    return {
      resultType: 'task',
      taskId: stored.taskId,
      status: 'working',
      createdAt: new Date(stored.createdAtMs).toISOString(),
      lastUpdatedAt: new Date(stored.lastUpdatedAtMs).toISOString(),
      pollIntervalMs: stored.pollIntervalMs,
      ttlMs: stored.ttlMs,
      ...(stored.statusMessage ? { statusMessage: stored.statusMessage } : {}),
    };
  }

  async get(caller: string, taskId: string): Promise<McpTaskRecord | undefined> {
    const nowMs = this.now();
    this.pruneExpired(nowMs);
    const task = this.tasks.get(taskId);
    if (!task || task.caller !== caller || task.expiresAtMs <= nowMs) {
      return undefined;
    }
    return this.toRecord(task);
  }

  async update(caller: string, taskId: string, inputResponses: Readonly<Record<string, unknown>>): Promise<McpTaskRecord> {
    const nowMs = this.now();
    this.pruneExpired(nowMs);
    const task = this.tasks.get(taskId);
    if (!task || task.caller !== caller || task.expiresAtMs <= nowMs) {
      throw new McpTaskError(INVALID_PARAMS, `Unknown task: ${JSON.stringify(taskId)}`);
    }
    if (task.status !== 'input_required' || !task.inputRequests) {
      throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} is not awaiting input (status: ${task.status})`);
    }
    for (const key of Object.keys(task.inputRequests)) {
      if (!(key in inputResponses)) {
        throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} requires input response for ${JSON.stringify(key)}`);
      }
    }
    for (const key of Object.keys(inputResponses)) {
      if (!(key in task.inputRequests)) {
        throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} did not request input ${JSON.stringify(key)}`);
      }
    }
    task.inputResponses = { ...inputResponses };
    task.inputRequests = undefined;
    task.status = 'working';
    task.lastUpdatedAtMs = nowMs;
    const record = this.toRecord(task);
    await this.onUpdate?.(record, task.inputResponses);
    return this.toRecord(task);
  }

  async cancel(caller: string, taskId: string): Promise<McpTaskRecord> {
    const nowMs = this.now();
    this.pruneExpired(nowMs);
    const task = this.tasks.get(taskId);
    if (!task || task.caller !== caller || task.expiresAtMs <= nowMs) {
      throw new McpTaskError(INVALID_PARAMS, `Unknown task: ${JSON.stringify(taskId)}`);
    }
    if (task.status === 'cancelled') {
      return this.toRecord(task);
    }
    if (!task.cancellable) {
      throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} cannot be cancelled`);
    }
    if (task.status === 'completed' || task.status === 'failed') {
      throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} is already in terminal state ${JSON.stringify(task.status)}`);
    }
    task.status = 'cancelled';
    task.inputRequests = undefined;
    task.lastUpdatedAtMs = nowMs;
    const record = this.toRecord(task);
    await this.onCancel?.(record);
    return record;
  }

  /** Transitions a working task to `input_required` with pending elicitation/input requests. */
  setInputRequired(
    taskId: string,
    inputRequests: Readonly<Record<string, Readonly<Record<string, unknown>>>>,
    statusMessage?: string
  ): McpTaskRecord {
    const task = this.requireTask(taskId);
    task.status = 'input_required';
    task.inputRequests = inputRequests;
    if (statusMessage !== undefined) task.statusMessage = statusMessage;
    task.lastUpdatedAtMs = this.now();
    return this.toRecord(task);
  }

  /** Updates progress message on a working task. */
  setProgress(taskId: string, statusMessage: string): McpTaskRecord {
    const task = this.requireTask(taskId);
    task.statusMessage = statusMessage;
    task.lastUpdatedAtMs = this.now();
    return this.toRecord(task);
  }

  /** Completes a task with its final tool result payload. */
  complete(taskId: string, result: Readonly<Record<string, unknown>>, statusMessage?: string): McpTaskRecord {
    const task = this.requireTask(taskId);
    task.status = 'completed';
    task.inputRequests = undefined;
    task.result = result;
    if (statusMessage !== undefined) task.statusMessage = statusMessage;
    task.lastUpdatedAtMs = this.now();
    return this.toRecord(task);
  }

  /** Fails a task with a JSON-RPC error object. */
  fail(taskId: string, error: McpTaskErrorPayload, statusMessage?: string): McpTaskRecord {
    const task = this.requireTask(taskId);
    task.status = 'failed';
    task.inputRequests = undefined;
    task.error = error;
    if (statusMessage !== undefined) task.statusMessage = statusMessage;
    task.lastUpdatedAtMs = this.now();
    return this.toRecord(task);
  }

  private requireTask(taskId: string): StoredTask {
    const task = this.tasks.get(taskId);
    if (!task) throw new Error(`MemoryMcpTaskStore: unknown task ${taskId}`);
    return task;
  }

  private pruneExpired(nowMs: number): void {
    for (const [id, task] of this.tasks) {
      if (task.expiresAtMs <= nowMs) {
        this.tasks.delete(id);
        if (task.idempotencyKey) {
          this.idempotencyIndex.delete(`${task.caller}\u0000${task.tool}\u0000${task.idempotencyKey}`);
        }
      }
    }
  }

  private toRecord(task: StoredTask): McpTaskRecord {
    const out: Record<string, unknown> = {
      taskId: task.taskId,
      status: task.status,
      createdAt: new Date(task.createdAtMs).toISOString(),
      lastUpdatedAt: new Date(task.lastUpdatedAtMs).toISOString(),
      pollIntervalMs: task.pollIntervalMs,
      ttlMs: task.ttlMs,
    };
    if (task.statusMessage !== undefined) out.statusMessage = task.statusMessage;
    if (task.status === 'input_required' && task.inputRequests) out.inputRequests = task.inputRequests;
    if (task.status === 'completed' && task.result !== undefined) out.result = task.result;
    if (task.status === 'failed' && task.error !== undefined) out.error = task.error;
    return out as unknown as McpTaskRecord;
  }
}
