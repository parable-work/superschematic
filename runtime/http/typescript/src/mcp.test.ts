import { describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import { mountManualOperation, mountOperation, type RouterRuntimeOptions } from './hono';
import { readFilter, type Authenticator, type FilterSpec, type OperationSpec, type RequestContext } from './index';
import {
  MCP_MAX_BODY_BYTES,
  MCP_TASKS_EXTENSION,
  McpUnknownToolError,
  MemoryMcpTaskStore,
  mountMcp,
  serveMcp,
  withServedTools,
  type McpRouteTool,
  type McpServedTool,
  type McpToolSet,
} from './mcp';

/*
The MCP endpoint of a generated router (D81): the transport's refusals,
which the engine's corpus (mcp-parity.test.ts) does not record, and the
router's endpoint, which authenticates as the router's routes do, lists
the tools whose routes its caller may call, and runs a call through the
route of its operation in process, so the route's checks apply.
*/

const auth = (permissions: string[] = []) => ({ public: false, required: true, permissions });

const specs = {
  getItem: {
    name: 'getItem',
    namespace: 'item',
    method: 'GET',
    path: '/api/items/{id}',
    pathParams: [{ name: 'id', kind: 'string', required: true }],
    queryParams: [{ name: 'tag', kind: 'string', required: false, isArray: true }],
    bodyParams: [],
    auth: auth(),
    manual: false,
  },
  renameItem: {
    name: 'renameItem',
    namespace: 'item',
    method: 'POST',
    path: '/api/items/{id}/rename',
    pathParams: [{ name: 'id', kind: 'string', required: true }],
    queryParams: [],
    bodyParams: [{ name: 'new_name', kind: 'string', required: true, minLength: 1 }],
    auth: auth(),
    rateLimitPerMinute: 2,
    manual: false,
  },
  report: {
    name: 'report',
    namespace: 'item',
    method: 'GET',
    path: '/api/report',
    pathParams: [],
    queryParams: [],
    bodyParams: [],
    auth: auth(['staff']),
    manual: false,
  },
  exportItems: {
    name: 'exportItems',
    namespace: 'item',
    method: 'GET',
    path: '/api/export',
    pathParams: [],
    queryParams: [],
    bodyParams: [],
    auth: auth(),
    manual: true,
  },
  ping: {
    name: 'ping',
    namespace: 'item',
    method: 'GET',
    path: '/api/ping',
    pathParams: [],
    queryParams: [],
    bodyParams: [],
    auth: { public: true, required: false, permissions: [] },
    manual: false,
  },
} as const satisfies Record<string, OperationSpec>;

const tool = (name: string, operation: keyof typeof specs, args: McpRouteTool['arguments'] = [], readOnly = true): McpRouteTool => ({
  name,
  title: name,
  description: `The ${name} tool.`,
  inputSchema: { type: 'object', additionalProperties: false, properties: Object.fromEntries(args.map(arg => [arg.key, {}])) },
  annotations: { readOnlyHint: readOnly },
  _meta: { invocationPolicy: readOnly ? 'auto' : 'ask' },
  operation,
  arguments: args,
});

const tools: McpRouteTool[] = [
  tool('get_item', 'getItem', [
    { key: 'id', in: 'path', name: 'id' },
    { key: 'tag', in: 'query', name: 'tag' },
  ]),
  tool(
    'rename_item',
    'renameItem',
    [
      { key: 'id', in: 'path', name: 'id' },
      { key: 'newName', in: 'body', name: 'new_name' },
    ],
    false
  ),
  tool('report', 'report'),
  tool('export_items', 'exportItems'),
  tool('ping', 'ping'),
];

const authenticate: Authenticator = async ctx => {
  if (ctx.bearerToken === 'ada') return { subject: 'ada', permissions: [] };
  if (ctx.bearerToken === 'root') return { subject: 'root', permissions: ['staff'] };
  return null;
};

function router(options: RouterRuntimeOptions = { authenticate }): Hono {
  const app = new Hono();
  mountOperation(
    app,
    specs.getItem,
    async (ctx, request) => ({ id: request.path.id, tags: request.query.tag ?? [], requestId: ctx.requestId, by: ctx.principal?.subject }),
    options
  );
  mountOperation(app, specs.renameItem, async (_ctx, request) => ({ id: request.path.id, name: request.body.new_name }), options);
  mountOperation(app, specs.report, async () => ({ rows: 3 }), options);
  mountManualOperation(app, specs.exportItems, async () => new Response('id,name\n1,desk\n', { headers: { 'content-type': 'text/csv' } }), options);
  mountOperation(app, specs.ping, async () => 'pong', options);
  mountMcp(app, specs, tools, options, { api: 'items-api', version: '1.0.0', requiresAuth: true });
  return app;
}

const JSONRPC = { accept: 'application/json, text/event-stream', 'content-type': 'application/json' };

let ids = 0;
function rpc(method: string, params?: unknown): Record<string, unknown> {
  return { jsonrpc: '2.0', id: ++ids, method, ...(params !== undefined ? { params } : {}) };
}

async function post(app: Hono, body: unknown, headers: Record<string, string> = {}): Promise<Response> {
  return app.request('/api/mcp', { method: 'POST', headers: { ...JSONRPC, ...headers }, body: typeof body === 'string' ? body : JSON.stringify(body) });
}

/** The JSON-RPC messages of an event-stream answer. */
async function messages(response: Response): Promise<Array<Record<string, any>>> {
  expect(response.headers.get('content-type')).toBe('text/event-stream');
  const text = await response.text();
  return text
    .split('\n\n')
    .filter(frame => frame.trim() !== '')
    .map(frame => {
      expect(frame.startsWith('event: message\ndata: ')).toBe(true);
      return JSON.parse(frame.slice('event: message\ndata: '.length));
    });
}

async function call(app: Hono, token: string, name: string, args?: unknown, headers: Record<string, string> = {}): Promise<Record<string, any>> {
  const [reply] = await messages(await post(app, rpc('tools/call', { name, ...(args !== undefined ? { arguments: args } : {}) }), { authorization: `Bearer ${token}`, ...headers }));
  return reply;
}

describe('the router endpoint', () => {
  test('authenticates as the routes do, and GET and DELETE answer 405 behind the gate', async () => {
    const app = router();
    const refused = await post(app, rpc('initialize', { protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 't', version: '1' } }));
    expect(refused.status).toBe(401);
    expect(refused.headers.get('content-type')).toBe('application/problem+json');
    expect((await refused.json()).code).toBe('unauthorized');
    expect((await app.request('/api/mcp', { headers: { authorization: 'Bearer nobody' } })).status).toBe(401);
    for (const method of ['GET', 'DELETE']) {
      const answer = await app.request('/api/mcp', { method, headers: { authorization: 'Bearer ada' } });
      expect(answer.status).toBe(405);
      expect(await answer.json()).toEqual({ jsonrpc: '2.0', error: { code: -32000, message: 'Method not allowed.' }, id: null });
    }
  });

  test('initialize names the API and its version, unless the options name a server', async () => {
    const init = rpc('initialize', { protocolVersion: '2099-01-01', capabilities: {}, clientInfo: { name: 't', version: '1' } });
    const [reply] = await messages(await post(router(), init, { authorization: 'Bearer ada' }));
    expect(reply.result).toEqual({ protocolVersion: '2025-11-25', capabilities: { tools: { listChanged: false } }, serverInfo: { name: 'items-api', version: '1.0.0' } });

    const app = new Hono();
    mountMcp(app, specs, [], { authenticate }, { api: 'items-api', version: '1.0.0', requiresAuth: true }, { serverInfo: { name: 'items', version: '2.0.0' }, instructions: 'Items.' });
    const [named] = await messages(await post(app, init, { authorization: 'Bearer ada' }));
    expect(named.result.serverInfo).toEqual({ name: 'items', version: '2.0.0' });
    expect(named.result.instructions).toBe('Items.');
  });

  test('tools/list holds the tools whose routes the caller may call', async () => {
    const app = router();
    const list = async (token: string) => (await messages(await post(app, rpc('tools/list'), { authorization: `Bearer ${token}` })))[0].result.tools;
    const ada = await list('ada');
    expect(ada.map((t: { name: string }) => t.name)).toEqual(['get_item', 'rename_item', 'export_items', 'ping']);
    expect(ada[1]).toEqual({
      name: 'rename_item',
      title: 'rename_item',
      description: 'The rename_item tool.',
      inputSchema: { type: 'object', additionalProperties: false, properties: { id: {}, newName: {} } },
      annotations: { readOnlyHint: false },
      _meta: { invocationPolicy: 'ask' },
    });
    expect((await list('root')).map((t: { name: string }) => t.name)).toContain('report');
  });

  test('tools/call runs the route with the arguments where it reads them, as the caller, under the request id', async () => {
    const reply = await call(router(), 'ada', 'get_item', { id: 'a b/c', tag: ['x', 'y'] }, { 'x-request-id': 'req-7' });
    const data = { id: 'a b/c', tags: ['x', 'y'], requestId: 'req-7', by: 'ada' };
    expect(reply.result).toEqual({ content: [{ type: 'text', text: JSON.stringify(data) }], structuredContent: data });

    const renamed = await call(router(), 'ada', 'rename_item', { id: 'i1', newName: 'Desk' });
    expect(renamed.result.structuredContent).toEqual({ id: 'i1', name: 'Desk' });
  });

  test("a refusal of the route is a tool error carrying the route's problem", async () => {
    const app = router();
    const invalid = await call(app, 'ada', 'rename_item', { id: 'i1', newName: '' }, { 'x-request-id': 'req-8' });
    expect(invalid.result.isError).toBe(true);
    expect(invalid.result.structuredContent).toMatchObject({ status: 400, code: 'bad_request', requestId: 'req-8' });
    expect(JSON.parse(invalid.result.content[0].text)).toEqual(invalid.result.structuredContent);
    // The route's @rateLimit (two a minute) counts the call: the third is refused.
    await call(app, 'ada', 'rename_item', { id: 'i1', newName: 'Desk' });
    const limited = await call(app, 'ada', 'rename_item', { id: 'i1', newName: 'Desk' });
    expect(limited.result.structuredContent).toMatchObject({ status: 429, code: 'too_many_requests' });
  });

  test('arguments the tool does not take, and a missing path argument, are tool errors', async () => {
    const app = router();
    const extra = await call(app, 'ada', 'get_item', { id: 'i1', extra: 1 });
    expect(extra.result.structuredContent).toMatchObject({ status: 400, detail: 'get_item takes id, tag, not "extra"' });
    const none = await call(app, 'ada', 'ping', { x: 1 });
    expect(none.result.structuredContent.detail).toBe('ping takes no arguments, not "x"');
    const missing = await call(app, 'ada', 'get_item', {});
    expect(missing.result.structuredContent.detail).toBe('get_item: id is required');
  });

  test('a tool served beside the routes is listed and called as the caller, and a name a route takes is refused', async () => {
    const app = new Hono();
    const served = {
      tool: { name: 'whoami', description: 'Who calls.', inputSchema: { type: 'object' } },
      call: async (principal: { subject: string } | null, args: Readonly<Record<string, unknown>>) =>
        args.fail ? { problem: { status: 400, title: 'Bad Request', detail: 'failed' } } : { result: { subject: principal?.subject } },
    };
    mountMcp(app, specs, tools, { authenticate }, { api: 'items-api', version: '1.0.0', requiresAuth: true }, { tools: [served] });
    const names = (await messages(await post(app, rpc('tools/list'), { authorization: 'Bearer ada' })))[0].result.tools.map((t: { name: string }) => t.name);
    expect(names).toEqual(['get_item', 'rename_item', 'export_items', 'ping', 'whoami']);
    expect((await call(app, 'ada', 'whoami', {})).result.structuredContent).toEqual({ subject: 'ada' });
    const refused = await call(app, 'ada', 'whoami', { fail: true });
    expect(refused.result.isError).toBe(true);
    expect(refused.result.structuredContent).toMatchObject({ status: 400, detail: 'failed' });
    const clash = () =>
      mountMcp(new Hono(), specs, tools, { authenticate }, { api: 'items-api', version: '1.0.0', requiresAuth: true }, { tools: [{ ...served, tool: { ...served.tool, name: 'ping' } }] });
    expect(clash).toThrow('two tools are named ping');
  });

  // A task tool beside a served tool (#1268): the set the endpoint wraps
  // served tools in answers the route tool's task config, as the router's does.
  describe('a task tool beside a served tool', () => {
    const whoami: McpServedTool = {
      tool: { name: 'whoami', description: 'Who calls.', inputSchema: { type: 'object' } },
      call: async principal => ({ result: { subject: principal?.subject } }),
    };

    /** A 2026-07-28 tools/call of name, its client advertising the tasks extension or not. */
    async function modernCall(app: Hono, name: string, args: Record<string, unknown>, tasksExtension: boolean): Promise<Record<string, any>> {
      const response = await app.request('/api/mcp', {
        method: 'POST',
        headers: { ...JSONRPC, authorization: 'Bearer ada', 'mcp-protocol-version': '2026-07-28', 'mcp-method': 'tools/call', 'mcp-name': name },
        body: JSON.stringify({
          jsonrpc: '2.0',
          id: ++ids,
          method: 'tools/call',
          params: {
            name,
            arguments: args,
            _meta: {
              'io.modelcontextprotocol/protocolVersion': '2026-07-28',
              'io.modelcontextprotocol/clientInfo': { name: 't', version: '1' },
              'io.modelcontextprotocol/clientCapabilities': tasksExtension ? { extensions: { [MCP_TASKS_EXTENSION]: {} } } : {},
            },
          },
        }),
      });
      return (await response.json()) as Record<string, any>;
    }

    /** A router whose get_item is a task tool of mode, with whoami served beside the routes' tools. */
    function taskRouter(mode: 'optional' | 'required'): { app: Hono; ran: string[] } {
      const app = new Hono();
      const ran: string[] = [];
      mountOperation(
        app,
        specs.getItem,
        async (_ctx, request) => {
          ran.push(request.path.id);
          return { id: request.path.id };
        },
        { authenticate }
      );
      const taskTool: McpRouteTool = { ...tool('get_item', 'getItem', [{ key: 'id', in: 'path', name: 'id' }]), task: { mode, ttlSeconds: 3600 } };
      mountMcp(app, specs, [taskTool], { authenticate }, { api: 'items-api', version: '1.0.0', requiresAuth: true }, {
        tools: [whoami],
        tasks: new MemoryMcpTaskStore(),
      });
      return { app, ran };
    }

    for (const mode of ['optional', 'required'] as const) {
      test(`a client that advertises the tasks extension is answered a task for a ${mode} task tool, and the route has not run`, async () => {
        const { app, ran } = taskRouter(mode);
        const reply = await modernCall(app, 'get_item', { id: 'i1' }, true);
        expect(reply.error).toBeUndefined();
        expect(reply.result).toMatchObject({ resultType: 'task', status: 'working', ttlMs: 3_600_000 });
        expect(typeof reply.result.taskId).toBe('string');
        expect(ran).toEqual([]);
      });
    }

    test('a required task tool is refused for a client that does not advertise the extension, and an optional one runs', async () => {
      const required = taskRouter('required');
      const refused = await modernCall(required.app, 'get_item', { id: 'i1' }, false);
      expect(refused.result.isError).toBe(true);
      expect(refused.result.structuredContent).toMatchObject({ status: 400, code: 'task_extension_required' });
      expect(required.ran).toEqual([]);

      const optional = taskRouter('optional');
      const ran = await modernCall(optional.app, 'get_item', { id: 'i1' }, false);
      expect(ran.result.structuredContent).toEqual({ id: 'i1' });
      expect(optional.ran).toEqual(['i1']);
    });

    test('the served tool makes no task, whatever the client advertises', async () => {
      const { app } = taskRouter('required');
      const reply = await modernCall(app, 'whoami', {}, true);
      expect(reply.result.structuredContent).toEqual({ subject: 'ada' });
    });

    test('every optional member of McpToolSet passes through the wrapper', async () => {
      const reached: string[] = [];
      const hook = { name: '_Stop', inputSchema: { type: 'object' } };
      const item = { name: 'get_item', inputSchema: { type: 'object' } };
      // A member added to McpToolSet and not passed through fails the
      // runtime's typecheck in withServedTools itself, whose members are
      // typed as every key of the interface. This holds what each one passes
      // today: a set with every optional member, none of which is dropped.
      const inner: Required<McpToolSet> = {
        instructions: 'Items.',
        openAPI: { openapi: '3.1.0' },
        list: () => (reached.push('list'), [item]),
        call: async name => (reached.push(`call ${name}`), { result: { called: name } }),
        hooks: () => (reached.push('hooks'), [hook]),
        callHook: async name => (reached.push(`callHook ${name}`), { result: { hook: name } }),
        confirms: name => (reached.push(`confirms ${name}`), item),
        check: name => (reached.push(`check ${name}`), undefined),
        taskConfig: name => (reached.push(`taskConfig ${name}`), { mode: 'required' as const }),
      };
      const ctx = { principal: { subject: 'ada', permissions: [] }, requestId: 'req-1' } as unknown as RequestContext;
      const wrapped = withServedTools(inner, new Map([[whoami.tool.name, whoami]]), ctx);
      for (const member of Object.keys(inner) as (keyof McpToolSet)[]) {
        expect(wrapped[member], `withServedTools drops ${member}`).toBeDefined();
      }
      expect(wrapped.instructions).toBe('Items.');
      expect(wrapped.openAPI).toEqual({ openapi: '3.1.0' });

      // A route's tool reaches the inner set through every member.
      expect((await wrapped.list()).map(t => t.name)).toEqual(['get_item', 'whoami']);
      expect(await wrapped.hooks?.()).toEqual([hook]);
      expect(await wrapped.confirms?.('get_item')).toEqual(item);
      expect(await wrapped.taskConfig?.('get_item')).toEqual({ mode: 'required' });
      expect(await wrapped.check?.('get_item', {})).toBeUndefined();
      expect(await wrapped.call('get_item', {})).toEqual({ result: { called: 'get_item' } });
      expect(await wrapped.callHook?.('_Stop', {})).toEqual({ result: { hook: '_Stop' } });
      expect(reached).toEqual(['list', 'hooks', 'confirms get_item', 'taskConfig get_item', 'check get_item', 'call get_item', 'callHook _Stop']);

      // A served tool and a hidden lifecycle hook have no task config and
      // do not confirm, and neither asks the inner set.
      reached.length = 0;
      for (const name of ['whoami', '_Stop']) {
        expect(await wrapped.taskConfig?.(name)).toBeUndefined();
        expect(await wrapped.confirms?.(name)).toBeUndefined();
      }
      expect(reached).toEqual([]);

      // A set with no served tool is the set itself.
      expect(withServedTools(inner, new Map(), ctx)).toBe(inner);
    });
  });

  test("a tool the caller is not offered, or the API has not got, is the JSON-RPC invalid-params error", async () => {
    const app = router();
    for (const name of ['report', 'nowhere']) {
      const reply = await call(app, 'ada', name);
      expect(reply.error).toEqual({ code: -32602, message: `items-api has no tool "${name}"` });
    }
    expect((await call(app, 'root', 'report')).result.structuredContent).toEqual({ rows: 3 });
  });

  test('a result that is no object is text alone, and a body that is no JSON its text', async () => {
    const app = router();
    expect((await call(app, 'ada', 'ping')).result).toEqual({ content: [{ type: 'text', text: '"pong"' }] });
    expect((await call(app, 'ada', 'export_items')).result).toEqual({ content: [{ type: 'text', text: 'id,name\n1,desk\n' }] });
  });

  test('refuses a tool that names an operation the router has not got', () => {
    expect(() => mountMcp(new Hono(), specs, [tool('lost', 'nowhere' as never)], {}, { api: 'items-api', version: '1.0.0', requiresAuth: false })).toThrow(
      'mountMcp: tool lost names operation nowhere, which the router does not have'
    );
  });

  test("a call carries the endpoint request's headers, so an authenticator of its own header authenticates it too", async () => {
    const byKey: Authenticator = async ctx => (ctx.headers.get('x-api-key') === 'k1' ? { subject: 'service-key', permissions: [] } : null);
    const app = router({ authenticate: byKey });
    const [reply] = await messages(await post(app, rpc('tools/call', { name: 'get_item', arguments: { id: 'i1' } }), { 'x-api-key': 'k1' }));
    expect(reply.result.structuredContent.by).toBe('service-key');
    expect((await post(app, rpc('tools/list'))).status).toBe(401);
  });

  describe('a filter argument (FilterBy, D106)', () => {
    const listParts = {
      name: 'listParts',
      namespace: 'item',
      method: 'GET',
      path: '/api/parts',
      pathParams: [],
      queryParams: [{ name: 'tag', kind: 'string', required: false }],
      bodyParams: [],
      auth: { public: true, required: false, permissions: [] },
      manual: false,
    } as const satisfies OperationSpec;
    const filter = {
      fields: [
        { name: 'name', operators: ['eq', 'ne', 'in', 'notIn', 'contains'], value: { name: 'filter[name]', kind: 'string', required: false } },
        {
          name: 'quantity',
          operators: ['eq', 'ne', 'in', 'notIn', 'gt', 'gte', 'lt', 'lte'],
          value: { name: 'filter[quantity]', kind: 'integer', required: false },
        },
        { name: 'discontinued', operators: ['eq', 'in'], value: { name: 'filter[discontinued]', kind: 'boolean', required: false } },
        { name: 'retiredOn', operators: ['eq', 'in', 'isNull'], value: { name: 'filter[retiredOn]', kind: 'string', required: false } },
      ],
    } as const satisfies FilterSpec;

    /** A router whose route answers the filter it read and its query's filter keys, and whose tool takes the filter as `where`. */
    function parts(): Hono {
      const app = new Hono();
      mountOperation(app, listParts, async (ctx, request) => ({
        filter: readFilter(ctx.query, filter),
        tag: request.query.tag ?? null,
        keys: [...ctx.query.keys()].filter(key => key.startsWith('filter')),
      }));
      const args: McpRouteTool['arguments'] = [
        { key: 'tag', in: 'query', name: 'tag' },
        { key: 'where', in: 'filter', name: 'filter' },
      ];
      const tools: McpRouteTool[] = [{ ...tool('list_parts', 'ping', args), operation: 'listParts' }];
      mountMcp(app, { listParts }, tools, {}, { api: 'items-api', version: '1.0.0', requiresAuth: false });
      return app;
    }
    const list = async (args: unknown) => (await call(parts(), 'none', 'list_parts', args)).result;

    test('reaches the route as the bracket form: a value is equality, an object its operators, an in joined by commas', async () => {
      const result = await list({
        tag: 'steel',
        where: {
          name: 'Hex bolt',
          quantity: { gte: 2, lt: 10, in: [3, 4] },
          discontinued: false,
          retiredOn: { isNull: true },
        },
      });
      expect(result.isError).toBeUndefined();
      expect(result.structuredContent).toEqual({
        filter: {
          name: { eq: 'Hex bolt' },
          quantity: { in: [3, 4], gte: 2, lt: 10 },
          discontinued: { eq: false },
          retiredOn: { isNull: true },
        },
        tag: 'steel',
        keys: ['filter[name]', 'filter[quantity][gte]', 'filter[quantity][lt]', 'filter[quantity][in]', 'filter[discontinued]', 'filter[retiredOn][isNull]'],
      });
      const text = await list({ where: { name: { contains: 'a&b=c d', eq: 'x, y ' }, quantity: { eq: 7 } } });
      expect(text.structuredContent.filter).toEqual({ name: { eq: 'x, y ', contains: 'a&b=c d' }, quantity: { eq: 7 } });
      // An in of one value, of 100, and of values with a space inside.
      const hundred = Array.from({ length: 100 }, (_, i) => i);
      const many = await list({ where: { quantity: { in: hundred }, name: { in: 'Hex nut' } } });
      expect(many.structuredContent.filter).toEqual({ name: { in: ['Hex nut'] }, quantity: { in: hundred } });
      // ne is a value and notIn a list, as eq and in are (D112).
      const negated = await list({ where: { name: { ne: 'x, y ', notIn: ['Hex nut', 'Wing nut'] }, quantity: { notIn: 7, ne: 3 } } });
      expect(negated.structuredContent).toEqual({
        filter: { name: { ne: 'x, y ', notIn: ['Hex nut', 'Wing nut'] }, quantity: { ne: 3, notIn: [7] } },
        tag: null,
        keys: ['filter[name][ne]', 'filter[name][notIn]', 'filter[quantity][notIn]', 'filter[quantity][ne]'],
      });
    });

    test('absent, null or empty, the route reads no filter', async () => {
      for (const args of [{}, { where: null }, { where: {} }, { where: { quantity: {} } }]) {
        expect((await list(args)).structuredContent).toEqual({ filter: {}, tag: null, keys: [] });
      }
    });

    test("a field, an operator or a value the route refuses is the route's 400 at filter[field]", async () => {
      for (const [where, detail] of [
        [{ secret: 1 }, 'Invalid query parameter filter[secret]: is not a field this operation filters by; expected one of name, quantity, discontinued, retiredOn'],
        [{ name: { gt: 'a' } }, 'Invalid query parameter filter[name]: takes no operator gt; expected one of eq, ne, in, notIn, contains'],
        [{ discontinued: { ne: true } }, 'Invalid query parameter filter[discontinued]: takes no operator ne; expected one of eq, in'],
        [{ quantity: { notIn: [] } }, 'Invalid query parameter filter[quantity]: notIn names no value'],
        [{ quantity: 'many' }, 'Invalid query parameter filter[quantity]: expected an integer'],
        [{ quantity: { in: [] } }, 'Invalid query parameter filter[quantity]: in names no value'],
        [{ retiredOn: { isNull: 'yes' } }, 'Invalid query parameter filter[retiredOn]: isNull expects true or false'],
      ] as const) {
        const result = await list({ where });
        expect(result.isError).toBe(true);
        expect(result.structuredContent).toMatchObject({ status: 400, code: 'bad_request', detail });
      }
    });

    test('a filter with no bracket form is a tool error that names the member', async () => {
      for (const [where, detail] of [
        ['name=x', 'list_parts: where is an object with a member per field'],
        [['name'], 'list_parts: where is an object with a member per field'],
        [{ retiredOn: null }, 'list_parts: where.retiredOn is a value, for equality, or an object of operators'],
        [{ name: ['a', 'b'] }, 'list_parts: where.name is a value, for equality, or an object of operators'],
        [{ quantity: { gte: null } }, 'list_parts: where.quantity.gte is a value'],
        [{ quantity: { gte: [1] } }, 'list_parts: where.quantity.gte is a value'],
        [{ quantity: { in: [1, [2]] } }, 'list_parts: where.quantity.in is a list of values'],
        [{ name: { in: { a: 1 } } }, 'list_parts: where.name.in is a list of values'],
        // What the bracket form would read as another filter than the caller sent.
        [{ name: { in: ['Hex nut', 'Smith, John'] } }, 'list_parts: where.name.in[1] must not be blank or hold a comma or a space at either end'],
        [{ name: { in: [''] } }, 'list_parts: where.name.in[0] must not be blank or hold a comma or a space at either end'],
        [{ name: { in: ['a', 'b', ' c'] } }, 'list_parts: where.name.in[2] must not be blank or hold a comma or a space at either end'],
        [{ name: { in: 'c\u0085' } }, 'list_parts: where.name.in[0] must not be blank or hold a comma or a space at either end'],
        [{ quantity: { in: Array.from({ length: 101 }, (_, i) => i) } }, 'list_parts: where.quantity.in holds more than 100 values'],
        [{ name: { contains: '' } }, 'list_parts: where.name.contains must not be empty'],
        [{ name: { ne: ['a'] } }, 'list_parts: where.name.ne is a value'],
        [{ name: { notIn: { a: 1 } } }, 'list_parts: where.name.notIn is a list of values'],
        [{ name: { notIn: ['Hex nut', 'Smith, John'] } }, 'list_parts: where.name.notIn[1] must not be blank or hold a comma or a space at either end'],
        [{ quantity: { notIn: Array.from({ length: 101 }, (_, i) => i) } }, 'list_parts: where.quantity.notIn holds more than 100 values'],
        // Groups (#816).
        [{ or: [{}, { name: 'x' }] }, 'list_parts: where.or[0] must hold at least one filter'],
        [{ or: [{ name: 'x' }, { name: { in: ['a,b'] } }] }, 'list_parts: where.or[1].name.in[0] must not be blank or hold a comma or a space at either end'],
        [{ or: [{ or: [{ name: 'x' }] }] }, 'list_parts: where.or[0].or is a value, for equality, or an object of operators'],
        [{ or: [1] }, 'list_parts: where.or[0] is an object with a member per field'],
        [{ or: Array.from({ length: 6 }, () => ({ name: 'x' })) }, 'list_parts: where.or holds more than 5 groups'],
      ] as const) {
        const result = await list({ where });
        expect(result.isError).toBe(true);
        expect(result.structuredContent).toMatchObject({ status: 400, code: 'bad_request', detail });
      }
    });
  });

  test('an API whose routes need no caller serves its endpoint to anyone', async () => {
    const app = new Hono();
    mountOperation(app, specs.ping, async () => 'pong');
    mountMcp(app, specs, [tool('ping', 'ping')], {}, { api: 'items-api', version: '1.0.0', requiresAuth: false });
    const [reply] = await messages(await post(app, rpc('tools/call', { name: 'ping' })));
    expect(reply.result.content[0].text).toBe('"pong"');
  });
});

describe('the transport', () => {
  const none: McpToolSet = {
    list: () => [],
    call: async name => {
      throw new McpUnknownToolError(`no tool ${name}`);
    },
  };
  const server = { serverInfo: { name: 'items-api', version: '1.0.0' } };
  const send = (body: string, headers: Record<string, string> = JSONRPC) =>
    serveMcp(new Request('http://api.test/api/mcp', { method: 'POST', headers, body }), none, server);
  const refusal = async (response: Response) => ({ status: response.status, body: await response.json() });

  test('refuses what is not a JSON-RPC exchange over JSON, as the SDK does', async () => {
    expect(await refusal(await send('{}', { accept: JSONRPC.accept, 'content-type': 'text/plain' }))).toEqual({
      status: 415,
      body: { jsonrpc: '2.0', error: { code: -32000, message: 'Unsupported Media Type: Content-Type must be application/json' }, id: null },
    });
    expect(await refusal(await send(JSON.stringify(rpc('ping')), { accept: 'application/json', 'content-type': 'application/json' }))).toEqual({
      status: 406,
      body: { jsonrpc: '2.0', error: { code: -32000, message: 'Not Acceptable: Client must accept both application/json and text/event-stream' }, id: null },
    });
    expect(await refusal(await send('{nope'))).toEqual({ status: 400, body: { jsonrpc: '2.0', error: { code: -32700, message: 'Parse error: Invalid JSON' }, id: null } });
    expect(await refusal(await send('[]'))).toEqual({ status: 400, body: { jsonrpc: '2.0', error: { code: -32600, message: 'Bad Request: empty JSON-RPC batch' }, id: null } });
    expect(await refusal(await send('{"id":1}'))).toEqual({
      status: 400,
      body: { jsonrpc: '2.0', error: { code: -32600, message: 'Bad Request: the request body is not a valid JSON-RPC message' }, id: null },
    });
    const init = rpc('initialize', { protocolVersion: '2025-11-25' });
    expect(await refusal(await send(JSON.stringify([init, rpc('ping')])))).toEqual({
      status: 400,
      body: { jsonrpc: '2.0', error: { code: -32600, message: 'Invalid Request: Only one initialization request is allowed' }, id: null },
    });
    expect((await refusal(await send(JSON.stringify(rpc('ping')), { ...JSONRPC, 'mcp-protocol-version': '2024-01-01' }))).body.error.message).toBe(
      'Bad Request: Unsupported protocol version: 2024-01-01 (supported versions: 2025-11-25, 2025-06-18, 2025-03-26, 2024-11-05, 2024-10-07)'
    );
    const big = await serveMcp(
      new Request('http://api.test/api/mcp', { method: 'POST', headers: { ...JSONRPC, 'content-length': String(MCP_MAX_BODY_BYTES + 1) }, body: '{}' }),
      none,
      server
    );
    expect(big.status).toBe(413);
  });

  test('answers a batch with one event per request, a notification with 202, and an unknown method with its error', async () => {
    const batch = await send(JSON.stringify([rpc('ping'), { jsonrpc: '2.0', method: 'notifications/initialized' }, rpc('resources/list')]));
    const [ping, unknown] = await messages(batch);
    expect(ping).toEqual({ result: {}, jsonrpc: '2.0', id: ids - 1 });
    expect(unknown).toEqual({ jsonrpc: '2.0', id: ids, error: { code: -32601, message: 'Method not found' } });
    const notified = await send(JSON.stringify({ jsonrpc: '2.0', method: 'notifications/initialized' }));
    expect(notified.status).toBe(202);
    expect(await notified.text()).toBe('');
    const [invalid] = await messages(await send(JSON.stringify(rpc('tools/call', { arguments: {} }))));
    expect(invalid.error).toEqual({ code: -32602, message: 'Invalid params for tools/call: name must be a string' });
  });

  test('a 2026-07-28 request is one JSON body, and its envelope and headers must agree', async () => {
    const meta = {
      'io.modelcontextprotocol/protocolVersion': '2026-07-28',
      'io.modelcontextprotocol/clientInfo': { name: 't', version: '1' },
      'io.modelcontextprotocol/clientCapabilities': {},
    };
    const modern = { ...JSONRPC, 'mcp-protocol-version': '2026-07-28' };
    const listed = await send(JSON.stringify(rpc('tools/list', { _meta: meta })), modern);
    expect(listed.headers.get('content-type')).toBe('application/json');
    expect((await listed.json()).result).toEqual({
      tools: [],
      resultType: 'complete',
      ttlMs: 0,
      cacheScope: 'private',
      _meta: { 'io.modelcontextprotocol/serverInfo': { name: 'items-api', version: '1.0.0' } },
    });
    const absent = await refusal(await send(JSON.stringify(rpc('tools/list', { _meta: meta }))));
    expect(absent.status).toBe(400);
    expect(absent.body.error.code).toBe(-32020);
    const missing = await refusal(await send(JSON.stringify(rpc('tools/list')), modern));
    expect(missing.body.error).toEqual({
      code: -32602,
      message:
        'Invalid params: the MCP-Protocol-Version header names protocol revision 2026-07-28, but the request is missing the required per-request envelope key(s): _meta',
      data: { envelope: { missing: ['_meta'] } },
    });
    const wrongMethod = await refusal(await send(JSON.stringify(rpc('tools/list', { _meta: meta })), { ...modern, 'mcp-method': 'tools/call' }));
    expect(wrongMethod.body.error.code).toBe(-32020);
    const unknown = await refusal(await send(JSON.stringify(rpc('initialize', { _meta: meta })), modern));
    expect(unknown).toMatchObject({ status: 404, body: { error: { code: -32601 } } });
  });
});

describe('an internal error (#1170)', () => {
  /** A logger that keeps each line it is given. */
  const recording = () => {
    const lines: Array<{ level: string; msg: string; fields: Record<string, unknown> }> = [];
    const at =
      (level: string) =>
      (msg: string, fields: Record<string, unknown> = {}) =>
        lines.push({ level, msg, fields });
    const logger = { debug: at('debug'), info: at('info'), warn: at('warn'), error: at('error'), child: () => logger };
    return { logger, lines };
  };
  const internal = { jsonrpc: '2.0', id: 0, error: { code: -32603, message: 'Internal error' } };
  const modern = { ...JSONRPC, 'mcp-protocol-version': '2026-07-28' };
  const meta = {
    'io.modelcontextprotocol/protocolVersion': '2026-07-28',
    'io.modelcontextprotocol/clientInfo': { name: 't', version: '1' },
    'io.modelcontextprotocol/clientCapabilities': {},
  };

  test("a tool whose handler throws answers -32603, and the endpoint's logger holds one error line with the method and the tool", async () => {
    const { logger, lines } = recording();
    const throwing: McpToolSet = {
      list: () => [{ name: 'boom', inputSchema: { type: 'object' } }],
      call: async () => {
        throw new Error('the database refused the insert', { cause: Object.assign(new Error('null value in column "tenant_id"'), { code: '23502' }) });
      },
    };
    const sent = rpc('tools/call', { name: 'boom', arguments: {} });
    const response = await serveMcp(new Request('http://api.test/api/mcp', { method: 'POST', headers: JSONRPC, body: JSON.stringify(sent) }), throwing, {
      serverInfo: { name: 'items-api', version: '1.0.0' },
      requestId: 'req-1',
      logger,
    });
    const [reply] = await messages(response);
    // The reply keeps the error back.
    expect(reply).toEqual({ ...internal, id: sent.id });
    expect(lines).toHaveLength(1);
    expect(lines[0]).toMatchObject({
      level: 'error',
      fields: { requestId: 'req-1', mcpMethod: 'tools/call', tool: 'boom', error: 'the database refused the insert', causes: ['null value in column "tenant_id"'], sqlstate: '23502' },
    });
  });

  test("an event store whose subscribe throws answers -32603 and is logged once, with the method", async () => {
    const { logger, lines } = recording();
    const events = {
      deliveryModes: () => ['webhook' as const],
      list: () => [{ name: 'ticket.changed', inputSchema: { type: 'object' }, payloadSchema: { type: 'object' }, deliveryModes: ['webhook' as const] }],
      poll: async () => ({ events: [], cursor: '0' }),
      subscribe: async () => {
        throw new Error('null value in column "tenant_id" of relation "event_subscription" violates not-null constraint');
      },
      unsubscribe: async () => ({ unsubscribed: false }),
    };
    const sent = rpc('events/subscribe', { _meta: meta, name: 'ticket.changed', callbackUrl: 'https://hooks.example.com/e', secret: 'a secret of sixteen or more' });
    const response = await serveMcp(new Request('http://api.test/api/mcp', { method: 'POST', headers: modern, body: JSON.stringify(sent) }), { list: () => [], call: async () => ({ result: null }) }, {
      serverInfo: { name: 'items-api', version: '1.0.0' },
      requestId: 'req-2',
      logger,
      events,
    });
    expect(await response.json()).toEqual({ ...internal, id: sent.id });
    expect(lines).toHaveLength(1);
    expect(lines[0]).toMatchObject({ level: 'error', fields: { requestId: 'req-2', mcpMethod: 'events/subscribe', error: expect.stringContaining('tenant_id') } });
    expect(lines[0]!.fields.tool).toBeUndefined();
  });

  test("a refusal the endpoint means to send is not logged", async () => {
    const { logger, lines } = recording();
    const response = await serveMcp(
      new Request('http://api.test/api/mcp', { method: 'POST', headers: JSONRPC, body: JSON.stringify(rpc('tools/call', { arguments: {} })) }),
      { list: () => [], call: async () => ({ result: null }) },
      { serverInfo: { name: 'items-api', version: '1.0.0' }, logger }
    );
    const [reply] = await messages(response);
    expect(reply.error.code).toBe(-32602);
    expect(lines).toEqual([]);
  });

  // An events/stream and its log lines (#1270).
  const changed = { name: 'ticket.changed', inputSchema: { type: 'object' }, payloadSchema: { type: 'object' }, deliveryModes: ['push' as const] };
  const occurrence = { eventId: 'evt_1', name: 'ticket.changed', timestamp: '2026-07-28T00:00:00.000Z', data: { id: 't1' }, cursor: '1' };
  /** An event set whose stream is iterator, and a 2026-07-28 events/stream of it. */
  const streamOf = (iterator: () => AsyncIterator<typeof occurrence>, logger: ReturnType<typeof recording>['logger'], requestId: string) => {
    const sent = rpc('events/stream', { _meta: meta, name: 'ticket.changed', cursor: '0' });
    const events = {
      deliveryModes: () => ['push' as const],
      list: () => [changed],
      poll: async () => ({ events: [], cursor: '0' }),
      stream: () => ({ [Symbol.asyncIterator]: iterator }),
    };
    const response = serveMcp(new Request('http://api.test/api/mcp', { method: 'POST', headers: modern, body: JSON.stringify(sent) }), { list: () => [], call: async () => ({ result: null }) }, {
      serverInfo: { name: 'items-api', version: '1.0.0' },
      requestId,
      logger,
      events,
    });
    return { sent, response };
  };

  test("an events/stream its client ends logs nothing, and the store's iterator is returned (#1270)", async () => {
    const { logger, lines } = recording();
    let returned = 0;
    let nexts = 0;
    let end: (() => void) | undefined;
    // One occurrence, then quiet until the stream is returned, as a
    // store's stream waits for the next one.
    const { response } = streamOf(
      () => ({
        next: () => {
          if (nexts++ === 0) return Promise.resolve({ done: false as const, value: occurrence });
          return new Promise<IteratorResult<typeof occurrence>>(resolve => {
            end = () => resolve({ done: true, value: undefined });
          });
        },
        return: async () => {
          returned++;
          end?.();
          return { done: true as const, value: undefined };
        },
      }),
      logger,
      'req-4'
    );
    const answered = await response;
    expect(answered.headers.get('content-type')).toBe('text/event-stream');
    const reader = answered.body!.getReader();
    const first = await reader.read();
    expect(new TextDecoder().decode(first.value)).toContain('"method":"notifications/events/occurrence"');
    // The store is waiting for the next occurrence when the client goes.
    while (end === undefined) await new Promise(resolve => setTimeout(resolve, 1));
    await reader.cancel();
    // The stream's loop sees its iterator end, and takes its turns.
    await new Promise(resolve => setTimeout(resolve, 20));
    expect(returned).toBe(1);
    expect(nexts).toBe(2);
    expect(lines).toEqual([]);
  });

  test("a store whose iterator throws while the stream is open is logged once, and the error is the stream's last message (#1270)", async () => {
    const { logger, lines } = recording();
    let nexts = 0;
    const { sent, response } = streamOf(
      () => ({
        next: async () => {
          if (nexts++ === 0) return { done: false as const, value: occurrence };
          throw new Error('the log could not be read');
        },
      }),
      logger,
      'req-5'
    );
    const frames = await messages(await response);
    expect(frames).toHaveLength(2);
    expect(frames[0]).toMatchObject({ method: 'notifications/events/occurrence', params: { cursor: '1' } });
    expect(frames[1]).toEqual({ ...internal, id: sent.id });
    expect(lines).toHaveLength(1);
    expect(lines[0]).toMatchObject({ level: 'error', msg: 'mcp internal error', fields: { requestId: 'req-5', mcpMethod: 'events/stream', error: 'the log could not be read' } });
  });

  test("the router's endpoint logs through the router's logger, under the request's id", async () => {
    const { logger, lines } = recording();
    const app = new Hono();
    mountOperation(app, specs.ping, async () => 'pong', { authenticate, logger });
    // A tool set's own failure, not the route's: an extra tool that throws.
    mountMcp(app, specs, [tool('ping', 'ping')], { authenticate, logger }, { api: 'items-api', version: '1.0.0', requiresAuth: false }, {
      tools: [
        {
          tool: { name: 'explode', inputSchema: { type: 'object' } },
          call: async () => {
            throw new Error('kaboom');
          },
        },
      ],
    });
    const sent = rpc('tools/call', { name: 'explode', arguments: {} });
    const [reply] = await messages(await post(app, sent, { 'x-request-id': 'req-3' }));
    expect(reply).toEqual({ ...internal, id: sent.id });
    expect(lines.filter(line => line.level === 'error')).toHaveLength(1);
    expect(lines[0]).toMatchObject({ level: 'error', fields: { mcpMethod: 'tools/call', tool: 'explode', error: 'kaboom' } });
    expect(typeof lines[0]!.fields.requestId).toBe('string');
  });
});
