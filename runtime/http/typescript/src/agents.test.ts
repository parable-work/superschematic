import { describe, expect, test } from 'bun:test';
import { AgentsError, createAgents, defaultAutonomy, effectiveAutonomy, narrowReaches, narrowTrust, paramsHash, trustOf } from './agents.js';
import { Injection, SecretValue, runAgentInstance, type CredentialProvider } from './providers/index.js';
import type { QueueDefinition } from './queue.js';

// The agent orchestration's pure parts and the sandbox-side runner (D158).
// The dispatcher, the run's token, autonomy, budgets and stop switches run
// against Postgres in TestAgentRunsEndToEnd (internal/generator/tsgen).

describe('autonomy', () => {
  test('a read and an internal write run; a message to a party and a money movement ask', () => {
    expect(defaultAutonomy('read')).toBe('auto');
    expect(defaultAutonomy('internalWrite')).toBe('auto');
    expect(defaultAutonomy('messageParty')).toBe('ask');
    expect(defaultAutonomy('moneyMovement')).toBe('ask');
  });

  test("an approval's hash is the operation and its parameters as canonical JSON: key order is no change, a value is", () => {
    const one = paramsHash('pay_invoice', { invoice: 'i1', amount: 100 });
    expect(paramsHash('pay_invoice', { amount: 100, invoice: 'i1' })).toBe(one);
    expect(paramsHash('pay_invoice', { invoice: 'i1', amount: 101 })).not.toBe(one);
    expect(paramsHash('refund_invoice', { invoice: 'i1', amount: 100 })).not.toBe(one);
    expect(one).toMatch(/^[0-9a-f]{64}$/u);
  });

  test("an entered sender's run asks before anything but a read, whatever the policy says (D183)", () => {
    expect(trustOf('verified')).toBe('verified');
    for (const recorded of ['entered', 'pending', null, undefined, 'VERIFIED']) expect(trustOf(recorded)).toBe('entered');
    expect(effectiveAutonomy('auto', 'internalWrite', 'verified')).toBe('auto');
    expect(effectiveAutonomy('tell', 'messageParty', null)).toBe('tell');
    expect(effectiveAutonomy('auto', 'moneyMovement', 'verified')).toBe('ask');
    expect(effectiveAutonomy('auto', 'read', 'entered')).toBe('auto');
    expect(effectiveAutonomy('tell', 'read', 'entered')).toBe('tell');
    for (const cls of ['internalWrite', 'messageParty', 'moneyMovement'] as const) expect(effectiveAutonomy('auto', cls, 'entered')).toBe('ask');
  });

  test("a party's run reaches through only the paths its grant of the same target reaches (D183)", () => {
    const role = { TaskNote: ['task'], Invoice: ['task', 'task.project'] };
    expect(narrowReaches(role, [{ Invoice: ['task'] }])).toEqual({ Invoice: ['task'] });
    expect(narrowReaches(role, [{ TaskNote: ['task'] }, { Invoice: ['task.project'] }])).toEqual({ TaskNote: ['task'], Invoice: ['task.project'] });
    // A path the party reaches and the role does not is no path of the run.
    expect(narrowReaches({ TaskNote: ['task'] }, [{ TaskNote: ['task'], Invoice: ['task'] }])).toEqual({ TaskNote: ['task'] });
    // No grant of the party names the target: the row alone.
    expect(narrowReaches(role, [])).toEqual({});
  });

  test('createAgents refuses an ORM with no orchestration tables', () => {
    expect(() => createAgents({ orm: {}, requests: {} as never, endpoint: 'http://localhost/api/agents' })).toThrow('no @agents("definitions") table');
    expect(new AgentsError(403, 'forbidden', 'no').status).toBe(403);
  });

  test('narrowTrust degrades verified senders on low or missing channel trust and preserves standard/high', () => {
    expect(narrowTrust('verified', 'standard')).toBe('verified');
    expect(narrowTrust('verified', 'high')).toBe('verified');
    expect(narrowTrust('verified', 'low')).toBe('entered');
    expect(narrowTrust('verified', undefined)).toBe('entered');
    expect(narrowTrust('verified', null)).toBe('entered');
    expect(narrowTrust('entered', 'high')).toBe('entered');
  });

  test('inbound { table, key } message populates text, trust, channel, scope, and narrows trust by @notifier("channelTrust")', async () => {
    let seq = 0;
    const matches = (row: Record<string, unknown>, filter?: Record<string, Record<string, unknown>>): boolean => {
      if (!filter) return true;
      for (const [k, cond] of Object.entries(filter)) {
        if (!cond || typeof cond !== 'object') continue;
        if ('eq' in cond && row[k] !== cond.eq) return false;
        if ('isNull' in cond && Boolean(row[k] === null || row[k] === undefined) !== Boolean(cond.isNull)) return false;
        if ('in' in cond && Array.isArray(cond.in) && !cond.in.includes(row[k])) return false;
      }
      return true;
    };
    const makeTable = (def: Record<string, unknown>, rows: Record<string, unknown>[] = []) => ({
      def,
      rows,
      async findOne(filter?: Record<string, Record<string, unknown>>) {
        return rows.find(r => matches(r, filter)) ?? null;
      },
      async findMany(filter?: Record<string, Record<string, unknown>>) {
        const matched = rows.filter(r => matches(r, filter));
        return { rows: matched, total: matched.length };
      },
      async createOne(input: Record<string, unknown>) {
        const defaults = def.agents === 'runs' ? { status: 'queued' } : {};
        const row = { id: input.id ?? `id-${++seq}`, ...defaults, ...input };
        rows.push(row);
        return row;
      },
      async updateOne(id: unknown, patch: Record<string, unknown>) {
        const row = rows.find(r => r.id === id);
        if (!row) throw new Error(`missing row ${String(id)}`);
        Object.assign(row, patch);
        return row;
      },
    });

    const definitions = makeTable({ name: 'Agent', key: 'id', agents: 'definitions' }, [
      { id: 'agent-1', name: 'responder', role: 'worker', inbound: true, _version: 1, tools: ['tasks.update'] },
    ]);
    const runs = makeTable({ name: 'AgentRun', key: 'id', agents: 'runs' });
    const policies = makeTable({ name: 'AgentPolicy', key: 'id', agents: 'policies' });
    const approvals = makeTable({ name: 'AgentApproval', key: 'id', agents: 'approvals' });
    const controls = makeTable({ name: 'AgentControl', key: 'id', agents: 'controls', relations: [] }, [
      { id: 'ctrl-all', agent: null, paused: false },
      { id: 'ctrl-1', agent: 'agent-1', paused: false },
    ]);
    const roles = makeTable({ name: 'UserRole', key: 'id', access: 'roles' }, [
      { id: 'role-worker', name: 'worker', permissions: ['tasks.read', 'tasks.write'], reaches: [] },
      { id: 'role-customer', name: 'customer', permissions: ['tasks.read', 'tasks.write'], reaches: [] },
    ]);
    const grants = makeTable({ name: 'AccessGrant', key: 'id', access: 'grants' }, [
      {
        id: 'party-grant-1',
        holder: 'party-1',
        holderKind: 'party',
        role: 'customer',
        targetType: 'Task',
        targetId: 'task-1',
        tokenHash: 'party-hash',
        startsAt: new Date('2026-01-01T00:00:00Z'),
        endsAt: null,
        revokedAt: null,
      },
    ]);
    const channelTrust = makeTable({ name: 'ChannelTrust', key: 'id', notifier: 'channelTrust' }, [
      { id: 'ct-email', channelKind: 'email', level: 'low', permissions: [] },
    ]);
    const customInbound = makeTable({ name: 'CustomInbound', key: 'id' }, [
      { id: 'cmsg-1', body: 'Please update task 1', trust: 'verified', via: 'email' },
    ]);
    const customer = makeTable({ name: 'Customer', key: 'id', party: { title: 'name' } }, [
      { id: 'party-1', name: 'Acme' },
    ]);
    const task = makeTable({ name: 'Task', key: 'id' }, [
      { id: 'task-1', title: 'Fix pump' },
    ]);

    const orm: any = {
      definitions,
      runs,
      policies,
      approvals,
      controls,
      roles,
      grants,
      channelTrust,
      customInbound,
      customer,
      task,
      asSystem() {
        return orm;
      },
      withBehaviorCaller() {
        return orm;
      },
      async transaction(fn: (tx: any) => Promise<unknown>) {
        return fn(orm);
      },
      async query() {
        return { rows: [] };
      },
    };

    const requests: QueueDefinition<any> = {
      name: 'AgentRunRequest',
      table: 'agent_run_request_queue',
      retries: 3,
      backoffSeconds: 10,
      maxBackoffSeconds: 60,
      leaseSeconds: 60,
      retainSeconds: 0,
      fields: [
        { name: 'step', column: 'step' },
        { name: 'run', column: 'run' },
      ],
      statements: {
        insert: 'INSERT INTO agent_run_request_queue',
        dueIn: "now() + make_interval(secs => $1)",
        expire: '',
        claim: '',
        complete: '',
        fail: '',
        extend: '',
        release: '',
        prune: '',
        slot: '',
        nextDue: '',
      },
    };

    let capturedToken = '';
    const providers: any = {
      configured(iface: string) {
        return iface === 'sandbox' ? [{ slot: 'SANDBOX' }] : [];
      },
      async sandbox() {
        return {
          async start(spec: { secrets: Record<string, SecretValue<string>> }) {
            capturedToken = spec.secrets.AGENT_RUN_TOKEN!.reveal();
            return { id: 'inst-1', startedAt: new Date('2026-11-30T12:00:00Z') };
          },
          async status() {
            return { state: 'running' };
          },
          async cancel() {},
          async cost() {
            return {};
          },
        };
      },
    };

    const agents = createAgents({
      orm,
      requests,
      endpoint: 'http://localhost/api/agents',
      providers,
      now: () => new Date('2026-11-30T12:00:00Z'),
    });

    await agents.handle({
      step: 'start',
      trigger: 'inbound',
      party: { table: 'Customer', key: 'party-1' },
      grant: 'party-grant-1',
      message: { table: 'CustomInbound', key: 'cmsg-1' },
    });

    expect(runs.rows.length).toBe(1);
    const run = runs.rows[0]!;
    expect(run.trust).toBe('verified');
    expect((run.input as Record<string, unknown>).inboundText).toBe('Please update task 1');
    expect((run.input as Record<string, unknown>).channel).toBe('email');
    expect(run.targets).toEqual([
      { table: 'Task', key: 'task-1' },
      { table: 'Customer', key: 'party-1' },
      { table: 'CustomInbound', key: 'cmsg-1' },
    ]);
    expect(capturedToken.startsWith('grant_')).toBe(true);

    const req = new Request('http://localhost/api/tasks', { headers: { authorization: `Bearer ${capturedToken}` } });
    // With ChannelTrust(email) = 'low', verified sender is narrowed to 'entered':
    const lowPrincipal = await agents.principalOf(req);
    expect(lowPrincipal?.claims?.trust).toBe('entered');
    const gatedLow = await agents.gate(lowPrincipal!, 'tasks.update', { id: 'task-1' }, { class: 'internalWrite' });
    expect(gatedLow.run).toBe(false);
    expect(gatedLow.status).toBe(428);

    // With ChannelTrust(email) = 'standard', verified sender stays 'verified' and internalWrite runs:
    channelTrust.rows[0]!.level = 'standard';
    run.status = 'running';
    const stdPrincipal = await agents.principalOf(req);
    expect(stdPrincipal?.claims?.trust).toBe('verified');
    const gatedStd = await agents.gate(stdPrincipal!, 'tasks.update', { id: 'task-1' }, { class: 'internalWrite' });
    expect(gatedStd.run).toBe(true);

    // With missing ChannelTrust row, verified sender degrades to 'entered':
    channelTrust.rows.length = 0;
    const missingPrincipal = await agents.principalOf(req);
    expect(missingPrincipal?.claims?.trust).toBe('entered');
    const gatedMissing = await agents.gate(missingPrincipal!, 'tasks.update', { id: 'task-1' }, { class: 'internalWrite' });
    expect(gatedMissing.run).toBe(false);
    expect(gatedMissing.status).toBe(428);
  });

  test('carries inbound request.channel onto run.input and tool behavior caller (#713)', async () => {
    let seq = 0;
    const makeTable = (def: Record<string, unknown>, initial: Record<string, unknown>[] = []) => {
      const rows = [...initial];
      const matches = (row: Record<string, unknown>, filter?: Record<string, unknown>): boolean => {
        if (!filter) return true;
        for (const [k, cond] of Object.entries(filter)) {
          if (!cond || typeof cond !== 'object' || Array.isArray(cond)) continue;
          const c = cond as Record<string, unknown>;
          const val = row[k];
          if ('eq' in c && val !== c.eq) return false;
          if ('in' in c && Array.isArray(c.in) && !c.in.includes(val)) return false;
          if ('isNull' in c && Boolean(val === null || val === undefined) !== Boolean(c.isNull)) return false;
        }
        return true;
      };
      return {
        def,
        rows,
        async getOne(id: unknown) {
          return rows.find(r => r.id === id) ?? null;
        },
        async findOne(filter?: Record<string, unknown>) {
          return rows.find(r => matches(r, filter)) ?? null;
        },
        async findMany(filter?: Record<string, unknown>) {
          const matched = rows.filter(r => matches(r, filter));
          return { rows: matched, total: matched.length };
        },
        async createOne(input: Record<string, unknown>) {
          const defaults = def.agents === 'runs' ? { status: 'queued' } : {};
          const row = { id: input.id ?? `id-${++seq}`, ...defaults, ...input };
          rows.push(row);
          return row;
        },
        async updateOne(id: unknown, patch: Record<string, unknown>) {
          const row = rows.find(r => r.id === id);
          if (!row) throw new Error(`missing row ${String(id)}`);
          Object.assign(row, patch);
          return row;
        },
      };
    };

    const definitions = makeTable({ name: 'Agent', key: 'id', agents: 'definitions' }, [
      { id: 'agent-1', name: 'responder', role: 'worker', inbound: true, _version: 1, tools: ['comments.post'] },
    ]);
    const runs = makeTable({ name: 'AgentRun', key: 'id', agents: 'runs' });
    const policies = makeTable({ name: 'AgentPolicy', key: 'id', agents: 'policies' });
    const approvals = makeTable({ name: 'AgentApproval', key: 'id', agents: 'approvals' });
    const controls = makeTable({ name: 'AgentControl', key: 'id', agents: 'controls', relations: [] }, [
      { id: 'ctrl-all', agent: null, paused: false },
      { id: 'ctrl-1', agent: 'agent-1', paused: false },
    ]);
    const roles = makeTable({ name: 'UserRole', key: 'id', access: 'roles' }, [
      { id: 'role-worker', name: 'worker', permissions: ['comments.write'], reaches: [] },
      { id: 'role-customer', name: 'customer', permissions: ['comments.write'], reaches: [] },
    ]);
    const grants = makeTable({ name: 'AccessGrant', key: 'id', access: 'grants' }, [
      {
        id: 'party-grant-1',
        holder: 'party-1',
        holderKind: 'party',
        role: 'customer',
        targetType: 'Ticket',
        targetId: 'ticket-1',
        tokenHash: 'party-hash',
        startsAt: new Date('2026-01-01T00:00:00Z'),
        endsAt: null,
        revokedAt: null,
      },
    ]);
    const channelTrust = makeTable({ name: 'ChannelTrust', key: 'id', notifier: 'channelTrust' }, [
      { id: 'ct-sms', channelKind: 'sms', level: 'standard', permissions: [] },
    ]);
    // Message row intentionally omits channel/via so request.channel is the sole source.
    const customInbound = makeTable({ name: 'CustomInbound', key: 'id' }, [
      { id: 'cmsg-1', body: 'Running late, there by 4.', trust: 'verified' },
    ]);
    const customer = makeTable({ name: 'Customer', key: 'id', party: { title: 'name' } }, [
      { id: 'party-1', name: 'Ben' },
    ]);
    const ticket = makeTable({ name: 'Ticket', key: 'id' }, [
      { id: 'ticket-1', title: 'Boiler pressure low' },
    ]);

    const capturedCallers: Record<string, unknown>[] = [];
    const orm: any = {
      definitions,
      runs,
      policies,
      approvals,
      controls,
      roles,
      grants,
      channelTrust,
      customInbound,
      customer,
      ticket,
      as() {
        return orm;
      },
      asSystem() {
        return orm;
      },
      withBehaviorCaller(caller: Record<string, unknown>) {
        capturedCallers.push(caller);
        return orm;
      },
      async transaction(fn: (tx: any) => Promise<unknown>) {
        return fn(orm);
      },
      async query() {
        return { rows: [] };
      },
    };

    const requests: QueueDefinition<any> = {
      name: 'AgentRunRequest',
      table: 'agent_run_request_queue',
      retries: 3,
      backoffSeconds: 10,
      maxBackoffSeconds: 60,
      leaseSeconds: 60,
      retainSeconds: 0,
      fields: [{ name: 'step', column: 'step' }, { name: 'run', column: 'run' }],
      statements: { insert: 'INSERT INTO agent_run_request_queue', dueIn: 'now()', expire: '', claim: '', complete: '', fail: '', extend: '', release: '', prune: '', slot: '', nextDue: '' },
    };

    let capturedToken = '';
    const providers: any = {
      configured(iface: string) {
        return iface === 'sandbox' ? [{ slot: 'SANDBOX' }] : [];
      },
      async sandbox() {
        return {
          async start(spec: { secrets: Record<string, SecretValue<string>> }) {
            capturedToken = spec.secrets.AGENT_RUN_TOKEN!.reveal();
            return { id: 'inst-1', startedAt: new Date('2026-11-30T12:00:00Z') };
          },
          async status() { return { state: 'running' }; },
          async cancel() {},
          async cost() { return {}; },
        };
      },
    };

    let toolCaller: Record<string, unknown> | undefined;
    const agents = createAgents({
      orm,
      requests,
      endpoint: 'http://localhost/api/agents',
      providers,
      now: () => new Date('2026-11-30T12:00:00Z'),
      tools: {
        'comments.post': {
          description: 'Post a comment',
          inputSchema: { type: 'object' },
          class: 'internalWrite',
          async run(ctx) {
            toolCaller = ctx.caller as unknown as Record<string, unknown>;
            return { posted: true };
          },
        },
      },
    });

    await agents.handle({
      step: 'start',
      trigger: 'inbound',
      party: { table: 'Customer', key: 'party-1' },
      grant: 'party-grant-1',
      message: { table: 'CustomInbound', key: 'cmsg-1' },
      channel: 'sms',
    });

    expect(runs.rows).toHaveLength(1);
    const run = runs.rows[0]!;
    expect((run.input as Record<string, unknown>).channel).toBe('sms');
    run.status = 'running';

    const req = new Request('http://localhost/api/agents/mcp', { headers: { authorization: `Bearer ${capturedToken}` } });
    const principal = await agents.principalOf(req);
    expect(principal).not.toBeNull();
    capturedCallers.length = 0;

    const toolSet = await agents.mcpTools(principal!, req);
    const outcome = await toolSet.call('comments.post', { body: 'Running late' });
    expect(outcome.problem).toBeUndefined();
    expect(toolCaller).toMatchObject({ kind: 'agent', actingFor: 'party-1', channel: 'sms' });
    expect(capturedCallers.some(c => c.channel === 'sms' && c.actingFor === 'party-1')).toBe(true);
  });
});

/** An endpoint that answers as the agent routes do: two turns, a tool call held for an approval once, and a record of what it was told. */
function endpoint() {
  const seen: { path: string; body: any; authorization: string | null }[] = [];
  let turns = 0;
  let asks = 0;
  const fetch = (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const url = new URL(String(input));
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    const headers = new Headers(init?.headers);
    seen.push({ path: url.pathname, body, authorization: headers.get('authorization') });
    if (url.host === 'site.test') return new Response(headers.get('x-api-key') === 'site-value' ? 'page' : 'no', { status: 200 });
    switch (url.pathname) {
      case '/api/agents/turn':
        turns++;
        if (turns === 1) {
          return Response.json({ content: '', stop: 'toolUse', toolCalls: [{ id: 'c1', name: 'pay', input: { amount: 5 } }, { id: 'c2', name: 'fetch_page', input: {} }] });
        }
        return Response.json({ content: 'all done', stop: 'end', toolCalls: [] });
      case '/api/agents/mcp': {
        asks++;
        const result =
          asks === 1
            ? { content: [{ type: 'text', text: JSON.stringify({ status: 428, code: 'approval_required' }) }], structuredContent: { status: 428, code: 'approval_required' }, isError: true }
            : { content: [{ type: 'text', text: '{"paid":5}' }], structuredContent: { paid: 5 } };
        return new Response(`event: message\ndata: ${JSON.stringify({ jsonrpc: '2.0', id: body.id, result })}\n\n`, { headers: { 'content-type': 'text/event-stream' } });
      }
      default:
        return Response.json({ recorded: true });
    }
  }) as typeof globalThis.fetch;
  return { seen, fetch };
}

describe('runAgentInstance', () => {
  test('it takes turns, tries a call an approval holds again, runs its own tools, and tells the endpoint a credential by its reference alone', async () => {
    const api = endpoint();
    const provider: CredentialProvider = {
      async list() {
        return [];
      },
      async resolve(ref, target) {
        return Injection.header(ref, target as never, new SecretValue('site-value'));
      },
    };
    const result = await runAgentInstance({
      env: {
        AGENT_ENDPOINT: 'http://app.test/api/agents',
        AGENT_RUN_TOKEN: 'grant_abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG',
        AGENT_CREDENTIALS: JSON.stringify([{ ref: 'vault://ops/site/password' }]),
      },
      fetch: api.fetch,
      credentials: { provider, name: 'test-broker' },
      pollMs: 1,
      tools: {
        async fetch_page(_input, ctx) {
          const headers = new Headers();
          await ctx.useCredential('vault://ops/site/password', { kind: 'header', site: 'http://site.test', name: 'x-api-key' }, { fill() {}, setHeader: (n, v) => headers.set(n, v) });
          return { body: await (await api.fetch('http://site.test/', { headers })).text() };
        },
      },
    });
    expect(result).toEqual({ outcome: 'done', turns: 2, summary: 'all done' });
    const paths = api.seen.map(s => s.path);
    expect(paths.filter(p => p === '/api/agents/mcp').length).toBe(2);
    expect(paths.at(-1)).toBe('/api/agents/finish');
    const second = api.seen.filter(s => s.path === '/api/agents/turn')[1]!;
    expect(second.body.messages.map((m: any) => m.toolCallId)).toEqual(['c1', 'c2']);
    expect(second.body.messages[1].content).toContain('page');
    const told = api.seen.find(s => s.path === '/api/agents/credential')!;
    expect(told.body).toMatchObject({ ref: 'vault://ops/site/password', provider: 'test-broker', target: { kind: 'header', site: 'http://site.test', name: 'x-api-key' } });
    // The value went to the site's request, and nowhere the endpoint sees.
    for (const call of api.seen.filter(s => s.path.startsWith('/api/agents/'))) expect(JSON.stringify(call.body ?? {})).not.toContain('site-value');
    expect(api.seen.every(s => s.path === '/' || s.authorization?.startsWith('Bearer grant_'))).toBe(true);
  });

  test('a credential the run does not hold is refused in the sandbox', async () => {
    const api = endpoint();
    let refused = '';
    await runAgentInstance({
      env: { AGENT_ENDPOINT: 'http://app.test/api/agents', AGENT_RUN_TOKEN: 'grant_x', AGENT_CREDENTIALS: '[]' },
      fetch: api.fetch,
      pollMs: 1,
      tools: {
        async fetch_page(_input, ctx) {
          try {
            await ctx.useCredential('vault://ops/other/password', { kind: 'header', site: 'http://site.test', name: 'x' }, { fill() {}, setHeader() {} });
          } catch (err) {
            refused = (err as Error).message;
          }
          return {};
        },
      },
    });
    expect(refused).toContain('no credential provider');
  });

  test('honors AGENT_MAX_TURNS past 20, reports failed with error detail on 502, and parses SSE turn streams', async () => {
    let turns = 0;
    let finishBody: any;
    const seenMessages: any[] = [];
    const fetch = (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const url = new URL(String(input));
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      if (url.pathname === '/api/agents/turn') {
        seenMessages.push(...(body?.messages ?? []));
        turns++;
        if (turns <= 22) {
          return new Response(
            `event: start\ndata: {}\n\nevent: done\ndata: ${JSON.stringify({
              content: '',
              stop: 'toolUse',
              toolCalls: [{ id: `c-${turns}`, name: 'ping', input: {} }],
            })}\n\n`,
            { status: 200, headers: { 'content-type': 'text/event-stream' } }
          );
        }
        return Response.json({ content: 'completed turn 23', stop: 'end', toolCalls: [] });
      }
      if (url.pathname === '/api/agents/mcp') {
        return Response.json({ jsonrpc: '2.0', id: body.id, result: { content: [{ type: 'text', text: '{"ok":true}' }] } });
      }
      if (url.pathname === '/api/agents/finish') {
        finishBody = body;
      }
      return Response.json({ recorded: true });
    }) as typeof globalThis.fetch;

    const done = await runAgentInstance({
      env: {
        AGENT_ENDPOINT: 'http://app.test/api/agents',
        AGENT_RUN_TOKEN: 'grant_abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG',
        AGENT_CREDENTIALS: '[]',
        AGENT_MAX_TURNS: '25',
      },
      fetch,
    });
    expect(done).toEqual({ outcome: 'done', turns: 23, summary: 'completed turn 23' });
    expect(seenMessages[0]?.toolName).toBe('ping');
    expect(finishBody?.outcome).toBe('done');

    let finish502: any;
    const failFetch = (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const url = new URL(String(input));
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      if (url.pathname === '/api/agents/turn') {
        return Response.json({ type: 'about:blank', title: 'model_failed', status: 502, code: 'model_failed', detail: 'upstream 502 rate limit' }, { status: 502 });
      }
      if (url.pathname === '/api/agents/finish') finish502 = body;
      return Response.json({ recorded: true });
    }) as typeof globalThis.fetch;

    const failed = await runAgentInstance({
      env: { AGENT_ENDPOINT: 'http://app.test/api/agents', AGENT_RUN_TOKEN: 'grant_x', AGENT_CREDENTIALS: '[]' },
      fetch: failFetch,
    });
    expect(failed.outcome).toBe('failed');
    expect(failed.summary).toContain('upstream 502 rate limit');
    expect(finish502?.summary).toContain('upstream 502 rate limit');

    // Exhausting maxTurns reports failed instead of done.
    let exhaustedFinish: any;
    const loopFetch = (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const url = new URL(String(input));
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      if (url.pathname === '/api/agents/turn') {
        return Response.json({ content: 'still working', stop: 'toolUse', toolCalls: [{ id: 'loop', name: 'ping', input: {} }] });
      }
      if (url.pathname === '/api/agents/mcp') {
        return Response.json({ jsonrpc: '2.0', id: body.id, result: { content: [{ type: 'text', text: 'ok' }] } });
      }
      if (url.pathname === '/api/agents/finish') exhaustedFinish = body;
      return Response.json({ recorded: true });
    }) as typeof globalThis.fetch;
    const exhausted = await runAgentInstance({
      env: { AGENT_ENDPOINT: 'http://app.test/api/agents', AGENT_RUN_TOKEN: 'grant_x', AGENT_CREDENTIALS: '[]', AGENT_MAX_TURNS: '3' },
      fetch: loopFetch,
    });
    expect(exhausted.outcome).toBe('failed');
    expect(exhausted.turns).toBe(3);
    expect(exhaustedFinish?.outcome).toBe('failed');
  });
});

describe('Agent reply conversations, confirmed autonomy, handoffs, and multimodal attachments', () => {
  function makeHarness(opts: {
    allowConfirmedInThreadWrites?: boolean;
    disambiguateReply?: (input: { reply: string; candidates: readonly { runId: string; agentName: string; question: string }[] }) => Promise<string | null>;
    bucketFiles?: Record<string, { bytes: Uint8Array; contentType?: string }>;
    attachments?: Array<Record<string, unknown>>;
    modelTurns?: Array<(turn: any) => any>;
    definitionOverrides?: Record<string, unknown>;
    extraDefinitions?: Array<Record<string, unknown>>;
    policies?: Array<Record<string, unknown>>;
    tools?: Record<string, any>;
  } = {}) {
    let seq = 0;
    const enqueued: Array<{ sql: string; values: unknown[] }> = [];
    const deliveries: Array<Record<string, unknown>> = [];
    const filedAttachments: Array<Record<string, unknown>> = [];
    const addedReferences: Array<Record<string, unknown>> = [];
    const seenModelTurns: any[] = [];
    const nowRef = { value: new Date('2026-12-01T12:00:00Z') };

    const matches = (row: Record<string, unknown>, filter?: Record<string, Record<string, unknown>>): boolean => {
      if (!filter) return true;
      for (const [k, cond] of Object.entries(filter)) {
        if (!cond || typeof cond !== 'object') continue;
        if ('eq' in cond && row[k] !== cond.eq) return false;
        if ('isNull' in cond && Boolean(row[k] === null || row[k] === undefined) !== Boolean(cond.isNull)) return false;
        if ('in' in cond && Array.isArray(cond.in) && !cond.in.includes(row[k])) return false;
      }
      return true;
    };
    const makeTable = (def: Record<string, unknown>, rows: Record<string, unknown>[] = []) => ({
      def,
      rows,
      async findOne(filter?: Record<string, Record<string, unknown>>) {
        return rows.find(r => matches(r, filter)) ?? null;
      },
      async findMany(filter?: Record<string, Record<string, unknown>>) {
        const matched = rows.filter(r => matches(r, filter));
        return { rows: matched, total: matched.length };
      },
      async createOne(input: Record<string, unknown>) {
        const defaults = def.agents === 'runs' ? { status: 'queued' } : {};
        const row = { id: input.id ?? `id-${++seq}`, ...defaults, ...input };
        rows.push(row);
        return row;
      },
      async updateOne(id: unknown, patch: Record<string, unknown>) {
        const row = rows.find(r => r.id === id);
        if (!row) throw new Error(`missing row ${String(id)}`);
        Object.assign(row, patch);
        return row;
      },
    });

    const definitions = makeTable({ name: 'Agent', key: 'id', agents: 'definitions' }, [
      {
        id: 'agent-assistant',
        name: 'assistant',
        role: 'agent-assistant',
        _version: 1,
        tools: [
          'message_user',
          'request_action',
          'handoff_run',
          'list_attachments',
          'read_attachment',
          'file_attachment',
          'link_reference',
          'create_record',
          'delete_record',
          'pay_bill',
        ],
        limits: { handoffTargets: ['specialist'], allowConfirmedWrites: true },
        ...opts.definitionOverrides,
      },
      {
        id: 'agent-specialist',
        name: 'specialist',
        role: 'agent-specialist',
        _version: 1,
        tools: ['browser'],
      },
      ...(opts.extraDefinitions ?? []),
    ]);
    const runs = makeTable({ name: 'AgentRun', key: 'id', agents: 'runs', events: [{ kind: 'agent.acted' }, { kind: 'approval.requested' }] }, []);
    const policies = makeTable({ name: 'AgentPolicy', key: 'id', agents: 'policies' }, opts.policies ?? []);
    const approvals = makeTable({ name: 'AgentApproval', key: 'id', agents: 'approvals', events: [{ kind: 'approval.requested' }] }, []);
    const controls = makeTable({ name: 'AgentControl', key: 'id', agents: 'controls', relations: [] }, [
      { id: 'ctrl-all', agent: null, paused: false },
      { id: 'ctrl-assistant', agent: 'agent-assistant', paused: false },
      { id: 'ctrl-specialist', agent: 'agent-specialist', paused: false },
    ]);
    const roles = makeTable({ name: 'UserRole', key: 'id', access: 'roles' }, [
      { id: 'role-assistant', name: 'agent-assistant', permissions: ['records.read', 'records.write', 'records.delete'], reaches: ['Record:read:*', 'Record:create'] },
      { id: 'role-specialist', name: 'agent-specialist', permissions: ['records.read'], reaches: [] },
    ]);
    const grants = makeTable({ name: 'AccessGrant', key: 'id', access: 'grants' }, []);
    const messages = makeTable({ name: 'Message', key: 'id', conversations: 'messages' }, [{ id: 'msg-1', body: 'Acme renewal notice' }]);
    const records = makeTable({ name: 'Record', key: 'id' }, [{ id: 'rec-1', name: 'Acme Plan' }]);

    const attachmentRows = opts.attachments ?? [];
    const attachmentsApi = {
      holds: (table: string) => table === 'Message' || table === 'Record',
      async list(row: { table: string; key: string }) {
        return attachmentRows.filter(a => a.table === row.table && a.key === row.key);
      },
      async get(file: { table: string; id: string }) {
        const found = attachmentRows.find(a => a.table === file.table && a.id === file.id);
        if (!found) {
          const err = new Error(`attachment ${file.id} not found`);
          err.name = 'NotFoundError';
          throw err;
        }
        return found;
      },
      async file(input: Record<string, unknown>) {
        filedAttachments.push(input);
        const src = attachmentRows.find(a => a.table === input.table && a.id === input.id)!;
        const to = input.to as { table: string; key: string };
        return { ...src, id: `filed-${++seq}`, table: to.table, key: to.key, filedFrom: `${src.table}:${src.key}:${src.id}` };
      },
    };
    const referencesApi = {
      async add(input: Record<string, unknown>) {
        const created = { id: `ref-${++seq}`, ...input, role: input.role ?? '', addedAt: nowRef.value };
        addedReferences.push(created);
        return created;
      },
    };

    const orm: any = {
      definitions,
      runs,
      policies,
      approvals,
      controls,
      roles,
      grants,
      messages,
      records,
      attachments: attachmentsApi,
      references: referencesApi,
      as(principal: any) {
        // Respect explicit record reach restriction in tests when principal has grants without Record:read:*
        return {
          ...orm,
          records: {
            ...records,
            async findOne(filter: any) {
              const row = await records.findOne(filter);
              if (!row) return null;
              if (principal?.kind === 'agent' && principal?.grants) {
                const reachable = principal.grants.some(
                  (g: any) => (g.targetType === 'Record' && g.targetId === row.id) || (g.reaches?.Record ?? []).some((p: string) => p === '*' || p === 'read:*')
                );
                if (!reachable) return null;
              }
              return row;
            },
          },
        };
      },
      asSystem() {
        return orm;
      },
      withBehaviorCaller() {
        return orm;
      },
      async transaction(fn: (tx: any) => Promise<unknown>) {
        return fn(orm);
      },
      async query(sqlOrConfig: string | { text: string; values?: unknown[] }, values: unknown[] = []) {
        if (typeof sqlOrConfig === 'object' && sqlOrConfig !== null) {
          enqueued.push({ sql: sqlOrConfig.text, values: sqlOrConfig.values ?? [] });
        } else {
          enqueued.push({ sql: sqlOrConfig, values });
        }
        return { rows: [], rowCount: 1 };
      },
    };

    const requests: QueueDefinition<any> = {
      name: 'AgentRunRequest',
      table: 'agent_run_request_queue',
      retries: 3,
      backoffSeconds: 10,
      maxBackoffSeconds: 60,
      leaseSeconds: 60,
      retainSeconds: 0,
      fields: [
        { name: 'step', column: 'step' },
        { name: 'run', column: 'run' },
        { name: 'agent', column: 'agent' },
        { name: 'trigger', column: 'trigger' },
        { name: 'subjectTable', column: 'subject_table' },
        { name: 'subjectKey', column: 'subject_key' },
        { name: 'targets', column: 'targets' },
        { name: 'actingFor', column: 'acting_for' },
        { name: 'requestedBy', column: 'requested_by' },
        { name: 'threadId', column: 'thread_id' },
        { name: 'input', column: 'input' },
        { name: 'replyFollowUp', column: 'reply_follow_up' },
      ],
      statements: {
        insert: 'INSERT INTO agent_run_request_queue',
        dueIn: 'now() + make_interval(secs => $1)',
        expire: '',
        claim: '',
        complete: '',
        fail: '',
        extend: '',
        release: '',
        prune: '',
        slot: '',
        nextDue: '',
      },
    };

    const notifier: any = {
      async raise() {},
      async identitiesOf(principal: { kind: string; id: string }) {
        if (principal.id === 'user-alice') {
          return [
            { kind: 'handle', address: 'chat:thread-alice' },
            { kind: 'email', address: 'alice@example.test' },
          ];
        }
        return [];
      },
      async deliverDirect(input: Record<string, unknown>) {
        const idx = deliveries.length + 1;
        deliveries.push(input);
        return { deliveryId: `del-${idx}`, providerMessageId: `msg-${idx}` };
      },
      async sendDirect(input: Record<string, unknown>) {
        const res = await notifier.deliverDirect(input);
        return res.deliveryId;
      },
    };

    let turnIdx = 0;
    const providers: any = {
      configured(iface: string) {
        return iface === 'model' ? [{ slot: 'MODEL' }] : [];
      },
      async model() {
        return {
          async complete(turn: any) {
            seenModelTurns.push(turn);
            const handler = opts.modelTurns?.[turnIdx++];
            if (handler) return handler(turn);
            return { content: 'ok', toolCalls: [], stop: 'end', usage: { inputTokens: 10, outputTokens: 5 } };
          },
        };
      },
    };

    const bucket: any = opts.bucketFiles
      ? {
          async get(key: string) {
            const item = opts.bucketFiles![key];
            if (!item) throw new Error(`missing bucket object ${key}`);
            return {
              object: { name: key, size: item.bytes.byteLength, contentType: item.contentType ?? 'application/octet-stream' },
              body: new ReadableStream({
                start(controller) {
                  controller.enqueue(item.bytes);
                  controller.close();
                },
              }),
            };
          },
        }
      : undefined;

    const stubFileProcessor = {
      mediaTypes: ['application/pdf'],
      async extractText(file: { mediaType: string; bytes: Uint8Array }) {
        const decoded = new TextDecoder().decode(file.bytes);
        return { text: `--- Page 1 ---\n${decoded}`, pages: 1, needsVision: false };
      },
      async preview() {
        return null;
      },
    };

    const agents = createAgents({
      orm,
      requests,
      endpoint: 'http://app.test/api/agents',
      notifier,
      providers,
      ...(bucket ? { bucket, fileProcessor: stubFileProcessor } : {}),
      ...(opts.allowConfirmedInThreadWrites !== undefined ? { allowConfirmedInThreadWrites: opts.allowConfirmedInThreadWrites } : {}),
      ...(opts.disambiguateReply ? { disambiguateReply: opts.disambiguateReply } : {}),
      tools: opts.tools ?? {
        create_record: {
          description: 'Creates a Record',
          inputSchema: { type: 'object', properties: { name: { type: 'string' } } },
          class: 'internalWrite',
          async run({ args }) {
            return { created: args.name };
          },
        },
        delete_record: {
          description: 'Deletes a Record',
          inputSchema: { type: 'object', properties: { id: { type: 'string' } } },
          class: 'internalWrite',
          async run({ args }) {
            return { deleted: args.id };
          },
        },
        pay_bill: {
          description: 'Moves money',
          inputSchema: { type: 'object', properties: { amount: { type: 'number' } } },
          class: 'moneyMovement',
          async run({ args }) {
            return { paid: args.amount };
          },
        },
      },
      now: () => nowRef.value,
    });

    const seedRun = async (overrides: Record<string, unknown> = {}) => {
      const id = String(overrides.id ?? `run-${++seq}`);
      const token = `grant_${id.replace(/[^A-Za-z0-9]/gu, '')}_abcdefghijklmnopqrstuvwxyz`;
      const hash = new Bun.CryptoHasher('sha256').update(token).digest('hex');
      const row = await runs.createOne({
        id,
        agent: 'agent-assistant',
        agentName: 'assistant',
        status: 'running',
        trust: 'verified',
        actingForKind: 'user',
        actingFor: 'user-alice',
        requestedByKind: 'user',
        requestedBy: 'user-alice',
        targets: [{ table: 'Message', key: 'msg-1' }],
        input: { task: 'Process Acme renewal notice' },
        transcript: [],
        ...overrides,
      });
      await grants.createOne({
        id: `g-${id}`,
        holder: id,
        holderKind: 'agent',
        role: 'agent-assistant',
        targetType: 'Message',
        targetId: 'msg-1',
        startsAt: new Date('2026-12-01T00:00:00Z'),
        endsAt: null,
        revokedAt: null,
        tokenHash: hash,
      });
      const principal = {
        subject: id,
        kind: 'agent' as const,
        actingFor: { kind: 'user' as const, subject: 'user-alice' },
        permissions: ['records.read', 'records.write', 'records.delete'],
        grants: [{ id: `g-${id}`, targetType: 'Message', targetId: 'msg-1', reaches: { Record: ['read:*', 'create'] } }],
        credential: { kind: 'grant' as const, id: `g-${id}` },
      };
      return { id, token, row, principal };
    };

    const handler = agents.routes();
    const postRoute = (path: string, token: string, body: unknown) =>
      handler(
        new Request(`http://app.test/api/agents/${path}`, {
          method: 'POST',
          headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
          body: JSON.stringify(body),
        })
      );

    return {
      agents,
      orm,
      runs,
      grants,
      enqueued,
      deliveries,
      filedAttachments,
      addedReferences,
      seenModelTurns,
      nowRef,
      seedRun,
      postRoute,
    };
  }

  test('message_user delivers over configured user channel, suspends waitingFor reply, preserves dynamic grants, and resumes on inbound reply + race guard', async () => {
    const h = makeHarness();
    const run = await h.seedRun();
    const tools = await h.agents.mcpTools(run.principal);

    // 1. message_user with an open actionId appends /a/<id> and signals waitForAction.
    const actRes = await tools.call('request_action', {
      spec: { context: { reason: 'Select vault credential' }, blocks: [{ id: 'pick', type: 'text', label: 'Vault' }] },
    });
    const actionId = (actRes as { result: { actionId: string; url: string } }).result.actionId;
    const msgAction = await tools.call('message_user', { body: 'Please pick credentials:', actionId });
    expect((msgAction as { result: any }).result).toMatchObject({ sent: true, channel: 'chat', actionId, waitForAction: true });
    expect(String(h.deliveries[0]!.body)).toContain(`/a/${actionId}`);

    // 2. message_user with expectReply: true signals awaitReply and stores _conversation state.
    const msgReply = await tools.call('message_user', {
      body: 'Should I link Acme Plan ($100/yr) to 100 Main St?',
      expectReply: true,
      followUpAfterSeconds: 600,
    });
    expect((msgReply as { result: any }).result).toMatchObject({
      sent: true,
      channel: 'chat',
      threadId: 'chat:thread-alice',
      awaitReply: true,
      followUpAfterSeconds: 600,
    });

    // Add a dynamically created Record grant before suspend to verify it gets merged onto run.targets before revocation.
    await h.grants.createOne({
      id: 'g-dynamic-rec',
      holder: run.id,
      holderKind: 'agent',
      role: 'agent-assistant',
      targetType: 'Record',
      targetId: 'rec-1',
      startsAt: new Date('2026-12-01T00:00:00Z'),
      endsAt: null,
      revokedAt: null,
      tokenHash: 'dyn-hash',
    });

    // 3. POST /suspend with waitingFor: 'reply' writes checkpoint, merges targets, revokes grants, and schedules replyFollowUp.
    const suspRes = await h.postRoute('suspend', run.token, {
      waitingFor: 'reply',
      followUpAfterSeconds: 600,
      sessionEntries: [{ type: 'message', text: 'asked user' }],
    });
    expect(suspRes?.status).toBe(200);
    const suspJson = (await suspRes!.json()) as any;
    expect(suspJson).toMatchObject({ suspended: true, waitingFor: 'reply', resumedImmediately: false });
    expect(run.row.status).toBe('waiting');
    expect((run.row.targets as any[]).some(t => t.table === 'Record' && t.key === 'rec-1')).toBe(true);
    expect((run.row.input as any)._checkpoint).toMatchObject({ waitingFor: 'reply', suspended: true, replyThreadId: 'chat:thread-alice' });
    expect(h.enqueued.some(e => e.values.includes('followUp'))).toBe(true);

    // 4. Inbound verified chat reply wakes the suspended run and increments verifiedReplies.
    const woken = await h.agents.resumeFromInbound({
      sender: { kind: 'user', subject: 'user-alice' },
      channel: 'chat',
      from: 'chat:thread-alice',
      threadId: 'chat:thread-alice',
      body: 'Yes, link it to 100 Main St and set a 30-day reminder.',
    });
    expect(woken).toEqual({ steered: true, runId: run.id, resumed: true });
    expect((run.row.input as any)._conversation.verifiedReplies).toBe(1);
    expect((run.row.input as any)._checkpoint.suspended).toBe(false);
    expect(h.enqueued.some(e => e.values.includes('start') && e.values.includes(run.id))).toBe(true);

    // 5. Race guard: reply arrives AFTER message_user and BEFORE POST /suspend -> resumedImmediately: true.
    const raceRun = await h.seedRun({ id: 'run-race' });
    const raceTools = await h.agents.mcpTools(raceRun.principal);
    await raceTools.call('message_user', { body: 'Confirm Vendor B renewal?', expectReply: true });
    h.nowRef.value = new Date('2026-12-01T12:00:05Z');
    await h.agents.resumeFromInbound({
      sender: { kind: 'user', subject: 'user-alice' },
      channel: 'chat',
      from: 'chat:thread-alice',
      inReplyTo: (raceRun.row.input as any)._conversation.lastProviderMessageId,
      body: 'Yes track it',
    });
    const raceSusp = await h.postRoute('suspend', raceRun.token, { waitingFor: 'reply' });
    expect(await raceSusp!.json()).toMatchObject({ suspended: true, waitingFor: 'reply', resumedImmediately: true });
  });

  test('resumeFromInbound disambiguates when multiple suspended runs share the same 1:1 thread', async () => {
    const disambiguateCalls: Array<{ reply: string; candidateIds: string[] }> = [];
    const h = makeHarness({
      disambiguateReply: async ({ reply, candidates }) => {
        disambiguateCalls.push({ reply, candidateIds: candidates.map(c => c.runId) });
        return candidates.find(c => c.question.includes('Vendor B'))?.runId ?? null;
      },
    });
    const r1 = await h.seedRun({
      id: 'run-vendor-a',
      status: 'waiting',
      input: {
        threadId: 'chat:thread-alice',
        _conversation: { channel: 'chat', threadId: 'chat:thread-alice', recipientUserId: 'user-alice', lastQuestion: 'Track Vendor A?', askedAt: '2026-12-01T12:00:00Z', verifiedReplies: 0 },
        _checkpoint: { version: 1, approvalId: '', waitingFor: 'reply', replyThreadId: 'chat:thread-alice', suspended: true, suspendedAt: '2026-12-01T12:00:00Z', pendingToolCalls: [] },
      },
    });
    const r2 = await h.seedRun({
      id: 'run-vendor-b',
      status: 'waiting',
      input: {
        threadId: 'chat:thread-alice',
        _conversation: { channel: 'chat', threadId: 'chat:thread-alice', recipientUserId: 'user-alice', lastQuestion: 'Track Vendor B?', askedAt: '2026-12-01T12:01:00Z', verifiedReplies: 0 },
        _checkpoint: { version: 1, approvalId: '', waitingFor: 'reply', replyThreadId: 'chat:thread-alice', suspended: true, suspendedAt: '2026-12-01T12:01:00Z', pendingToolCalls: [] },
      },
    });

    const outcome = await h.agents.resumeFromInbound({
      sender: { kind: 'user', subject: 'user-alice' },
      channel: 'chat',
      from: 'chat:thread-alice',
      threadId: 'chat:thread-alice',
      body: 'Go ahead and create the Vendor B reminder',
    });
    expect(outcome).toEqual({ steered: true, runId: r2.id, resumed: true });
    expect(disambiguateCalls).toHaveLength(1);
    expect(disambiguateCalls[0]!.candidateIds.sort()).toEqual([r1.id, r2.id].sort());
  });

  test('confirmed-in-thread autonomy downgrades non-destructive internalWrite to tell after verified reply while keeping deletes, moneyMovement, and entered runs as ask', async () => {
    const h = makeHarness({
      allowConfirmedInThreadWrites: true,
      policies: [{ id: 'pol-1', agent: 'agent-assistant', operationClass: 'internalWrite', mode: 'ask' }],
    });
    const run = await h.seedRun();
    const tools = await h.agents.mcpTools(run.principal);

    // Before verified user reply: create_record requires approval (428),
    // while message_user MUST still succeed so the agent can ask the user.
    const before = await tools.call('create_record', { name: 'Acme' });
    expect((before as { problem: { status: number; code: string } }).problem).toMatchObject({ status: 428, code: 'approval_required' });
    const ask = await tools.call('message_user', { body: 'Should I add Acme Plan?', expectReply: true });
    expect((ask as { result: { to: string } }).result.to).toBe('chat:thread-alice');

    // Record a verified reply in conversation.
    (run.row.input as any)._conversation = {
      channel: 'chat',
      threadId: 'chat:thread-alice',
      recipientUserId: 'user-alice',
      askedAt: '2026-12-01T12:00:00Z',
      verifiedReplies: 1,
    };

    // After verified reply: non-destructive create_record runs under tell without 428.
    const after = await tools.call('create_record', { name: 'Acme' });
    expect((after as { result: unknown }).result).toEqual({ created: 'Acme' });

    // Destructive delete_record and moneyMovement ALWAYS stay 428 ask even after verified reply.
    const delRes = await tools.call('delete_record', { id: 'rec-1' });
    expect((delRes as { problem: { status: number; code: string } }).problem).toMatchObject({ status: 428, code: 'approval_required' });
    const payRes = await tools.call('pay_bill', { amount: 100 });
    expect((payRes as { problem: { status: number; code: string } }).problem).toMatchObject({ status: 428, code: 'approval_required' });

    // An entered-trust run NEVER downgrades even if verifiedReplies >= 1.
    const enteredRun = await h.seedRun({
      id: 'run-entered',
      trust: 'entered',
      input: {
        _conversation: { channel: 'chat', threadId: 't', recipientUserId: 'user-alice', askedAt: '2026-12-01T12:00:00Z', verifiedReplies: 2 },
      },
    });
    const enteredTools = await h.agents.mcpTools(enteredRun.principal);
    const enteredRes = await enteredTools.call('create_record', { name: 'Untrusted' });
    expect((enteredRes as { problem: { status: number; code: string } }).problem).toMatchObject({ status: 428, code: 'approval_required' });
  });

  test('handoff_run enforces allowlist, verified-reply gate, and target reach before enqueuing clean specialist task', async () => {
    const h = makeHarness();
    const run = await h.seedRun();
    const tools = await h.agents.mcpTools(run.principal);

    // 1. Non-allowlisted target refused with 403.
    const disallowed = await tools.call('handoff_run', { agent: 'admin-bot', task: 'Do something' });
    expect((disallowed as { problem: { status: number } }).problem.status).toBe(403);

    // 2. Before verified reply, handoff requires 428 approval.
    const unverified = await tools.call('handoff_run', { agent: 'specialist', task: 'Check remaining quota on vendor portal' });
    expect((unverified as { problem: { status: number; code: string } }).problem).toMatchObject({ status: 428, code: 'approval_required' });

    // 3. After verified user reply, target reach is still checked.
    (run.row.input as any)._conversation = {
      channel: 'chat',
      threadId: 'chat:thread-alice',
      recipientUserId: 'user-alice',
      askedAt: '2026-12-01T12:00:00Z',
      verifiedReplies: 1,
    };
    const badTarget = await tools.call('handoff_run', {
      agent: 'specialist',
      task: 'Check remaining quota on vendor portal',
      targets: [{ table: 'Record', key: 'rec-nonexistent' }],
    });
    expect((badTarget as { problem: { status: number } }).problem.status).toBe(403);

    // 4. Reachable target succeeds and enqueues a clean specialist run preserving actingFor.
    const ok = await tools.call('handoff_run', {
      agent: 'specialist',
      task: 'Check remaining quota on vendor portal',
      targets: [{ table: 'Record', key: 'rec-1' }],
    });
    expect((ok as { result: any }).result).toEqual({
      handedOff: true,
      agent: 'specialist',
      targets: [{ table: 'Record', key: 'rec-1' }],
    });
    const lastEnqueue = h.enqueued.at(-1)!;
    expect(lastEnqueue.values).toContain('specialist');
    expect(lastEnqueue.values).toContain('principal');
  });

  test('attachment/reference tools and multimodal /turn keep live binary blocks for current turn while stripping base64 from transcripts', async () => {
    const samplePdfBytes = new TextEncoder().encode('Acme Statement DOC-1001 Annual Total $100 Effective Dec 1, 2026');
    const sampleImgBytes = new Uint8Array([137, 80, 78, 71, 13, 10, 26, 10, 0, 0, 0, 1]);

    const h = makeHarness({
      bucketFiles: {
        'sha256/pdf-obj': { bytes: samplePdfBytes, contentType: 'application/pdf' },
        'sha256/img-obj': { bytes: sampleImgBytes, contentType: 'image/png' },
      },
      attachments: [
        {
          id: 'att-pdf-indexed',
          table: 'Message',
          key: 'msg-1',
          name: 'DOC-1001.pdf',
          mediaType: 'application/pdf',
          size: samplePdfBytes.byteLength,
          contentHash: 'a'.repeat(64),
          objectKey: 'sha256/pdf-obj',
          state: 'ready',
          extraction: 'done',
          extractedText: '--- Page 1 ---\nWelcome to Acme\n\n--- Page 2 ---\nStatement DOC-1001 Total $100/yr',
          preview: 'none',
          uploadedAt: new Date('2026-12-01T12:00:00Z'),
        },
        {
          id: 'att-pdf-raw',
          table: 'Message',
          key: 'msg-1',
          name: 'Unindexed.pdf',
          mediaType: 'application/pdf',
          size: samplePdfBytes.byteLength,
          contentHash: 'b'.repeat(64),
          objectKey: 'sha256/pdf-obj',
          state: 'ready',
          extraction: 'pending',
          preview: 'none',
          uploadedAt: new Date('2026-12-01T12:00:00Z'),
        },
        {
          id: 'att-scan',
          table: 'Message',
          key: 'msg-1',
          name: 'receipt.png',
          mediaType: 'image/png',
          size: sampleImgBytes.byteLength,
          contentHash: 'c'.repeat(64),
          objectKey: 'sha256/img-obj',
          state: 'ready',
          extraction: 'none',
          preview: 'none',
          uploadedAt: new Date('2026-12-01T12:00:00Z'),
        },
      ],
    });
    const run = await h.seedRun();
    const tools = await h.agents.mcpTools(run.principal);

    // 1. list_attachments
    const listed = (await tools.call('list_attachments', { table: 'Message', key: 'msg-1' })) as { result: any };
    expect(listed.result.attachments).toHaveLength(3);

    // 2. read_attachment text mode with page slicing (always untrusted: true)
    const page2 = (await tools.call('read_attachment', { fileId: 'att-pdf-indexed', pages: '2' })) as { result: any };
    expect(page2.result.untrusted).toBe(true);
    expect(page2.result.pagesReturned).toEqual([2]);
    expect(page2.result.text).toContain('DOC-1001');
    expect(page2.result.text).not.toContain('Welcome to Acme');

    // 3. read_attachment falls back to on-the-fly FileProcessor extraction from options.bucket when extractedText is absent
    const onTheFly = (await tools.call('read_attachment', { fileId: 'att-pdf-raw' })) as { result: any };
    expect(onTheFly.result.untrusted).toBe(true);
    expect(onTheFly.result.text).toContain('DOC-1001');
    expect(onTheFly.result.needsVision).toBe(false);

    // 4. read_attachment vision mode returns multimodal contentBlocks (image/document)
    const vision = (await tools.call('read_attachment', { fileId: 'att-scan', mode: 'vision' })) as { result: any };
    expect(vision.result.untrusted).toBe(true);
    expect(vision.result.mode).toBe('vision');
    expect(vision.result.contentBlocks[1]).toMatchObject({ type: 'image', mediaType: 'image/png' });
    const imgBase64 = vision.result.contentBlocks[1].dataBase64 as string;
    expect(imgBase64.length).toBeGreaterThan(8);

    // 5. POST /turn receives the JSON-stringified read_attachment vision result, promotes it to live ModelContentBlock[]
    //    for the current model turn, and strips dataBase64 to document_ref in the persisted transcript.
    const turn1 = await h.postRoute('turn', run.token, {
      messages: [{ role: 'tool', toolCallId: 'tc-1', toolName: 'read_attachment', content: JSON.stringify(vision.result) }],
    });
    expect(turn1?.status).toBe(200);
    const sentToModel1 = h.seenModelTurns[0]!.messages.at(-1)!;
    expect(Array.isArray(sentToModel1.content)).toBe(true);
    expect(sentToModel1.content[1]).toEqual({ type: 'image', mediaType: 'image/png', dataBase64: imgBase64 });
    expect(sentToModel1.untrusted).toBe(true);

    // Verify persisted transcript holds zero raw base64.
    const storedTranscriptJson = JSON.stringify(run.row.transcript);
    expect(storedTranscriptJson).not.toContain(imgBase64);
    expect(storedTranscriptJson).toContain('document_ref');

    // Next turn replays the earlier multimodal message cleanly as text reminder.
    const turn2 = await h.postRoute('turn', run.token, {
      messages: [{ role: 'user', content: 'Continue' }],
    });
    expect(turn2?.status).toBe(200);
    const replayedMsg = h.seenModelTurns[1]!.messages.find((m: any) => m.toolCallId === 'tc-1');
    expect(typeof replayedMsg.content).toBe('string');
    expect(replayedMsg.content).toContain('[image/png: image (12 bytes)]');

    // 6. file_attachment and link_reference execute cleanly via ORM row features.
    const filed = (await tools.call('file_attachment', {
      fileId: 'att-pdf-indexed',
      targetTable: 'Record',
      targetKey: 'rec-1',
    })) as { result: any };
    expect(filed.result.filed).toBe(true);
    expect(h.filedAttachments[0]).toMatchObject({ table: 'Message', id: 'att-pdf-indexed', to: { table: 'Record', key: 'rec-1' } });

    const linked = (await tools.call('link_reference', {
      fromTable: 'Record',
      fromKey: 'rec-1',
      toTable: 'Message',
      toKey: 'msg-1',
      role: 'source',
    })) as { result: any };
    expect(linked.result.linked).toBe(true);
    expect(h.addedReferences[0]).toMatchObject({ from: { table: 'Record', key: 'rec-1' }, to: { table: 'Message', key: 'msg-1' }, role: 'source' });
  });
});
