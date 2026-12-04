import { describe, expect, test } from 'bun:test';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { Hono } from 'hono';
import {
  ActionValidationError,
  MemoryActionStore,
  MemoryEphemeralSecretStore,
  createBucketCiphertextBackend,
  createEncryptedEphemeralSecretStore,
  createKvCiphertextBackend,
  createOrmActionStore,
  evaluateActionAccess,
  validateActionSpec,
} from '../agent-actions.js';
import { InProcessMemoryStore } from '../memorystore.js';
import { applyInjection } from './credentials.js';
import {
  createAgents,
  isToolAllowed,
  matchesToolPattern,
  type AgentRunRequest,
} from '../agents.js';
import type { Principal } from '../auth.js';
import { currentAccess } from '../caller.js';
import { mountOperation, type RouterRuntimeOptions } from '../hono.js';
import { createInbound } from '../inbound.js';
import { createRouterMcpBridge, type McpRouteTool } from '../mcp.js';
import { createNotifier } from '../notify.js';
import type { OperationSpec } from '../operation.js';
import type { TableDefinition } from '../orm.js';
import { enqueue, type QueueDefinition } from '../queue-orm.js';
import type { ChannelAdapter, OutboundMessage } from './channel.js';
import { InjectionError } from './credentials.js';
import type { ModelCompletion, ModelProvider, ModelTurn } from './model.js';
import { runPiAgentInstance } from './pi-runner.js';
import type { Providers } from './registry.js';
import type { SandboxProvider } from './sandbox.js';
import { createBrowserTool, createHardenedFetchTools, type BrowserDriver } from './sandbox-tools.js';

function createProviders(spec: {
  model?: Record<string, () => ModelProvider>;
  sandbox?: Record<string, () => SandboxProvider>;
  channel?: Record<string, () => ChannelAdapter>;
}): Providers {
  const byIface = {
    model: spec.model ?? {},
    sandbox: spec.sandbox ?? {},
    channel: spec.channel ?? {},
    credentials: {} as Record<string, () => any>,
    files: {} as Record<string, () => any>,
    search: {} as Record<string, () => any>,
  };
  return {
    configured(iface) {
      if (iface) {
        return Object.keys(byIface[iface]).map(slot => ({ slot, interface: iface, provider: slot }));
      }
      return (['model', 'sandbox', 'channel', 'credentials', 'files', 'search'] as const).flatMap(i =>
        Object.keys(byIface[i]).map(slot => ({ slot, interface: i, provider: slot }))
      );
    },
    async get(slot, iface) {
      const fn = (byIface[iface] as Record<string, () => any>)[slot];
      if (!fn) throw new Error(`provider ${iface}:${slot} not configured`);
      return fn();
    },
    async model(slot) {
      return byIface.model[slot]!();
    },
    async sandbox(slot) {
      return byIface.sandbox[slot]!();
    },
    async channel(slot) {
      return byIface.channel[slot]!();
    },
    async credentials(slot) {
      return byIface.credentials[slot]!();
    },
    async files(slot) {
      return byIface.files[slot]!();
    },
    async search(slot) {
      return byIface.search[slot]!();
    },
    principalOf(slot) {
      return { subject: `extension:${slot}`, kind: 'service', permissions: [] };
    },
  };
}

type Row = Record<string, any>;

function createMockOrm() {
  const tables = new Map<string, Row[]>();
  const seq = { n: 0 };
  const nextId = () => `id-${++seq.n}`;

  const matchFilter = (row: Row, where: Record<string, any> | undefined): boolean => {
    if (!where) return true;
    for (const [k, cond] of Object.entries(where)) {
      if (k === 'anyOf' && Array.isArray(cond)) {
        if (!cond.some(sub => matchFilter(row, sub))) return false;
        continue;
      }
      const val = row[k];
      if (cond && typeof cond === 'object') {
        if ('eq' in cond && String(val) !== String(cond.eq)) return false;
        if ('isNull' in cond && (cond.isNull ? val !== null && val !== undefined : val === null || val === undefined)) return false;
        if ('in' in cond && !cond.in.map(String).includes(String(val))) return false;
        if ('gt' in cond && !(new Date(val).getTime() > new Date(cond.gt).getTime())) return false;
        if ('gte' in cond && !(new Date(val).getTime() >= new Date(cond.gte).getTime())) return false;
        if ('lt' in cond && !(new Date(val).getTime() < new Date(cond.lt).getTime())) return false;
        if ('lte' in cond && !(new Date(val).getTime() <= new Date(cond.lte).getTime())) return false;
      } else if (val !== cond) {
        return false;
      }
    }
    return true;
  };

  const makeRepo = (name: string, meta: Record<string, unknown>, filterByPrincipal?: (row: Row, p: Principal | null) => boolean) => {
    if (!tables.has(name)) tables.set(name, []);
    const list = tables.get(name)!;
    const build = (principal: Principal | null) => ({
      def: { name, key: 'id', ...meta },
      async findOne(where: Record<string, any>) {
        const found = list.find(r => matchFilter(r, where) && (!filterByPrincipal || filterByPrincipal(r, principal)));
        return found ? structuredClone(found) : null;
      },
      async findMany(where: Record<string, any>) {
        return { rows: list.filter(r => matchFilter(r, where) && (!filterByPrincipal || filterByPrincipal(r, principal))).map(r => structuredClone(r)) };
      },
      async createOne(values: Row) {
        const row: Row = { id: values.id ?? nextId(), ...structuredClone(values) };
        if (name === 'AgentRun' && !row.status) row.status = 'queued';
        if (name === 'AgentDefinition' && row._version === undefined) row._version = 1;
        list.push(row);
        return structuredClone(row);
      },
      async updateOne(id: string, patch: Row) {
        const idx = list.findIndex(r => String(r.id) === String(id));
        if (idx < 0) throw new Error(`${name} ${id} not found`);
        list[idx] = { ...list[idx]!, ...structuredClone(patch) };
        return structuredClone(list[idx]!);
      },
      async updateMany(where: Record<string, any>, patch: Row) {
        let count = 0;
        for (let i = 0; i < list.length; i++) {
          if (matchFilter(list[i]!, where)) {
            list[i] = { ...list[i]!, ...structuredClone(patch) };
            count++;
          }
        }
        return count;
      },
      async deleteMany(where: Record<string, any>) {
        const before = list.length;
        const kept = list.filter(r => !matchFilter(r, where));
        list.length = 0;
        list.push(...kept);
        return before - list.length;
      },
    });
    return build;
  };

  const queueMessages: Record<string, unknown[]> = {};
  const repoBuilders: Record<string, (p: Principal | null) => any> = {
    agentDefinitions: makeRepo('AgentDefinition', { agents: 'definitions' }),
    agentRuns: makeRepo('AgentRun', { agents: 'runs' }),
    agentPolicies: makeRepo('AgentPolicy', { agents: 'policies' }),
    agentApprovals: makeRepo('AgentApproval', { agents: 'approvals' }),
    agentControls: makeRepo('AgentControl', { agents: 'controls' }),
    accessGrants: makeRepo('AccessGrant', { access: 'grants' }),
    roles: makeRepo('UserRole', { access: 'roles' }),
    userRoleGrants: makeRepo('UserRoleGrant', {}),
    tasks: makeRepo('Task', {}, (row, p) => {
      if (!p) return true;
      if (p.permissions.includes('*')) return true;
      const audience = (row.audience as string[] | undefined) ?? [];
      if (audience.length === 0) return true;
      return audience.includes(p.subject);
    }),
    parties: makeRepo('Partner', { party: true }),
    conversations: makeRepo('Conversation', { conversations: 'conversations' }),
    messages: makeRepo('ConversationMessage', { conversations: 'messages' }),
    channelIdentities: makeRepo('ChannelIdentity', { notifier: 'channelIdentities' }),
    notices: makeRepo('Notice', { notifier: 'inbox' }),
    deliveries: makeRepo('Delivery', { notifier: 'deliveries' }),
    notificationRoutes: makeRepo('NotificationRoute', { notifier: 'routes' }),
    replies: makeRepo('Reply', { notifier: 'replies' }),
    channelTrust: makeRepo('ChannelTrust', { notifier: 'channelTrust' }),
  };

  const makeView = (principal: Principal | null): any => {
    const view: any = {
      dialect: 'postgres',
      __queueMessages: queueMessages,
      __tables: tables,
      query: async (sqlOrObj: string | { text: string; values?: unknown[] }, maybeParams?: unknown[]) => {
        const sql = typeof sqlOrObj === 'string' ? sqlOrObj : sqlOrObj.text;
        const params = typeof sqlOrObj === 'string' ? (maybeParams ?? []) : (sqlOrObj.values ?? []);
        // Intercept queue enqueue INSERTs from queue-orm.ts
        const match = /INSERT INTO\s+"?([^"\s(]+)"?\s*\(([^)]+)\)/iu.exec(sql);
        if (match) {
          const table = match[1]!;
          const cols = match[2]!.split(',').map(c => c.trim().replace(/^"|"$/gu, ''));
          const record: Record<string, unknown> = {};
          const offset = cols[0] === 'due_at' ? 1 : 0;
          cols.slice(offset).forEach((col, i) => {
            const raw = params[i + offset];
            if (typeof raw === 'string' && (raw.startsWith('{') || raw.startsWith('['))) {
              try {
                record[col] = JSON.parse(raw);
                return;
              } catch {
                // fall through
              }
            }
            record[col] = raw;
          });
          queueMessages[table] ??= [];
          queueMessages[table]!.push(record);
        }
        return { rows: [] };
      },
      asSystem: () => makeView(null),
      as: (p: Principal) => makeView(p),
      withBehaviorCaller: () => view,
      transaction: async (fn: (tx: any) => Promise<any>) => fn(view),
    };
    for (const [k, builder] of Object.entries(repoBuilders)) {
      view[k] = builder(principal);
    }
    return view;
  };

  return makeView(null);
}

function makeQueueDef<M>(table: string): QueueDefinition<M> {
  return {
    name: table,
    table,
    fields: [
      { name: 'step', column: 'step' },
      { name: 'run', column: 'run' },
      { name: 'agent', column: 'agent' },
      { name: 'trigger', column: 'trigger' },
      { name: 'party', column: 'party', json: true },
      { name: 'message', column: 'message', json: true },
      { name: 'grant', column: 'grant' },
      { name: 'threadId', column: 'thread_id' },
      { name: 'isGroup', column: 'is_group' },
    ],
    statements: {
      insert: `INSERT INTO "${table}"`,
      dueIn: `NOW() + ($1 * INTERVAL '1 second')`,
      expire: '',
      claim: '',
      complete: '',
      fail: '',
      extend: '',
      release: '',
      prune: '',
    },
  } as unknown as QueueDefinition<M>;
}

const requestsQueue = makeQueueDef<AgentRunRequest>('agent_requests');
const dispatchQueue = makeQueueDef<any>('notify_dispatch');
const inboundRunsQueue = makeQueueDef<any>('inbound_runs');

function makeInProcessSandbox(
  getRoutes: () => (req: Request) => Promise<Response | null>,
  onRun: (env: Record<string, string>, fetchFn: typeof fetch) => Promise<void>
): SandboxProvider {
  const states = new Map<string, { state: 'running' | 'succeeded' | 'failed' | 'cancelled'; promise?: Promise<void> }>();
  let n = 0;
  return {
    name: 'test-sandbox',
    async start(spec) {
      const id = `inst-${++n}`;
      const env: Record<string, string> = { ...spec.env };
      for (const [k, v] of Object.entries(spec.secrets ?? {})) {
        env[k] = v.reveal();
      }
      const routeFetch: typeof fetch = async (input, init) => {
        const req = input instanceof Request ? input : new Request(String(input), init);
        const res = await getRoutes()(req);
        return res ?? new Response('not found', { status: 404 });
      };
      const rec = { state: 'running' as 'running' | 'succeeded' | 'failed' | 'cancelled', promise: undefined as Promise<void> | undefined };
      states.set(id, rec);
      rec.promise = onRun(env, routeFetch)
        .then(() => {
          if (rec.state === 'running') rec.state = 'succeeded';
        })
        .catch(err => {
          console.error('IN-PROCESS SANDBOX ERROR:', err);
          if (rec.state === 'running') rec.state = 'failed';
        });
      return { id, startedAt: new Date() };
    },
    async status(id) {
      return { state: states.get(id)?.state ?? 'succeeded' };
    },
    async cancel(id) {
      const rec = states.get(id);
      if (rec) rec.state = 'cancelled';
    },
    async cost() {
      return { wallSeconds: 1, cpuSeconds: 0.2 };
    },
  };
}

describe('platform harness: generated MCP CRUD delegation, lazy discovery, live steering, group chat, and ephemeral actions', () => {
  test('matchesToolPattern and isToolAllowed support area wildcards and !exclusions', () => {
    expect(matchesToolPattern('tasks.*', 'tasks.update')).toBe(true);
    expect(matchesToolPattern('tasks.*', 'calendar.list')).toBe(false);
    expect(isToolAllowed(['tasks.*', 'calendar.*', '!tasks.delete'], 'tasks.update')).toBe(true);
    expect(isToolAllowed(['tasks.*', 'calendar.*', '!tasks.delete'], 'tasks.delete')).toBe(false);
    expect(isToolAllowed(['tasks.*', 'calendar.*', '!tasks.delete'], 'billing.charge')).toBe(false);
    expect(isToolAllowed(['!billing.*'], 'tasks.update')).toBe(true);
    expect(isToolAllowed(['!billing.*'], 'billing.charge')).toBe(false);
  });

  test('validateActionSpec strictly rejects raw HTML, scripts, event handlers, and unknown block types', () => {
    expect(() =>
      validateActionSpec({
        context: { reason: 'Click <script>alert(1)</script>' },
        blocks: [{ id: 'a', type: 'boolean', label: 'Confirm' }],
      })
    ).toThrow(ActionValidationError);

    expect(() =>
      validateActionSpec({
        context: { reason: 'Confirm payment' },
        blocks: [{ id: 'a', type: 'text', label: '<img src=x onerror=alert(1)>' }],
      })
    ).toThrow(ActionValidationError);

    expect(() =>
      validateActionSpec({
        context: { reason: 'Confirm payment' },
        blocks: [{ id: 'a', type: 'custom_html', label: 'Bad' }],
      })
    ).toThrow(ActionValidationError);

    expect(() =>
      validateActionSpec({
        context: { reason: 'Confirm payment' },
        blocks: [
          { id: 'dup', type: 'boolean', label: 'One' },
          { id: 'dup', type: 'boolean', label: 'Two' },
        ],
      })
    ).toThrow(ActionValidationError);
  });

  test('bridges 300+ generated API MCP tools via createRouterMcpBridge with wildcard allowlists, lazy search_tools discovery, and moneyMovement ask enforcement', async () => {
    const orm = createMockOrm();
    const taskState: Record<string, { id: string; title: string; status: string }> = {
      'task-1': { id: 'task-1', title: 'Buy 2 movie tickets', status: 'open' },
    };
    await orm.roles.createOne({
      id: 'role-ops',
      name: 'ops',
      permissions: ['tasks.read', 'tasks.update', 'tasks.delete', 'billing.charge', 'calendar.read', 'services.read'],
      reaches: [],
    });
    await orm.tasks.createOne({ id: 'task-1', title: 'Buy 2 movie tickets', status: 'open' });

    // Build a real Hono API router with generated OperationSpec + 300+ MCP tools.
    const apiApp = new Hono();
    const operations: Record<string, OperationSpec> = {};
    const mcpRouteTools: McpRouteTool[] = [];

    const taskGetSpec: OperationSpec = {
      name: 'tasks_get',
      namespace: 'tasks',
      method: 'GET',
      path: '/api/tasks/{id}',
      pathParams: [{ name: 'id', required: true, parse: v => String(v) }],
      queryParams: [],
      bodyParams: [],
      auth: { public: false, required: true, permissions: ['tasks.read'] },
      manual: false,
    };
    const taskUpdateSpec: OperationSpec = {
      name: 'tasks_update',
      namespace: 'tasks',
      method: 'PATCH',
      path: '/api/tasks/{id}',
      pathParams: [{ name: 'id', required: true, parse: v => String(v) }],
      queryParams: [],
      bodyParams: [{ name: 'status', required: true, parse: v => String(v) }],
      auth: { public: false, required: true, permissions: ['tasks.update'] },
      manual: false,
    };
    const taskDeleteSpec: OperationSpec = {
      name: 'tasks_delete',
      namespace: 'tasks',
      method: 'DELETE',
      path: '/api/tasks/{id}',
      pathParams: [{ name: 'id', required: true, parse: v => String(v) }],
      queryParams: [],
      bodyParams: [],
      auth: { public: false, required: true, permissions: ['tasks.delete'] },
      manual: false,
    };
    const billingChargeSpec: OperationSpec = {
      name: 'billing_charge',
      namespace: 'billing',
      method: 'POST',
      path: '/api/billing/charge',
      pathParams: [],
      queryParams: [],
      bodyParams: [{ name: 'amount', required: true, parse: v => Number(v) }],
      auth: { public: false, required: true, permissions: ['billing.charge'] },
      manual: false,
    };

    operations['tasks_get'] = taskGetSpec;
    operations['tasks_update'] = taskUpdateSpec;
    operations['tasks_delete'] = taskDeleteSpec;
    operations['billing_charge'] = billingChargeSpec;

    mcpRouteTools.push(
      {
        name: 'tasks.get',
        title: 'Get task',
        description: 'Reads a task by id',
        operation: 'tasks_get',
        arguments: [{ key: 'id', in: 'path', name: 'id' }],
        inputSchema: { type: 'object', required: ['id'], properties: { id: { type: 'string' } } },
        autonomy: { class: 'read' },
      },
      {
        name: 'tasks.update',
        title: 'Update task',
        description: 'Updates a task status',
        operation: 'tasks_update',
        arguments: [
          { key: 'id', in: 'path', name: 'id' },
          { key: 'status', in: 'body', name: 'status' },
        ],
        inputSchema: { type: 'object', required: ['id', 'status'], properties: { id: { type: 'string' }, status: { type: 'string' } } },
        autonomy: { class: 'internalWrite' },
      },
      {
        name: 'tasks.delete',
        title: 'Delete task',
        description: 'Deletes a task permanently',
        operation: 'tasks_delete',
        arguments: [{ key: 'id', in: 'path', name: 'id' }],
        inputSchema: { type: 'object', required: ['id'], properties: { id: { type: 'string' } } },
        autonomy: { class: 'internalWrite' },
      },
      {
        name: 'billing.charge',
        title: 'Charge payment method',
        description: 'Charges a card for tickets',
        operation: 'billing_charge',
        arguments: [{ key: 'amount', in: 'body', name: 'amount' }],
        inputSchema: { type: 'object', required: ['amount'], properties: { amount: { type: 'number' } } },
        autonomy: { class: 'moneyMovement' },
      }
    );

    // Add 300 additional generated catalog operations across calendar.* and services.* to prove lazy discovery keeps prompts lean.
    for (let i = 1; i <= 300; i++) {
      const area = i % 2 === 0 ? 'calendar' : 'services';
      const opName = `${area}_op_${i}`;
      const spec: OperationSpec = {
        name: opName,
        namespace: area,
        method: 'GET',
        path: `/api/${area}/item-${i}`,
        pathParams: [],
        queryParams: [],
        bodyParams: [],
        auth: { public: false, required: true, permissions: [`${area}.read`] },
        manual: false,
      };
      operations[opName] = spec;
      mcpRouteTools.push({
        name: `${area}.item_${i}`,
        description: `Catalog tool ${i} in ${area}`,
        operation: opName,
        arguments: [],
        inputSchema: { type: 'object', properties: {} },
        autonomy: { class: 'read' },
      });
    }

    const turnToolCounts: number[] = [];
    const seenToolNamesPerTurn: string[][] = [];
    let turnNum = 0;

    const model: ModelProvider = {
      name: 'mock-model',
      async complete(turn: ModelTurn): Promise<ModelCompletion> {
        turnNum++;
        const names = (turn.tools ?? []).map(t => t.name);
        turnToolCounts.push(names.length);
        seenToolNamesPerTurn.push(names);
        if (turnNum === 1) {
          return {
            content: 'Discovering task tools first.',
            toolCalls: [{ id: 'tc-search', name: 'search_tools', input: { area: 'tasks', query: 'update' } }],
            stop: 'toolUse',
            usage: { inputTokens: 20, outputTokens: 10 },
          };
        }
        if (turnNum === 2) {
          return {
            content: 'Updating task-1 via newly discovered tasks.update tool.',
            toolCalls: [{ id: 'tc-upd', name: 'tasks.update', input: { id: 'task-1', status: 'done' } }],
            stop: 'toolUse',
            usage: { inputTokens: 30, outputTokens: 15 },
          };
        }
        return {
          content: 'Task updated successfully.',
          toolCalls: [],
          stop: 'stop',
          usage: { inputTokens: 20, outputTokens: 10 },
        };
      },
    };

    let runFinished!: Promise<void>;
    let capturedToken = '';
    const tempDir = mkdtempSync(join(tmpdir(), 'ss-mcp-bridge-'));

    try {
      let routesHandler!: (req: Request) => Promise<Response | null>;
      const sandbox = makeInProcessSandbox(
        () => routesHandler,
        async (env, fetchFn) => {
          capturedToken = env.AGENT_RUN_TOKEN!;
          const result = await runPiAgentInstance({
            env,
            fetch: fetchFn,
            cwd: tempDir,
            agentDir: join(tempDir, 'pi-agent'),
            steerPollMs: 0,
          });
          expect(result.outcome).toBe('done');
        }
      );

      const providers = createProviders({
        model: { default: () => model },
        sandbox: { default: () => sandbox },
      });

      let agents!: ReturnType<typeof createAgents>;
      const routerRuntime: RouterRuntimeOptions = {
        authenticate: ctx => agents.authenticator()(ctx),
      };

      mountOperation(apiApp, taskGetSpec, async (_ctx, params) => taskState[String(params.path.id)] ?? null, routerRuntime);
      mountOperation(
        apiApp,
        taskUpdateSpec,
        async (_ctx, params) => {
          const id = String(params.path.id);
          taskState[id] = { ...taskState[id]!, status: String(params.body.status) };
          return taskState[id]!;
        },
        routerRuntime
      );
      mountOperation(apiApp, taskDeleteSpec, async () => ({ deleted: true }), routerRuntime);
      mountOperation(apiApp, billingChargeSpec, async () => ({ charged: true }), routerRuntime);

      const bridge = createRouterMcpBridge({
        app: apiApp,
        operations,
        tools: mcpRouteTools,
        runtime: routerRuntime,
        mount: { api: 'platform', version: '1.0.0', requiresAuth: true },
      });

      agents = createAgents({
        orm,
        requests: requestsQueue,
        endpoint: 'http://agent.test/api/agent-endpoint',
        providers,
        mcp: ({ principal, request }) => bridge({ principal, request }),
        toolDiscovery: { threshold: 25 },
      });
      routesHandler = agents.routes();

      await orm.agentDefinitions.createOne({
        id: 'def-generalist',
        name: 'generalist',
        role: 'ops',
        tools: ['tasks.*', 'calendar.*', 'services.*', 'billing.*', '!tasks.delete', 'search_tools'],
        limits: { maxTurns: 10 },
      });

      await agents.handle({
        step: 'start',
        agent: 'generalist',
        trigger: 'principal',
        subjectTable: 'Task',
        subjectKey: 'task-1',
        input: { task: 'Find the task update tool and mark task-1 done.' },
      });

      // Wait for in-process sandbox to complete
      const runsList = (await orm.agentRuns.findMany({})).rows;
      const runId = String(runsList[0]!.id);
      for (let i = 0; i < 100; i++) {
        const cur = await orm.agentRuns.findOne({ id: { eq: runId } });
        if (cur?.outcome === 'done') break;
        await new Promise(r => setTimeout(r, 20));
      }

      // 1. Turn 1 stayed lean (< 15 tool schemas, NOT 304) and included `search_tools`.
      expect(turnToolCounts[0]!).toBeLessThan(15);
      expect(seenToolNamesPerTurn[0]!).toContain('search_tools');
      expect(seenToolNamesPerTurn[0]!).not.toContain('tasks.delete');
      expect(seenToolNamesPerTurn[0]!).not.toContain('tasks.update');

      // 2. Turn 2 received newly discovered `tasks.update`, executed it through Hono `app.fetch`!
      expect(seenToolNamesPerTurn[1]!).toContain('tasks.update');
      expect(taskState['task-1']!.status).toBe('done');

      // 3. Direct MCP checks while run is still active:
      //    - `tasks.delete` is excluded by `!tasks.delete` allowlist
      //    - `billing.charge` (moneyMovement) ALWAYS returns 428 approval_required!
      const parseMcpRes = async (res: Response): Promise<any> => {
        const text = await res.text();
        const data = text
          .split(/\r?\n/u)
          .filter(l => l.startsWith('data:'))
          .map(l => l.slice(5).trim())
          .join('');
        return JSON.parse(data || text);
      };

      const delRes = await routesHandler(
        new Request('http://agent.test/api/agent-endpoint/mcp', {
          method: 'POST',
          headers: { authorization: `Bearer ${capturedToken}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
          body: JSON.stringify({ jsonrpc: '2.0', id: 90, method: 'tools/call', params: { name: 'tasks.delete', arguments: { id: 'task-1' } } }),
        })
      );
      const delBody = await parseMcpRes(delRes!);
      expect(delBody.result.isError).toBe(true);
      expect(delBody.result.structuredContent.status).toBe(404);

      const chargeRes = await routesHandler(
        new Request('http://agent.test/api/agent-endpoint/mcp', {
          method: 'POST',
          headers: { authorization: `Bearer ${capturedToken}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
          body: JSON.stringify({ jsonrpc: '2.0', id: 91, method: 'tools/call', params: { name: 'billing.charge', arguments: { amount: 38.5 } } }),
        })
      );
      const chargeBody = await parseMcpRes(chargeRes!);
      expect(chargeBody.result.isError).toBe(true);
      expect(chargeBody.result.structuredContent.status).toBe(428);
      expect(chargeBody.result.structuredContent.code).toBe('approval_required');
    } finally {
      rmSync(tempDir, { recursive: true, force: true });
    }
  });

  test('group chat (threadId/isGroup) and live mid-run steering inject partner updates into Pi without restarting', async () => {
    const orm = createMockOrm();
    const sentMessages: OutboundMessage[] = [];
    const imessageAdapter: ChannelAdapter = {
      name: 'bluebubbles',
      kind: 'imessage',
      async send(msg) {
        sentMessages.push(msg);
        return { providerMessageId: `bb-${sentMessages.length}`, state: 'sent' };
      },
      async health() {
        return { ok: true };
      },
    };

    await orm.roles.createOne({ id: 'role-concierge', name: 'concierge', permissions: ['parties.message', 'tasks.read'], reaches: [] });
    await orm.tasks.createOne({ id: 'task-movie', title: 'Movie Night' });
    await orm.parties.createOne({ id: 'partner-a', name: 'Robin' });
    await orm.accessGrants.createOne({
      id: 'grant-partner-a',
      holder: 'partner-a',
      holderKind: 'party',
      role: 'concierge',
      targetType: 'Task',
      targetId: 'task-movie',
      startsAt: new Date(Date.now() - 60_000),
      endsAt: new Date(Date.now() + 86_400_000),
      revokedAt: null,
    });
    await orm.channelIdentities.createOne({
      id: 'ident-partner-a',
      kind: 'handle',
      address: '+15551110001',
      principalKind: 'party',
      principalTable: 'Partner',
      principal: 'partner-a',
      trust: 'verified',
    });
    await orm.channelIdentities.createOne({
      id: 'ident-user-b',
      kind: 'handle',
      address: '+15552220002',
      principalKind: 'user',
      principal: 'user-partner-b',
      trust: 'verified',
    });

    const GROUP_THREAD = 'iMessage;+;chat884422';
    const turnMessagesSeen: string[][] = [];
    let turnNum = 0;
    let releaseFirstTool!: () => void;
    const firstToolStarted = new Promise<void>(r => {
      // resolved inside tool
      releaseFirstTool = r;
    });
    let waitForSteering!: () => void;
    const steeringDelivered = new Promise<void>(r => {
      waitForSteering = r;
    });

    const model: ModelProvider = {
      name: 'mock-model',
      async complete(turn: ModelTurn): Promise<ModelCompletion> {
        turnNum++;
        turnMessagesSeen.push(turn.messages.map(m => `${m.role}:${m.content}`));
        if (turnNum === 1) {
          return {
            content: 'Checking theater listings.',
            toolCalls: [{ id: 'tc-check', name: 'check_showtimes', input: { movie: 'Dune' } }],
            stop: 'toolUse',
            usage: { inputTokens: 15, outputTokens: 10 },
          };
        }
        if (turnNum === 2) {
          return {
            content: 'Got partner update; replying to group chat.',
            toolCalls: [
              {
                id: 'tc-reply',
                name: 'message_party',
                input: { channel: 'imessage', body: 'Updated to 7:30pm IMAX aisle seats!' },
              },
            ],
            stop: 'toolUse',
            usage: { inputTokens: 25, outputTokens: 15 },
          };
        }
        return {
          content: 'Coordinated in group chat with live steering update.',
          toolCalls: [],
          stop: 'stop',
          usage: { inputTokens: 20, outputTokens: 10 },
        };
      },
    };

    const tempDir = mkdtempSync(join(tmpdir(), 'ss-steer-'));
    let routesHandler!: (req: Request) => Promise<Response | null>;
    let sandboxDone!: Promise<void>;

    try {
      const sandbox = makeInProcessSandbox(
        () => routesHandler,
        async (env, fetchFn) => {
          const result = await runPiAgentInstance({
            env,
            fetch: fetchFn,
            cwd: tempDir,
            agentDir: join(tempDir, 'pi-agent'),
            steerPollMs: 25,
          });
          expect(result.outcome).toBe('done');
        }
      );

      const providers = createProviders({
        model: { default: () => model },
        sandbox: { default: () => sandbox },
        channel: { bluebubbles: () => imessageAdapter },
      });

      const notifier = createNotifier({ orm, dispatch: dispatchQueue, providers });

      let agents!: ReturnType<typeof createAgents>;
      const inbound = createInbound({
        orm,
        notifier,
        runs: inboundRunsQueue,
        providers,
        approve: () => 'allow',
        steerRun: async msg => {
          if (!msg.threadId) return null;
          const active = await agents.findActiveRunByThread(msg.threadId);
          if (!active) return null;
          const senderPrincipal: Principal = {
            subject: msg.sender.subject,
            kind: msg.sender.kind,
            permissions: ['agents.steer'],
          };
          await agents.steer(senderPrincipal, String(active.id), {
            message: msg.body,
            channel: msg.channel,
            threadId: msg.threadId,
          });
          return { steered: true, runId: String(active.id) };
        },
      });

      agents = createAgents({
        orm,
        requests: requestsQueue,
        endpoint: 'http://agent.test/api/agent-endpoint',
        providers,
        inbound,
        tools: {
          check_showtimes: {
            description: 'Checks movie showtimes',
            inputSchema: { type: 'object', properties: { movie: { type: 'string' } } },
            class: 'read',
            async run() {
              releaseFirstTool();
              await steeringDelivered;
              return { showtimes: ['6:00pm', '7:30pm IMAX'] };
            },
          },
        },
      });
      routesHandler = agents.routes();

      await orm.agentDefinitions.createOne({
        id: 'def-concierge',
        name: 'concierge',
        role: 'concierge',
        limits: { maxTurns: 10 },
      });
      // Policy allows message_party automatically for this test.
      await orm.agentPolicies.createOne({ agent: 'def-concierge', operationClass: 'messageParty', mode: 'auto' });

      // Start the agent run triggered from the iMessage group chat.
      await agents.handle({
        step: 'start',
        agent: 'concierge',
        trigger: 'principal',
        subjectTable: 'Task',
        subjectKey: 'task-movie',
        actingFor: { kind: 'party', subject: 'partner-a', table: 'Partner' },
        threadId: GROUP_THREAD,
        isGroup: true,
        input: { task: 'Check movie showtimes and message the group.' },
      });

      // Wait until Pi is mid-run inside `check_showtimes`.
      await firstToolStarted;

      const activeRun = await agents.findActiveRunByThread(GROUP_THREAD);
      expect(activeRun).not.toBeNull();

      // Unauthorized outsider cannot steer the run.
      await expect(
        agents.steer({ subject: 'outsider', kind: 'user', permissions: [] }, String(activeRun!.id), { message: 'hijack' })
      ).rejects.toThrow(/agents\.steer/);

      // Partner B sends a live commander update inside the same iMessage group chat (`chatGuid` + Partner B's `from`).
      const steerOutcome = await inbound.receive({
        channel: 'imessage',
        from: '+15552220002',
        body: 'Actually make it 2 aisle seats for the 7:30pm IMAX showing!',
        threadId: GROUP_THREAD,
        isGroup: true,
      });
      expect(steerOutcome.outcome).toBe('steered');
      expect(steerOutcome.steeredRun).toBe(String(activeRun!.id));
      expect(steerOutcome.threadId).toBe(GROUP_THREAD);

      // Unblock tool 1 so Pi picks up the live steering directive before Turn 2 without restarting!
      waitForSteering();

      for (let i = 0; i < 150; i++) {
        const cur = await orm.agentRuns.findOne({ id: { eq: activeRun!.id } });
        if (cur?.outcome === 'done') break;
        await new Promise(r => setTimeout(r, 20));
      }

      // Turn 2 received Partner B's live steering directive mid-loop!
      expect(turnMessagesSeen.length).toBeGreaterThanOrEqual(2);
      expect(turnMessagesSeen[1]!.some(m => m.includes('7:30pm IMAX showing') && m.includes('user:user-partner-b'))).toBe(true);

      // Outbound reply from `message_party` targeted the group chat `threadId` (`chatGuid`)!
      expect(sentMessages.length).toBe(1);
      expect(sentMessages[0]!.threadId).toBe(GROUP_THREAD);
      expect(sentMessages[0]!.isGroup).toBe(true);
      expect(sentMessages[0]!.body).toContain('7:30pm IMAX');
    } finally {
      rmSync(tempDir, { recursive: true, force: true });
    }
  });

  test('end-to-end movie ticket scenario: ephemeral /a/<id> link, group-chat auth & per-block RBAC, one-shot AES-256-GCM sealed card, bash lockout, 410 Gone, and durable Pi resume', async () => {
    const orm = createMockOrm();
    let clock = new Date(Date.now() + 60_000);
    const now = () => clock;

    await orm.roles.createOne({
      id: 'role-buyer',
      name: 'buyer',
      permissions: ['tasks.read', 'tasks.update'],
      reaches: [],
    });
    await orm.tasks.createOne({
      id: 'task-tickets',
      title: 'Buy 2 movie tickets',
      status: 'open',
      audience: ['partner-alice', 'partner-bob'],
    });

    const CARD_SECRET = '4242-9999-8888-1111';
    const filledFields: { selector: string; value: string; url: string }[] = [];
    let currentPageUrl = '';
    const mockDriver: BrowserDriver = {
      currentUrl: () => currentPageUrl,
      async goto(url) {
        currentPageUrl = url;
        return { url, title: 'Regal Cinema Checkout', status: 200 };
      },
      async click() {},
      async fill(selector, value) {
        filledFields.push({ selector, value, url: currentPageUrl });
      },
      async textContent() {
        return 'Total: $38.50 for 2 IMAX tickets. Enter payment card in #card-number.';
      },
    };

    const browserPack = createBrowserTool({ driver: mockDriver, allowedHosts: ['tickets.example'] });
    const fetchPack = createHardenedFetchTools({ allowedHosts: ['tickets.example'] });

    const actionStore = new MemoryActionStore();
    const secretStore = new MemoryEphemeralSecretStore();
    const apiApp = new Hono();
    const taskUpdateSpec: OperationSpec = {
      name: 'tasks_update',
      namespace: 'tasks',
      method: 'PATCH',
      path: '/api/tasks/{id}',
      pathParams: [{ name: 'id', required: true, parse: v => String(v) }],
      queryParams: [],
      bodyParams: [{ name: 'status', required: true, parse: v => String(v) }],
      auth: { public: false, required: true, permissions: ['tasks.update'] },
      manual: false,
    };
    const operations = { tasks_update: taskUpdateSpec };
    const mcpToolsList: McpRouteTool[] = [
      {
        name: 'tasks.update',
        description: 'Updates a task status',
        operation: 'tasks_update',
        arguments: [
          { key: 'id', in: 'path', name: 'id' },
          { key: 'status', in: 'body', name: 'status' },
        ],
        inputSchema: { type: 'object', required: ['id', 'status'], properties: { id: { type: 'string' }, status: { type: 'string' } } },
        autonomy: { class: 'internalWrite' },
      },
    ];

    let updatedTaskStatus = 'open';
    let turnNum = 0;
    let capturedActionUrl = '';
    let capturedActionId = '';
    let pendingApprovalId = '';

    const model: ModelProvider = {
      name: 'mock-model',
      async complete(turn: ModelTurn): Promise<ModelCompletion> {
        turnNum++;
        // Turn 1: navigate to theater checkout page via Playwright browser tool.
        if (turnNum === 1) {
          return {
            content: 'Navigating to Regal Cinema checkout.',
            toolCalls: [{ id: 'tc-nav', name: 'browser', input: { action: 'navigate', url: 'https://tickets.example/checkout' } }],
            stop: 'toolUse',
            usage: { inputTokens: 30, outputTokens: 15 },
          };
        }
        // Turn 2: request ephemeral mobile UI link collecting approval + seat + one-shot sealed credit card, suspending durably!
        if (turnNum === 2) {
          return {
            content: 'Requesting approval and one-shot payment card via ephemeral link.',
            toolCalls: [
              {
                id: 'tc-action',
                name: 'request_action',
                input: {
                  waitForSubmission: true,
                  ttlSeconds: 600,
                  spec: {
                    context: {
                      title: 'Confirm 2 Movie Tickets ($38.50)',
                      reason: 'Please confirm seats, approve purchase, and enter a one-shot card for Regal Cinema.',
                      target: { table: 'Task', key: 'task-tickets' },
                    },
                    blocks: [
                      { id: 'preview', type: 'record_preview', table: 'Task', key: 'task-tickets', fields: ['title', 'status'] },
                      {
                        id: 'seats',
                        type: 'select',
                        label: 'Preferred Row',
                        variant: 'radio',
                        required: true,
                        options: [
                          { value: 'row_f', label: 'Row F (Center)' },
                          { value: 'row_g', label: 'Row G (Aisle)' },
                        ],
                      },
                      { id: 'purchase_approval', type: 'approval', label: 'Approve $38.50 charge', approvalId: pendingApprovalId, required: true },
                      {
                        id: 'card',
                        type: 'sealed',
                        label: 'One-shot Credit Card',
                        kind: 'card',
                        site: 'https://tickets.example',
                        selector: '#card-number',
                        required: true,
                      },
                    ],
                  },
                },
              },
            ],
            stop: 'toolUse',
            usage: { inputTokens: 40, outputTokens: 25 },
          };
        }
        // Turn 3 (resumed in fresh container!): parse opaque `ephemeral://...` handle from steering message, fill via sealed browser, update task!
        if (turnNum === 3) {
          const allText = turn.messages.map(m => m.content).join('\n');
          // Verify raw card digits NEVER entered the LLM prompt!
          expect(allText).not.toContain(CARD_SECRET);
          const refMatch = /ephemeral:\/\/[^\s"\\]+/u.exec(allText);
          expect(refMatch).not.toBeNull();
          return {
            content: 'Filling sealed one-shot card and updating task.',
            toolCalls: [
              {
                id: 'tc-fill',
                name: 'browser',
                input: { action: 'fill_credential', selector: '#card-number', credentialRef: refMatch![0] },
              },
              {
                id: 'tc-task',
                name: 'tasks.update',
                input: { id: 'task-tickets', status: 'purchased' },
              },
            ],
            stop: 'toolUse',
            usage: { inputTokens: 50, outputTokens: 20 },
          };
        }
        return {
          content: 'Purchased 2 IMAX tickets and marked task purchased.',
          toolCalls: [],
          stop: 'stop',
          usage: { inputTokens: 20, outputTokens: 10 },
        };
      },
    };

    const tempDir = mkdtempSync(join(tmpdir(), 'ss-e2e-tickets-'));
    const runOutcomes: { outcome: string; actionId?: string }[] = [];
    let containerRunCount = 0;
    let latestRunToken = '';
    let routesHandler!: (req: Request) => Promise<Response | null>;
    let agents!: ReturnType<typeof createAgents>;

    try {
      const routerRuntime: RouterRuntimeOptions = {
        authenticate: ctx => agents.authenticator()(ctx),
      };
      mountOperation(
        apiApp,
        taskUpdateSpec,
        async (_ctx, params) => {
          updatedTaskStatus = String(params.body.status);
          return { id: String(params.path.id), status: updatedTaskStatus };
        },
        routerRuntime
      );
      const bridge = createRouterMcpBridge({
        app: apiApp,
        operations,
        tools: mcpToolsList,
        runtime: routerRuntime,
      });

      const sandbox = makeInProcessSandbox(
        () => routesHandler,
        async (env, fetchFn) => {
          containerRunCount++;
          latestRunToken = env.AGENT_RUN_TOKEN!;
          const runId = env.AGENT_RUN_ID!;
          const result = await runPiAgentInstance({
            env,
            fetch: fetchFn,
            cwd: tempDir,
            agentDir: join(tempDir, `pi-agent-${containerRunCount}`),
            suspendOnApproval: true,
            steerPollMs: 0,
            tools: { ...browserPack.handlers, ...fetchPack.handlers },
            toolSchemas: { ...browserPack.schemas, ...fetchPack.schemas },
            // Isolated credential provider for non-bash browser fill_credential (resolves ephemeral:// one-shot secrets)
            credentials: {
              name: 'ephemeral-broker',
              provider: agents.actions.credentialProviderForRun(runId),
            },
          });
          runOutcomes.push({ outcome: result.outcome, ...(result.actionId ? { actionId: result.actionId } : {}) });
        }
      );

      const providers = createProviders({
        model: { default: () => model },
        sandbox: { default: () => sandbox },
      });

      agents = createAgents({
        orm,
        requests: requestsQueue,
        endpoint: 'http://agent.test/api/agent-endpoint',
        providers,
        suspendOnApproval: true,
        sandboxTools: [...browserPack.definitions, ...fetchPack.definitions],
        mcp: ({ principal, request }) => bridge({ principal, request }),
        actions: {
          store: actionStore,
          secrets: secretStore,
          baseUrl: 'https://app.example.com',
          defaultTtlSeconds: 600,
        },
        now,
      });

      const sessionUsers: Record<string, Principal> = {
        'sess-outsider': { subject: 'outsider-charlie', kind: 'user', permissions: ['agents.approve'] },
        'sess-member-no-approve': { subject: 'partner-bob', kind: 'user', permissions: ['tasks.read'] },
        'sess-approver': { subject: 'partner-alice', kind: 'user', permissions: ['tasks.read', 'agents.approve', 'agents.credentials'] },
      };
      const authenticateSession = async (req: Request): Promise<Principal | null> => {
        const cookie = req.headers.get('x-session') ?? '';
        return sessionUsers[cookie] ?? null;
      };

      routesHandler = agents.routes({ authenticate: authenticateSession });
      const actionHandler = agents.actionRoutes({ authenticate: authenticateSession });

      await orm.agentDefinitions.createOne({
        id: 'def-buyer',
        name: 'ticket-buyer',
        role: 'buyer',
        capabilityProfile: 'coding',
        enableInternet: true,
        tools: ['browser', 'fetch', 'http_request', 'bash', 'request_action', 'tasks.*'],
        limits: { maxTurns: 10 },
      });
      await orm.agentPolicies.createOne({ agent: 'def-buyer', operationClass: 'internalWrite', mode: 'auto' });

      // Pre-create a pending approval for the run right after run creation by wrapping handle/create,
      // OR start the run and attach a pending approval before Turn 2:
      const origCreate = orm.agentRuns.createOne.bind(orm.agentRuns);
      // Actually we can create the run row queued first, create the approval tied to run.id, then start!
      const createdRun = await orm.agentRuns.createOne({
        id: 'run-tickets-1',
        agent: 'def-buyer',
        agentName: 'ticket-buyer',
        definitionVersion: 1,
        trigger: 'principal',
        triggerTable: 'Task',
        triggerKey: 'task-tickets',
        targets: [{ table: 'Task', key: 'task-tickets' }],
        status: 'queued',
        input: { task: 'Buy 2 IMAX movie tickets on Regal Cinema and update the task.' },
      });
      const createdApproval = await orm.agentApprovals.createOne({
        id: 'appr-tickets-1',
        agent: 'def-buyer',
        run: createdRun.id,
        operation: 'ticket_purchase',
        operationClass: 'moneyMovement',
        params: { amount: 38.5 },
        paramsHash: 'hash-tickets',
        summary: 'Approve $38.50 ticket purchase',
        permission: 'agents.approve',
        state: 'pending',
      });
      pendingApprovalId = String(createdApproval.id);

      // Start container #1 -> navigates -> calls request_action(waitForSubmission: true) -> durably suspends!
      await agents.handle({ step: 'start', run: String(createdRun.id) });
      for (let i = 0; i < 150; i++) {
        if (runOutcomes.length >= 1) break;
        await new Promise(r => setTimeout(r, 20));
      }
      expect(runOutcomes[0]!.outcome).toBe('waiting');
      capturedActionId = runOutcomes[0]!.actionId!;
      expect(capturedActionId).toBeTruthy();

      const waitingRun = await orm.agentRuns.findOne({ id: { eq: 'run-tickets-1' } });
      expect(waitingRun.status).toBe('waiting');
      expect(waitingRun.input._checkpoint.suspended).toBe(true);
      expect(waitingRun.input._checkpoint.actionId).toBe(capturedActionId);
      capturedActionUrl = `https://app.example.com/a/${capturedActionId}`;

      // --- Group-chat-safe Auth, Row Visibility, and Per-Block RBAC checks on `/a/<id>` ---
      // 1. Unauthenticated visit -> 401 with login redirectTo (zero ambient bearer authority in URL!)
      const unauthRes = await actionHandler(new Request(capturedActionUrl, { method: 'GET' }));
      expect(unauthRes!.status).toBe(401);
      const unauthBody = (await unauthRes!.json()) as any;
      expect(unauthBody.redirectTo).toContain(`/login?next=${encodeURIComponent(`/a/${capturedActionId}`)}`);

      // 2. Authenticated outsider not in Task @audience -> 403 forbidden!
      const outsiderRes = await actionHandler(new Request(capturedActionUrl, { method: 'GET', headers: { 'x-session': 'sess-outsider' } }));
      expect(outsiderRes!.status).toBe(403);

      // 3. Authenticated group member (partner-bob, in audience) WITHOUT agents.approve -> GET shows per-block access, POST submitting approval block -> 403!
      const bobGet = await actionHandler(new Request(capturedActionUrl, { method: 'GET', headers: { 'x-session': 'sess-member-no-approve' } }));
      expect(bobGet!.status).toBe(200);
      const bobDoc = (await bobGet!.json()) as any;
      expect(bobDoc.previews.preview).toEqual({ title: 'Buy 2 movie tickets', status: 'open' });
      const bobApprovalAccess = bobDoc.access.find((a: any) => a.id === 'purchase_approval');
      const bobSeatsAccess = bobDoc.access.find((a: any) => a.id === 'seats');
      expect(bobApprovalAccess.writable).toBe(false);
      expect(bobSeatsAccess.writable).toBe(true);

      const bobSubmit = await actionHandler(
        new Request(`${capturedActionUrl}/submit`, {
          method: 'POST',
          headers: { 'x-session': 'sess-member-no-approve', 'content-type': 'application/json' },
          body: JSON.stringify({ values: { seats: 'row_f', purchase_approval: 'approved', card: CARD_SECRET } }),
        })
      );
      expect(bobSubmit!.status).toBe(403);

      // 4. Authenticated approver (partner-alice, in audience + agents.approve) submits seats + approval + one-shot sealed card!
      const aliceSubmit = await actionHandler(
        new Request(`${capturedActionUrl}/submit`, {
          method: 'POST',
          headers: { 'x-session': 'sess-approver', 'content-type': 'application/json' },
          body: JSON.stringify({ values: { seats: 'row_g', purchase_approval: 'approved', card: CARD_SECRET } }),
        })
      );
      expect(aliceSubmit!.status).toBe(200);
      const submitJson = (await aliceSubmit!.json()) as any;
      expect(submitJson.state).toBe('submitted');
      expect(submitJson.approvalDecisions[pendingApprovalId]).toBe('approved');
      expect(submitJson.ephemeralRefs.length).toBe(1);
      const ephemeralRef = String(submitJson.ephemeralRefs[0].ref);
      expect(ephemeralRef.startsWith('ephemeral://')).toBe(true);
      // Zero plaintext card digits in HTTP response or persisted Action!
      expect(JSON.stringify(submitJson)).not.toContain(CARD_SECRET);
      const storedAction = await agents.actions.get(capturedActionId);
      expect(JSON.stringify(storedAction)).not.toContain(CARD_SECRET);
      expect((await orm.agentApprovals.findOne({ id: { eq: pendingApprovalId } })).state).toBe('approved');

      // 5. True ephemerality: re-opening or re-submitting `/a/<id>` immediately returns 410 Gone!
      const replayGet = await actionHandler(new Request(capturedActionUrl, { method: 'GET', headers: { 'x-session': 'sess-approver' } }));
      expect(replayGet!.status).toBe(410);
      const replayPost = await actionHandler(
        new Request(`${capturedActionUrl}/submit`, {
          method: 'POST',
          headers: { 'x-session': 'sess-approver', 'content-type': 'application/json' },
          body: JSON.stringify({ values: { seats: 'row_f' } }),
        })
      );
      expect(replayPost!.status).toBe(410);

      // 6. Verify workflow queued `{ step: 'start', run: 'run-tickets-1' }` to wake the suspended run!
      const queuedStarts = (orm.__queueMessages['agent_requests'] ?? []).filter((m: any) => m.step === 'start' && m.run === 'run-tickets-1');
      expect(queuedStarts.length).toBe(1);

      // 7. Verify hard `bash` lockout on `/gate` while the unconsumed ephemeral secret is active on the run!
      // Start container #2 (resumed from checkpoint), first checking bash gate while secret is active by temporarily inspecting before fill:
      expect(await secretStore.hasActiveForRun('run-tickets-1', now())).toBe(true);
      // Simulate checking `/gate` for bash while secret is active by issuing a direct gate check once container #2 has a token — or test via a second open secret right after!
      await agents.handle({ step: 'start', run: 'run-tickets-1' });
      for (let i = 0; i < 150; i++) {
        if (runOutcomes.length >= 2) break;
        await new Promise(r => setTimeout(r, 20));
      }
      expect(runOutcomes[1]!.outcome).toBe('done');
      expect(containerRunCount).toBe(2);

      // 8. Browser filled exact one-shot card into #card-number on https://tickets.example, and task was updated via bridged MCP!
      expect(filledFields).toEqual([{ selector: '#card-number', value: CARD_SECRET, url: 'https://tickets.example/checkout' }]);
      expect(updatedTaskStatus).toBe('purchased');

      // 9. One-shot & hard wipe verification: secret is gone immediately after consumption!
      expect(await secretStore.hasActiveForRun('run-tickets-1', now())).toBe(false);
      await expect(
        secretStore.consume(ephemeralRef, 'run-tickets-1', { kind: 'fill', site: 'https://tickets.example', selector: '#card-number' }, now())
      ).rejects.toThrow(InjectionError);

      // 10. Zero card digits EVER leaked into transcript or run row!
      const transcript = await agents.transcript('run-tickets-1');
      expect(JSON.stringify(transcript)).not.toContain(CARD_SECRET);
      const finalRunRow = await orm.agentRuns.findOne({ id: { eq: 'run-tickets-1' } });
      expect(JSON.stringify(finalRunRow)).not.toContain(CARD_SECRET);

      // 11. Explicit bash lockout check on `/gate` while an ephemeral secret is active:
      await secretStore.seal({
        runId: 'run-tickets-1',
        actionId: 'act-lock',
        blockId: 'otp',
        kind: 'otp',
        value: '998877',
        expiresAt: new Date(now().getTime() + 60_000),
      });
      const gateBashRes = await routesHandler(
        new Request('http://agent.test/api/agent-endpoint/gate', {
          method: 'POST',
          headers: { authorization: `Bearer ${latestRunToken}`, 'content-type': 'application/json' },
          body: JSON.stringify({ tool: 'bash', input: { command: 'env' }, phase: 'pre' }),
        })
      );
      expect(gateBashRes!.status).toBe(403);
      const gateBashBody = (await gateBashRes!.json()) as any;
      expect(gateBashBody.code).toBe('bash_locked_during_credential_step');

      // Once wiped, bash is allowed again!
      await secretStore.wipeAction('act-lock');
      const gateBashAfter = await routesHandler(
        new Request('http://agent.test/api/agent-endpoint/gate', {
          method: 'POST',
          headers: { authorization: `Bearer ${latestRunToken}`, 'content-type': 'application/json' },
          body: JSON.stringify({ tool: 'bash', input: { command: 'echo ok' }, phase: 'pre' }),
        })
      );
      expect(gateBashAfter!.status).toBe(200);

      // 12. TTL auto-expiry returns 410 Gone and wipes secrets!
      const expiringAction = await actionStore.create({
        id: 'act-ttl',
        runId: 'run-tickets-1',
        agentId: 'def-buyer',
        agentName: 'ticket-buyer',
        state: 'open',
        spec: {
          context: { reason: 'Short TTL test', target: { table: 'Task', key: 'task-tickets' } },
          blocks: [{ id: 'ok', type: 'boolean', label: 'Confirm' }],
        },
        target: { table: 'Task', key: 'task-tickets' },
        createdAt: now().toISOString(),
        expiresAt: new Date(now().getTime() + 60_000).toISOString(),
      });
      clock = new Date(now().getTime() + 120_000);
      const expiredRes = await actionHandler(
        new Request(`https://app.example.com/a/${expiringAction.id}`, {
          method: 'GET',
          headers: { 'x-session': 'sess-approver' },
        })
      );
      expect(expiredRes!.status).toBe(410);
      expect((await actionStore.get(expiringAction.id))!.state).toBe('expired');
    } finally {
      await browserPack.close();
      rmSync(tempDir, { recursive: true, force: true });
    }
  });

  test('multi-replica durable stores: OrmActionStore auto-detection, Bucket/KV AES-256-GCM shared secrets with MemoryStore atomic claim, attachMcp, and steerFromInbound RBAC', async () => {
    const sharedKeyHex = '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef';

    // 1. Shared Bucket ciphertext backend + MemoryStore atomic claim across two replica store instances
    const bucketObjs = new Map<string, Uint8Array>();
    const mockBucket = {
      async put(name: string, body: any) {
        const text = typeof body === 'string' ? body : await new Response(body).text();
        bucketObjs.set(name, new TextEncoder().encode(text));
      },
      async get(name: string) {
        const bytes = bucketObjs.get(name);
        if (!bytes) return null;
        return {
          body: new ReadableStream<Uint8Array>({
            start(c) {
              c.enqueue(bytes);
              c.close();
            },
          }),
        } as any;
      },
      async delete(name: string) {
        bucketObjs.delete(name);
      },
      async list(opts?: { prefix?: string }) {
        const prefix = opts?.prefix ?? '';
        const objects = [...bucketObjs.keys()].filter(k => k.startsWith(prefix)).map(name => ({ name, size: bucketObjs.get(name)!.length, updatedAt: new Date() }));
        return { objects };
      },
    };
    const claimStore = new InProcessMemoryStore('shared');
    const replicaA = createEncryptedEphemeralSecretStore({
      backend: createBucketCiphertextBackend(mockBucket),
      key: sharedKeyHex,
      claimStore,
    });
    const replicaB = createEncryptedEphemeralSecretStore({
      backend: createBucketCiphertextBackend(mockBucket),
      key: sharedKeyHex,
      claimStore,
    });

    const sealed = await replicaA.seal({
      runId: 'run-rep',
      actionId: 'act-rep',
      blockId: 'card',
      kind: 'card',
      value: '5555-4444-3333-2222',
      site: 'https://checkout.example',
      selector: '#cc',
      expiresAt: new Date(Date.now() + 60_000),
    });
    // Ciphertext stored in bucket contains ZERO plaintext card digits
    const storedRaw = new TextDecoder().decode([...bucketObjs.values()][0]!);
    expect(storedRaw).not.toContain('5555-4444-3333-2222');
    expect(await replicaB.hasActiveForRun('run-rep')).toBe(true);

    // Replica B consumes it once -> succeeds and deletes object from bucket!
    const inj = await replicaB.consume(sealed.ref, 'run-rep', { kind: 'fill', site: 'https://checkout.example', selector: '#cc' });
    let filled = '';
    await applyInjection(inj, {
      fill(_s, v) {
        filled = v;
      },
      setHeader() {},
    });
    expect(filled).toBe('5555-4444-3333-2222');
    expect(bucketObjs.size).toBe(0);
    // Second consumption on Replica A fails immediately
    await expect(replicaA.consume(sealed.ref, 'run-rep', { kind: 'fill', site: 'https://checkout.example', selector: '#cc' })).rejects.toThrow(InjectionError);

    // 2. KV ciphertext backend (Cloudflare Workers KV shape)
    const kvMap = new Map<string, string>();
    const kvStore = createEncryptedEphemeralSecretStore({
      backend: createKvCiphertextBackend({
        async get(k) {
          return kvMap.get(k) ?? null;
        },
        async put(k, v) {
          kvMap.set(k, v);
        },
        async delete(k) {
          kvMap.delete(k);
        },
        async list(opts) {
          const p = opts?.prefix ?? '';
          return { keys: [...kvMap.keys()].filter(k => k.startsWith(p)).map(name => ({ name })) };
        },
      }),
      key: sharedKeyHex,
    });
    const kvRef = await kvStore.seal({
      runId: 'run-kv',
      actionId: 'act-kv',
      blockId: 'otp',
      kind: 'otp',
      value: '123456',
      expiresAt: new Date(Date.now() + 60_000),
    });
    expect(kvMap.size).toBe(1);
    const kvInj = await kvStore.consume(kvRef.ref, 'run-kv', { kind: 'header', site: 'https://api.example', name: 'x-otp' });
    let otpHeader = '';
    await applyInjection(kvInj, {
      fill() {},
      setHeader(_n, v) {
        otpHeader = v;
      },
    });
    expect(otpHeader).toBe('123456');
    expect(kvMap.size).toBe(0);

    // 3. OrmActionStore auto-detection when ORM declares @agents("actions") + steerFromInbound DB RBAC
    const orm = createMockOrm();
    const actionRows: Row[] = [];
    orm.agentActions = {
      def: { name: 'AgentAction', key: 'id', agents: 'actions' },
      async findOne(where: Record<string, any>) {
        return actionRows.find(r => String(r.id) === String(where.id?.eq)) ?? null;
      },
      async findMany(where: Record<string, any>) {
        return {
          rows: actionRows.filter(r => {
            if (where.run?.eq && String(r.run) !== String(where.run.eq)) return false;
            if (where.state?.eq && String(r.state) !== String(where.state.eq)) return false;
            if (where.expiresAt?.lte && !(new Date(r.expiresAt).getTime() <= new Date(where.expiresAt.lte).getTime())) return false;
            return true;
          }),
        };
      },
      async createOne(v: Row) {
        const row = structuredClone(v);
        actionRows.push(row);
        return structuredClone(row);
      },
      async updateOne(id: string, patch: Row) {
        const idx = actionRows.findIndex(r => String(r.id) === String(id));
        actionRows[idx] = { ...actionRows[idx]!, ...structuredClone(patch) };
        return structuredClone(actionRows[idx]!);
      },
    };
    const origAsSystem = orm.asSystem.bind(orm);
    orm.asSystem = () => {
      const v = origAsSystem();
      v.agentActions = orm.agentActions;
      return v;
    };

    const ormActionStore = createOrmActionStore(orm);
    await ormActionStore.create({
      id: 'act-db-1',
      runId: 'run-db-1',
      agentId: 'def-1',
      agentName: 'agent-1',
      state: 'open',
      spec: { context: { reason: 'DB persisted action' }, blocks: [{ id: 'ok', type: 'boolean', label: 'Confirm' }] },
      target: { table: 'Task', key: 'task-1' },
      createdAt: new Date().toISOString(),
      expiresAt: new Date(Date.now() + 60_000).toISOString(),
    });
    expect(actionRows.length).toBe(1);
    expect((await ormActionStore.get('act-db-1'))?.target).toEqual({ table: 'Task', key: 'task-1' });

    // steerFromInbound checks real DB role permissions
    await orm.roles.createOne({ id: 'role-steerer', name: 'steerer', permissions: ['agents.steer'], reaches: [] });
    await orm.userRoleGrants.createOne({ id: 'urg-1', userId: 'user-allowed', roleId: 'role-steerer' });
    await orm.agentRuns.createOne({
      id: 'run-steer-1',
      agent: 'def-1',
      agentName: 'agent-1',
      status: 'running',
      input: { threadId: 'iMessage;+;chat-db-steer' },
    });
    const agents = createAgents({
      orm,
      requests: requestsQueue,
      endpoint: 'http://agent.test/api/agent-endpoint',
    });
    // Unauthorized user gets null (refused)
    const denied = await agents.steerFromInbound({
      sender: { kind: 'user', subject: 'user-random' },
      channel: 'imessage',
      from: '+15550000001',
      body: 'hijack',
      threadId: 'iMessage;+;chat-db-steer',
    });
    expect(denied).toBeNull();
    // Authorized user (with agents.steer via UserRoleGrant) steers the run!
    const ok = await agents.steerFromInbound({
      sender: { kind: 'user', subject: 'user-allowed' },
      channel: 'imessage',
      from: '+15550000002',
      body: 'Switch to 8pm',
      threadId: 'iMessage;+;chat-db-steer',
    });
    expect(ok).toEqual({ steered: true, runId: 'run-steer-1' });
    // userMcpTools returns null before attachMcp
    const principal = { subject: 'user-allowed', kind: 'user' as const, permissions: ['finances.read', 'tasks.task.create'] };
    expect(await agents.userMcpTools(principal)).toBeNull();
    // attachMcp works after construction and powers userMcpTools with readOnly/allowWrite/instructions filtering
    const called: string[] = [];
    agents.attachMcp(() => ({
      instructions: 'Amounts are integer cents.',
      list: () => [
        { name: 'list_transactions', description: 'List txns', inputSchema: { type: 'object', properties: {} }, annotations: { readOnlyHint: true } },
        { name: 'create_task', description: 'Create task', inputSchema: { type: 'object', properties: {} }, annotations: { readOnlyHint: false } },
        { name: 'delete_account', description: 'Delete account', inputSchema: { type: 'object', properties: {} }, annotations: { readOnlyHint: false } },
        { name: 'platform_deploy', description: 'Plane 2', inputSchema: { type: 'object', properties: {} }, annotations: { readOnlyHint: true } },
      ],
      call: async (name, args) => {
        called.push(name);
        return { result: { name, args } };
      },
    }));
    const readSet = await agents.userMcpTools(principal, { readOnly: true, allowWrite: ['create_task'] });
    expect(readSet).not.toBeNull();
    expect(readSet!.instructions).toBe('Amounts are integer cents.');
    expect((await readSet!.list()).map(t => t.name)).toEqual(['list_transactions', 'create_task']);
    expect(await readSet!.call('list_transactions', { start: '2026-09-01' })).toEqual({ result: { name: 'list_transactions', args: { start: '2026-09-01' } } });
    expect(await readSet!.call('create_task', { title: 'Check Misc' })).toEqual({ result: { name: 'create_task', args: { title: 'Check Misc' } } });
    const blockedWrite = await readSet!.call('delete_account', {});
    expect('problem' in blockedWrite && blockedWrite.problem.status).toBe(404);
    const blockedPlane2 = await readSet!.call('platform_deploy', {});
    expect('problem' in blockedPlane2 && blockedPlane2.problem.status).toBe(403);
    expect(called).toEqual(['list_transactions', 'create_task']);
  });

  test('alignment: diff_preview block, discover_tools alias, browser fill_secret & submit moneyMovement gate, GET /steer SSE, and expireDue wake', async () => {
    // 1. diff_preview block validation (allows plain code diff, rejects javascript: previewUrl, read-only RBAC)
    const diffSpec = validateActionSpec({
      context: { reason: 'Approve deployment of Vehicles table' },
      blocks: [
        {
          id: 'preview',
          type: 'diff_preview',
          label: 'Vehicles PR diff',
          summary: 'Adds Vehicle table and /vehicles page',
          diff: '+ export function Vehicles() { return <div onclick="safe-in-code">ok</div>; }',
          migrationPlan: 'CREATE TABLE vehicle (id UUID PRIMARY KEY);',
          previewUrl: 'https://preview-123.example.workers.dev',
          commitSha: 'abcdef1234567890',
          migrationHash: 'sha256:999',
          checks: [{ name: 'superschematic check', status: 'passed' }],
          permission: 'platform.deploy',
        },
        { id: 'deploy', type: 'approval', label: 'Deploy to Production', approvalId: 'app-1', permission: 'platform.deploy', required: true },
      ],
    });
    expect(diffSpec.blocks[0]?.type).toBe('diff_preview');
    expect(() =>
      validateActionSpec({
        context: { reason: 'bad url' },
        blocks: [{ id: 'preview', type: 'diff_preview', previewUrl: 'javascript:alert(1)' }],
      })
    ).toThrow(ActionValidationError);

    const noDeployAccess = evaluateActionAccess({ subject: 'u1', kind: 'user', permissions: ['agents.approve'] }, diffSpec);
    expect(noDeployAccess[0]).toMatchObject({ id: 'preview', readable: false, writable: false });
    const deployerAccess = evaluateActionAccess({ subject: 'u2', kind: 'user', permissions: ['platform.deploy'] }, diffSpec);
    expect(deployerAccess[0]).toMatchObject({ id: 'preview', readable: true, writable: false });
    expect(deployerAccess[1]).toMatchObject({ id: 'deploy', readable: true, writable: true });

    // 2. browser.fill_secret({ selector, ref }) + submit action
    const filled: Array<{ selector: string; value: string }> = [];
    const clicked: string[] = [];
    const browserPack = createBrowserTool({
      driver: {
        currentUrl: () => 'https://tickets.example.com/checkout',
        goto: async url => ({ url, title: 'Checkout', status: 200 }),
        click: async selector => {
          clicked.push(selector);
        },
        fill: async (selector, value) => {
          filled.push({ selector, value });
        },
        textContent: async () => 'Checkout',
      },
    });
    const usedRefs: string[] = [];
    const resFill = await browserPack.handlers.browser!(
      { action: 'fill_secret', selector: '#card-number', ref: 'ephemeral://act-1/card' },
      {
        runId: 'run-b',
        enableInternet: true,
        credentials: [{ ref: 'ephemeral://act-1/card', site: 'https://tickets.example.com', selector: '#card-number' }],
        useCredential: async (ref, _target, runner) => {
          usedRefs.push(ref);
          await runner.fill('#card-number', '4242-0000-0000-4242');
        },
      }
    );
    expect(resFill).toMatchObject({ ok: true, filled: '#card-number', ref: 'ephemeral://act-1/card', untrusted: true });
    expect(usedRefs).toEqual(['ephemeral://act-1/card']);
    expect(filled).toEqual([{ selector: '#card-number', value: '4242-0000-0000-4242' }]);

    const resSubmit = await browserPack.handlers.browser!(
      { action: 'submit', selector: '#pay-now' },
      { runId: 'run-b', enableInternet: true, credentials: [], useCredential: async () => undefined }
    );
    expect(resSubmit).toMatchObject({ ok: true, action: 'submit', untrusted: true });
    expect(clicked).toEqual(['#pay-now']);

    // 3. /gate classifies browser submit as moneyMovement (428 ask), fill_secret as internalWrite+untrusted, discover_tools works, GET /steer SSE streams, and expireDue wakes suspended run
    const nowTime = new Date();
    let clock = nowTime;
    const orm = createMockOrm();
    const bigCatalog = Array.from({ length: 10 }, (_, idx) => ({
      name: `tasks.op_${idx}`,
      description: `Task operation ${idx}`,
      inputSchema: { type: 'object', properties: {} },
    }));
    const actionStore = new MemoryActionStore();
    const secretStore = new MemoryEphemeralSecretStore();
    let capturedToken = '';
    const providers = createProviders({
      sandbox: {
        default: () => ({
          async start(spec) {
            capturedToken = spec.secrets?.AGENT_RUN_TOKEN?.reveal() ?? '';
            return { id: 'sb-align-1', startedAt: clock };
          },
          async cancel() {},
          async status(id) {
            return { id, state: 'running' };
          },
          async cost(id) {
            return { id, wallSeconds: 1, cpuSeconds: 1 };
          },
        }),
      },
    });
    const agents = createAgents({
      orm,
      requests: requestsQueue,
      endpoint: 'http://agent.test/api/agent-endpoint',
      providers,
      now: () => clock,
      toolDiscovery: { threshold: 5, toolName: 'discover_tools' },
      mcp: {
        list: () => bigCatalog,
        call: async name => ({ result: { called: name } }),
      },
      actions: {
        store: actionStore,
        secrets: secretStore,
        baseUrl: 'https://app.example.com',
      },
    });
    const def = await orm.agentDefinitions.createOne({
      id: 'def-align',
      name: 'align-agent',
      role: 'r-align',
      tools: ['browser', 'tasks.*', 'request_action', 'discover_tools'],
      limits: { capabilityProfile: 'browser', enableInternet: true },
    });
    await orm.roles.createOne({ id: 'r-align', name: 'r-align', permissions: ['*'], reaches: [] });
    await orm.tasks.createOne({ id: 't1', title: 'Movie Tickets' });
    await agents.handle({
      agent: def.name,
      trigger: 'principal',
      targets: [{ table: 'Task', key: 't1' }],
    });
    const run = (await orm.agentRuns.findMany()).rows[0]!;
    const token = capturedToken;
    expect(token).toMatch(/^grant_/u);
    const handler = agents.routes({
      authenticate: async () => ({ subject: 'partner-1', kind: 'user', permissions: ['agents.steer', 'agents.approve'] }),
    });

    // POST /gate on browser submit -> 428 moneyMovement approval_required
    const gateSubmit = await handler(
      new Request('http://agent.test/api/agent-endpoint/gate', {
        method: 'POST',
        headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
        body: JSON.stringify({ tool: 'browser', input: { action: 'submit', selector: '#pay-now' } }),
      })
    );
    expect(gateSubmit?.status).toBe(428);

    // POST /gate on browser fill_secret is internalWrite + untrusted: true (already authorized via /a/<id> sealed submit)
    const gateFillSecret = await handler(
      new Request('http://agent.test/api/agent-endpoint/gate', {
        method: 'POST',
        headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
        body: JSON.stringify({ tool: 'browser', input: { action: 'fill_secret', selector: '#card', ref: 'ephemeral://act-1/card' } }),
      })
    );
    expect(gateFillSecret?.status).toBe(200);
    expect(await gateFillSecret!.json()).toMatchObject({ allowed: true, untrusted: true });

    // discover_tools & search_tools alias both work on MCP
    const mcpPrincipal = (await agents.principalOf(new Request('http://agent.test/', { headers: { authorization: `Bearer ${token}` } })))!;
    const mcpSet = await agents.mcpTools(mcpPrincipal);
    const listedNames = (await mcpSet.list()).map(t => t.name);
    expect(listedNames).toContain('discover_tools');
    const discoveredViaAlias = await mcpSet.call('search_tools', { query: 'op_3' });
    expect((discoveredViaAlias as { result?: { activated?: Array<{ name: string }> } }).result?.activated?.map(a => a.name)).toContain('tasks.op_3');

    // GET /steer with Accept: text/event-stream streams SSE steer + sync events
    await agents.steer({ subject: 'partner-1', kind: 'user', permissions: ['agents.steer'] }, String(run.id), { message: 'Use aisle seats' });
    const steerSse = await handler(
      new Request('http://agent.test/api/agent-endpoint/steer?after=0', {
        method: 'GET',
        headers: { authorization: `Bearer ${token}`, accept: 'text/event-stream' },
      })
    );
    expect(steerSse?.status).toBe(200);
    expect(steerSse?.headers.get('content-type')).toContain('text/event-stream');
    const sseBody = await steerSse!.text();
    expect(sseBody).toContain('event: steer\n');
    expect(sseBody).toContain('Use aisle seats');
    expect(sseBody).toContain('event: sync\n');

    // expireDue() wakes suspended run waiting on an expired action and wipes secrets
    await actionStore.create({
      id: 'act-exp-1',
      runId: String(run.id),
      agent: String(def.id),
      agentName: String(def.name),
      state: 'open',
      spec: { context: { reason: 'Enter OTP' }, blocks: [{ id: 'otp', type: 'sealed', label: 'OTP', kind: 'otp', required: true }] },
      createdAt: clock.toISOString(),
      expiresAt: new Date(clock.getTime() + 60_000).toISOString(),
    });
    await orm.agentRuns.updateOne(run.id, {
      status: 'waiting',
      input: {
        _checkpoint: {
          version: 1,
          approvalId: '',
          actionId: 'act-exp-1',
          suspended: true,
          suspendedAt: clock.toISOString(),
          pendingToolCalls: [],
        },
      },
    });
    clock = new Date(clock.getTime() + 120_000);
    const expiredCount = await agents.actions.expireDue();
    expect(expiredCount).toBe(1);
    expect((await actionStore.get('act-exp-1'))?.state).toBe('expired');
    const queued = (orm.__queueMessages.agent_requests ?? []) as Array<{ step?: string; run?: string }>;
    expect(queued.some(m => m.step === 'start' && m.run === String(run.id))).toBe(true);
  });

  test('live verification fixes: TableDefinition.agents accepts actions, MCP bridge propagates Principal past IdentityService without opening external /api/*, and POST /credential-fill powers remote non-bash browser.fill_secret', async () => {
    // 1. Compile-time & runtime check: TableDefinition.agents includes 'actions'.
    const actionTableDef: Pick<TableDefinition, 'name' | 'agents'> = {
      name: 'AgentAction',
      agents: 'actions',
    };
    expect(actionTableDef.agents).toBe('actions');

    // 2. Generated MCP CRUD bridge + IdentityService (rejects Bearer grant_... on external HTTP).
    const orm = createMockOrm();
    const requestsQueue = makeQueueDef<AgentRunRequest>('agent_requests');
    let identityCalls = 0;
    const identityLikeAuth = Object.assign(
      async (ctx: { headers: Headers }): Promise<Principal | null> => {
        identityCalls++;
        const auth = ctx.headers.get('authorization') ?? '';
        // Mimics IdentityService: rejects agent grant_... tokens and only accepts user sessions.
        if (auth === 'Bearer session_human_1') {
          return { subject: 'human-1', kind: 'user', permissions: ['tasks.read'] };
        }
        return null;
      },
      { readsAuthorization: true }
    );
    const routerRuntime: RouterRuntimeOptions = { authenticate: identityLikeAuth };
    const app = new Hono();
    const listTasksSpec: OperationSpec = {
      name: 'list_tasks',
      namespace: 'tasks',
      method: 'GET',
      path: '/tasks',
      pathParams: [],
      queryParams: [],
      bodyParams: [],
      auth: { public: false, required: true, permissions: ['tasks.read'] },
    };
    const deleteTaskSpec: OperationSpec = {
      name: 'delete_task',
      namespace: 'tasks',
      method: 'DELETE',
      path: '/tasks/:id',
      pathParams: ['id'],
      queryParams: [],
      bodyParams: [],
      auth: { public: false, required: true, permissions: ['tasks.delete'] },
    };
    const internalOnlySpec: OperationSpec = {
      name: 'internal_probe',
      namespace: 'tasks',
      method: 'GET',
      path: '/internal-probe',
      pathParams: [],
      queryParams: [],
      bodyParams: [],
      auth: { public: false, required: true, permissions: ['tasks.read'] },
    };

    let observedCallerSubject: string | undefined;
    let observedCallerKind: string | undefined;
    let nestedUnauthStatus = 0;
    mountOperation(
      app,
      listTasksSpec,
      async ctx => {
        observedCallerSubject = ctx.principal?.subject;
        observedCallerKind = currentAccess()?.kind;
        // Nested unauthenticated in-process fetch MUST NOT inherit the outer bridged principal.
        const nested = await app.fetch(new Request('http://api.test/internal-probe'));
        nestedUnauthStatus = nested.status;
        return { tasks: [{ id: 't1', title: 'Buy movie tickets' }] };
      },
      routerRuntime
    );
    mountOperation(app, deleteTaskSpec, async () => ({ deleted: true }), routerRuntime);
    mountOperation(app, internalOnlySpec, async () => ({ ok: true }), routerRuntime);

    const mcpToolsSpec: McpRouteTool[] = [
      { name: 'list_tasks', operation: 'tasks.list_tasks', description: 'List tasks', inputSchema: { type: 'object', properties: {} }, arguments: [] },
      { name: 'delete_task', operation: 'tasks.delete_task', description: 'Delete task', inputSchema: { type: 'object', properties: { id: { type: 'string' } }, required: ['id'] }, arguments: [{ key: 'id', in: 'path', name: 'id' }] },
    ];
    const bridge = createRouterMcpBridge({
      app,
      operations: { 'tasks.list_tasks': listTasksSpec, 'tasks.delete_task': deleteTaskSpec },
      tools: mcpToolsSpec,
      runtime: routerRuntime,
      mount: { api: 'finances-api', version: '1', requiresAuth: true },
    });

    let capturedBrowserToken = '';
    let capturedCodingToken = '';
    const sandbox: SandboxProvider = {
      async start(spec) {
        const tok = (spec.secrets.AGENT_RUN_TOKEN as { reveal(): string }).reveal();
        if (spec.env.AGENT_NAME === 'browser-agent') capturedBrowserToken = tok;
        else capturedCodingToken = tok;
        return { id: `inst_${spec.runId}`, startedAt: new Date() };
      },
      async poll() {
        return { state: 'running' };
      },
      async stop() {
        return { cost: { wallSeconds: 1 } };
      },
      async logs() {
        return '';
      },
    };
    let turnStep = 0;
    let ephemeralRefToFill = '';
    const model: ModelProvider = {
      async complete() {
        turnStep++;
        if (turnStep === 1) {
          return {
            content: '',
            toolCalls: [{ id: 'tc_nav', name: 'browser', input: { action: 'navigate', url: 'https://tickets.example.com/checkout' } }],
            usage: { inputTokens: 10, outputTokens: 10 },
            stop: 'tool_use',
          };
        }
        if (turnStep === 2) {
          return {
            content: '',
            toolCalls: [{ id: 'tc_fill', name: 'browser', input: { action: 'fill_secret', selector: '#card-number', ref: ephemeralRefToFill } }],
            usage: { inputTokens: 10, outputTokens: 10 },
            stop: 'tool_use',
          };
        }
        return { content: 'Card filled cleanly without local credential provider', toolCalls: [], usage: { inputTokens: 5, outputTokens: 5 }, stop: 'end' };
      },
    };

    let activePageUrl = '';
    const filledInputs: { selector: string; value: string }[] = [];
    const mockDriver: BrowserDriver = {
      async goto(url) {
        activePageUrl = url;
        return { url, title: 'Checkout' };
      },
      currentUrl() {
        return activePageUrl;
      },
      async click() {},
      async fill(selector, value) {
        filledInputs.push({ selector, value });
      },
      async textContent() {
        return 'Checkout';
      },
      async close() {},
    };
    const browserPack = createBrowserTool({ driver: mockDriver });

    const actionStore = new MemoryActionStore();
    const secretStore = new MemoryEphemeralSecretStore();
    const agents = createAgents({
      orm,
      requests: requestsQueue,
      endpoint: 'http://agent.test/api/agent-endpoint',
      providers: createProviders({ model: { default: () => model }, sandbox: { default: () => sandbox } }),
      sandboxTools: [...browserPack.definitions],
      actions: { store: actionStore, secrets: secretStore, baseUrl: 'https://app.example.com' },
    });
    agents.attachMcp(ctx => bridge({ principal: ctx.principal, ...(ctx.request ? { request: ctx.request } : {}) }));

    await orm.roles.createOne({ id: 'r-tasks', name: 'r-tasks', permissions: ['tasks.read'], reaches: [] });
    await orm.tasks.createOne({ id: 't1', title: 'Buy movie tickets' });
    const browserDef = await orm.agentDefinitions.createOne({
      id: 'def-browser-remote',
      name: 'browser-agent',
      role: 'r-tasks',
      tools: ['list_tasks', 'delete_task', 'browser'],
      limits: { capabilityProfile: 'browser', enableInternet: true },
    });
    const codingDef = await orm.agentDefinitions.createOne({
      id: 'def-coding-remote',
      name: 'coding-agent',
      role: 'r-tasks',
      tools: ['bash', 'browser'],
      limits: { capabilityProfile: 'coding', enableInternet: true },
    });

    await agents.handle({ agent: browserDef.name, trigger: 'principal', targets: [{ table: 'Task', key: 't1' }] });
    await agents.handle({ agent: codingDef.name, trigger: 'principal', targets: [{ table: 'Task', key: 't1' }] });
    expect(capturedBrowserToken).toMatch(/^grant_/u);
    expect(capturedCodingToken).toMatch(/^grant_/u);

    // Direct external HTTP to /tasks with Bearer grant_... STILL fails with 401!
    const externalAttempt = await app.fetch(
      new Request('http://api.test/tasks', { headers: { authorization: `Bearer ${capturedBrowserToken}` } })
    );
    expect(externalAttempt.status).toBe(401);

    // Bridged MCP call to list_tasks SUCCEEDS with the verified agent Principal (even though rawRequest carries Bearer grant_...)!
    const routeHandler = agents.routes({
      authenticate: async () => ({ subject: 'human-1', kind: 'user', permissions: ['agents.approve', 'tasks.read'] }),
    });
    const mcpCallRes = await routeHandler(
      new Request('http://agent.test/api/agent-endpoint/mcp', {
        method: 'POST',
        headers: {
          authorization: `Bearer ${capturedBrowserToken}`,
          'content-type': 'application/json',
          accept: 'application/json, text/event-stream',
        },
        body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: 'list_tasks', arguments: {} } }),
      })
    );
    expect(mcpCallRes?.status).toBe(200);
    const mcpRaw = await mcpCallRes!.text();
    expect(mcpRaw).toContain('Buy movie tickets');
    expect(observedCallerSubject).toBeTruthy();
    expect(observedCallerKind).toBe('agent');
    expect(nestedUnauthStatus).toBe(401);

    // delete_task (permission tasks.delete not held by role) is NOT offered / refused.
    const deleteAttempt = await routeHandler(
      new Request('http://agent.test/api/agent-endpoint/mcp', {
        method: 'POST',
        headers: {
          authorization: `Bearer ${capturedBrowserToken}`,
          'content-type': 'application/json',
          accept: 'application/json, text/event-stream',
        },
        body: JSON.stringify({ jsonrpc: '2.0', id: 2, method: 'tools/call', params: { name: 'delete_task', arguments: { id: 't1' } } }),
      })
    );
    const deleteText = await deleteAttempt!.text();
    expect(deleteText).toContain('no tool delete_task');

    // 3. Out-of-process browser.fill_secret via POST /credential-fill from an isolated Pi container (NO local options.credentials).
    const allRuns = (await orm.agentRuns.findMany()).rows;
    const browserRun = allRuns.find((r: any) => r.agentName === 'browser-agent')!;
    const codingRun = allRuns.find((r: any) => r.agentName === 'coding-agent')!;

    const sealedCard = await secretStore.seal({
      actionId: 'act-remote-fill',
      blockId: 'card',
      runId: String(browserRun.id),
      kind: 'card',
      value: '4111-1111-1111-4242',
      site: 'https://tickets.example.com',
      selector: '#card-number',
      expiresAt: new Date(Date.now() + 300_000),
    });
    ephemeralRefToFill = sealedCard.ref;

    // Also seal one for the coding (bash-capable) run to prove bash_secret_wall refuses it without consuming!
    const codingSecret = await secretStore.seal({
      actionId: 'act-coding-fill',
      blockId: 'card',
      runId: String(codingRun.id),
      kind: 'card',
      value: '4222-2222-2222-4242',
      site: 'https://tickets.example.com',
      selector: '#card-number',
      expiresAt: new Date(Date.now() + 300_000),
    });

    // Bash-capable coding agent calling POST /credential-fill MUST get 403 bash_secret_wall.
    const codingFillRes = await routeHandler(
      new Request('http://agent.test/api/agent-endpoint/credential-fill', {
        method: 'POST',
        headers: { authorization: `Bearer ${capturedCodingToken}`, 'content-type': 'application/json' },
        body: JSON.stringify({ ref: codingSecret.ref, site: 'https://tickets.example.com', selector: '#card-number' }),
      })
    );
    expect(codingFillRes?.status).toBe(403);
    expect(await codingFillRes!.json()).toMatchObject({ code: 'bash_secret_wall' });
    // Secret was NOT consumed by the refused call.
    expect(await secretStore.hasActiveForRun(String(codingRun.id), new Date())).toBe(true);

    // Wrong site or wrong selector on browser run returns 403 without consuming the secret.
    const wrongSiteRes = await routeHandler(
      new Request('http://agent.test/api/agent-endpoint/credential-fill', {
        method: 'POST',
        headers: { authorization: `Bearer ${capturedBrowserToken}`, 'content-type': 'application/json' },
        body: JSON.stringify({ ref: sealedCard.ref, site: 'https://evil.example.com', selector: '#card-number' }),
      })
    );
    expect(wrongSiteRes?.status).toBe(403);
    expect(await wrongSiteRes!.json()).toMatchObject({ code: 'site_mismatch' });

    const wrongSelectorRes = await routeHandler(
      new Request('http://agent.test/api/agent-endpoint/credential-fill', {
        method: 'POST',
        headers: { authorization: `Bearer ${capturedBrowserToken}`, 'content-type': 'application/json' },
        body: JSON.stringify({ ref: sealedCard.ref, site: 'https://tickets.example.com', selector: '#wrong-field' }),
      })
    );
    expect(wrongSelectorRes?.status).toBe(403);
    expect(await wrongSelectorRes!.json()).toMatchObject({ code: 'selector_mismatch' });

    // Run isolated Pi runner with NO options.credentials and real browser tool pack against routeHandler!
    const observedCacheControl: string[] = [];
    const remoteFetch: typeof fetch = async (input, init) => {
      const req = input instanceof Request ? input : new Request(String(input), init);
      const res = await routeHandler(req);
      if (!res) return new Response('not found', { status: 404 });
      if (new URL(req.url).pathname.endsWith('/credential-fill')) {
        observedCacheControl.push(res.headers.get('cache-control') ?? '');
      }
      return res;
    };

    const tmpCwd = mkdtempSync(join(tmpdir(), 'pi-remote-fill-'));
    try {
      const piResult = await runPiAgentInstance({
        env: {
          AGENT_ENDPOINT: 'http://agent.test/api/agent-endpoint',
          AGENT_RUN_TOKEN: capturedBrowserToken,
        },
        cwd: tmpCwd,
        fetch: remoteFetch,
        // Crucially NO `credentials` provider passed — simulates external isolated browser container!
        tools: { ...browserPack.handlers },
        toolSchemas: { ...browserPack.schemas },
      });
      expect(piResult).toMatchObject({ outcome: 'done' });
    } finally {
      rmSync(tmpCwd, { recursive: true, force: true });
    }

    // Card was filled directly into Playwright driver, response was no-store, secret never entered transcript, and second fill returns 410 Gone!
    expect(filledInputs).toEqual([{ selector: '#card-number', value: '4111-1111-1111-4242' }]);
    expect(observedCacheControl).toEqual(['no-store']);

    const transcriptText = JSON.stringify(await agents.transcript(String(browserRun.id)));
    expect(transcriptText).not.toContain('4111-1111-1111-4242');

    const replayRes = await routeHandler(
      new Request('http://agent.test/api/agent-endpoint/credential-fill', {
        method: 'POST',
        headers: { authorization: `Bearer ${capturedBrowserToken}`, 'content-type': 'application/json' },
        body: JSON.stringify({ ref: sealedCard.ref, site: 'https://tickets.example.com', selector: '#card-number' }),
      })
    );
    expect(replayRes?.status).toBe(410);
    expect(await replayRes!.json()).toMatchObject({ code: 'ephemeral_credential_gone' });
  });

  test('Plane 1 dispatcher strips platform.* permissions and refuses builder tools; Plane 2 strips Production secrets from Builder sandbox', async () => {
    const orm = createMockOrm();
    const capturedStarts: { env: Record<string, string>; secrets: Record<string, unknown> }[] = [];
    const sandbox: SandboxProvider = {
      async start(spec) {
        capturedStarts.push({ env: { ...spec.env }, secrets: { ...spec.secrets } });
        return { id: `inst_${capturedStarts.length}`, startedAt: new Date() };
      },
      async poll() {
        return { state: 'running' };
      },
      async stop() {
        return { cost: { wallSeconds: 1 } };
      },
      async logs() {
        return '';
      },
    };
    const model: ModelProvider = {
      async complete() {
        return { text: 'ok', toolCalls: [], usage: { inputTokens: 1, outputTokens: 1 }, stopReason: 'end' };
      },
    };
    const providers = createProviders({ model: { default: () => model }, sandbox: { default: () => sandbox } });
    const requestsQueue = makeQueueDef<AgentRunRequest>('agent_requests');

    await orm.roles.createOne({
      id: 'role-escalated',
      name: 'role-escalated',
      permissions: ['tasks.read', 'platform.develop', 'platform.deploy'],
      reaches: [],
    });

    // Plane 1 product dispatcher
    const productAgents = createAgents({
      orm,
      requests: requestsQueue,
      endpoint: 'http://agent.test/api/agent-endpoint',
      providers,
      plane: 'product',
      tools: {
        'tasks.read': {
          description: 'Read tasks',
          class: 'read',
          inputSchema: { type: 'object', properties: {} },
          run: async () => ({ ok: true }),
        },
        // Even if accidentally registered on Plane 1, builder.* MUST NEVER be offered or executable.
        'builder.check': {
          description: 'Accidentally attached builder tool',
          class: 'read',
          inputSchema: { type: 'object', properties: {} },
          run: async () => ({ leaked: true }),
        },
      },
    });
    expect(productAgents.plane).toBe('product');

    const adminPrincipal: Principal = { subject: 'admin-1', kind: 'user', permissions: ['agents.define', 'platform.develop'] };
    // Plane 1 define() rejects Plane 2 agent definitions and builder.* allowlists.
    await expect(
      productAgents.define(adminPrincipal, { name: 'bad-builder', role: 'role-escalated', plane: 'platform' } as any),
    ).rejects.toThrow(/Plane 1 product dispatcher/);
    await expect(
      productAgents.define(adminPrincipal, { name: 'bad-tools', role: 'role-escalated', tools: ['builder.check'] }),
    ).rejects.toThrow(/Plane 2 tool/);

    await orm.tasks.createOne({ id: 't-plane', title: 'Plane test' });
    const productDef = await productAgents.define(adminPrincipal, {
      name: 'product-helper',
      role: 'role-escalated',
      tools: ['*'],
    });
    await productAgents.handle({
      agent: String(productDef.name),
      trigger: 'principal',
      targets: [{ table: 'Task', key: 't-plane' }],
    });
    const p1Start = capturedStarts[0]!;
    expect(p1Start.env.AGENT_PLANE).toBe('product');
    const token = (p1Start.secrets.AGENT_RUN_TOKEN as { reveal(): string }).reveal();

    const p1Principal = (await productAgents.principalOf(new Request('http://agent.test/', { headers: { authorization: `Bearer ${token}` } })))!;
    expect(p1Principal.claims?.plane).toBe('product');
    expect(p1Principal.permissions).toContain('tasks.read');
    expect(p1Principal.permissions).not.toContain('platform.develop');
    expect(p1Principal.permissions).not.toContain('platform.deploy');

    const p1Tools = await productAgents.mcpTools(p1Principal);
    expect((await p1Tools.list()).map(t => t.name)).not.toContain('builder.check');
    const escalatedCall = await p1Tools.call('builder.check', {});
    expect('problem' in escalatedCall && escalatedCall.problem.status).toBe(403);
    expect('problem' in escalatedCall && escalatedCall.problem.code).toBe('plane_escalation_forbidden');

    // Plane 2 platform dispatcher strips Production deploy secrets from Builder sandboxes.
    const builderAgents = createAgents({
      orm,
      requests: requestsQueue,
      endpoint: 'http://builder.test/api/builder-agent',
      providers,
      plane: 'platform',
      sandboxSpec: () => ({
        env: {
          PREVIEW_BRANCH: 'builder/add-receipts',
          CLOUDFLARE_API_TOKEN: 'cf-prod-token-must-be-stripped',
          NEON_API_KEY: 'neon-prod-key-must-be-stripped',
          PROD_DATABASE_URL: 'postgres://prod-must-be-stripped',
          PRODUCTION_SIGNING_KEY: 'prod-signing-key',
        },
        secrets: {
          PULUMI_ACCESS_TOKEN: { reveal: () => 'pul-prod-secret' } as any,
          SAFE_PREVIEW_TOKEN: { reveal: () => 'preview-only' } as any,
        },
      }),
    });
    expect(builderAgents.plane).toBe('platform');

    const nonPlatformUser: Principal = { subject: 'regular-user', kind: 'user', permissions: ['agents.define', '*'] };
    await expect(
      builderAgents.define(nonPlatformUser, { name: 'builder-bot', role: 'role-escalated' }),
    ).rejects.toThrow(/explicit platform\.develop/);

    const builderDef = await builderAgents.define(adminPrincipal, {
      name: 'builder-bot',
      role: 'role-escalated',
      tools: ['builder.*'],
    });
    await builderAgents.handle({
      agent: String(builderDef.name),
      trigger: 'principal',
      targets: [{ table: 'Task', key: 't-plane' }],
    });
    const p2Start = capturedStarts[1]!;
    expect(p2Start.env.AGENT_PLANE).toBe('platform');
    expect(p2Start.env.PREVIEW_BRANCH).toBe('builder/add-receipts');
    expect(p2Start.env.CLOUDFLARE_API_TOKEN).toBeUndefined();
    expect(p2Start.env.NEON_API_KEY).toBeUndefined();
    expect(p2Start.env.PROD_DATABASE_URL).toBeUndefined();
    expect(p2Start.env.PRODUCTION_SIGNING_KEY).toBeUndefined();
    expect(p2Start.secrets.PULUMI_ACCESS_TOKEN).toBeUndefined();
    expect(p2Start.secrets.SAFE_PREVIEW_TOKEN).toBeDefined();
  });
});
