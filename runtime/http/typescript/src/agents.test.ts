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
