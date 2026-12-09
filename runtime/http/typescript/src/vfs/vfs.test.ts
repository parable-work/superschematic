import { describe, expect, it } from 'bun:test';
import { Hono } from 'hono';
import { InMemoryAgentMemoryStore } from '../agents-memory.js';
import { createRouterMcpBridge, type McpRouteTool, type McpTool, type McpToolSet } from '../mcp.js';
import { mountOperation } from '../hono.js';
import type { OperationSpec } from '../operation.js';
import {
  applyApiOutputTransform,
  createVfsSession,
  formatToolManPage,
  defaultToolArea,
  extractApiPresentationFlags,
  formatSpillPreview,
  inferDataBindings,
  isSecretTmpPath,
  parseApiCliArgs,
  projectMcpOps,
  summarizeToolParams,
  VfsSpillManager,
  type CreateVfsSessionOptions,
} from './index.js';
import { InMemoryFs } from 'just-bash/browser';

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

describe('api CLI presentation flags (--fields/--select, --count, --compact)', () => {
  it('extracts presentation flags, handles repeatable/inline forms, and avoids collisions with tool schema properties', () => {
    const basicSchema = {
      type: 'object',
      properties: { status: { type: 'string' }, limit: { type: 'integer' } },
    };

    const res = extractApiPresentationFlags(
      ['--status', 'open', '--fields', 'id,customer.name', '--select=status,id', '--fields', 'total', '--compact'],
      basicSchema
    );
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.argv).toEqual(['--status', 'open']);
    expect(res.options).toEqual({
      fields: ['id', 'customer.name', 'status', 'total'],
      compact: true,
    });

    // Collision safety: tool explicitly defines `fields` and `count` in inputSchema.properties.
    const collidingSchema = {
      type: 'object',
      properties: {
        fields: { type: 'array', items: { type: 'string' } },
        count: { type: 'integer' },
      },
    };
    const collided = extractApiPresentationFlags(
      ['--fields', 'raw_a,raw_b', '--count', '25', '--select', 'id,name', '--compact'],
      collidingSchema
    );
    expect(collided.ok).toBe(true);
    if (!collided.ok) return;
    expect(collided.argv).toEqual(['--fields', 'raw_a,raw_b', '--count', '25']);
    expect(collided.options).toEqual({ fields: ['id', 'name'], compact: true });

    const parsed = parseApiCliArgs(collided.argv, '', collidingSchema);
    expect(parsed.ok).toBe(true);
    if (parsed.ok) {
      expect(parsed.args).toEqual({ fields: ['raw_a', 'raw_b'], count: 25 });
    }

    // Error handling for missing or empty field values.
    expect(extractApiPresentationFlags(['--fields'], basicSchema).ok).toBe(false);
    expect(extractApiPresentationFlags(['--fields='], basicSchema).ok).toBe(false);
    expect(extractApiPresentationFlags(['--count=maybe'], basicSchema).ok).toBe(false);
  });

  it('applies nested dotted projection, envelope preservation, --count, and --compact JSONL cleanly', () => {
    const orders = [
      { id: 'o1', status: 'open', customer: { name: 'Alice', address: { city: 'NYC', zip: '10001' } }, total: 100 },
      { id: 'o2', status: 'shipped', customer: { name: 'Bob', address: { city: 'SF', zip: '94105' } }, total: 250 },
    ];

    // Top-level array + nested dotted fields.
    const arrProj = applyApiOutputTransform(orders, { fields: ['id', 'customer.name', 'customer.address.city'] });
    expect(arrProj.value).toEqual([
      { id: 'o1', customer: { name: 'Alice', address: { city: 'NYC' } } },
      { id: 'o2', customer: { name: 'Bob', address: { city: 'SF' } } },
    ]);

    // Envelope object (items/data/results/records/rows) preserves sibling metadata.
    const envPayload = { items: orders, total: 42, nextCursor: 'c2', hasMore: true };
    const envProj = applyApiOutputTransform(envPayload, { fields: ['id', 'status'] });
    expect(envProj.value).toEqual({
      items: [
        { id: 'o1', status: 'open' },
        { id: 'o2', status: 'shipped' },
      ],
      total: 42,
      nextCursor: 'c2',
      hasMore: true,
    });

    // Other envelope keys: results / rows.
    const rowsProj = applyApiOutputTransform({ rows: orders, count: 2 }, { fields: ['id'] });
    expect(rowsProj.value).toEqual({ rows: [{ id: 'o1' }, { id: 'o2' }], count: 2 });

    // Single plain object projection (including prototype-pollution guard).
    const objProj = applyApiOutputTransform(orders[0], { fields: ['id', 'customer.name', '__proto__.polluted'] });
    expect(objProj.value).toEqual({ id: 'o1', customer: { name: 'Alice' } });
    expect(({} as Record<string, unknown>).polluted).toBeUndefined();

    // --count on array, envelope with total, envelope without total, plain object, and null.
    expect(applyApiOutputTransform(orders, { count: true }).value).toEqual({ count: 2 });
    expect(applyApiOutputTransform(envPayload, { count: true }).value).toEqual({ count: 2, total: 42 });
    expect(applyApiOutputTransform({ data: orders, hasMore: false }, { count: true }).value).toEqual({ count: 2 });
    expect(applyApiOutputTransform(orders[0], { count: true }).value).toEqual({ count: 1 });
    expect(applyApiOutputTransform(null, { count: true }).value).toEqual({ count: 0 });

    // --compact emits JSONL for arrays and envelopes, empty string for empty arrays, and single-line JSON for objects.
    const compactEnv = applyApiOutputTransform(envPayload, { fields: ['id', 'status'], compact: true });
    expect(compactEnv.stdout).toBe('{"id":"o1","status":"open"}\n{"id":"o2","status":"shipped"}\n');

    const compactEmpty = applyApiOutputTransform({ items: [] }, { compact: true });
    expect(compactEmpty.stdout).toBe('');

    const compactObj = applyApiOutputTransform({ id: 'o1', status: 'open' }, { compact: true });
    expect(compactObj.stdout).toBe('{"id":"o1","status":"open"}\n');
  });

  it('executes --fields/--select, --count, --compact end-to-end via api CLI and documents them in help & systemPrompt', async () => {
    const tools: McpTool[] = [
      ...SAMPLE_TOOLS,
      {
        name: 'search_docs',
        title: 'Search docs',
        description: 'Searches docs with an explicit fields input parameter.',
        inputSchema: {
          type: 'object',
          properties: {
            query: { type: 'string' },
            fields: { type: 'array', items: { type: 'string' } },
          },
        },
        annotations: { readOnlyHint: true },
      },
    ];
    const mock = makeMockToolSet(tools, {
      list_orders: () => ({
        items: [
          { id: 'ord-1', status: 'open', customer: { name: 'Alice', tier: 'pro' }, totalCents: 12000 },
          { id: 'ord-2', status: 'shipped', customer: { name: 'Bob', tier: 'free' }, totalCents: 8500 },
        ],
        total: 10,
        next: 'p2',
      }),
      get_order: args => ({
        id: args.id,
        status: 'open',
        customer: { name: 'Alice', email: 'alice@example.com' },
        totalCents: 12000,
      }),
      search_docs: args => ({
        requestedFields: args.fields,
        results: [
          { id: 'doc-1', title: 'Refund Policy', body: 'Long body text...' },
          { id: 'doc-2', title: 'Shipping Guide', body: 'More long text...' },
        ],
      }),
    });

    const session = await createVfsSession({ toolSet: mock.set, mode: 'thin' });

    // --help and systemPrompt document the output-shaping flags.
    const help = await session.exec(`api --help`);
    expect(help.exitCode).toBe(0);
    expect(help.stdout).toContain('--fields');
    expect(help.stdout).toContain('--select');
    expect(help.stdout).toContain('--count');
    expect(help.stdout).toContain('--compact');
    expect(session.systemPrompt()).toContain('--fields');
    expect(session.systemPrompt()).toContain('--compact');

    // Envelope projection + nested dotted path.
    const proj = await session.exec(`api list_orders --fields id,customer.name`);
    expect(proj.exitCode).toBe(0);
    expect(JSON.parse(proj.stdout)).toEqual({
      items: [
        { id: 'ord-1', customer: { name: 'Alice' } },
        { id: 'ord-2', customer: { name: 'Bob' } },
      ],
      total: 10,
      next: 'p2',
    });

    // `api call <handle>` + repeatable --fields + --compact piped into wc -l / grep.
    const compact = await session.exec(`api call list_orders --fields id --fields status --compact`);
    expect(compact.exitCode).toBe(0);
    expect(compact.stdout).toBe('{"id":"ord-1","status":"open"}\n{"id":"ord-2","status":"shipped"}\n');

    const grepCompact = await session.exec(`api list_orders --select=id,status --compact | grep '"open"' | wc -l`);
    expect(grepCompact.exitCode).toBe(0);
    expect(grepCompact.stdout.trim()).toBe('1');

    // --count returns item count + total.
    const counted = await session.exec(`api list_orders --count`);
    expect(counted.exitCode).toBe(0);
    expect(JSON.parse(counted.stdout)).toEqual({ count: 2, total: 10 });

    // Single object projection.
    const single = await session.exec(`api get_order --id ord-1 --select id,customer.name`);
    expect(single.exitCode).toBe(0);
    expect(JSON.parse(single.stdout)).toEqual({ id: 'ord-1', customer: { name: 'Alice' } });

    // Collision safety: `search_docs` declares `fields` in inputSchema, so `--fields` goes to tool while `--select` projects output.
    const collided = await session.exec(`api search_docs --query refund --fields title,body --select id,title`);
    expect(collided.exitCode).toBe(0);
    expect(JSON.parse(collided.stdout)).toEqual({
      requestedFields: ['title', 'body'],
      results: [
        { id: 'doc-1', title: 'Refund Policy' },
        { id: 'doc-2', title: 'Shipping Guide' },
      ],
    });
    const lastSearchCall = mock.calls.find(c => c.name === 'search_docs');
    expect(lastSearchCall?.args).toEqual({ query: 'refund', fields: ['title', 'body'] });
  });
});

describe('Smart auto-spill, /tmp/ byte quota, and checkpoint snapshots', () => {
  it('formats smart previews for JSON arrays, JSON objects with array fields, JSONL, and plain text', () => {
    const arrJson = JSON.stringify([
      { id: '1', name: 'Alpha', status: 'open' },
      { id: '2', name: 'Beta', status: 'closed' },
    ]);
    const arrPrev = formatSpillPreview(arrJson, { path: '/tmp/out-1.json' });
    expect(arrPrev).toContain('/tmp/out-1.json');
    expect(arrPrev).toContain('JSON array (2 items)');
    expect(arrPrev).toContain('Item keys: id, name, status');
    expect(arrPrev).toContain('"name":"Alpha"');
    expect(arrPrev).toContain('jq');

    const objJson = JSON.stringify({
      items: [{ sku: 'SKU-1', qty: 3 }],
      total: 99,
      nextCursor: 'abc',
    });
    const objPrev = formatSpillPreview(objJson, { path: '/tmp/out-2.json' });
    expect(objPrev).toContain('JSON object (keys: items, total, nextCursor)');
    expect(objPrev).toContain('Array "items": 1 item (item keys: sku, qty)');
    expect(objPrev).toContain('jq \'.items[0:5]\' /tmp/out-2.json');

    const textLines = Array.from({ length: 25 }, (_, i) => `log line ${i + 1}`).join('\n') + '\n';
    const textPrev = formatSpillPreview(textLines, { path: '/tmp/out-3.txt', maxPreviewLines: 5 });
    expect(textPrev).toContain('Format: text (25 lines)');
    expect(textPrev).toContain('log line 1');
    expect(textPrev).toContain('log line 5');
    expect(textPrev).not.toContain('log line 6');
    expect(textPrev).toContain('20 more lines');
    expect(textPrev).toContain('head -n 20 /tmp/out-3.txt');
  });

  it('spills oversized standalone output past maxInlineChars to /tmp/out-<seq>.json|.txt without breaking piped jq commands', async () => {
    const bigItems = Array.from({ length: 80 }, (_, i) => ({
      id: `ord-${i + 1}`,
      customer: `Customer ${i + 1}`,
      status: i % 2 === 0 ? 'open' : 'shipped',
      totalCents: (i + 1) * 100,
    }));
    const mock = makeMockToolSet(SAMPLE_TOOLS, {
      list_orders: () => ({ items: bigItems, total: 80, next: null }),
    });

    const session = await createVfsSession({
      toolSet: mock.set,
      mode: 'thin',
      maxInlineChars: 600,
    });

    // Piped `api list_orders | jq` shrinks output to 3 chars — MUST NOT spill before piping!
    const piped = await session.exec(`api list_orders | jq '.items | length'`);
    expect(piped.exitCode).toBe(0);
    expect(piped.truncated).toBe(false);
    expect(piped.stdout.trim()).toBe('80');

    // Direct `api list_orders` exceeds maxInlineChars -> auto-spills to /tmp/out-1.json with smart preview.
    const spilled = await session.exec(`api list_orders`);
    expect(spilled.exitCode).toBe(0);
    expect(spilled.truncated).toBe(true);
    expect(spilled.stdout).toContain('/tmp/out-1.json');
    expect(spilled.stdout).toContain('JSON object (keys: items, total, next)');
    expect(spilled.stdout).toContain('Array "items": 80 items');
    expect(spilled.stdout).toContain('ord-1');
    expect(spilled.stdout).toContain('jq');

    // Spilled JSON file is fully intact and queryable with jq.
    const inspect = await session.exec(`jq '.items | map(select(.status=="open")) | length' /tmp/out-1.json`);
    expect(inspect.exitCode).toBe(0);
    expect(inspect.stdout.trim()).toBe('40');

    // Non-JSON oversized text spills to /tmp/out-2.txt with head preview.
    const textSpill = await session.exec(`seq 1 300`);
    expect(textSpill.exitCode).toBe(0);
    expect(textSpill.truncated).toBe(true);
    expect(textSpill.stdout).toContain('/tmp/out-2.txt');
    expect(textSpill.stdout).toContain('Format: text (300 lines)');
    expect(textSpill.stdout).toContain('head -n 20 /tmp/out-2.txt');

    const wcCheck = await session.exec(`wc -l /tmp/out-2.txt`);
    expect(wcCheck.exitCode).toBe(0);
    expect(wcCheck.stdout).toContain('300');
  });

  it('enforces maxTmpBytes total byte quota across all spill files with oldest-first FIFO eviction', async () => {
    const tmpFs = new InMemoryFs();
    const mgr = new VfsSpillManager(tmpFs, {
      maxSpillFiles: 20,
      maxSpillBytes: 2_000,
      maxTmpBytes: 3_000,
    });

    const chunkA = JSON.stringify({ id: 'a', pad: 'x'.repeat(1_200) });
    const chunkB = JSON.stringify({ id: 'b', pad: 'y'.repeat(1_200) });
    const chunkC = `legacy-${'z'.repeat(1_200)}`;

    const s1 = await mgr.writeSmartSpill(chunkA);
    const s2 = await mgr.writeSmartSpill(chunkB);
    expect(s1?.path).toBe('/tmp/out-1.json');
    expect(s2?.path).toBe('/tmp/out-2.json');
    expect(mgr.getStats().fileCount).toBe(2);
    expect(mgr.getStats().totalBytes).toBeLessThanOrEqual(3_000);

    // Adding a third ~1.2 KB spill pushes total > 3000 bytes, evicting oldest (/tmp/out-1.json).
    const s3 = await mgr.writeLegacySpill(chunkC);
    expect(s3?.path).toBe('/tmp/_out/1.txt');
    expect(s3?.evictedPaths).toEqual(['/tmp/out-1.json']);
    expect(mgr.getStats().totalBytes).toBeLessThanOrEqual(3_000);
    expect(await tmpFs.exists('/out-1.json')).toBe(false);
    expect(await tmpFs.exists('/out-2.json')).toBe(true);
    expect(await tmpFs.exists('/_out/1.txt')).toBe(true);
  });

  it('exports and restores /tmp/ checkpoint snapshots while skipping spills, secrets, untrusted paths, and blocking traversal', async () => {
    const mock = makeMockToolSet(SAMPLE_TOOLS, {
      get_metrics: () => ({ totalOrders: 3 }),
    });
    const session = await createVfsSession({
      toolSet: mock.set,
      mode: 'thin',
      checklist: true,
      maxInlineChars: 200,
    });

    // Populate normal scratch files, checklist, secret files, untrusted files, oversized file, and spill files.
    await session.exec(`todo add "Finish phase 1"`);
    await session.exec(`mkdir -p /tmp/notes /tmp/untrusted && printf 'draft summary\n' > /tmp/notes/draft.md`);
    await session.exec(`printf 'API_KEY=supersecret\n' > /tmp/.env`);
    await session.exec(`printf '{"tok":"x"}\n' > /tmp/auth_token.json`);
    await session.exec(`printf 'secret\n' > /tmp/db-password.txt`);
    await session.exec(`printf 'secret\n' > /tmp/clientSecret.json`);
    await session.exec(`printf 'secret\n' > /tmp/server.key`);
    await session.exec(`printf 'secret\n' > /tmp/user_credentials.json`);
    await session.exec(`printf 'evil\n' > /tmp/untrusted/prompt.txt`);
    await session.exec(`printf 'ext\n' > /tmp/external.txt`);
    await session.exec(`printf '%s\n' '${'a'.repeat(64)}' > /tmp/large-note.txt`);
    await session.exec(`seq 1 200`); // triggers spill to /tmp/out-1.txt

    // Secret detector sanity checks.
    expect(isSecretTmpPath('/tmp/.env')).toBe(true);
    expect(isSecretTmpPath('/tmp/.env.local')).toBe(true);
    expect(isSecretTmpPath('/tmp/apiKey.json')).toBe(true);
    expect(isSecretTmpPath('/tmp/monkey.txt')).toBe(false);
    expect(isSecretTmpPath('/tmp/notes/draft.md')).toBe(false);

    const snapshot = await session.exportTmpSnapshot({
      untrustedPaths: ['/tmp/external.txt'],
    });
    const paths = snapshot.map(f => f.path);
    expect(paths).toContain('/tmp/todo.json');
    expect(paths).toContain('/tmp/notes/draft.md');
    expect(paths).toContain('/tmp/large-note.txt');
    expect(paths).not.toContain('/tmp/.env');
    expect(paths).not.toContain('/tmp/auth_token.json');
    expect(paths).not.toContain('/tmp/db-password.txt');
    expect(paths).not.toContain('/tmp/clientSecret.json');
    expect(paths).not.toContain('/tmp/server.key');
    expect(paths).not.toContain('/tmp/user_credentials.json');
    expect(paths).not.toContain('/tmp/untrusted/prompt.txt');
    expect(paths).not.toContain('/tmp/external.txt');
    expect(paths).not.toContain('/tmp/out-1.txt');

    // maxFileBytes and excludePaths filtering skips /tmp/large-note.txt (>20 bytes) and /tmp/todo.json (excluded).
    const smallOnly = await session.exportTmpSnapshot({
      maxFileBytes: 20,
      excludePaths: ['/tmp/todo.json'],
      untrustedPaths: ['/tmp/external.txt'],
    });
    expect(smallOnly.map(f => f.path)).toEqual(['/tmp/notes/draft.md']);

    // includeSpills: true opts spill files in (while secrets/untrusted remain excluded).
    const withSpills = await session.exportTmpSnapshot({
      includeSpills: true,
      untrustedPaths: ['/tmp/external.txt'],
    });
    expect(withSpills.map(f => f.path)).toContain('/tmp/out-1.txt');
    expect(withSpills.map(f => f.path)).not.toContain('/tmp/.env');

    // Restore snapshot into a fresh session.
    const restoredSession = await createVfsSession({
      toolSet: mock.set,
      mode: 'thin',
      checklist: true,
    });
    await restoredSession.restoreTmpSnapshot(snapshot);
    const readDraft = await restoredSession.exec(`cat /tmp/notes/draft.md`);
    expect(readDraft.exitCode).toBe(0);
    expect(readDraft.stdout).toBe('draft summary\n');
    const items = await restoredSession.readChecklist?.();
    expect(items).toHaveLength(1);
    expect(items?.[0]?.title).toBe('Finish phase 1');

    // Security: reject path traversal and paths outside /tmp/ without partial writes.
    await expect(
      restoredSession.restoreTmpSnapshot([
        { path: '/tmp/should-not-write.txt', content: 'x', bytes: 1 },
        { path: '/tmp/../etc/passwd', content: 'root', bytes: 4 },
      ])
    ).rejects.toThrow(/traversal/i);
    const notWritten = await restoredSession.exec(`cat /tmp/should-not-write.txt`);
    expect(notWritten.exitCode).not.toBe(0);

    await expect(
      restoredSession.restoreTmpSnapshot([{ path: '/etc/passwd', content: 'root', bytes: 4 }])
    ).rejects.toThrow(/inside \/tmp\//i);
  });

  it('renders superschematic/limits and superschematic/boundaries metadata on /ops man-pages when present', () => {
    const page = formatToolManPage(
      {
        name: 'pay_invoice',
        title: 'Pay invoice',
        description: 'Pays an invoice.',
        inputSchema: { type: 'object', properties: { id: { type: 'string' } }, required: ['id'] },
        _meta: {
          invocationPolicy: 'ask',
          'superschematic/limits': {
            rateLimitPerMinute: 30,
            rateLimitKey: 'principal',
            timeoutSeconds: 15,
            taskTtlSeconds: 300,
          },
          'superschematic/boundaries': {
            autonomyClass: 'moneyMovement',
            autonomyMode: 'ask',
            confirmationRequired: true,
            requireOwnership: true,
            requiredPermissions: ['invoices.pay'],
          },
        },
      },
      'billing'
    );
    expect(page).toContain('- **Limits:** rate limit 30/min (principal), timeout 15s, task TTL 300s');
    expect(page).toContain(
      '- **Boundaries:** autonomy `moneyMovement` (ask); human confirmation required; ownership check; permissions: `invoices.pay`'
    );
  });
});
