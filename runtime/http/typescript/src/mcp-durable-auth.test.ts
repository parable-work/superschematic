import { afterAll, describe, expect, test } from 'bun:test';
import type { Principal } from './auth.js';
import { identityTaskPrincipal } from './identity/authenticator.js';
import type { IdentityStore, StoredUser } from './identity/store.js';
import {
  MCP_TASKS_EXTENSION,
  MemoryMcpEventStore,
  SqlMcpEventStore,
  SqlMcpTaskStore,
  intersectPermissions,
  mcpEventAuthorizer,
  mcpTaskRunner,
  serveMcp,
  type McpEventDefinition,
  type McpEventSet,
  type McpToolSet,
  type RouterMcpBridgeContext,
} from './mcp.js';
import { mcpStoreBackends, type McpStoreBackend } from './mcp-sql.testing.js';

/*
Who a durable MCP task runs as, and who reads an event (#1106). A task
records its creating caller's principal (callerJson), an API key's
narrowed permissions among them, and runs with no more: a lookup of the
subject now (identityTaskPrincipal, or an implementation's
mcpTaskPrincipal) narrows it further, so a role revoked since takes
effect, and a row that records no principal fails without running. An
event whose operation names permissions is listed, polled, streamed and
subscribed to only by a caller holding one, on the in-memory set and the
durable one alike.
*/

const backends: readonly McpStoreBackend[] = await mcpStoreBackends('auth');
afterAll(() => Promise.all(backends.map(backend => backend.close())));

const tools = [{ name: 'export.run', operation: 'exports.run', task: { mode: 'optional' as const, cancellable: true } }];
const alice = JSON.stringify(['user:alice', null]);

function modernRequest(method: string, params: Record<string, unknown>, tasks = false): Request {
  return new Request('https://example.test/api/mcp', {
    method: 'POST',
    headers: { 'content-type': 'application/json', 'mcp-protocol-version': '2026-07-28', 'mcp-method': method },
    body: JSON.stringify({
      jsonrpc: '2.0',
      id: 1,
      method,
      params: {
        ...params,
        _meta: {
          'io.modelcontextprotocol/protocolVersion': '2026-07-28',
          'io.modelcontextprotocol/clientInfo': { name: 'auth-client', version: '1.0.0' },
          'io.modelcontextprotocol/clientCapabilities': tasks ? { extensions: { [MCP_TASKS_EXTENSION]: {} } } : {},
        },
      },
    }),
  });
}

/** A tool set whose call records the principal it ran as. */
function recordingBridge(seen: (Principal | null)[]): (context: RouterMcpBridgeContext) => McpToolSet {
  return context => ({
    list: () => [],
    call: async () => {
      seen.push(context.principal);
      return { result: { ok: true } };
    },
  });
}

/** An identity store whose one user holds roles, as getUser answers them. */
function identityWith(user: () => StoredUser): { readonly store: IdentityStore } {
  return { store: { getUser: async () => user() } as unknown as IdentityStore };
}

function role(name: string, permissions: string[]): StoredUser['roles'][number] {
  return { name, permissions } as unknown as StoredUser['roles'][number];
}

test('permissions intersect as covers reads them', () => {
  expect(intersectPermissions(['tickets'], ['tickets.read', 'orders.read']).sort()).toEqual(['tickets.read']);
  expect(intersectPermissions(['tickets.read', 'orders'], ['tickets', 'orders.write']).sort()).toEqual(['orders.write', 'tickets.read']);
  expect(intersectPermissions(['tickets.read'], [])).toEqual([]);
});

for (const backend of backends) {
  describe(`task principals on ${backend.name}`, () => {
    test("tools/call records the caller's principal as the call had it, an API key's narrowing kept", async () => {
      const store = new SqlMcpTaskStore(await backend.fresh(), { tools });
      // An API key narrowed to tickets.read of a user whose roles grant tickets.
      const principal: Principal = { subject: 'user:alice', permissions: ['tickets.read'], kind: 'user' };
      const res = await serveMcp(
        modernRequest('tools/call', { name: 'export.run', arguments: { format: 'csv' } }, true),
        { list: () => [{ name: 'export.run', inputSchema: { type: 'object' } }], call: () => ({ result: {} }), taskConfig: () => tools[0]!.task } as unknown as McpToolSet,
        { serverInfo: { name: 'auth-api', version: '1.0.0' }, caller: alice, principal, deployable: null, tasks: store },
      );
      const body = (await res.json()) as { result?: { taskId?: string }; error?: unknown };
      expect(body.error).toBeUndefined();
      const row = await store.load(body.result!.taskId!);
      expect(row?.callerPrincipal).toEqual({ subject: 'user:alice', deployable: null, permissions: ['tickets.read'], kind: 'user' });
    });

    test("a narrowed key's task runs with the key's permissions, not the user's roles", async () => {
      const store = new SqlMcpTaskStore(await backend.fresh(), { tools });
      const created = await store.create({
        caller: alice,
        callerPrincipal: { subject: 'user:alice', deployable: null, permissions: ['tickets.read'] },
        tool: 'export.run',
        args: {},
      });
      const seen: (Principal | null)[] = [];
      const runner = mcpTaskRunner({
        tasks: store,
        tools: recordingBridge(seen),
        principalOf: identityTaskPrincipal(identityWith(() => ({ id: 'user:alice', login: 'alice', name: 'Alice', disabled: false, pending: false, roles: [role('agent', ['tickets'])] }))),
      });
      await runner.handle({ taskId: (await store.load(created.taskId))!.key, action: 'start' });
      expect(seen.map(p => p?.permissions)).toEqual([['tickets.read']]);
      expect((await store.get(alice, created.taskId))?.status).toBe('completed');
    });

    test('a role revoked since the call takes effect, and an override gains nothing', async () => {
      const store = new SqlMcpTaskStore(await backend.fresh(), { tools });
      const created = () =>
        store.create({
          caller: alice,
          callerPrincipal: { subject: 'user:alice', deployable: null, permissions: ['tickets.read', 'tickets.write'] },
          tool: 'export.run',
          args: {},
        });
      const seen: (Principal | null)[] = [];
      // The user lost the writer role after the call.
      const revoked = mcpTaskRunner({
        tasks: store,
        tools: recordingBridge(seen),
        principalOf: identityTaskPrincipal(identityWith(() => ({ id: 'user:alice', login: 'alice', name: 'Alice', disabled: false, pending: false, roles: [role('reader', ['tickets.read'])] }))),
      });
      const first = await created();
      await revoked.handle({ taskId: (await store.load(first.taskId))!.key, action: 'start' });
      // An implementation's mcpTaskPrincipal that answers more than the caller had.
      const broad = mcpTaskRunner({ tasks: store, tools: recordingBridge(seen), principalOf: () => ({ subject: 'user:alice', permissions: ['tickets', 'admin'] }) });
      const second = await created();
      await broad.handle({ taskId: (await store.load(second.taskId))!.key, action: 'start' });
      expect(seen.map(p => [...(p?.permissions ?? [])].sort())).toEqual([['tickets.read'], ['tickets.read', 'tickets.write']]);
    });

    test('a task whose row records no principal fails and runs nothing', async () => {
      const store = new SqlMcpTaskStore(await backend.fresh(), { tools });
      const created = await store.create({ caller: alice, tool: 'export.run', args: {} });
      const seen: (Principal | null)[] = [];
      const runner = mcpTaskRunner({ tasks: store, tools: recordingBridge(seen), principalOf: () => ({ subject: 'user:alice', permissions: ['tickets'] }) });
      await runner.handle({ taskId: (await store.load(created.taskId))!.key, action: 'start' });
      expect(seen).toEqual([]);
      const failed = await store.get(alice, created.taskId);
      expect(failed?.status).toBe('failed');
      expect(failed?.error?.message).toContain('callerJson');
    });
  });
}

const definitions: McpEventDefinition[] = [
  { name: 'ticket.changed', inputSchema: { type: 'object' }, payloadSchema: { type: 'object' }, deliveryModes: ['poll', 'push', 'webhook'] },
  { name: 'status.changed', inputSchema: { type: 'object' }, payloadSchema: { type: 'object' }, deliveryModes: ['poll', 'push'] },
];
const authorizeEvent = mcpEventAuthorizer({ 'ticket.changed': { required: true, permissions: ['tickets.read'] } });

const eventSets: { readonly name: string; make(): Promise<{ set: McpEventSet; publish(name: string): Promise<unknown> }> }[] = [
  {
    name: 'memory',
    make: async () => {
      const set = new MemoryMcpEventStore({ definitions, authorizeEvent });
      return { set, publish: async name => set.publish(name, { n: 1 }) };
    },
  },
  ...backends.map(backend => ({
    name: backend.name,
    make: async () => {
      const set = new SqlMcpEventStore(await backend.fresh(), { definitions, authorizeEvent, fieldKeys: backend.fieldKeys, allowInsecureLocalhost: false });
      return { set, publish: (name: string) => set.publish(name, { n: 1 }) };
    },
  })),
];

for (const backend of eventSets) {
  test(`on ${backend.name} an event that names a permission is hidden from a caller without it`, async () => {
    const { set, publish } = await backend.make();
    await publish('ticket.changed');
    await publish('status.changed');
    const call = async (principal: Principal | null, method: string, params: Record<string, unknown> = {}) =>
      (await (
        await serveMcp(modernRequest(method, params), { list: () => [], call: () => ({ result: {} }) }, {
          serverInfo: { name: 'events-api', version: '1.0.0' },
          caller: JSON.stringify([principal?.subject ?? null, null]),
          principal,
          events: set,
        })
      ).json()) as { result?: { events?: { name?: string }[] }; error?: { code: number } };

    const reader: Principal = { subject: 'user:reader', permissions: ['tickets'] };
    const outsider: Principal = { subject: 'user:outsider', permissions: ['orders.read'] };

    expect((await call(reader, 'events/list')).result?.events?.map(e => e.name)).toEqual(['ticket.changed', 'status.changed']);
    expect((await call(outsider, 'events/list')).result?.events?.map(e => e.name)).toEqual(['status.changed']);
    expect((await call(null, 'events/list')).result?.events?.map(e => e.name)).toEqual(['status.changed']);

    expect((await call(reader, 'events/poll', { name: 'ticket.changed', cursor: '0' })).result?.events).toHaveLength(1);
    expect((await call(outsider, 'events/poll', { name: 'ticket.changed', cursor: '0' })).error?.code).toBe(-32602);
    expect((await call(outsider, 'events/poll', { name: 'status.changed', cursor: '0' })).result?.events).toHaveLength(1);
    expect((await call(outsider, 'events/stream', { name: 'ticket.changed', cursor: null })).error?.code).toBe(-32602);
    expect(
      (await call(outsider, 'events/subscribe', { name: 'ticket.changed', callbackUrl: 'https://hooks.example.com/e', secret: 'whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw' })).error?.code,
    ).toBe(-32602);
  });
}
