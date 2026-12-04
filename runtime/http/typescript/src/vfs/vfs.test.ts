import { describe, expect, it } from 'bun:test';
import { Hono } from 'hono';
import { InMemoryAgentMemoryStore } from '../agents-memory.js';
import { createRouterMcpBridge, type McpRouteTool, type McpTool, type McpToolSet } from '../mcp.js';
import { mountOperation } from '../hono.js';
import type { OperationSpec } from '../operation.js';
import {
  createVfsSession,
  defaultToolArea,
  inferDataBindings,
  parseApiCliArgs,
  projectMcpOps,
  summarizeToolParams,
  type CreateVfsSessionOptions,
} from './index.js';

function makeMockToolSet(
  tools: readonly McpTool[],
  handlers: Readonly<Record<string, (args: Readonly<Record<string, unknown>>) => Promise<unknown> | unknown>>,
  extras: { readonly instructions?: string; readonly openAPI?: string | Readonly<Record<string, unknown>> } = {}
): { set: McpToolSet; calls: { name: string; args: Record<string, unknown> }[] } {
  const calls: { name: string; args: Record<string, unknown> }[] = [];
  const byName = new Map(tools.map(t => [t.name, t]));
  const set: McpToolSet = {
    ...(extras.instructions ? { instructions: extras.instructions } : {}),
    ...(extras.openAPI ? { openAPI: extras.openAPI } : {}),
    list: () => tools,
    call: async (name, args) => {
      calls.push({ name, args: { ...args } });
      if (!byName.has(name)) {
        return { problem: { type: 'about:blank', title: 'Not Found', status: 404, detail: `no tool ${name}` } };
      }
      const handler = handlers[name];
      if (!handler) {
        return { problem: { type: 'about:blank', title: 'Not Implemented', status: 500, detail: `no mock for ${name}` } };
      }
      const out = await handler(args);
      if (out && typeof out === 'object' && 'problem' in (out as Record<string, unknown>)) {
        return out as { problem: { type: string; title: string; status: number; detail?: string; [k: string]: unknown } };
      }
      return { result: out };
    },
  };
  return { set, calls };
}

const SAMPLE_OPENAPI = {
  openapi: '3.1.0',
  info: { title: 'Catalog & Orders API', version: '1.0.0' },
  paths: {
    '/api/orders': {
      get: {
        operationId: 'listOrders',
        responses: {
          '200': {
            description: 'OK',
            content: {
              'application/json': {
                schema: { $ref: '#/components/schemas/OrderPage' },
              },
            },
          },
        },
      },
    },
    '/api/orders/{id}': {
      get: {
        operationId: 'getOrder',
        responses: {
          '200': {
            description: 'OK',
            content: {
              'application/json': {
                schema: { $ref: '#/components/schemas/Order' },
              },
            },
          },
        },
      },
    },
    '/api/metrics': {
      get: {
        operationId: 'getMetrics',
        responses: {
          '200': {
            description: 'OK',
            content: {
              'application/json': {
                schema: {
                  type: 'object',
                  properties: {
                    totalOrders: { type: 'integer' },
                    revenueCents: { type: 'integer' },
                    openTickets: { type: 'integer' },
                  },
                },
              },
            },
          },
        },
      },
    },
  },
  components: {
    schemas: {
      Order: {
        type: 'object',
        properties: {
          id: { type: 'string' },
          customer: { type: 'string' },
          status: { type: 'string' },
          totalCents: { type: 'integer' },
        },
      },
      OrderPage: {
        type: 'object',
        properties: {
          items: { type: 'array', items: { $ref: '#/components/schemas/Order' } },
          next: { type: ['string', 'null'] },
        },
      },
    },
  },
};

const SAMPLE_TOOLS: readonly McpTool[] = [
  {
    name: 'list_orders',
    title: 'List orders',
    description: 'Lists customer orders with cursor pagination and status filtering.',
    inputSchema: {
      type: 'object',
      properties: {
        cursor: { type: 'string' },
        limit: { type: 'integer', maximum: 100 },
        filter: {
          type: 'object',
          properties: {
            status: {
              oneOf: [
                { type: 'string', enum: ['open', 'shipped', 'cancelled'] },
                { type: 'object', properties: { eq: { type: 'string' }, in: { type: 'array', items: { type: 'string' } } } },
              ],
            },
          },
        },
      },
    },
    annotations: { readOnlyHint: true },
    _meta: { operation: 'orders.listOrders', invocationPolicy: 'auto' },
  },
  {
    name: 'get_order',
    title: 'Get an order',
    description: 'Fetches one order by identifier.',
    inputSchema: {
      type: 'object',
      required: ['id'],
      properties: {
        id: {
          type: 'string',
          description: 'UUID v4 with automatic base62 encoding for client-facing APIs',
          'x-superschematic-scalar': 'Identity.UUID',
        },
      },
    },
    annotations: { readOnlyHint: true },
    _meta: { operation: 'orders.getOrder', invocationPolicy: 'auto' },
  },
  {
    name: 'get_metrics',
    title: 'Get workspace metrics',
    description: 'Returns high-level order and support summary counts.',
    inputSchema: { type: 'object', properties: {} },
    annotations: { readOnlyHint: true },
    _meta: { operation: 'analytics.getMetrics', invocationPolicy: 'auto' },
  },
  {
    name: 'list_events',
    title: 'List audit events',
    description: 'Lists events within a required date range.',
    inputSchema: {
      type: 'object',
      required: ['start', 'end'],
      properties: {
        start: { type: 'string', 'x-superschematic-scalar': 'Temporal.Date' },
        end: { type: 'string', 'x-superschematic-scalar': 'Temporal.Date' },
        includeArchived: { type: 'boolean' },
        minScore: { type: 'integer' },
        tags: { type: 'array', items: { type: 'string' } },
        page: { type: 'integer' },
        pageSize: { type: 'integer' },
      },
    },
    outputSchema: {
      type: 'object',
      properties: {
        total: { type: 'integer' },
        items: {
          type: 'array',
          items: {
            type: 'object',
            properties: {
              id: { type: 'string' },
              kind: { type: 'string' },
              actor: { type: 'string' },
            },
          },
        },
      },
    },
    annotations: { readOnlyHint: true },
    _meta: { invocationPolicy: 'auto' },
  },
  {
    name: 'cancel_order',
    title: 'Cancel an order',
    description: 'Cancels an open order after user confirmation.',
    inputSchema: {
      type: 'object',
      required: ['id'],
      properties: {
        id: { type: 'string', 'x-superschematic-scalar': 'Identity.UUID' },
        reason: { type: 'string' },
        confirmationToken: { type: 'string' },
      },
    },
    annotations: { readOnlyHint: false },
    _meta: { operation: 'orders.cancelOrder', invocationPolicy: 'ask' },
  },
];

describe('VFS ops projection', () => {
  it('groups tools by namespace/stem, writes params column to INDEX.tsv, and extracts OpenAPI & outputSchema response shapes', () => {
    expect(defaultToolArea(SAMPLE_TOOLS[0]!)).toBe('orders');
    expect(defaultToolArea(SAMPLE_TOOLS[2]!)).toBe('analytics');
    expect(defaultToolArea(SAMPLE_TOOLS[3]!)).toBe('events');
    expect(summarizeToolParams(SAMPLE_TOOLS[4]!)).toBe('id*,reason');
    expect(summarizeToolParams(SAMPLE_TOOLS[2]!)).toBe('-');

    const projected = projectMcpOps(SAMPLE_TOOLS, { openAPI: JSON.stringify(SAMPLE_OPENAPI) });
    expect(projected.areas).toEqual(['analytics', 'events', 'orders']);

    const indexTsv = projected.files['/ops/INDEX.tsv']!;
    const lines = indexTsv.trim().split('\n');
    expect(lines[0]).toBe('handle\tarea\tmode\tparams\ttitle\tsummary');
    expect(lines.length).toBe(SAMPLE_TOOLS.length + 1);
    expect(indexTsv).toContain('get_order\torders\tread\tid*\t');
    expect(indexTsv).toContain('cancel_order\torders\task\tid*,reason\t');
    expect(indexTsv).toContain('list_events\tevents\tread\tstart*,end*,');

    const getOrderDoc = projected.manPages.get('get_order')!;
    expect(getOrderDoc).toContain('**Returns:** `{ id, customer, status, totalCents }`');
    expect(getOrderDoc).not.toContain('UUID v4 with automatic base62 encoding');

    const listOrdersDoc = projected.manPages.get('list_orders')!;
    expect(listOrdersDoc).toContain('Filter fields: status(');
    expect(listOrdersDoc).toContain('**Returns:** `{ items: Array<{ id, customer, status, totalCents }>, next }`');

    const listEventsDoc = projected.manPages.get('list_events')!;
    expect(listEventsDoc).toContain('**Returns:** `{ total, items: Array<{ id, kind, actor }> }`');
  });
});

describe('parseApiCliArgs', () => {
  const eventSchema = SAMPLE_TOOLS.find(t => t.name === 'list_events')!.inputSchema;

  it('parses kebab-case, camelCase, booleans, negative ints, arrays, JSON argv, and stdin', () => {
    const res = parseApiCliArgs(
      [
        '--start',
        '2026-04-01',
        '--end=2026-04-30',
        '--no-include-archived',
        '--min-score',
        '-25',
        '--tags',
        'alpha,beta',
        '--page-size',
        '50',
      ],
      '',
      eventSchema
    );
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.args).toEqual({
      start: '2026-04-01',
      end: '2026-04-30',
      includeArchived: false,
      minScore: -25,
      tags: ['alpha', 'beta'],
      pageSize: 50,
    });

    const fromJson = parseApiCliArgs(['{"start":"2026-04-01"}', '--end', '2026-04-15'], '', eventSchema);
    expect(fromJson.ok).toBe(true);
    if (fromJson.ok) expect(fromJson.args).toEqual({ start: '2026-04-01', end: '2026-04-15' });

    const fromStdin = parseApiCliArgs([], '{"start":"2026-05-01","end":"2026-05-31"}', eventSchema);
    expect(fromStdin.ok).toBe(true);
    if (fromStdin.ok) expect(fromStdin.args).toEqual({ start: '2026-05-01', end: '2026-05-31' });

    const badPositional = parseApiCliArgs(['unexpected'], '', eventSchema);
    expect(badPositional.ok).toBe(false);
  });
});

describe('createVfsSession', () => {
  const makeSession = async (
    allowedTools: readonly McpTool[] = SAMPLE_TOOLS,
    opts: Partial<Omit<CreateVfsSessionOptions, 'toolSet'>> = {}
  ) => {
    const mock = makeMockToolSet(
      allowedTools,
      {
        list_orders: args => {
          if (args.cursor === 'p2') {
            return {
              items: [{ id: 'ord-3', customer: 'Carol', status: 'shipped', totalCents: 15000 }],
              next: null,
            };
          }
          return {
            items: [
              { id: 'ord-1', customer: 'Alice', status: 'open', totalCents: 12000 },
              { id: 'ord-2', customer: 'Bob', status: 'open', totalCents: 8500 },
            ],
            next: 'p2',
          };
        },
        get_order: args => ({ id: args.id, customer: 'Alice', status: 'open', totalCents: 12000 }),
        get_metrics: () => ({ totalOrders: 3, revenueCents: 35500, openTickets: 2 }),
        list_events: args => {
          if (String(args.start).startsWith('2026-03')) {
            return {
              total: 2,
              items: [
                { id: 'ev-1', kind: 'order.created', actor: 'alice' },
                { id: 'ev-2', kind: 'order.shipped', actor: 'system' },
              ],
            };
          }
          return { total: 0, items: [] };
        },
        cancel_order: args => {
          if (!args.confirmationToken) {
            return {
              problem: {
                type: 'about:blank',
                title: 'Confirmation Required',
                status: 428,
                detail: `Cancel order ${args.id}`,
                details: { confirmationToken: 'tok_confirm_1' },
              },
            };
          }
          return { id: args.id, status: 'cancelled' };
        },
      },
      {
        instructions: 'All monetary amounts are integer cents.',
        openAPI: SAMPLE_OPENAPI,
      }
    );

    const session = await createVfsSession({
      ...opts,
      toolSet: mock.set,
      mode: opts.mode ?? 'full',
      data:
        opts.data !== undefined
          ? opts.data
          : opts.mode === 'thin'
            ? false
            : {
                auto: true,
                bindings: [
                  {
                    kind: 'pattern',
                    pattern: /^\/events\/(\d{4}-\d{2})\.jsonl$/u,
                    advertisedPath: '/data/events/YYYY-MM.jsonl',
                    tool: 'list_events',
                    format: 'jsonl',
                    pagination: 'page',
                    limitParam: 'pageSize',
                    resolveArgs: match => {
                      const ym = match[1]!;
                      return { start: `${ym}-01`, end: `${ym}-28` };
                    },
                  },
                ],
              },
    });

    return { session, mock };
  };

  it('auto-infers lazy read-only /data files, caches reads, supports dynamic patterns, and runs jq aggregations', async () => {
    const inferred = inferDataBindings(SAMPLE_TOOLS);
    expect(inferred.map(b => ('path' in b ? b.path : ''))).toEqual(['/metrics.json', '/orders.jsonl']);
    const ordersBinding = inferred.find(b => b.kind === 'jsonl' && b.path === '/orders.jsonl');
    expect(ordersBinding && ordersBinding.kind === 'jsonl' ? ordersBinding.pageSize : null).toBe(100);

    const { session, mock } = await makeSession();
    // Zero backing calls at mount time.
    expect(mock.calls).toHaveLength(0);

    // Cursor-paginated /data/orders.jsonl aggregates across both pages in one bash call.
    const r1 = await session.exec(
      `jq -s '{count: length, openTotalCents: (map(select(.status=="open") | .totalCents) | add)}' /data/orders.jsonl`
    );
    expect(r1.exitCode).toBe(0);
    expect(JSON.parse(r1.stdout)).toEqual({ count: 3, openTotalCents: 20500 });
    expect(mock.calls.filter(c => c.name === 'list_orders')).toHaveLength(2);

    // Second read hits in-memory session cache (no extra backing calls).
    const r2 = await session.exec(`wc -l /data/orders.jsonl`);
    expect(r2.exitCode).toBe(0);
    expect(r2.stdout).toContain('3');
    expect(mock.calls.filter(c => c.name === 'list_orders')).toHaveLength(2);

    // Dynamic regex-matched partition materializes on demand.
    const r3 = await session.exec(`jq -r .kind /data/events/2026-03.jsonl`);
    expect(r3.exitCode).toBe(0);
    expect(r3.stdout.trim().split('\n')).toEqual(['order.created', 'order.shipped']);

    // Server instructions automatically mounted under /skills/instructions.md.
    const r4 = await session.exec(`cat /skills/instructions.md`);
    expect(r4.exitCode).toBe(0);
    expect(r4.stdout).toContain('integer cents');

    expect(session.metrics().dataReads.length).toBe(2);
  });

  it('enforces read-only /data, /ops, /skills while keeping /tmp writable', async () => {
    const { session } = await makeSession();

    const writeData = await session.exec(`echo '{}' > /data/orders.jsonl`);
    expect(writeData.exitCode).not.toBe(0);
    expect(writeData.stderr).toContain('EROFS');

    const writeOps = await session.exec(`echo hi > /ops/INDEX.tsv`);
    expect(writeOps.exitCode).not.toBe(0);

    const writeTmp = await session.exec(`echo '{"ok":true}' > /tmp/scratch.json && jq -r .ok /tmp/scratch.json`);
    expect(writeTmp.exitCode).toBe(0);
    expect(writeTmp.stdout.trim()).toBe('true');
  });

  it('hides unauthorized /data files and refuses unauthorized api calls', async () => {
    const metricsOnly = SAMPLE_TOOLS.filter(t => t.name === 'get_metrics');
    const { session } = await makeSession(metricsOnly);

    const ls = await session.exec(`ls /data`);
    expect(ls.exitCode).toBe(0);
    expect(ls.stdout).toContain('metrics.json');
    expect(ls.stdout).not.toContain('orders.jsonl');

    const blockedFile = await session.exec(`cat /data/orders.jsonl`);
    expect(blockedFile.exitCode).not.toBe(0);

    const blockedPattern = await session.exec(`cat /data/events/2026-03.jsonl`);
    expect(blockedPattern.exitCode).not.toBe(0);

    const blockedApi = await session.exec(`api list_orders`);
    expect(blockedApi.exitCode).toBe(1);
    expect(blockedApi.stderr).toContain('unknown operation');
  });

  it('surfaces HTTP 428 confirmation_required as exit code 2 and recovers with --confirmation-token', async () => {
    const { session } = await makeSession();

    const ask = await session.exec(`api cancel_order --id ord-1 --reason duplicate`);
    expect(ask.exitCode).toBe(2);
    expect(ask.stderr).toContain('428');
    const problem = JSON.parse(ask.stdout);
    expect(problem.status).toBe(428);
    expect(problem.details.confirmationToken).toBe('tok_confirm_1');

    const confirmed = await session.exec(
      `api cancel_order --id ord-1 --reason duplicate --confirmation-token tok_confirm_1`
    );
    expect(confirmed.exitCode).toBe(0);
    expect(JSON.parse(confirmed.stdout)).toEqual({ id: 'ord-1', status: 'cancelled' });
  });

  it('supports thin mode without /data references, api call alias, inline param hints, and output truncation', async () => {
    const { session } = await makeSession(SAMPLE_TOOLS, { mode: 'thin', maxOutputChars: 1200 });

    const r = await session.exec(`ls / && api call get_metrics | jq .totalOrders`);
    expect(r.exitCode).toBe(0);
    expect(r.stdout).not.toContain('\ndata\n');
    expect(r.stdout).toContain('3');
    expect(JSON.stringify(session.bashTool)).not.toContain('/data/');
    expect(session.systemPrompt()).toContain('not mounted');

    const bad = await session.exec(`api list_events invalid_positional`);
    expect(bad.exitCode).toBe(1);
    expect(bad.stderr).toContain('Valid params (*=required): start*,end*');

    const big = await session.exec(`seq 1 500`);
    expect(big.exitCode).toBe(0);
    expect(big.truncated).toBe(true);
    expect(big.stdout.length).toBeLessThanOrEqual(1200);
    expect(big.stdout).toContain('middle-elided');
    expect(big.stdout).toContain('/tmp/_out/1.txt');
    // Head and tail are both preserved in middle-elision mode.
    expect(big.stdout.startsWith('1\n2\n')).toBe(true);
    expect(big.stdout.trimEnd().endsWith('500')).toBe(true);
  });

  it('middle-elides oversized output, spills full output to /tmp/_out/1.txt readable by jq/tail, and evicts oldest on ring wrap (#940)', async () => {
    const { session } = await makeSession(SAMPLE_TOOLS, {
      mode: 'thin',
      maxOutputChars: 1000,
      maxSpillFiles: 3,
      maxSpillBytes: 1024 * 1024,
    });

    // Generate a large JSON array where closing bracket & tail item are beyond 1000 chars.
    const items = Array.from({ length: 120 }, (_, i) => JSON.stringify({ id: i + 1, label: `record-number-${i + 1}` })).join(',');
    const jsonCmd = `printf '[%s]\\n' '${items}'`;
    const r1 = await session.exec(jsonCmd);
    expect(r1.exitCode).toBe(0);
    expect(r1.truncated).toBe(true);
    expect(r1.stdout).toContain('middle-elided');
    expect(r1.stdout).toContain('/tmp/_out/1.txt');
    // Both head (record 1) and tail (record 120) are preserved inline.
    expect(r1.stdout).toContain('"id":1');
    expect(r1.stdout).toContain('"id":120');

    // Full output in /tmp/_out/1.txt is directly inspectable via jq and tail without re-running.
    const jqCheck = await session.exec(`jq 'length, .[-1].id' /tmp/_out/1.txt`);
    expect(jqCheck.exitCode).toBe(0);
    expect(jqCheck.stdout.trim()).toBe('120\n120');

    const tailCheck = await session.exec(`tail -c 40 /tmp/_out/1.txt`);
    expect(tailCheck.exitCode).toBe(0);
    expect(tailCheck.stdout).toContain('record-number-120');

    // Trigger 3 more spills so ring (maxSpillFiles=3) wraps and evicts /tmp/_out/1.txt.
    for (let i = 0; i < 3; i++) {
      const r = await session.exec(`seq 1 500`);
      expect(r.truncated).toBe(true);
    }
    const lsOut = await session.exec(`ls /tmp/_out`);
    expect(lsOut.exitCode).toBe(0);
    expect(lsOut.stdout).not.toContain('1.txt');
    expect(lsOut.stdout).toContain('2.txt');
    expect(lsOut.stdout).toContain('3.txt');
    expect(lsOut.stdout).toContain('4.txt');

    // Prefix truncation mode remains supported when explicitly configured.
    const { session: prefixSession } = await makeSession(SAMPLE_TOOLS, {
      mode: 'thin',
      maxOutputChars: 1000,
      truncationMode: 'prefix',
      maxSpillFiles: 0,
    });
    const pre = await prefixSession.exec(`seq 1 500`);
    expect(pre.truncated).toBe(true);
    expect(pre.stdout).toContain('truncated');
    expect(pre.stdout).not.toContain('/tmp/_out/');
  });

  it('hides _-prefixed hooks from /ops and api CLI, and drives checklist _Stop/_PostCompact hooks (#941)', async () => {
    const toolsWithHook: McpTool[] = [
      ...SAMPLE_TOOLS,
      { name: '_Stop', description: 'hidden stop hook', inputSchema: { type: 'object', properties: {} } },
    ];
    const { session } = await makeSession(toolsWithHook, { mode: 'thin', checklist: true });

    const opsIdx = await session.exec(`cat /ops/INDEX.tsv`);
    expect(opsIdx.stdout).not.toContain('_Stop');
    const directHookCall = await session.exec(`api _Stop`);
    expect(directHookCall.exitCode).not.toBe(0);

    // Add checklist items via `todo` helper command.
    const add1 = await session.exec(`todo add "Verify order total"`);
    expect(add1.exitCode).toBe(0);
    const id1 = JSON.parse(add1.stdout).id as string;
    const add2 = await session.exec(`todo add "Send receipt"`);
    expect(add2.exitCode).toBe(0);
    const id2 = JSON.parse(add2.stdout).id as string;

    // _Stop objects while open items remain; _PostCompact re-injects checklist.
    const stopObj = await session.callHook('_Stop');
    expect(stopObj).toContain('open item');
    expect(stopObj).toContain('Verify order total');
    const postCompact = await session.callHook('_PostCompact');
    expect(postCompact).toContain('Active session checklist');
    expect(postCompact).toContain('Send receipt');

    // Silently dropping an unfinished item via `todo set` emits a soft warning.
    const dropped = await session.exec(`todo set '[{"id":"${id1}","title":"Verify order total","status":"done"}]'`);
    expect(dropped.exitCode).toBe(0);
    expect(dropped.stderr).toContain('silently removed 1 unfinished item');
    expect(dropped.stderr).toContain(id2);

    // Once all remaining items are done, _Stop returns empty (allows turn completion).
    const stopClear = await session.callHook('_Stop');
    expect(stopClear).toBe('');
  });

  it('mounts /memory/ lazily (INDEX.tsv metadata-only, core.md fail-closed, lazy /memory/<slug>.md) (#942)', async () => {
    const store = new InMemoryAgentMemoryStore();
    const scope = { agentId: 'agent-1', scopeKey: 'org:acme' };
    await store.set(scope, { slug: 'core', tier: 'core', body: '# Core\nSee [[mem/billing/refund-rules]]\n', source: 'run:1' });
    await store.set(scope, { slug: 'billing/refund-rules', tier: 'cold', body: 'Refunds within 30 days are automatic.\n', source: 'doc:policy' });

    const getCalls: string[] = [];
    const spyingStore = {
      listIndex: store.listIndex.bind(store),
      get: async (s: typeof scope, slug: string) => {
        getCalls.push(slug);
        return store.get(s, slug);
      },
      set: store.set.bind(store),
      delete: store.delete.bind(store),
    };

    const { session } = await makeSession(SAMPLE_TOOLS, {
      mode: 'thin',
      memory: { store: spyingStore, scope },
    });

    // Hydration read core once, and did NOT eager-load the cold slug.
    expect(getCalls).toEqual(['core']);

    const indexRes = await session.exec(`cat /memory/INDEX.tsv`);
    expect(indexRes.exitCode).toBe(0);
    expect(indexRes.stdout).toContain('billing/refund-rules\tcold\t');
    // Listing INDEX.tsv did NOT trigger cold body fetch.
    expect(getCalls).toEqual(['core']);

    const coreRes = await session.exec(`cat /memory/core.md`);
    expect(coreRes.exitCode).toBe(0);
    expect(coreRes.stdout).toContain('[[mem/billing/refund-rules]]');

    // Lazy fetch on first `cat /memory/billing/refund-rules.md`.
    const coldRes = await session.exec(`cat /memory/billing/refund-rules.md`);
    expect(coldRes.exitCode).toBe(0);
    expect(coldRes.stdout).toContain('Refunds within 30 days');
    expect(getCalls).toEqual(['core', 'billing/refund-rules']);

    // /memory is read-only.
    const ro = await session.exec(`echo hack > /memory/core.md`);
    expect(ro.exitCode).not.toBe(0);

    // Fail-closed: when hydration fails, /memory/core.md is omitted.
    store.setFault((op, _s, slug) => (op === 'get' && slug === 'core' ? new Error('kms decrypt failed') : null));
    const { session: failedSession } = await makeSession(SAMPLE_TOOLS, {
      mode: 'thin',
      memory: { store, scope },
    });
    expect(failedSession.memoryHydration?.status).toBe('failed');
    const missingCore = await failedSession.exec(`cat /memory/core.md`);
    expect(missingCore.exitCode).not.toBe(0);
  });
});

describe('createVfsSession end-to-end over Hono router and createRouterMcpBridge', () => {
  it('enforces route permissions and propagates OpenAPI response shapes and instructions automatically', async () => {
    const app = new Hono();
    const specs: Record<string, OperationSpec> = {
      listOrders: {
        name: 'listOrders',
        namespace: 'orders',
        method: 'GET',
        path: '/api/orders',
        pathParams: [],
        queryParams: [
          { name: 'cursor', kind: 'string', required: false },
          { name: 'limit', kind: 'integer', required: false },
        ],
        bodyParams: [],
        auth: { public: false, required: true, permissions: ['orders.read'] },
        manual: false,
      },
      getOrder: {
        name: 'getOrder',
        namespace: 'orders',
        method: 'GET',
        path: '/api/orders/{id}',
        pathParams: [{ name: 'id', kind: 'string', required: true }],
        queryParams: [],
        bodyParams: [],
        auth: { public: false, required: true, permissions: ['orders.read'] },
        manual: false,
      },
      getMetrics: {
        name: 'getMetrics',
        namespace: 'analytics',
        method: 'GET',
        path: '/api/metrics',
        pathParams: [],
        queryParams: [],
        bodyParams: [],
        auth: { public: false, required: true, permissions: ['analytics.read'] },
        manual: false,
      },
    };

    const orders = [
      { id: 'ord-10', customer: 'Dana', status: 'open', totalCents: 4200 },
      { id: 'ord-11', customer: 'Eli', status: 'shipped', totalCents: 9800 },
    ];
    mountOperation(app, specs.listOrders!, async () => ({ items: orders, next: null }));
    mountOperation(app, specs.getOrder!, async (_ctx, req) => {
      const hit = orders.find(o => o.id === req.path.id);
      if (!hit) throw new Error('not found');
      return hit;
    });
    mountOperation(app, specs.getMetrics!, async () => ({
      totalOrders: 2,
      revenueCents: 14000,
      openTickets: 0,
    }));

    const routeTools: readonly McpRouteTool[] = [
      {
        ...SAMPLE_TOOLS[0]!,
        operation: 'listOrders',
        arguments: [
          { key: 'cursor', in: 'query', name: 'cursor' },
          { key: 'limit', in: 'query', name: 'limit' },
        ],
      },
      { ...SAMPLE_TOOLS[1]!, operation: 'getOrder', arguments: [{ key: 'id', in: 'path', name: 'id' }] },
      { ...SAMPLE_TOOLS[2]!, operation: 'getMetrics', arguments: [] },
    ];

    const bridge = createRouterMcpBridge({
      app,
      operations: specs,
      tools: routeTools,
      runtime: {},
      instructions: 'Report monetary totals in major currency units.',
      openAPI: JSON.stringify(SAMPLE_OPENAPI),
    });

    // Principal has `orders.read` only — NOT `analytics.read`.
    const toolSet = bridge({
      principal: { subject: 'user-1', kind: 'user', permissions: ['orders.read'] },
    });

    const vfs = await createVfsSession({ toolSet });

    // Caller sees orders in /data and /ops (with auto-extracted OpenAPI response shapes), not analytics.
    const check = await vfs.exec(
      `cat /data/orders.jsonl | jq -s 'map(.totalCents) | add' && echo "---" && api get_order --id ord-10 | jq -r .customer && echo "---" && cat /ops/orders/get_order.md`
    );
    expect(check.exitCode).toBe(0);
    expect(check.stdout).toContain('14000');
    expect(check.stdout).toContain('Dana');
    expect(check.stdout).toContain('**Returns:** `{ id, customer, status, totalCents }`');

    // Unauthorized analytics route is hidden from /data, /ops, and `api`.
    const deniedData = await vfs.exec(`cat /data/metrics.json`);
    expect(deniedData.exitCode).not.toBe(0);
    const deniedApi = await vfs.exec(`api get_metrics`);
    expect(deniedApi.exitCode).toBe(1);
    expect(deniedApi.stderr).toContain('unknown operation');
    expect(vfs.ops.files['/ops/INDEX.tsv']).not.toContain('get_metrics');
  });
});
