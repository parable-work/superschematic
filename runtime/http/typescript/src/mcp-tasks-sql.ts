import type { SqlDatabase, SqlValue } from './d1.js';
import { currentQueueTraceparent, type QueueDefinition } from './queue-core.js';
import { canonicalJson } from './mcpconfirm.js';
import {
  DEFAULT_MCP_TASK_POLL_INTERVAL_MS,
  DEFAULT_MCP_TASK_TTL_MS,
  McpTaskError,
  type McpCreateTaskResult,
  type McpTaskCaller,
  type McpTaskCreateRequest,
  type McpTaskErrorPayload,
  type McpTaskRecord,
  type McpTaskSet,
  type McpTaskStatus,
  type McpTaskToolConfig,
} from './mcp-tasks.js';
import {
  jsonOf,
  jsonText,
  mcpSqlOf,
  millisOf,
  newUuid,
  numberOf,
  ownTenant,
  quote,
  scopeOf,
  tenantIdOf,
  timestampOf,
  uuidOfWireId,
  uuidText,
  wireId,
  type McpPgPool,
  type McpSql,
  type McpSqlStep,
  type McpTenantScope,
} from './mcp-sql.js';
import { currentTenant } from './tenancy.js';

/*
The durable MCP task set (SEP-2663, #1106): McpTaskSet over the table a
DB schema's @mcpTasks("tasks") class expands to, on Postgres or SQLite,
with the work of each task on its @queue() @mcpTasks("work") queue. It
keeps what MemoryMcpTaskStore keeps, and decides each call as it does
(runtime/http/testdata/mcp_tasks_parity.json): a task is its caller's
alone, a task past its expiresAt is unknown, a repeat of a call with the
same idempotency key and arguments answers the first call's task, and
another call's arguments under the key are refused.

A task's id on the wire is tsk_ and its row key's 32 hex digits. Its ttlMs
is expiresAt less createdAt. Whether a task may be cancelled is its tool's
task config (tools), since the table keeps no column for it.

tools/call writes the task's row and a start message on the work queue in
one transaction, tasks/update a resume message with the answers, and
tasks/cancel a cancel message with the cancellation, so a worker of the
queue (mcpTaskRunner, mcp-task-runner.ts) runs the call, on whichever
replica claims it, and a task outlives the process that took the call.
A state change the worker records (complete, fail, setProgress,
setInputRequired) applies only to a task still working or waiting for
input: a cancelled task keeps its cancellation.

On a tenant-scoped database (tenancy.defaultScoped, #1269) the tasks
table and the work queue are tenant-scoped as any other table and queue,
and the table names its tenant column (McpTaskTable.tenant). Every
statement on it then names a tenant, and on Postgres runs with
app.tenant_id set, so row-level security admits it, as the event set's do
(#1166, mcp-events-sql.ts). A task is kept in the tenant of the tools/call
that made it, the request's. tasks/get, tasks/update and tasks/cancel read
the caller's tenant alone, so a task of another tenant is unknown there,
and a call's idempotency key is its tenant's. The work message is written
under the same tenant, which the queue's row keeps and a worker restores
before it hands the message over (runWorker), so the steps the worker
records (load, complete, fail and the rest) name the tenant the task was
made in. With no tenant, a call on a tenant-scoped table is refused with
NoTenantError, as a repository refuses one. prune sweeps every tenant's
expired tasks under the bypass.
*/

/** The SQL names of the @mcpTasks("tasks") table and its columns, unquoted, as the build writes them. */
export interface McpTaskTable {
  readonly table: string;
  /** The tenant column of a tenant-scoped tasks table (tenancy.defaultScoped, #1269); absent for a table of the deployment. */
  readonly tenant?: string;
  readonly columns: {
    readonly id: string;
    readonly callerSubject: string;
    readonly callerJson: string;
    readonly toolName: string;
    readonly operationKey: string;
    readonly idempotencyKey: string;
    readonly argumentsJson: string;
    readonly status: string;
    readonly statusMessage: string;
    readonly inputRequestsJson: string;
    readonly inputResponsesJson: string;
    readonly resultJson: string;
    readonly errorJson: string;
    readonly pollIntervalMs: string;
    readonly expiresAt: string;
    readonly traceparent: string;
    readonly createdAt: string;
    readonly updatedAt: string;
  };
}

/** The names the build gives the expanded table by default: McpTask's. */
export const DEFAULT_MCP_TASK_TABLE: McpTaskTable = {
  table: 'mcp_task',
  columns: {
    id: 'id',
    callerSubject: 'caller_subject',
    callerJson: 'caller_json',
    toolName: 'tool_name',
    operationKey: 'operation_key',
    idempotencyKey: 'idempotency_key',
    argumentsJson: 'arguments_json',
    status: 'status',
    statusMessage: 'status_message',
    inputRequestsJson: 'input_requests_json',
    inputResponsesJson: 'input_responses_json',
    resultJson: 'result_json',
    errorJson: 'error_json',
    pollIntervalMs: 'poll_interval_ms',
    expiresAt: 'expires_at',
    traceparent: 'traceparent',
    createdAt: 'created_at',
    updatedAt: 'updated_at',
  },
};

/** What a step of a task's work is: the @mcpTasks("work") queue's action column. */
export type McpTaskWorkAction = 'start' | 'resume' | 'cancel' | 'prune';

/** A message of the @mcpTasks("work") queue: the task's row key and the step. */
export interface McpTaskWorkMessage {
  readonly taskId: string;
  readonly action: McpTaskWorkAction;
}

/** A tool as the task set reads it: its name, its operation and its task config, as the generated mcpTools list them. */
export interface McpTaskTool {
  readonly name: string;
  readonly operation?: string;
  readonly task?: McpTaskToolConfig;
}

export interface SqlMcpTaskStoreOptions {
  /** The table's names; McpTask's by default. */
  readonly table?: McpTaskTable;
  /** The @queue() @mcpTasks("work") queue's definition, as the DB's types package exports it; without it no work is written. */
  readonly work?: QueueDefinition<any, any>;
  /** The tools, for each one's operation and whether its tasks may be cancelled. */
  readonly tools?: readonly McpTaskTool[];
  readonly now?: () => number;
  /** Called once tasks/update has stored a task's answers. */
  readonly onUpdate?: (task: McpTaskRecord, inputResponses: Readonly<Record<string, unknown>>) => void | Promise<void>;
  /** Called once tasks/cancel has cancelled a task. */
  readonly onCancel?: (task: McpTaskRecord) => void | Promise<void>;
}

/** A task's row as the worker reads it. */
export interface McpStoredTask {
  /** The row key, hyphenated. */
  readonly key: string;
  /** The wire id, tsk_ and the key's hex. */
  readonly taskId: string;
  readonly caller: string;
  /** The creating caller's principal (callerJson): what the task may do at most. Absent on a row written without one, which the worker refuses to run. */
  readonly callerPrincipal?: McpTaskCaller;
  readonly tool: string;
  readonly operation: string;
  readonly args: Readonly<Record<string, unknown>>;
  readonly idempotencyKey?: string;
  readonly status: McpTaskStatus;
  readonly statusMessage?: string;
  readonly inputRequests?: Readonly<Record<string, Readonly<Record<string, unknown>>>>;
  readonly inputResponses?: Readonly<Record<string, unknown>>;
  readonly result?: Readonly<Record<string, unknown>>;
  readonly error?: McpTaskErrorPayload;
  readonly pollIntervalMs: number;
  readonly createdAtMs: number;
  readonly updatedAtMs: number;
  readonly expiresAtMs: number;
  readonly traceparent?: string;
}

const INVALID_PARAMS = -32602;
const TASK_PREFIX = 'tsk_';
const LIVE: readonly McpTaskStatus[] = ['working', 'input_required'];

/**
 * McpTaskSet over db, a pg Pool or a SqlDatabase, and the table the
 * build expanded @mcpTasks("tasks") to.
 */
export class SqlMcpTaskStore implements McpTaskSet {
  private readonly sql: McpSql;
  private readonly names: McpTaskTable;
  private readonly t: string;
  private readonly c: Record<keyof McpTaskTable['columns'], string>;
  /** The quoted tenant column of a tenant-scoped tasks table (#1269). */
  private readonly tTenant?: string;
  private readonly work?: QueueDefinition<any, any>;
  private readonly tools: ReadonlyMap<string, McpTaskTool>;
  private readonly now: () => number;
  private readonly onUpdate?: SqlMcpTaskStoreOptions['onUpdate'];
  private readonly onCancel?: SqlMcpTaskStoreOptions['onCancel'];

  constructor(db: McpPgPool | SqlDatabase | McpSql, options: SqlMcpTaskStoreOptions = {}) {
    this.sql = mcpSqlOf(db);
    this.names = options.table ?? DEFAULT_MCP_TASK_TABLE;
    this.t = quote(this.names.table);
    this.c = Object.fromEntries(Object.entries(this.names.columns).map(([member, name]) => [member, quote(name)])) as Record<keyof McpTaskTable['columns'], string>;
    if (this.names.tenant !== undefined) this.tTenant = quote(this.names.tenant);
    this.work = options.work;
    this.tools = new Map((options.tools ?? []).map(tool => [tool.name, tool]));
    this.now = options.now ?? (() => Date.now());
    this.onUpdate = options.onUpdate;
    this.onCancel = options.onCancel;
  }

  /** The dialect of the database the set runs on. */
  get dialect(): 'postgres' | 'sqlite' {
    return this.sql.dialect;
  }

  /**
   * The tenant the statements of one call name (#1269): the active
   * tenant's id on a tenant-scoped tasks table, which refuses a call with
   * none, and undefined for a table of the deployment.
   */
  private tenantId(): string | undefined {
    return tenantIdOf(this.tTenant, this.names.table, currentTenant());
  }

  /**
   * The scope a write of a task with its work message runs in on Postgres:
   * the tenant's when the table is tenant-scoped (tenantId), or when the
   * work queue alone is, whose row-level security checks its message.
   */
  private writeScope(tenantId: string | undefined): McpTenantScope | undefined {
    if (tenantId !== undefined) return { tenantId };
    const tenant = currentTenant();
    return this.work?.tenantScoped && tenant !== undefined ? { tenantId: tenant.tenantId } : undefined;
  }

  async create(req: McpTaskCreateRequest): Promise<McpCreateTaskResult> {
    // The request's tenant (#1269), refused up front when the table is a tenant's.
    const tenantId = this.tenantId();
    const own = ownTenant(this.tTenant, tenantId);
    const nowMs = this.now();
    const argsCanonical = canonicalJson(req.args);
    if (req.idempotencyKey) {
      const existing = await this.liveByKey(req.caller, req.tool, req.idempotencyKey, nowMs, tenantId);
      if (existing) return this.replayed(existing, req, argsCanonical);
    }
    const key = newUuid();
    const pollIntervalMs = req.pollIntervalMs ?? DEFAULT_MCP_TASK_POLL_INTERVAL_MS;
    const ttlMs = req.ttlMs ?? DEFAULT_MCP_TASK_TTL_MS;
    const c = this.c;
    const traceparent = currentQueueTraceparent();
    const operation = req.operation ?? this.tools.get(req.tool)?.operation ?? req.tool;
    const columns = [
      c.id,
      c.callerSubject,
      c.callerJson,
      c.toolName,
      c.operationKey,
      c.idempotencyKey,
      c.argumentsJson,
      c.status,
      c.statusMessage,
      c.pollIntervalMs,
      c.expiresAt,
      c.traceparent,
      c.createdAt,
      c.updatedAt,
    ];
    const values: SqlValue[] = [
      key,
      req.caller,
      req.callerPrincipal ? jsonText(req.callerPrincipal) : null,
      req.tool,
      operation,
      req.idempotencyKey ?? null,
      argsCanonical,
      'working',
      req.statusMessage ?? null,
      pollIntervalMs,
      timestampOf(nowMs + ttlMs),
      traceparent ?? null,
      timestampOf(nowMs),
      timestampOf(nowMs),
    ];
    // Postgres reads an INSERT ... SELECT's values as text unless cast.
    const pg = this.sql.dialect === 'postgres';
    const cast = (type: string) => (pg ? `?::${type}` : '?');
    const placeholders = [
      cast('uuid'),
      '?',
      cast('jsonb'),
      '?',
      '?',
      '?',
      cast('jsonb'),
      '?',
      '?',
      cast('bigint'),
      cast('timestamptz'),
      '?',
      cast('timestamptz'),
      cast('timestamptz'),
      // The tenant's column, last, on a tenant-scoped table.
      ...(own.column ? [cast('uuid')] : []),
    ].join(', ');
    const into = `${columns.join(', ')}${own.column}`;
    values.push(...own.values);
    const steps: McpSqlStep[] = [];
    let insert: string;
    if (req.idempotencyKey) {
      // Two calls with one key race to insert: on Postgres the key's lock
      // orders them, on SQLite the one writer does, and the second finds
      // the first's row and inserts none.
      // A key is its tenant's: each tenant's calls take their own lock.
      if (this.sql.dialect === 'postgres') {
        steps.push({
          sql: 'SELECT pg_advisory_xact_lock(hashtextextended(?, 0))',
          values: [`${this.names.table}\u001f${req.caller}\u001f${req.tool}\u001f${req.idempotencyKey}${tenantId !== undefined ? `\u001f${tenantId}` : ''}`],
        });
      }
      insert =
        `INSERT INTO ${this.t} (${into}) SELECT ${placeholders} ` +
        `WHERE NOT EXISTS (SELECT 1 FROM ${this.t} WHERE ${c.callerSubject} = ? AND ${c.toolName} = ? AND ${c.idempotencyKey} = ? AND ${c.expiresAt} > ${cast('timestamptz')}${own.and})`;
      values.push(req.caller, req.tool, req.idempotencyKey, timestampOf(nowMs), ...own.values);
    } else {
      insert = `INSERT INTO ${this.t} (${into}) VALUES (${placeholders})`;
    }
    const insertAt = steps.length;
    steps.push({ sql: insert, values });
    // A start message of a task another call inserted first finds no row
    // of its key, and the worker drops it. A tenant-scoped queue writes the
    // message under the request's tenant, which its worker restores.
    if (this.work) steps.push({ queue: this.work, message: { taskId: key, action: 'start' } satisfies McpTaskWorkMessage });
    const results = await this.sql.atomic(steps, this.writeScope(tenantId));
    if (results[insertAt]!.changes === 0 && req.idempotencyKey) {
      const existing = await this.liveByKey(req.caller, req.tool, req.idempotencyKey, nowMs, tenantId);
      if (existing) return this.replayed(existing, req, argsCanonical);
      throw new McpTaskError(-32603, 'the task could not be created: try the call again');
    }
    return {
      resultType: 'task',
      taskId: wireId(TASK_PREFIX, key),
      status: 'working',
      createdAt: timestampOf(nowMs),
      lastUpdatedAt: timestampOf(nowMs),
      pollIntervalMs,
      ttlMs,
      ...(req.statusMessage ? { statusMessage: req.statusMessage } : {}),
    };
  }

  async get(caller: string, taskId: string): Promise<McpTaskRecord | undefined> {
    const task = await this.load(taskId);
    if (!task || task.caller !== caller || task.expiresAtMs <= this.now()) return undefined;
    return recordOf(task);
  }

  async update(caller: string, taskId: string, inputResponses: Readonly<Record<string, unknown>>): Promise<McpTaskRecord> {
    const nowMs = this.now();
    const task = await this.load(taskId);
    if (!task || task.caller !== caller || task.expiresAtMs <= nowMs) {
      throw new McpTaskError(INVALID_PARAMS, `Unknown task: ${JSON.stringify(taskId)}`);
    }
    const requests = task.inputRequests;
    if (task.status !== 'input_required' || !requests) {
      throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} is not awaiting input (status: ${task.status})`);
    }
    for (const key of Object.keys(requests)) {
      if (!(key in inputResponses)) {
        throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} requires input response for ${JSON.stringify(key)}`);
      }
    }
    for (const key of Object.keys(inputResponses)) {
      if (!(key in requests)) {
        throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} did not request input ${JSON.stringify(key)}`);
      }
    }
    const c = this.c;
    // The caller's tenant's task alone (#1269), as load found it.
    const tenantId = this.tenantId();
    const own = ownTenant(this.tTenant, tenantId);
    const steps: McpSqlStep[] = [
      {
        sql: `UPDATE ${this.t} SET ${c.inputResponsesJson} = ?, ${c.inputRequestsJson} = NULL, ${c.status} = 'working', ${c.updatedAt} = ? WHERE ${c.id} = ? AND ${c.status} = 'input_required'${own.and}`,
        values: [jsonText({ ...inputResponses }), timestampOf(nowMs), task.key, ...own.values],
      },
    ];
    if (this.work) steps.push({ queue: this.work, message: { taskId: task.key, action: 'resume' } satisfies McpTaskWorkMessage });
    const [updated] = await this.sql.atomic(steps, this.writeScope(tenantId));
    if (updated!.changes === 0) {
      const now = await this.load(taskId);
      throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} is not awaiting input (status: ${now?.status ?? 'unknown'})`);
    }
    const record = recordOf((await this.load(taskId))!);
    await this.onUpdate?.(record, inputResponses);
    return record;
  }

  async cancel(caller: string, taskId: string): Promise<McpTaskRecord> {
    const nowMs = this.now();
    const task = await this.load(taskId);
    if (!task || task.caller !== caller || task.expiresAtMs <= nowMs) {
      throw new McpTaskError(INVALID_PARAMS, `Unknown task: ${JSON.stringify(taskId)}`);
    }
    if (task.status === 'cancelled') return recordOf(task);
    if (!(this.tools.get(task.tool)?.task?.cancellable ?? true)) {
      throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} cannot be cancelled`);
    }
    if (task.status === 'completed' || task.status === 'failed') {
      throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} is already in terminal state ${JSON.stringify(task.status)}`);
    }
    const c = this.c;
    // The caller's tenant's task alone (#1269), as load found it.
    const tenantId = this.tenantId();
    const own = ownTenant(this.tTenant, tenantId);
    const steps: McpSqlStep[] = [
      {
        sql: `UPDATE ${this.t} SET ${c.status} = 'cancelled', ${c.inputRequestsJson} = NULL, ${c.updatedAt} = ? WHERE ${c.id} = ? AND ${c.status} IN ('working', 'input_required')${own.and}`,
        values: [timestampOf(nowMs), task.key, ...own.values],
      },
    ];
    if (this.work) steps.push({ queue: this.work, message: { taskId: task.key, action: 'cancel' } satisfies McpTaskWorkMessage });
    const [cancelled] = await this.sql.atomic(steps, this.writeScope(tenantId));
    const after = (await this.load(taskId))!;
    if (cancelled!.changes === 0 && after.status !== 'cancelled') {
      throw new McpTaskError(INVALID_PARAMS, `Task ${JSON.stringify(taskId)} is already in terminal state ${JSON.stringify(after.status)}`);
    }
    const record = recordOf(after);
    if (cancelled!.changes > 0) await this.onCancel?.(record);
    return record;
  }

  /**
   * The task taskId names, its wire id or its row key, whoever's it is,
   * expired or not; undefined for none. On a tenant-scoped table, a task
   * of the active tenant alone (#1269): another tenant's is none.
   */
  async load(taskId: string): Promise<McpStoredTask | undefined> {
    const tenantId = this.tenantId();
    const own = ownTenant(this.tTenant, tenantId);
    const key = uuidOfWireId(TASK_PREFIX, taskId);
    if (key === undefined) return undefined;
    const found = await this.sql.query(`${this.select()} WHERE ${this.c.id} = ?${own.and}`, [key, ...own.values], scopeOf(tenantId));
    const row = found.rows[0];
    return row ? this.storedOf(row) : undefined;
  }

  /** Waits for input: the task's inputRequests, while it is working. Undefined when it is not. */
  async setInputRequired(
    taskId: string,
    inputRequests: Readonly<Record<string, Readonly<Record<string, unknown>>>>,
    statusMessage?: string
  ): Promise<McpTaskRecord | undefined> {
    const c = this.c;
    return this.change(
      taskId,
      `${c.status} = 'input_required', ${c.inputRequestsJson} = ?${statusMessage !== undefined ? `, ${c.statusMessage} = ?` : ''}`,
      [jsonText(inputRequests), ...(statusMessage !== undefined ? [statusMessage] : [])],
      ['working']
    );
  }

  /** The progress message of a task still running. Undefined when it is not. */
  async setProgress(taskId: string, statusMessage: string): Promise<McpTaskRecord | undefined> {
    return this.change(taskId, `${this.c.statusMessage} = ?`, [statusMessage], LIVE);
  }

  /** Completes a task still running with the tool's result. Undefined when it is not running (cancelled, say). */
  async complete(taskId: string, result: Readonly<Record<string, unknown>>, statusMessage?: string): Promise<McpTaskRecord | undefined> {
    const c = this.c;
    return this.change(
      taskId,
      `${c.status} = 'completed', ${c.inputRequestsJson} = NULL, ${c.resultJson} = ?${statusMessage !== undefined ? `, ${c.statusMessage} = ?` : ''}`,
      [jsonText(result), ...(statusMessage !== undefined ? [statusMessage] : [])],
      LIVE
    );
  }

  /** Fails a task still running with a JSON-RPC error. Undefined when it is not running. */
  async fail(taskId: string, error: McpTaskErrorPayload, statusMessage?: string): Promise<McpTaskRecord | undefined> {
    const c = this.c;
    return this.change(
      taskId,
      `${c.status} = 'failed', ${c.inputRequestsJson} = NULL, ${c.errorJson} = ?${statusMessage !== undefined ? `, ${c.statusMessage} = ?` : ''}`,
      [jsonText(error), ...(statusMessage !== undefined ? [statusMessage] : [])],
      LIVE
    );
  }

  /** Deletes up to limit tasks past their expiresAt, the oldest first, of every tenant; how many it deleted. */
  async prune(limit: number): Promise<number> {
    const c = this.c;
    // A tenant-scoped table is swept for every tenant under the bypass, as the event log is (#1166).
    const scope: McpTenantScope | undefined = this.tTenant !== undefined ? { bypass: true } : undefined;
    const pruned = await this.sql.query(
      `DELETE FROM ${this.t} WHERE ${c.id} IN (SELECT ${c.id} FROM ${this.t} WHERE ${c.expiresAt} <= ? ORDER BY ${c.expiresAt} LIMIT ?)`,
      [timestampOf(this.now()), limit],
      scope
    );
    return pruned.changes;
  }

  private async change(taskId: string, set: string, values: readonly SqlValue[], from: readonly McpTaskStatus[]): Promise<McpTaskRecord | undefined> {
    // The worker's tenant, its message's (#1269): the task is changed there alone.
    const tenantId = this.tenantId();
    const own = ownTenant(this.tTenant, tenantId);
    const key = uuidOfWireId(TASK_PREFIX, taskId);
    if (key === undefined) return undefined;
    const c = this.c;
    const changed = await this.sql.query(
      `UPDATE ${this.t} SET ${set}, ${c.updatedAt} = ? WHERE ${c.id} = ? AND ${c.status} IN (${from.map(() => '?').join(', ')})${own.and}`,
      [...values, timestampOf(this.now()), key, ...from, ...own.values],
      scopeOf(tenantId)
    );
    if (changed.changes === 0) return undefined;
    const task = await this.load(key);
    return task ? recordOf(task) : undefined;
  }

  private async liveByKey(caller: string, tool: string, idempotencyKey: string, nowMs: number, tenantId: string | undefined): Promise<McpStoredTask | undefined> {
    const c = this.c;
    const own = ownTenant(this.tTenant, tenantId);
    const found = await this.sql.query(
      `${this.select()} WHERE ${c.callerSubject} = ? AND ${c.toolName} = ? AND ${c.idempotencyKey} = ? AND ${c.expiresAt} > ?${own.and} ORDER BY ${c.createdAt}, ${c.id} LIMIT 1`,
      [caller, tool, idempotencyKey, timestampOf(nowMs), ...own.values],
      scopeOf(tenantId)
    );
    const row = found.rows[0];
    return row ? this.storedOf(row) : undefined;
  }

  private replayed(existing: McpStoredTask, req: McpTaskCreateRequest, argsCanonical: string): McpCreateTaskResult {
    if (canonicalJson(existing.args) !== argsCanonical) {
      throw new McpTaskError(INVALID_PARAMS, `Idempotency key ${JSON.stringify(req.idempotencyKey)} was already used with different arguments`);
    }
    return {
      resultType: 'task',
      taskId: existing.taskId,
      status: 'working',
      createdAt: timestampOf(existing.createdAtMs),
      lastUpdatedAt: timestampOf(existing.updatedAtMs),
      pollIntervalMs: existing.pollIntervalMs,
      ttlMs: existing.expiresAtMs - existing.createdAtMs,
      ...(existing.statusMessage ? { statusMessage: existing.statusMessage } : {}),
    };
  }

  private select(): string {
    const c = this.c;
    const text = (column: string) => `CAST(${column} AS TEXT) AS ${column}`;
    return (
      `SELECT ${c.id}, ${c.callerSubject}, ${text(c.callerJson)}, ${c.toolName}, ${c.operationKey}, ${c.idempotencyKey}, ${text(c.argumentsJson)}, ${c.status}, ${c.statusMessage}, ` +
      `${text(c.inputRequestsJson)}, ${text(c.inputResponsesJson)}, ${text(c.resultJson)}, ${text(c.errorJson)}, ${c.pollIntervalMs}, ${c.expiresAt}, ${c.traceparent}, ${c.createdAt}, ${c.updatedAt} FROM ${this.t}`
    );
  }

  private storedOf(row: Readonly<Record<string, unknown>>): McpStoredTask {
    const n = this.names.columns;
    const key = uuidText(row[n.id]);
    const optional = (value: unknown) => (value === null || value === undefined ? undefined : String(value));
    return {
      key,
      taskId: wireId(TASK_PREFIX, key),
      caller: String(row[n.callerSubject]),
      callerPrincipal: (jsonOf(row[n.callerJson]) ?? undefined) as McpTaskCaller | undefined,
      tool: String(row[n.toolName]),
      operation: String(row[n.operationKey]),
      args: (jsonOf(row[n.argumentsJson]) ?? {}) as Readonly<Record<string, unknown>>,
      idempotencyKey: optional(row[n.idempotencyKey]),
      status: String(row[n.status]) as McpTaskStatus,
      statusMessage: optional(row[n.statusMessage]),
      inputRequests: jsonOf(row[n.inputRequestsJson]) as McpStoredTask['inputRequests'],
      inputResponses: jsonOf(row[n.inputResponsesJson]) as McpStoredTask['inputResponses'],
      result: jsonOf(row[n.resultJson]) as McpStoredTask['result'],
      error: jsonOf(row[n.errorJson]) as McpStoredTask['error'],
      pollIntervalMs: numberOf(row[n.pollIntervalMs]),
      createdAtMs: millisOf(row[n.createdAt]),
      updatedAtMs: millisOf(row[n.updatedAt]),
      expiresAtMs: millisOf(row[n.expiresAt]),
      traceparent: optional(row[n.traceparent]),
    };
  }
}

/** The task as tasks/get answers it, as MemoryMcpTaskStore answers it. */
function recordOf(task: McpStoredTask): McpTaskRecord {
  const out: Record<string, unknown> = {
    taskId: task.taskId,
    status: task.status,
    createdAt: timestampOf(task.createdAtMs),
    lastUpdatedAt: timestampOf(task.updatedAtMs),
    pollIntervalMs: task.pollIntervalMs,
    ttlMs: task.expiresAtMs - task.createdAtMs,
  };
  if (task.statusMessage !== undefined) out.statusMessage = task.statusMessage;
  if (task.status === 'input_required' && task.inputRequests) out.inputRequests = task.inputRequests;
  if (task.status === 'completed' && task.result !== undefined) out.result = task.result;
  if (task.status === 'failed' && task.error !== undefined) out.error = task.error;
  return out as unknown as McpTaskRecord;
}

/** The durable task set on Postgres, over a pg Pool. */
export function postgresMcpTaskStore(pool: McpPgPool, options: SqlMcpTaskStoreOptions = {}): SqlMcpTaskStore {
  return new SqlMcpTaskStore(pool, options);
}

/** The durable task set on SQLite or D1, over a SqlDatabase. */
export function sqliteMcpTaskStore(db: SqlDatabase, options: SqlMcpTaskStoreOptions = {}): SqlMcpTaskStore {
  return new SqlMcpTaskStore(db, options);
}
