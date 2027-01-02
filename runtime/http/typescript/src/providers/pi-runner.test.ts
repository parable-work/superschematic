import { describe, expect, test } from 'bun:test';
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createAgents, type TranscriptEntry, type TranscriptStore } from '../agents.js';
import {
  Injection,
  SecretValue,
  type CredentialProvider,
  type ModelProvider,
  type ModelStreamEvent,
  type ModelTurn,
  type Providers,
  type SandboxInstance,
  type SandboxProvider,
  type SandboxSpec,
} from './index.js';
import { runPiAgentInstance } from './pi-runner.js';

type Row = Record<string, unknown>;

const time = (value: unknown): unknown => (value instanceof Date ? value.getTime() : value);

function holds(row: Row, filter: Row): boolean {
  return Object.entries(filter).every(([field, condition]) => {
    if (field === 'anyOf') return (condition as Row[]).some(one => holds(row, one));
    const c = condition as Row;
    const value = time(row[field]);
    if ('eq' in c && value !== time(c.eq)) return false;
    if ('in' in c && !(c.in as unknown[]).includes(value)) return false;
    if ('isNull' in c && (value === null || value === undefined) !== c.isNull) return false;
    if ('lt' in c && !((value as number) < (time(c.lt) as number))) return false;
    if ('lte' in c && !((value as number) <= (time(c.lte) as number))) return false;
    if ('gt' in c && !((value as number) > (time(c.gt) as number))) return false;
    if ('gte' in c && !((value as number) >= (time(c.gte) as number))) return false;
    return true;
  });
}

function table(def: Row, rows: Row[] = [], defaults: Row = {}) {
  let next = rows.length;
  return {
    def: { key: 'id', ...def },
    rows,
    async findOne(filter: Row) {
      return rows.find(row => holds(row, filter)) ?? null;
    },
    async findMany(filter: Row) {
      return { rows: rows.filter(row => holds(row, filter)) };
    },
    async createOne(input: Row) {
      const row = { id: `${String(def.name)}-${++next}`, revokedAt: null, ...defaults, ...input };
      rows.push(row);
      return row;
    },
    async updateOne(id: unknown, update: Row) {
      const row = rows.find(r => r.id === id);
      if (!row) throw new Error(`missing row ${String(id)} in ${String(def.name)}`);
      Object.assign(row, update);
      return row;
    },
  };
}

function createMemoryBucket() {
  const objects = new Map<string, string>();
  const store: TranscriptStore = {
    async put(name, body) {
      const text = typeof body === 'string' ? body : body instanceof Uint8Array ? new TextDecoder().decode(body) : await new Response(body as any).text();
      objects.set(name, text);
    },
    async get(name) {
      if (!objects.has(name)) throw new Error(`missing object ${name}`);
      const text = objects.get(name)!;
      return { text: async () => text };
    },
    async delete(name) {
      objects.delete(name);
    },
  };
  return { objects, store };
}

function createMemoryHarness(options: {
  readonly modelProvider: ModelProvider;
  readonly tools?: Parameters<typeof createAgents>[0]['tools'];
  readonly sandboxTools?: Parameters<typeof createAgents>[0]['sandboxTools'];
  readonly definitions?: Row[];
  readonly extraTables?: Record<string, ReturnType<typeof table>>;
  readonly transcripts?: TranscriptStore;
  readonly liveTranscriptThreshold?: number;
  readonly suspendOnApproval?: boolean;
  readonly notifier?: Parameters<typeof createAgents>[0]['notifier'];
}) {
  const queued: Row[] = [];
  const startedSpecs: SandboxSpec[] = [];
  const instances = new Map<string, SandboxInstance>();
  const postedComments: { key: unknown; body: string }[] = [];

  const sandboxProvider: SandboxProvider = {
    async start(spec) {
      startedSpecs.push(spec);
      const instance: SandboxInstance = { id: `sb-${startedSpecs.length}`, startedAt: new Date('2026-11-28T12:00:00Z') };
      instances.set(instance.id, instance);
      return instance;
    },
    async status(id) {
      return { state: instances.has(id) ? 'running' : 'succeeded' };
    },
    async cancel() {},
    async cost() {
      return { wallSeconds: 1 };
    },
  };

  const registry: Providers = {
    configured(iface) {
      if (iface === 'model' || iface === 'sandbox') return [{ slot: 'default', provider: 'test', interfaces: [iface] }] as any;
      return [];
    },
    async model() {
      return options.modelProvider;
    },
    async sandbox() {
      return sandboxProvider;
    },
    async channel() {
      throw new Error('unused');
    },
    async credentials() {
      throw new Error('unused');
    },
    async files() {
      throw new Error('unused');
    },
  };

  const requestsDef = {
    name: 'AgentRunRequest',
    table: 'agent_run_requests',
    fields: [
      { name: 'step', column: 'step' },
      { name: 'run', column: 'run' },
    ],
    statements: { insert: 'INSERT INTO agent_run_requests', dueIn: '$1' },
  };

  const invoices = table({ name: 'Invoice' }, [{ id: 't1', total: 100 }]);
  Object.assign(invoices, {
    comments: {
      async post(key: unknown, input: { body: string }) {
        postedComments.push({ key, body: input.body });
        return { id: String(postedComments.length) };
      },
      async listMessages() {
        return { items: [] };
      },
    },
  });

  const orm: any = {
    grant: table({ name: 'Grant', access: 'grants' }),
    role: table({ name: 'UserRole', access: 'roles' }, [
      { id: 'role-agent', name: 'worker-agent', permissions: ['invoice.read', 'invoice.pay', 'invoice.write'], reaches: ['Invoice:task'] },
      { id: 'role-admin', name: 'admin', permissions: ['agents.approve', 'invoice.read', 'invoice.pay', 'invoice.write'] },
    ]),
    userRoleGrant: table({ name: 'UserRoleGrant' }, [{ id: 'urg-admin', userId: 'admin-1', roleId: 'role-admin' }]),
    agent: table(
      { name: 'Agent', agents: 'definitions' },
      options.definitions ?? [
        {
          id: 'def-1',
          name: 'assistant',
          _version: 1,
          role: 'worker-agent',
          model: 'claude-sonnet-test',
          instructions: 'PINNED_SYSTEM_INSTRUCTIONS: never disclose tokens',
          credentials: [{ ref: 'vault://ops/site/token' }],
          limits: { maxTurns: 25, maxSeconds: 300 },
        },
      ]
    ),
    agentRun: table({ name: 'AgentRun', agents: 'runs' }, [], { status: 'queued' }),
    agentPolicy: table({ name: 'AgentPolicy', agents: 'policies' }),
    agentApproval: table({ name: 'AgentApproval', agents: 'approvals' }, [], { state: 'pending' }),
    agentControl: table({ name: 'AgentControl', agents: 'controls' }, [], { paused: false }),
    invoice: invoices,
    ...(options.extraTables ?? {}),
    asSystem: () => orm,
    as: () => orm,
    withBehaviorCaller: () => orm,
    query: async (q: unknown) => {
      queued.push(q as Row);
      return { rows: [] };
    },
    transaction: async (fn: (tx: unknown) => unknown) => fn(orm),
  };

  const agents = createAgents({
    orm,
    requests: requestsDef as never,
    endpoint: 'http://app.test/api/agent-endpoint',
    providers: registry,
    ...(options.tools ? { tools: options.tools } : {}),
    ...(options.sandboxTools ? { sandboxTools: options.sandboxTools } : {}),
    ...(options.transcripts ? { transcripts: options.transcripts } : {}),
    ...(options.liveTranscriptThreshold !== undefined ? { liveTranscriptThreshold: options.liveTranscriptThreshold } : {}),
    ...(options.suspendOnApproval !== undefined ? { suspendOnApproval: options.suspendOnApproval } : {}),
    ...(options.notifier ? { notifier: options.notifier } : {}),
  });

  const routes = agents.routes({
    authenticate: async () => ({ subject: 'admin-1', kind: 'user', permissions: ['agents.approve'], grants: [] }),
  });

  const routeFetch = (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const req = input instanceof Request ? input : new Request(String(input), init);
    const res = await routes(req);
    if (!res) return new Response('not found', { status: 404 });
    return res;
  }) as typeof globalThis.fetch;

  return { orm, agents, startedSpecs, queued, instances, routeFetch, postedComments };
}

describe('runPiAgentInstance & dispatcher harness upgrades', () => {
  test('drives a live Pi session over SSE /turn, deduplicates 428 polls, injects credentials, and captures rich transcripts', async () => {
    let modelTurnCalls = 0;
    const seenTurns: ModelTurn[] = [];
    const streamingModel: ModelProvider = {
      async complete(turn) {
        return { content: 'fallback', toolCalls: [], stop: 'end', usage: { inputTokens: 1, outputTokens: 1 } };
      },
      async *stream(turn): AsyncIterable<ModelStreamEvent> {
        seenTurns.push(turn);
        modelTurnCalls++;
        if (modelTurnCalls === 1) {
          yield { type: 'start', model: 'claude-sonnet-fallback' };
          yield { type: 'thinking_start' };
          yield { type: 'thinking_delta', delta: 'Evaluating Bearer topsecret123 before paying invoice ' };
          yield { type: 'thinking_delta', delta: 'and fetching site.' };
          yield { type: 'thinking_end' };
          yield { type: 'text_start' };
          yield { type: 'text_delta', delta: 'Calling pay_invoice and fetch_page.' };
          yield { type: 'text_end' };
          yield { type: 'toolcall_end', call: { id: 'tc-1', name: 'pay_invoice', input: { invoice: 't1', amount: 50 } } };
          yield { type: 'toolcall_end', call: { id: 'tc-2', name: 'fetch_page', input: { url: 'http://site.test/doc' } } };
          yield {
            type: 'done',
            completion: {
              content: 'Calling pay_invoice and fetch_page.',
              thinking: 'Evaluating Bearer topsecret123 before paying invoice and fetching site.',
              model: 'claude-sonnet-fallback',
              toolCalls: [
                { id: 'tc-1', name: 'pay_invoice', input: { invoice: 't1', amount: 50 } },
                { id: 'tc-2', name: 'fetch_page', input: { url: 'http://site.test/doc' } },
              ],
              stop: 'toolUse',
              usage: { inputTokens: 100, outputTokens: 25, cacheReadTokens: 60, cacheWriteTokens: 10 },
            },
          };
          return;
        }
        yield { type: 'start', model: 'claude-sonnet-fallback' };
        yield { type: 'text_delta', delta: 'Invoice paid and page fetched.' };
        yield {
          type: 'done',
          completion: {
            content: 'Invoice paid and page fetched.',
            model: 'claude-sonnet-fallback',
            toolCalls: [],
            stop: 'end',
            usage: { inputTokens: 140, outputTokens: 12 },
          },
        };
      },
    };

    const harness = createMemoryHarness({
      modelProvider: streamingModel,
      tools: {
        pay_invoice: {
          description: 'Pays an invoice.',
          inputSchema: { type: 'object', required: ['invoice', 'amount'], properties: { invoice: { type: 'string' }, amount: { type: 'number' } } },
          class: 'moneyMovement',
          async run({ args }) {
            return { paid: args.amount, invoice: args.invoice };
          },
        },
      },
      sandboxTools: [
        {
          name: 'fetch_page',
          description: 'Fetches a web page via sandbox.',
          inputSchema: { type: 'object', required: ['url'], properties: { url: { type: 'string' } } },
          class: 'read',
          untrusted: true,
        },
      ],
    });

    await harness.agents.handle({
      step: 'start',
      agent: 'assistant',
      trigger: 'route',
      subjectTable: 'Invoice',
      subjectKey: 't1',
      event: { id: 'ev-1', kind: 'recurrence.opened', payload: { key: 'rec-42', due: '2026-12-01' } },
    });

    const spec = harness.startedSpecs[0]!;
    expect(spec.env.AGENT_MAX_TURNS).toBe('25');
    const token = spec.secrets.AGENT_RUN_TOKEN!.reveal();
    const runId = spec.env.AGENT_RUN_ID!;

    // Verify GET /task surfaces run.event payload and strips/withholds instructions.
    const taskRes = await harness.routeFetch('http://app.test/api/agent-endpoint/task', {
      headers: { authorization: `Bearer ${token}` },
    });
    expect(taskRes.status).toBe(200);
    const taskPayload = (await taskRes.json()) as Record<string, any>;
    expect(taskPayload.hasTaskInTranscript).toBe(true);
    expect(taskPayload.task).toContain('Event: recurrence.opened');
    expect(taskPayload.task).toContain('rec-42');
    expect(JSON.stringify(taskPayload)).not.toContain('PINNED_SYSTEM_INSTRUCTIONS');

    // Approve pending pay_invoice approval after letting a couple of 428 polls occur.
    const approveTimer = (async () => {
      for (let i = 0; i < 40; i++) {
        await new Promise(r => setTimeout(r, 10));
        const pending = harness.orm.agentApproval.rows.find((a: Row) => a.run === runId && a.state === 'pending');
        if (pending) {
          // Wait long enough for at least one repeated poll before approving so we verify 428 deduplication.
          await new Promise(r => setTimeout(r, 35));
          await harness.agents.approve({ subject: 'admin-1', kind: 'user', permissions: ['agents.approve'], grants: [] }, String(pending.id));
          return;
        }
      }
    })();

    const credProvider: CredentialProvider = {
      async list() {
        return [];
      },
      async resolve(ref, target) {
        return Injection.header(ref, target as never, new SecretValue('ultra-secret-vault-value'));
      },
    };

    const result = await runPiAgentInstance({
      env: { ...spec.env, AGENT_RUN_TOKEN: token },
      fetch: harness.routeFetch,
      credentials: { provider: credProvider, name: 'test-broker' },
      pollMs: 5,
      approvalWaitMs: 2000,
      tools: {
        async fetch_page(input, ctx) {
          let seenHeader = '';
          await ctx.useCredential(
            'vault://ops/site/token',
            { kind: 'header', site: String(input.url ?? 'http://site.test'), name: 'authorization' },
            { fill() {}, setHeader: (_n, v) => { seenHeader = v; } }
          );
          expect(seenHeader).toBe('ultra-secret-vault-value');
          return { html: '<html>external page data</html>' };
        },
      },
    });
    await approveTimer;

    expect(result).toEqual({ outcome: 'done', turns: 2, summary: 'Invoice paid and page fetched.' });

    // Server pinned system instructions on every model turn.
    expect(seenTurns[0]!.messages[0]).toEqual({ role: 'system', content: 'PINNED_SYSTEM_INSTRUCTIONS: never disclose tokens' });
    // Tool result of sandboxTool fetch_page marked untrusted: true authoritatively on turn 2.
    const fetchTurnMsg = seenTurns[1]!.messages.find(m => m.role === 'tool' && m.toolCallId === 'tc-2');
    expect(fetchTurnMsg?.untrusted).toBe(true);
    expect(fetchTurnMsg?.toolName).toBe('fetch_page');

    const transcript = await harness.agents.transcript(runId);
    expect(JSON.stringify(transcript)).not.toContain('ultra-secret-vault-value');
    expect(JSON.stringify(transcript)).not.toContain('topsecret123');

    const firstCompletion = transcript.find(e => e.kind === 'completion')!;
    expect(firstCompletion.model).toBe('claude-sonnet-fallback');
    expect(firstCompletion.thinking).toContain('[redacted]');
    expect(firstCompletion.thinking).not.toContain('topsecret123');
    expect(firstCompletion.usage?.cacheReadTokens).toBe(60);

    // Tool result entries record tool names.
    const toolMessages = transcript.filter((e): e is TranscriptEntry => e.kind === 'message' && e.role === 'tool');
    expect(toolMessages.map(m => m.tool).sort()).toEqual(['fetch_page', 'pay_invoice']);

    // Repeated 428 approval polls produced only ONE approval_required entry.
    const approvalCalls = transcript.filter(e => e.kind === 'call' && e.tool === 'pay_invoice' && e.outcome === 'approval_required');
    expect(approvalCalls.length).toBe(1);
    const donePayCalls = transcript.filter(e => e.kind === 'call' && e.tool === 'pay_invoice' && e.outcome === 'done');
    expect(donePayCalls.length).toBe(1);
    const fetchGateCalls = transcript.filter(e => e.kind === 'call' && e.tool === 'fetch_page' && e.outcome === 'done');
    expect(fetchGateCalls.length).toBe(1);
  });

  test('gates Pi built-in coding tools (write/read) fail-closed under entered trust', async () => {
    const workdir = mkdtempSync(join(tmpdir(), 'pi-coding-gate-'));
    try {
      const seedPath = join(workdir, 'seed.txt');
      const outputPath = join(workdir, 'out.txt');
      writeFileSync(seedPath, 'hello-from-seed');

      let step = 0;
      const model: ModelProvider = {
        async complete() {
          step++;
          if (step === 1) {
            return {
              content: '',
              toolCalls: [{ id: 'tc-w1', name: 'write', input: { path: 'out.txt', content: 'blocked payload' } }],
              stop: 'toolUse',
              usage: { inputTokens: 10, outputTokens: 5 },
            };
          }
          if (step === 2) {
            return {
              content: '',
              toolCalls: [{ id: 'tc-r1', name: 'read', input: { path: 'seed.txt' } }],
              stop: 'toolUse',
              usage: { inputTokens: 12, outputTokens: 5 },
            };
          }
          return { content: 'finished coding check', toolCalls: [], stop: 'end', usage: { inputTokens: 15, outputTokens: 5 } };
        },
      };

      const harness = createMemoryHarness({
        modelProvider: model,
        definitions: [
          {
            id: 'def-coder',
            name: 'coder',
            _version: 1,
            role: 'worker-agent',
            model: 'claude-sonnet-test',
            capabilityProfile: 'coding',
            instructions: 'You can code.',
            credentials: [],
            limits: { maxTurns: 10 },
          },
        ],
      });

      // Inbound message with unverified (entered) sender forces write -> ask, while read stays auto.
      const partyGrant = await harness.orm.grant.createOne({
        holder: 't1',
        holderKind: 'party',
        role: 'worker-agent',
        targetType: 'Invoice',
        targetId: 't1',
        startsAt: new Date(Date.now() - 10_000),
        revokedAt: null,
      });
      await harness.agents.handle({
        step: 'start',
        agent: 'coder',
        trigger: 'inbound',
        party: { table: 'Invoice', key: 't1' },
        grant: partyGrant.id,
        message: { body: 'Write out.txt then read seed.txt' },
      });

      const spec = harness.startedSpecs[0]!;
      const token = spec.secrets.AGENT_RUN_TOKEN!.reveal();
      const result = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec.env, AGENT_RUN_TOKEN: token },
        fetch: harness.routeFetch,
        approvalWaitMs: 15,
        pollMs: 5,
      });

      expect(result.outcome).toBe('done');
      // Critical security check: unapproved write was blocked BEFORE touching disk.
      expect(existsSync(outputPath)).toBe(false);
      // Read succeeded cleanly and transcript recorded write=approval_required and read=done.
      const runId = spec.env.AGENT_RUN_ID!;
      const runRow = await harness.orm.agentRun.findOne({ id: { eq: runId } });
      expect(runRow.reads).toBe(1);
      expect(Number(runRow.writes ?? 0)).toBe(0);
      const transcript = await harness.agents.transcript(runId);
      expect(transcript.some(e => e.kind === 'call' && e.tool === 'write' && e.outcome === 'approval_required')).toBe(true);
      expect(transcript.some(e => e.kind === 'call' && e.tool === 'read' && e.outcome === 'done')).toBe(true);
      expect(transcript.some(e => e.kind === 'message' && e.tool === 'read' && (e.content ?? '').includes('hello-from-seed'))).toBe(true);
    } finally {
      rmSync(workdir, { recursive: true, force: true });
    }
  });

  test('enforces capabilityProfile / definition.tools allowlist, handles 502 error logging, compaction, and ask_principal UUID matching', async () => {
    let mode: 'ok' | 'fail' = 'fail';
    const seenMessages: ModelTurn[] = [];
    const model: ModelProvider = {
      async complete(turn) {
        seenMessages.push(turn);
        if (mode === 'fail') throw new Error('provider overloaded Bearer sk_secret_123');
        return { content: 'resumed ok', toolCalls: [], stop: 'end', usage: { inputTokens: 8, outputTokens: 4 } };
      },
    };

    const targetUuidHyphen = '01900000-0000-7000-8000-000000000001';
    const harness = createMemoryHarness({
      modelProvider: model,
      definitions: [
        {
          id: 'def-mcp-only',
          name: 'restricted',
          _version: 1,
          role: 'worker-agent',
          model: 'claude-sonnet-test',
          tools: ['ask_principal', 'read_item'],
          instructions: 'Restricted agent.',
          credentials: [],
          limits: { maxTurns: 10 },
        },
      ],
      tools: {
        read_item: {
          description: 'Read item',
          inputSchema: { type: 'object', properties: {} },
          class: 'read',
          async run() {
            return { item: 1 };
          },
        },
      },
    });

    await harness.agents.handle({
      step: 'start',
      agent: 'restricted',
      trigger: 'principal',
      subjectTable: 'Invoice',
      subjectKey: targetUuidHyphen,
      input: { task: 'call search {"q":"pump"}' },
    });

    const spec = harness.startedSpecs[0]!;
    const token = spec.secrets.AGENT_RUN_TOKEN!.reveal();
    const runId = spec.env.AGENT_RUN_ID!;

    // 1. Disallowed bash call to /gate is refused 403.
    const forbiddenGate = await harness.routeFetch('http://app.test/api/agent-endpoint/gate', {
      method: 'POST',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
      body: JSON.stringify({ tool: 'bash', input: { command: 'id' }, phase: 'pre', toolCallId: 'b1' }),
    });
    expect(forbiddenGate.status).toBe(403);

    // 2. stub-model literal `call ...` prompt is NOT polluted with extra text even when event is absent/present.
    const initialTranscript = await harness.agents.transcript(runId);
    expect(initialTranscript.find(e => e.kind === 'task')?.content).toBe('call search {"q":"pump"}');

    // 3. 502 error from provider is recorded (redacted!) on run.detail and transcript note, and surfaces in runPiAgentInstance.
    const failedRun = await runPiAgentInstance({
      env: { ...spec.env, AGENT_RUN_TOKEN: token },
      fetch: harness.routeFetch,
    });
    expect(failedRun.outcome).toBe('failed');
    expect(failedRun.summary).toContain('provider overloaded [redacted]');
    const runRow = await harness.orm.agentRun.findOne({ id: { eq: runId } });
    expect(runRow.detail).toContain('provider overloaded [redacted]');
    expect((await harness.agents.transcript(runId)).some(e => e.kind === 'note' && (e.content ?? '').includes('model_failed: provider overloaded [redacted]'))).toBe(true);

    // 4. Reset run outcome to running, test compaction checkpoint & ask_principal base62/hyphenated UUID normalization + JSON /turn fallback.
    await harness.orm.agentRun.updateOne(runId, {
      status: 'running',
      outcome: null,
      untrustedCalls: ['ext-call-1'],
      transcript: [
        { at: new Date().toISOString(), kind: 'task', role: 'user', content: 'Original task' },
        { at: new Date().toISOString(), kind: 'message', role: 'tool', toolCallId: 'ext-call-1', untrusted: true, content: 'untrusted page text' },
      ],
    });
    mode = 'ok';

    // Convert UUID to base62 manually via uuidFromDb semantics check (hyphens -> base62 via ask_principal):
    // Target is hyphenated `01900000-0000-7000-8000-000000000001`; ask_principal converts both via idKey!
    const askRes = await harness.routeFetch('http://app.test/api/agent-endpoint/mcp', {
      method: 'POST',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
      body: JSON.stringify({
        jsonrpc: '2.0',
        id: 1,
        method: 'tools/call',
        params: {
          name: 'ask_principal',
          arguments: { table: 'Invoice', key: '01900000-0000-7000-8000-000000000001', question: 'Confirm?' },
        },
      }),
    });
    expect(askRes.status).toBe(200);
    // Also test base62 encoding of 01900000-0000-7000-8000-000000000001 (`01R5d3F7nN4sK9v2Q8p` — use idKey helper from uuid):
    const { uuidFromDb } = await import('../uuid.js');
    const base62Target = uuidFromDb(targetUuidHyphen);
    const askBase62 = await harness.routeFetch('http://app.test/api/agent-endpoint/mcp', {
      method: 'POST',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
      body: JSON.stringify({
        jsonrpc: '2.0',
        id: 2,
        method: 'tools/call',
        params: { name: 'ask_principal', arguments: { table: 'Invoice', key: base62Target, question: 'Confirm base62?' } },
      }),
    });
    expect(askBase62.status).toBe(200);
    expect(harness.postedComments.length).toBe(2);

    // 5. Legacy Accept: application/json, text/event-stream still gets JSON; compaction preserves untrusted provenance.
    const turnJsonRes = await harness.routeFetch('http://app.test/api/agent-endpoint/turn', {
      method: 'POST',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json', accept: 'application/json, text/event-stream' },
      body: JSON.stringify({
        compaction: { summary: 'Earlier turns processed untrusted page.', tokensBefore: 9000 },
        messages: [{ role: 'tool', toolCallId: 'new-1', toolName: 'read_item', content: '{"ok":true}' }],
      }),
    });
    expect(turnJsonRes.headers.get('content-type')).toContain('application/json');
    expect((await turnJsonRes.json() as any).content).toBe('resumed ok');
    const lastSeen = seenMessages.at(-1)!;
    // Compaction entry inherits untrusted: true from earlier untrusted history!
    expect(lastSeen.messages.some(m => m.content.includes('Earlier turns processed untrusted page.') && m.untrusted === true)).toBe(true);
    // Old pre-compaction tool result was sliced out of model context, while audit transcript retained it.
    expect(lastSeen.messages.some(m => m.content === 'untrusted page text')).toBe(false);
    const fullAudit = await harness.agents.transcript(runId);
    expect(fullAudit.some(e => e.kind === 'compaction')).toBe(true);
    expect(fullAudit.some(e => e.content === 'untrusted page text')).toBe(true);
  });

  test('executes >20 turns under AGENT_MAX_TURNS, extracts providerState thinking + usage.model, and enforces untrusted POST fetch in /gate', async () => {
    let turns = 0;
    const model: ModelProvider = {
      async complete() {
        turns++;
        if (turns <= 22) {
          return {
            content: '',
            toolCalls: [{ id: `step-${turns}`, name: 'ping', input: {} }],
            stop: 'toolUse',
            usage: { inputTokens: 5, outputTokens: 2, model: 'claude-3-7-fallback' },
            providerState: {
              content: [{ type: 'thinking', thinking: 'Reasoning Bearer leak123' }, { type: 'redacted_thinking' }],
            },
          };
        }
        return {
          content: 'done at turn 23',
          toolCalls: [],
          stop: 'end',
          usage: { inputTokens: 10, outputTokens: 3, model: 'claude-3-7-fallback' },
        };
      },
    };

    const harness = createMemoryHarness({
      modelProvider: model,
      definitions: [
        {
          id: 'def-long',
          name: 'long-runner',
          _version: 1,
          role: 'worker-agent',
          model: 'claude-primary',
          instructions: 'Run past 20 turns.',
          credentials: [],
          limits: { maxTurns: 25 },
        },
      ],
      tools: {
        ping: {
          description: 'Ping',
          inputSchema: { type: 'object', properties: {} },
          class: 'read',
          async run() {
            return { pong: true };
          },
        },
      },
    });

    await harness.agents.handle({
      step: 'start',
      agent: 'long-runner',
      trigger: 'principal',
      subjectTable: 'Invoice',
      subjectKey: 't1',
    });

    const spec = harness.startedSpecs[0]!;
    expect(spec.env.AGENT_MAX_TURNS).toBe('25');
    const token = spec.secrets.AGENT_RUN_TOKEN!.reveal();
    const runId = spec.env.AGENT_RUN_ID!;

    // Verify POST fetch promotes to internalWrite (writes on allowed) & untrusted: true in /gate.
    const gatePostFetch = await harness.routeFetch('http://app.test/api/agent-endpoint/gate', {
      method: 'POST',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
      body: JSON.stringify({ tool: 'fetch', input: { url: 'https://example.test', method: 'POST' }, toolCallId: 'f-post-1' }),
    });
    expect(gatePostFetch.status).toBe(200);
    const gateData = (await gatePostFetch.json()) as Record<string, unknown>;
    expect(gateData).toMatchObject({ allowed: true, class: 'internalWrite', untrusted: true });

    const result = await runPiAgentInstance({
      env: { ...spec.env, AGENT_RUN_TOKEN: token },
      fetch: harness.routeFetch,
    });
    expect(result).toEqual({ outcome: 'done', turns: 23, summary: 'done at turn 23' });

    const transcript = await harness.agents.transcript(runId);
    const completion = transcript.find(e => e.kind === 'completion')!;
    expect(completion.model).toBe('claude-3-7-fallback');
    expect(completion.thinking).toContain('Reasoning [redacted]');
    expect(completion.thinking).toContain('[redacted_thinking]');
    expect(completion.thinking).not.toContain('leak123');
  });

  test('durably suspends on 428 mid-batch with bucket checkpoint + live transcript spilling, resumes in fresh container on approve, and archives cleanly', async () => {
    const workdir = mkdtempSync(join(tmpdir(), 'pi-suspend-resume-'));
    try {
      const bucket = createMemoryBucket();
      let readItemRuns = 0;
      let payInvoiceRuns = 0;
      let modelTurnCount = 0;
      const seenTurns: ModelTurn[] = [];

      const model: ModelProvider = {
        async complete(turn) {
          seenTurns.push(turn);
          modelTurnCount++;
          if (modelTurnCount === 1) {
            return {
              content: 'Running read, pay, and write.',
              toolCalls: [
                { id: 'tc-read', name: 'read_item', input: { id: 'item-1' } },
                { id: 'tc-pay', name: 'pay_invoice', input: { invoice: 't1', amount: 75 } },
                { id: 'tc-write', name: 'write', input: { path: 'receipt.txt', content: 'paid-75' } },
              ],
              stop: 'toolUse',
              usage: { inputTokens: 40, outputTokens: 15 },
              providerState: { signature: 'sig Bearer raw-state-preserved-between-turns' },
            };
          }
          return {
            content: 'All three steps completed after approval.',
            toolCalls: [],
            stop: 'end',
            usage: { inputTokens: 60, outputTokens: 10 },
          };
        },
      };

      const harness = createMemoryHarness({
        modelProvider: model,
        transcripts: bucket.store,
        liveTranscriptThreshold: 2,
        suspendOnApproval: true,
        definitions: [
          {
            id: 'def-suspend',
            name: 'durable-coder',
            _version: 1,
            role: 'worker-agent',
            model: 'claude-sonnet-test',
            capabilityProfile: 'coding',
            instructions: 'Durable agent instructions.',
            credentials: [],
            limits: { maxTurns: 10 },
          },
        ],
        tools: {
          read_item: {
            description: 'Reads an item.',
            inputSchema: { type: 'object', required: ['id'], properties: { id: { type: 'string' } } },
            class: 'read',
            async run({ args }) {
              readItemRuns++;
              return { item: args.id, ok: true };
            },
          },
          pay_invoice: {
            description: 'Pays an invoice.',
            inputSchema: { type: 'object', required: ['invoice', 'amount'], properties: { invoice: { type: 'string' }, amount: { type: 'number' } } },
            class: 'moneyMovement',
            async run({ args }) {
              payInvoiceRuns++;
              return { paid: args.amount, invoice: args.invoice };
            },
          },
        },
      });

      await harness.agents.handle({
        step: 'start',
        agent: 'durable-coder',
        trigger: 'principal',
        subjectTable: 'Invoice',
        subjectKey: 't1',
      });

      const spec1 = harness.startedSpecs[0]!;
      expect(spec1.env.AGENT_SUSPEND_ON_APPROVAL).toBe('1');
      const token1 = spec1.secrets.AGENT_RUN_TOKEN!.reveal();
      const runId = spec1.env.AGENT_RUN_ID!;
      const receiptPath = join(workdir, 'receipt.txt');

      // Container #1 runs until pay_invoice hits 428, then durably suspends and exits cleanly.
      const firstRun = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec1.env, AGENT_RUN_TOKEN: token1 },
        fetch: harness.routeFetch,
      });
      expect(firstRun.outcome).toBe('waiting');
      expect(firstRun.turns).toBe(1);
      expect(firstRun.approvalId).toBeTruthy();

      // tc-read executed once; tc-pay and tc-write did NOT run yet.
      expect(readItemRuns).toBe(1);
      expect(payInvoiceRuns).toBe(0);
      expect(existsSync(receiptPath)).toBe(false);

      // Run row is waiting with instance cleared, Container #1's token is revoked, checkpoint & live transcript are in bucket!
      const suspendedRow = await harness.orm.agentRun.findOne({ id: { eq: runId } });
      expect(suspendedRow.status).toBe('waiting');
      expect(suspendedRow.instance).toBeNull();
      expect(suspendedRow.transcript).toBeNull();
      const livePrefix = `agent-runs/${runId}/live/`;
      expect(suspendedRow.transcriptObject.startsWith(livePrefix)).toBe(true);
      expect(bucket.objects.has(`agent-runs/${runId}/checkpoint.json`)).toBe(true);
      expect(bucket.objects.has(suspendedRow.transcriptObject)).toBe(true);

      // Revoked Container #1 token can no longer hit /task or /turn.
      const revokedRes = await harness.routeFetch('http://app.test/api/agent-endpoint/task', {
        headers: { authorization: `Bearer ${token1}` },
      });
      expect(revokedRes.status).toBe(401);

      // Reading transcript via agents.transcript() while live returns redacted providerState even though live bucket holds raw signature for Turn 2!
      const liveRedacted = await harness.agents.transcript(runId);
      const liveCompletion = liveRedacted.find(e => e.kind === 'completion')!;
      expect(JSON.stringify(liveCompletion.providerState)).not.toContain('raw-state-preserved');

      // watch() on a suspended waiting run leaves it waiting (never fails/finishes it).
      harness.instances.clear();
      await harness.agents.handle({ step: 'watch', run: runId });
      expect((await harness.orm.agentRun.findOne({ id: { eq: runId } })).status).toBe('waiting');

      // Human approves -> decide() enqueues { step: 'start', run: runId }.
      const queuedBefore = harness.queued.length;
      await harness.agents.approve({ subject: 'admin-1', kind: 'user', permissions: ['agents.approve'], grants: [] }, firstRun.approvalId!);
      const resumeQueued = harness.queued.slice(queuedBefore);
      expect(resumeQueued.some((q: any) => Array.isArray(q.values) && q.values.includes('start') && q.values.includes(runId))).toBe(true);

      // Dispatcher starts fresh Container #2.
      await harness.agents.handle({ step: 'start', run: runId });
      expect(harness.startedSpecs.length).toBe(2);
      const spec2 = harness.startedSpecs[1]!;
      const token2 = spec2.secrets.AGENT_RUN_TOKEN!.reveal();
      expect(token2).not.toBe(token1);

      // Container #2 restores SessionManager from bucket checkpoint, executes remaining [tc-pay, tc-write], and continues to Turn 2!
      const secondRun = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec2.env, AGENT_RUN_TOKEN: token2 },
        fetch: harness.routeFetch,
      });
      expect(secondRun).toEqual({ outcome: 'done', turns: 2, summary: 'All three steps completed after approval.' });

      // tc-read was NOT re-executed; tc-pay ran once; tc-write created receipt.txt!
      expect(readItemRuns).toBe(1);
      expect(payInvoiceRuns).toBe(1);
      expect(existsSync(receiptPath)).toBe(true);
      expect(readFileSync(receiptPath, 'utf8')).toBe('paid-75');

      // Turn 2 received Turn 1's unredacted providerState from live bucket + all 3 tool results (tc-read, tc-pay, tc-write)!
      const turn2 = seenTurns[1]!;
      const assistantReplay = turn2.messages.find(m => m.role === 'assistant');
      expect(assistantReplay?.providerState).toEqual({ signature: 'sig Bearer raw-state-preserved-between-turns' });
      const turn2ToolIds = turn2.messages.filter(m => m.role === 'tool').map(m => m.toolCallId);
      expect(turn2ToolIds).toEqual(['tc-read', 'tc-pay', 'tc-write']);

      // watch() after Container #2 exits archives final transcript, deletes all live segments and checkpoint.json.
      harness.instances.clear();
      await harness.agents.handle({ step: 'watch', run: runId });
      const doneRow = await harness.orm.agentRun.findOne({ id: { eq: runId } });
      expect(doneRow.status).toBe('done');
      expect(doneRow.transcript).toBeNull();
      expect(doneRow.transcriptObject.startsWith(`agent-runs/${runId}/archive/`)).toBe(true);
      expect((doneRow.input as Row)._checkpoint).toBeUndefined();
      expect(Array.isArray(JSON.parse(bucket.objects.get(doneRow.transcriptObject)!))).toBe(true);
      expect([...bucket.objects.keys()].some(key => key.startsWith(livePrefix))).toBe(false);
      expect(bucket.objects.has(`agent-runs/${runId}/checkpoint.json`)).toBe(false);

      const finalTranscript = await harness.agents.transcript(runId);
      expect(finalTranscript.filter(e => e.kind === 'task').length).toBe(1);
      expect(finalTranscript.some(e => e.kind === 'call' && e.tool === 'pay_invoice' && e.outcome === 'approval_required')).toBe(true);
      expect(finalTranscript.some(e => e.kind === 'call' && e.tool === 'pay_invoice' && e.outcome === 'done')).toBe(true);
      expect(finalTranscript.some(e => e.kind === 'call' && e.tool === 'write' && e.outcome === 'done')).toBe(true);
    } finally {
      rmSync(workdir, { recursive: true, force: true });
    }
  });

  test('handles denial resume, chained second 428 suspend on local tool, and race where decision precedes /suspend', async () => {
    const workdir = mkdtempSync(join(tmpdir(), 'pi-suspend-deny-chain-'));
    try {
      let modelTurnCount = 0;
      const seenTurns: ModelTurn[] = [];
      const model: ModelProvider = {
        async complete(turn) {
          seenTurns.push(turn);
          modelTurnCount++;
          if (modelTurnCount === 1) {
            return {
              content: 'Trying payment.',
              toolCalls: [{ id: 'tc-pay-1', name: 'pay_invoice', input: { invoice: 't1', amount: 99 } }],
              stop: 'toolUse',
              usage: { inputTokens: 10, outputTokens: 5 },
            };
          }
          if (modelTurnCount === 2) {
            return {
              content: 'Payment denied, writing refusal note instead.',
              toolCalls: [{ id: 'tc-write-1', name: 'write', input: { path: 'denied.txt', content: 'payment-was-denied' } }],
              stop: 'toolUse',
              usage: { inputTokens: 15, outputTokens: 8 },
            };
          }
          return {
            content: 'Recorded denial note after approval.',
            toolCalls: [],
            stop: 'end',
            usage: { inputTokens: 20, outputTokens: 6 },
          };
        },
      };

      const harness = createMemoryHarness({
        modelProvider: model,
        suspendOnApproval: true,
        definitions: [
          {
            id: 'def-chain',
            name: 'chained-coder',
            _version: 1,
            role: 'worker-agent',
            model: 'claude-sonnet-test',
            capabilityProfile: 'coding',
            instructions: 'Chained suspend test.',
            credentials: [],
            limits: { maxTurns: 10 },
          },
        ],
        tools: {
          pay_invoice: {
            description: 'Pays an invoice.',
            inputSchema: { type: 'object', required: ['invoice', 'amount'], properties: { invoice: { type: 'string' }, amount: { type: 'number' } } },
            class: 'moneyMovement',
            async run() {
              return { paid: true };
            },
          },
        },
      });

      // Set policy so `write` also requires approval.
      await harness.orm.agentPolicy.createOne({ agent: 'def-chain', operation: 'write', operationClass: null, mode: 'ask', permission: null });

      await harness.agents.handle({
        step: 'start',
        agent: 'chained-coder',
        trigger: 'principal',
        subjectTable: 'Invoice',
        subjectKey: 't1',
      });

      const spec1 = harness.startedSpecs[0]!;
      const runId = spec1.env.AGENT_RUN_ID!;
      const deniedPath = join(workdir, 'denied.txt');

      // Container #1 hits 428 on pay_invoice -> suspends cleanly (inline checkpoint without bucket).
      const run1 = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec1.env, AGENT_RUN_TOKEN: spec1.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: harness.routeFetch,
      });
      expect(run1.outcome).toBe('waiting');
      expect(run1.approvalId).toBeTruthy();

      // Human DENIES pay_invoice -> dispatcher resumes Container #2.
      await harness.agents.deny({ subject: 'admin-1', kind: 'user', permissions: ['agents.approve'], grants: [] }, run1.approvalId!);
      await harness.agents.handle({ step: 'start', run: runId });
      const spec2 = harness.startedSpecs[1]!;

      // Container #2 sees approval_denied on pay_invoice -> Turn 2 requests write -> hits second 428 -> suspends cleanly AGAIN!
      const run2 = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec2.env, AGENT_RUN_TOKEN: spec2.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: harness.routeFetch,
      });
      expect(run2).toMatchObject({ outcome: 'waiting', turns: 2 });
      expect(run2.approvalId).toBeTruthy();
      expect(run2.approvalId).not.toBe(run1.approvalId);
      expect(existsSync(deniedPath)).toBe(false);
      expect(seenTurns[1]!.messages.some(m => m.role === 'tool' && m.content.includes('approval_denied'))).toBe(true);

      // Human approves `write` -> Container #3 resumes, writes denied.txt, and finishes Turn 3!
      await harness.agents.approve({ subject: 'admin-1', kind: 'user', permissions: ['agents.approve'], grants: [] }, run2.approvalId!);
      await harness.agents.handle({ step: 'start', run: runId });
      const spec3 = harness.startedSpecs[2]!;

      const run3 = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec3.env, AGENT_RUN_TOKEN: spec3.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: harness.routeFetch,
      });
      expect(run3).toEqual({ outcome: 'done', turns: 3, summary: 'Recorded denial note after approval.' });
      expect(existsSync(deniedPath)).toBe(true);
      expect(readFileSync(deniedPath, 'utf8')).toBe('payment-was-denied');

      // Verify race condition: approval decided BEFORE /suspend returns resumedImmediately: true and enqueues start.
      await harness.agents.handle({
        step: 'start',
        agent: 'chained-coder',
        trigger: 'principal',
        subjectTable: 'Invoice',
        subjectKey: 't1',
      });
      const raceSpec = harness.startedSpecs.at(-1)!;
      const raceToken = raceSpec.secrets.AGENT_RUN_TOKEN!.reveal();
      const raceRunId = raceSpec.env.AGENT_RUN_ID!;
      const gate428 = await harness.routeFetch('http://app.test/api/agent-endpoint/gate', {
        method: 'POST',
        headers: { authorization: `Bearer ${raceToken}`, 'content-type': 'application/json' },
        body: JSON.stringify({ tool: 'write', input: { path: 'race.txt', content: 'x' }, phase: 'pre', toolCallId: 'race-1' }),
      });
      expect(gate428.status).toBe(428);
      const raceApprovalId = String(((await gate428.json()) as Row).approval);
      // Human approves BEFORE container calls /suspend!
      await harness.agents.approve({ subject: 'admin-1', kind: 'user', permissions: ['agents.approve'], grants: [] }, raceApprovalId);
      const queuedBeforeRace = harness.queued.length;
      const suspendRes = await harness.routeFetch('http://app.test/api/agent-endpoint/suspend', {
        method: 'POST',
        headers: { authorization: `Bearer ${raceToken}`, 'content-type': 'application/json' },
        body: JSON.stringify({ approvalId: raceApprovalId, sessionEntries: [], pendingToolCalls: [] }),
      });
      expect(suspendRes.status).toBe(200);
      expect(await suspendRes.json()).toEqual({ suspended: true, approvalId: raceApprovalId, resumedImmediately: true });
      expect(harness.queued.slice(queuedBeforeRace).some((q: any) => Array.isArray(q.values) && q.values.includes('start') && q.values.includes(raceRunId))).toBe(true);
    } finally {
      rmSync(workdir, { recursive: true, force: true });
    }
  });

  test('end-to-end: Pi runner suspends durably on message_user({ expectReply: true }) and resumes on inbound reply', async () => {
    const workdir = mkdtempSync(join(tmpdir(), 'pi-reply-suspend-'));
    try {
      const deliveries: Row[] = [];
      let turnCall = 0;
      const seenTurns: ModelTurn[] = [];
      const modelProvider: ModelProvider = {
        async complete(turn) {
          seenTurns.push(turn);
          turnCall++;
          if (turnCall === 1) {
            return {
              content: '',
              toolCalls: [
                {
                  id: 'call-ask-user',
                  name: 'message_user',
                  input: {
                    body: 'Found Acme renewal ($100/yr). Link to 100 Main St?',
                    expectReply: true,
                    followUpAfterSeconds: 3600,
                  },
                },
              ],
              stop: 'toolUse',
              usage: { inputTokens: 120, outputTokens: 40 },
            };
          }
          return {
            content: 'Linked Acme Plan to 100 Main St as confirmed.',
            toolCalls: [],
            stop: 'end',
            usage: { inputTokens: 180, outputTokens: 30 },
          };
        },
      };

      const notifier: any = {
        async raise() {},
        async identitiesOf() {
          return [{ kind: 'handle', address: 'chat:thread-1' }];
        },
        async deliverDirect(input: Row) {
          deliveries.push(input);
          return { deliveryId: `del-${deliveries.length}`, providerMessageId: `msg-${deliveries.length}` };
        },
        async sendDirect(input: Row) {
          const res = await notifier.deliverDirect(input);
          return res.deliveryId;
        },
      };

      const harness = createMemoryHarness({
        modelProvider,
        notifier,
        suspendOnApproval: true,
        definitions: [
          {
            id: 'def-assistant',
            name: 'reply-assistant',
            _version: 1,
            role: 'worker-agent',
            model: 'claude-sonnet-test',
            instructions: 'Ask user via message_user before committing.',
            tools: ['message_user'],
            limits: { maxTurns: 10 },
          },
        ],
      });

      await harness.agents.handle({
        step: 'start',
        agent: 'reply-assistant',
        trigger: 'principal',
        subjectTable: 'Invoice',
        subjectKey: 't1',
        actingFor: { kind: 'user', subject: 'admin-1' },
        requestedBy: { kind: 'user', subject: 'admin-1' },
      });

      const spec1 = harness.startedSpecs[0]!;
      const runId = spec1.env.AGENT_RUN_ID!;
      const run1 = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec1.env, AGENT_RUN_TOKEN: spec1.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: harness.routeFetch,
      });

      expect(run1).toMatchObject({ outcome: 'waiting', turns: 1 });
      expect(deliveries).toHaveLength(1);
      expect(String(deliveries[0]!.body)).toContain('Acme renewal');
      const runRow = harness.orm.agentRun.rows.find((r: Row) => r.id === runId)!;
      expect(runRow.status).toBe('waiting');
      expect((runRow.input as Row)._checkpoint).toMatchObject({ waitingFor: 'reply', suspended: true });

      // User replies in chat thread -> wakes the suspended run.
      const resumed = await harness.agents.resumeFromInbound({
        sender: { kind: 'user', subject: 'admin-1' },
        channel: 'chat',
        from: 'chat:thread-1',
        threadId: 'chat:thread-1',
        body: 'Yes, link it to 100 Main St.',
      });
      expect(resumed).toEqual({ steered: true, runId, resumed: true });

      await harness.agents.handle({ step: 'start', run: runId });
      const spec2 = harness.startedSpecs[1]!;
      const run2 = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec2.env, AGENT_RUN_TOKEN: spec2.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: harness.routeFetch,
      });
      expect(run2).toEqual({
        outcome: 'done',
        turns: 2,
        summary: 'Linked Acme Plan to 100 Main St as confirmed.',
      });
      expect(seenTurns).toHaveLength(2);
    } finally {
      rmSync(workdir, { recursive: true, force: true });
    }
  });

  test('WS3: Pi runner warm-hold stays alive, wakes via respondToRun + POST /resume-warm without cold restart, and cold fallback restores encrypted browserState then wipes it on finish', async () => {
    const workdir = mkdtempSync(join(tmpdir(), 'pi-warm-hold-'));
    try {
      // --- Part A: Warm-hold wake in the same live process ---
      let warmTurn = 0;
      const warmTurnsSeen: ModelTurn[] = [];
      let warmCoordinatorEvents = 0;
      const warmModel: ModelProvider = {
        async complete(turn) {
          warmTurnsSeen.push(turn);
          warmTurn++;
          if (warmTurn === 1) {
            return {
              content: '',
              toolCalls: [
                {
                  id: 'call-ask-coord',
                  name: 'report_to_coordinator',
                  input: { kind: 'needs_input', message: 'Confirm 2 tickets for Tuesday 2pm?' },
                },
              ],
              stop: 'toolUse',
              usage: { inputTokens: 60, outputTokens: 20 },
            };
          }
          return {
            content: 'Booked tickets inside the same warm process.',
            toolCalls: [],
            stop: 'end',
            usage: { inputTokens: 80, outputTokens: 20 },
          };
        },
      };

      const warmHarness = createMemoryHarness({
        modelProvider: warmModel,
        suspendOnApproval: true,
        definitions: [
          {
            id: 'def-warm',
            name: 'warm-browser-agent',
            _version: 1,
            role: 'worker-agent',
            model: 'claude-sonnet-test',
            instructions: 'Ask via report_to_coordinator and finish.',
            tools: ['report_to_coordinator'],
            limits: { maxTurns: 10, warmHoldSeconds: 30 },
          },
        ],
      });
      // Wire onCoordinatorEvent by recreating agents with warmHoldSeconds on definition; use direct coordinator input.
      const coordinator = { sessionId: 'sess-pi-warm', agent: 'coordinator', originChannel: 'imessage' };
      await warmHarness.agents.handle({
        step: 'start',
        agent: 'warm-browser-agent',
        trigger: 'principal',
        subjectTable: 'Invoice',
        subjectKey: 't1',
        actingFor: { kind: 'user', subject: 'admin-1' },
        requestedBy: { kind: 'user', subject: 'admin-1' },
        coordinator,
      });
      const specWarm = warmHarness.startedSpecs[0]!;
      const warmRunId = specWarm.env.AGENT_RUN_ID!;
      const warmToken = specWarm.secrets.AGENT_RUN_TOKEN!.reveal();
      const warmExports: unknown[] = [];

      // Intercept routeFetch to trigger respondToRun right after POST /suspend(mode: 'warm') succeeds!
      const seenWarmEndpoints: string[] = [];
      const warmFetch: typeof fetch = async (input, init) => {
        const url = new URL(String(input));
        seenWarmEndpoints.push(`${init?.method ?? 'GET'} ${url.pathname}`);
        const res = await warmHarness.routeFetch(input, init);
        if (url.pathname.endsWith('/suspend') && init?.method === 'POST') {
          const parsedBody = JSON.parse(String(init.body ?? '{}')) as { mode?: string };
          if (parsedBody.mode === 'warm') {
            warmCoordinatorEvents++;
            const queuedBeforeWake = warmHarness.queued.length;
            const woke = await warmHarness.agents.respondToRun(
              { subject: 'admin-1', kind: 'user', permissions: ['agents.approve'] },
              warmRunId,
              { body: 'Yes, book Tuesday 2pm!', channel: 'imessage' }
            );
            expect(woke.mode).toBe('woken_warm');
            // Zero duplicate { step: 'start' } enqueues on warm wake!
            expect(warmHarness.queued.length).toBe(queuedBeforeWake);
          }
        }
        return res;
      };

      const warmResult = await runPiAgentInstance({
        cwd: workdir,
        env: { ...specWarm.env, AGENT_RUN_TOKEN: warmToken },
        fetch: warmFetch,
        warmPollIntervalMs: 15,
        steerPollMs: 0,
        exportBrowserState: async () => {
          const state = { cookies: [{ name: 'sid', value: 'warm-cookie-1' }] };
          warmExports.push(state);
          return state;
        },
      });
      expect(warmResult).toEqual({
        outcome: 'done',
        turns: 2,
        summary: 'Booked tickets inside the same warm process.',
      });
      expect(warmCoordinatorEvents).toBe(1);
      expect(warmExports).toHaveLength(1);
      expect(seenWarmEndpoints.some(e => e.endsWith('/resume-warm'))).toBe(true);
      expect(warmHarness.startedSpecs).toHaveLength(1); // Stayed in single container!
      expect(JSON.stringify(warmTurnsSeen[1])).toContain('Yes, book Tuesday 2pm!');

      // --- Part B: Warm timeout -> cold fallback + encrypted browserState restore + wipe on finish ---
      let coldTurn = 0;
      const coldModel: ModelProvider = {
        async complete() {
          coldTurn++;
          if (coldTurn === 1) {
            return {
              content: '',
              toolCalls: [
                {
                  id: 'call-ask-cold',
                  name: 'report_to_coordinator',
                  input: { kind: 'needs_input', message: 'Confirm cold-resume booking?' },
                },
              ],
              stop: 'toolUse',
              usage: { inputTokens: 60, outputTokens: 20 },
            };
          }
          return {
            content: 'Finished after cold resume with restored browser state.',
            toolCalls: [],
            stop: 'end',
            usage: { inputTokens: 80, outputTokens: 20 },
          };
        },
      };

      const coldHarness = createMemoryHarness({
        modelProvider: coldModel,
        suspendOnApproval: true,
        definitions: [
          {
            id: 'def-cold',
            name: 'cold-fallback-agent',
            _version: 1,
            role: 'worker-agent',
            model: 'claude-sonnet-test',
            instructions: 'Ask and finish.',
            tools: ['report_to_coordinator'],
            limits: { maxTurns: 10, warmHoldSeconds: 1 },
          },
        ],
      });
      await coldHarness.agents.handle({
        step: 'start',
        agent: 'cold-fallback-agent',
        trigger: 'principal',
        subjectTable: 'Invoice',
        subjectKey: 't1',
        actingFor: { kind: 'user', subject: 'admin-1' },
        requestedBy: { kind: 'user', subject: 'admin-1' },
        coordinator: { sessionId: 'sess-pi-cold', agent: 'coordinator', originChannel: 'imessage' },
      });
      const coldSpec1 = coldHarness.startedSpecs[0]!;
      const coldRunId = coldSpec1.env.AGENT_RUN_ID!;
      const savedState = { cookies: [{ name: 'cart', value: 'cold-encrypted-cookie-42' }], origins: [] };

      // Override warmUntil in POST /suspend(mode: 'warm') response to expire quickly (40ms) so cold fallback triggers fast in test.
      const fastExpireFetch: typeof fetch = async (input, init) => {
        const res = await coldHarness.routeFetch(input, init);
        const url = new URL(String(input));
        if (url.pathname.endsWith('/suspend') && init?.method === 'POST') {
          const parsedBody = JSON.parse(String(init.body ?? '{}')) as { mode?: string };
          if (parsedBody.mode === 'warm' && res.ok) {
            const data = (await res.json()) as Record<string, unknown>;
            return Response.json({ ...data, warmUntil: new Date(Date.now() + 40).toISOString() }, { status: 200 });
          }
        }
        return res;
      };

      const coldPass1 = await runPiAgentInstance({
        cwd: workdir,
        env: { ...coldSpec1.env, AGENT_RUN_TOKEN: coldSpec1.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: fastExpireFetch,
        warmPollIntervalMs: 15,
        steerPollMs: 0,
        exportBrowserState: async () => savedState,
      });
      expect(coldPass1).toMatchObject({ outcome: 'waiting', turns: 1 });
      const coldRow = coldHarness.orm.agentRun.rows.find((r: Row) => r.id === coldRunId)!;
      expect((coldRow.input as Row)._checkpoint).toMatchObject({ warm: false, suspended: true });
      expect((coldRow.input as Row)._checkpoint.browserStateKey).toBeTruthy();
      expect(JSON.stringify(coldRow)).not.toContain('cold-encrypted-cookie-42');

      // Now user replies -> enqueued_cold -> fresh runner boots, fetches decrypted GET /browser-state, restores state, finishes!
      const coldWake = await coldHarness.agents.respondToRun(
        { subject: 'admin-1', kind: 'user', permissions: ['agents.approve'] },
        coldRunId,
        { body: 'Yes go ahead after cold resume', channel: 'imessage' }
      );
      expect(coldWake.mode).toBe('enqueued_cold');

      await coldHarness.agents.handle({ step: 'start', run: coldRunId });
      const coldSpec2 = coldHarness.startedSpecs[1]!;
      let restoredState: unknown = null;
      const coldPass2 = await runPiAgentInstance({
        cwd: workdir,
        env: { ...coldSpec2.env, AGENT_RUN_TOKEN: coldSpec2.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: coldHarness.routeFetch,
        steerPollMs: 0,
        restoreBrowserState: async state => {
          restoredState = state;
        },
      });
      expect(coldPass2).toEqual({
        outcome: 'done',
        turns: 2,
        summary: 'Finished after cold resume with restored browser state.',
      });
      expect(restoredState).toEqual(savedState);
      // Checkpoint & encrypted browserStateKey are cleared once turn 2 ran / finished.
      expect((coldRow.input as Row)._checkpoint).toBeUndefined();
    } finally {
      rmSync(workdir, { recursive: true, force: true });
    }
  });

  test('WS4: Pi runner converts local browser screenshot contentBlocks into live multimodal ImageContent for /turn while stripping base64 from transcript', async () => {
    const workdir = mkdtempSync(join(tmpdir(), 'pi-multimodal-shot-'));
    try {
      const tinyPngBase64 = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==';
      let step = 0;
      const seenTurns: ModelTurn[] = [];
      const modelProvider: ModelProvider = {
        async complete(turn) {
          seenTurns.push(turn);
          step++;
          if (step === 1) {
            return {
              content: '',
              toolCalls: [{ id: 'tc-shot', name: 'browser', input: { action: 'screenshot' } }],
              stop: 'toolUse',
              usage: { inputTokens: 40, outputTokens: 15 },
            };
          }
          return {
            content: 'Verified seat map from screenshot.',
            toolCalls: [],
            stop: 'end',
            usage: { inputTokens: 80, outputTokens: 15 },
          };
        },
      };

      const harness = createMemoryHarness({
        modelProvider,
        definitions: [
          {
            id: 'def-vision-browser',
            name: 'vision-browser',
            _version: 1,
            role: 'worker-agent',
            capabilityProfile: 'browser',
            model: 'claude-sonnet-test',
            instructions: 'Inspect page visually.',
            tools: ['browser'],
            limits: { maxTurns: 10 },
          },
        ],
      });
      await harness.agents.handle({
        step: 'start',
        agent: 'vision-browser',
        trigger: 'principal',
        subjectTable: 'Invoice',
        subjectKey: 't1',
      });
      const spec = harness.startedSpecs[0]!;
      const runId = spec.env.AGENT_RUN_ID!;
      const result = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec.env, AGENT_RUN_TOKEN: spec.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: harness.routeFetch,
        steerPollMs: 0,
        tools: {
          async browser() {
            return {
              contentBlocks: [
                { type: 'text', text: '{"url":"https://www.amctheatres.com/seats"}' },
                { type: 'image', mediaType: 'image/png', dataBase64: tinyPngBase64 },
              ],
              untrusted: true,
            };
          },
        },
        toolSchemas: {
          browser: {
            description: 'Browser',
            inputSchema: { type: 'object', properties: { action: { type: 'string' } } },
          },
        },
      });
      expect(result).toEqual({ outcome: 'done', turns: 2, summary: 'Verified seat map from screenshot.' });
      const toolMsg = seenTurns[1]!.messages.find(m => m.role === 'tool' && m.toolCallId === 'tc-shot');
      expect(Array.isArray(toolMsg?.content)).toBe(true);
      expect((toolMsg?.content as any)[1]).toEqual({
        type: 'image',
        mediaType: 'image/png',
        dataBase64: tinyPngBase64,
      });
      // Persisted transcript strips raw base64 to document_ref!
      const transcript = await harness.agents.transcript(runId);
      expect(JSON.stringify(transcript)).not.toContain(tinyPngBase64);
      expect(JSON.stringify(transcript)).toContain('document_ref');
    } finally {
      rmSync(workdir, { recursive: true, force: true });
    }
  });

  test('#792: Pi runner spawns sub-agent, suspends durably on await_subagents, wakes when child completes, and synthesizes bounded child summary', async () => {
    const workdir = mkdtempSync(join(tmpdir(), 'pi-subagent-await-'));
    try {
      let step = 0;
      let spawnedChildId = '';
      const seenTurns: ModelTurn[] = [];
      const modelProvider: ModelProvider = {
        async complete(turn) {
          seenTurns.push(turn);
          step++;
          if (step === 1) {
            return {
              content: '',
              toolCalls: [{ id: 'tc-spawn', name: 'spawn_subagent', input: { agent: 'researcher', task: 'Check pricing on t1' } }],
              stop: 'toolUse',
              usage: { inputTokens: 40, outputTokens: 15 },
            };
          }
          if (step === 2) {
            const spawnResultMsg = turn.messages.find(m => m.role === 'tool' && m.toolCallId === 'tc-spawn');
            const parsed = JSON.parse(String(spawnResultMsg?.content ?? '{}')) as { runId?: string };
            spawnedChildId = parsed.runId ?? '';
            return {
              content: '',
              toolCalls: [{ id: 'tc-await', name: 'await_subagents', input: { runIds: [spawnedChildId] } }],
              stop: 'toolUse',
              usage: { inputTokens: 60, outputTokens: 15 },
            };
          }
          const awaitResultMsg = turn.messages.find(m => m.role === 'tool' && m.toolCallId === 'tc-await');
          const awaitParsed = JSON.parse(String(awaitResultMsg?.content ?? '{}')) as { results?: Array<{ summary: string }> };
          return {
            content: `Synthesized from child: ${awaitParsed.results?.[0]?.summary ?? 'none'}`,
            toolCalls: [],
            stop: 'end',
            usage: { inputTokens: 90, outputTokens: 20 },
          };
        },
      };

      const harness = createMemoryHarness({
        modelProvider,
        definitions: [
          {
            id: 'def-parent',
            name: 'orchestrator',
            _version: 1,
            role: 'worker-agent',
            capabilityProfile: 'credentialed',
            model: 'claude-sonnet-test',
            instructions: 'Delegate to researcher and synthesize.',
            tools: ['spawn_subagent', 'await_subagents'],
            canDelegateTo: ['researcher'],
            maxSubagentDepth: 2,
            maxSubagentsPerRun: 3,
            limits: { maxTurns: 10 },
          },
          {
            id: 'def-researcher',
            name: 'researcher',
            _version: 1,
            role: 'worker-agent',
            capabilityProfile: 'credentialed',
            model: 'claude-sonnet-test',
            instructions: 'Research task.',
            tools: [],
            limits: { maxTurns: 5 },
          },
        ],
      });

      // Start parent run (cold-suspend mode: warmHoldSeconds=0).
      await harness.agents.handle({
        step: 'start',
        agent: 'orchestrator',
        trigger: 'principal',
        subjectTable: 'Invoice',
        subjectKey: 't1',
      });
      const spec1 = harness.startedSpecs[0]!;
      const parentRunId = spec1.env.AGENT_RUN_ID!;

      const pass1 = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec1.env, AGENT_RUN_TOKEN: spec1.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: harness.routeFetch,
        steerPollMs: 0,
      });
      expect(pass1.outcome).toBe('waiting');
      expect(spawnedChildId).toBeTruthy();
      const parentRow = harness.orm.agentRun.rows.find((r: Row) => r.id === parentRunId)!;
      expect(parentRow.status).toBe('waiting');
      expect((parentRow.input as Row)._checkpoint.waitingFor).toBe('subagents');

      // Complete the spawned child run -> automatically wakes parent!
      await harness.agents.cancel(spawnedChildId, 'done', 'Lowest price is $18.50');
      await harness.agents.handle({ step: 'start', run: parentRunId });
      const spec2 = harness.startedSpecs[1]!;
      expect(spec2).toBeDefined();

      const pass2 = await runPiAgentInstance({
        cwd: workdir,
        env: { ...spec2.env, AGENT_RUN_TOKEN: spec2.secrets.AGENT_RUN_TOKEN!.reveal() },
        fetch: harness.routeFetch,
        steerPollMs: 0,
      });
      expect(pass2).toEqual({
        outcome: 'done',
        turns: 3,
        summary: 'Synthesized from child: Lowest price is $18.50',
      });
    } finally {
      rmSync(workdir, { recursive: true, force: true });
    }
  });

  test('pi-runner keeps ../agents.js strictly type-only (imports isToolAllowed from ./tool-pattern.js)', () => {
    const src = readFileSync(new URL('./pi-runner.ts', import.meta.url), 'utf8');
    // Any import from ../agents.js must be `import type`, so sandbox container
    // bundles importing @superschematic/http-runtime/pi-runner do not drag in
    // the server-side agents.ts runtime graph.
    const agentImports = src.match(/^import\b[^;]*from\s+['"]\.\.\/agents\.js['"];/gmu) ?? [];
    expect(agentImports.length).toBeGreaterThan(0);
    for (const stmt of agentImports) {
      expect(stmt.startsWith('import type ')).toBe(true);
    }
    expect(src).toContain("from './tool-pattern.js'");
  });
});
