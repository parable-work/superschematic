import { afterAll, describe, expect, test } from 'bun:test';
import { createServer, type Server } from 'node:http';
import type { AddressInfo } from 'node:net';
import type { SqlDatabase } from './d1.js';
import {
  DEFAULT_MCP_EVENT_LOG_TABLE,
  DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE,
  SqlMcpEventStore,
  mcpEventBridge,
  mcpWebhookDeliverer,
  type McpEventDefinition,
  type McpEventDeliveryMessage,
  type McpEventOccurrence,
  type McpPgPool,
} from './mcp.js';
import { mcpSqlOf } from './mcp-sql.js';
import { mcpTenantStoreBackends, type McpTenantStoreBackend } from './mcp-sql.testing.js';
import type { QueueDefinition } from './queue-core.js';
import type { QueueQueryable } from './queue-orm.js';
import { NoTenantError, createTestTenantContext, withTenant, type TenantContext } from './tenancy.js';

/*
The MCP event set on a tenant-scoped database (#1166): the log, the
subscriptions and the deliveries queue tenant-scoped as tenancy's
defaultScoped makes them, on SQLite, and on Postgres, with row-level
security forced and the store connected as a role it holds, when
SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL names one. One event,
published in two tenants: each tenant's poll and stream hold its own
occurrence, each cursor starts at 1, a subscription is its tenant's, a
fan-out reaches the subscriptions of the occurrence's tenant alone, and a
webhook is delivered to the right tenant's subscriber alone. A publish, a
read or a subscription with no tenant is refused.
*/

const backends: readonly McpTenantStoreBackend[] = await mcpTenantStoreBackends('events');
afterAll(() => Promise.all(backends.map(backend => backend.close())));

const definitions: McpEventDefinition[] = [
  { name: 'ticket.changed', inputSchema: { type: 'object' }, payloadSchema: { type: 'object' }, deliveryModes: ['poll', 'push', 'webhook'] },
];

const alice = JSON.stringify(['user:alice', null]);
const bob = JSON.stringify(['user:bob', null]);
const SECRET = 'whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw';
const policy = { allowCidrs: ['127.0.0.1/32'], allowHttp: true };

const acme = createTestTenantContext('0b8a6c1e-3f0d-4b8e-9a51-7c2d4e6f8a10');
const globex = createTestTenantContext('5d2e8f4a-1c7b-4e3d-8b9a-0f6c2d4e8a21');

const log = { ...DEFAULT_MCP_EVENT_LOG_TABLE, tenant: 'tenant_id' };
const subscriptionTable = { ...DEFAULT_MCP_EVENT_SUBSCRIPTION_TABLE, tenant: 'tenant_id' };

/** The @mcpEvents("deliveries") queue, tenant-scoped as defaultScoped makes a queue. */
const deliveries: QueueDefinition<McpEventDeliveryMessage> = {
  name: 'McpEventDelivery',
  table: 'mcp_event_delivery_queue',
  retries: 2,
  backoffSeconds: 1,
  maxBackoffSeconds: 60,
  leaseSeconds: 30,
  retainSeconds: 0,
  tenantScoped: true,
  fields: [
    { name: 'subscriptionId', column: 'subscription_id', uuid: true },
    { name: 'eventId', column: 'event_id', uuid: true },
    { name: 'eventName', column: 'event_name' },
    { name: 'payloadJson', column: 'payload_json', json: true },
    { name: 'cursor', column: '"cursor"' },
  ],
  statements: { insert: 'INSERT INTO mcp_event_delivery_queue', expire: '', claim: '', complete: '', fail: '', extend: '', release: '', prune: '' },
  sqliteStatements: { insert: 'INSERT INTO mcp_event_delivery_queue', expire: '', claim: '', complete: '', fail: '', extend: '', release: '', prune: '' },
};

/** A receiver on 127.0.0.1 that answers 204 and records the path of each POST. */
async function receiver(): Promise<{ readonly port: number; readonly paths: string[]; close(): Promise<void> }> {
  const paths: string[] = [];
  const server: Server = createServer((req, res) => {
    req.resume();
    req.on('end', () => {
      paths.push(req.url ?? '');
      res.statusCode = 204;
      res.end();
    });
  });
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve));
  return { port: (server.address() as AddressInfo).port, paths, close: () => new Promise<void>(resolve => server.close(() => resolve())) };
}

/** The deliveries every tenant's queue holds, read past row-level security, with their tenants. */
async function queued(backend: McpTenantStoreBackend): Promise<Array<McpEventDeliveryMessage & { readonly tenantId: string }>> {
  const rows = await backend.admin('SELECT CAST(tenant_id AS TEXT) AS tenant_id, CAST(subscription_id AS TEXT) AS subscription_id, CAST(event_id AS TEXT) AS event_id, event_name, CAST(payload_json AS TEXT) AS payload_json, "cursor" FROM mcp_event_delivery_queue ORDER BY tenant_id');
  return rows.map(row => ({
    tenantId: String(row.tenant_id),
    subscriptionId: String(row.subscription_id),
    eventId: String(row.event_id),
    eventName: String(row.event_name),
    payloadJson: JSON.parse(String(row.payload_json)),
    cursor: String(row.cursor),
  }));
}

/** The first occurrence the stream yields within ms, or undefined. */
async function firstWithin(stream: AsyncIterable<McpEventOccurrence>, ms: number): Promise<McpEventOccurrence | undefined> {
  const iterator = stream[Symbol.asyncIterator]();
  const timeout = new Promise<undefined>(resolve => setTimeout(() => resolve(undefined), ms));
  return Promise.race([iterator.next().then(step => (step.done ? undefined : step.value)), timeout]);
}

const wire = (subscriptionId: string) => subscriptionId.slice('sub_'.length);
const hex = (uuid: string) => uuid.replaceAll('-', '');
const as = <T>(tenant: TenantContext, fn: () => Promise<T>): Promise<T> => withTenant(tenant, fn);

for (const backend of backends) {
  describe(`MCP events on a tenant-scoped database on ${backend.name} (#1166)`, () => {
    const storeOver = (db: McpPgPool | SqlDatabase) =>
      new SqlMcpEventStore(db, { definitions, log, subscriptionTable, deliveries, fieldKeys: backend.fieldKeys, webhookPolicy: policy, wakeIntervalMs: 50 });

    test("each tenant's log, cursor, subscriptions and webhooks are its own", async () => {
      const db = await backend.fresh();
      const store = storeOver(db);
      const hooks = await receiver();
      try {
        const callback = (path: string) => `http://127.0.0.1:${hooks.port}/${path}`;
        // Alice subscribes at acme's host, and Bob at globex's.
        const acmeSub = await as(acme, () => store.subscribe(alice, { name: 'ticket.changed', callbackUrl: callback('acme'), secret: SECRET }));
        const globexSub = await as(globex, () => store.subscribe(bob, { name: 'ticket.changed', callbackUrl: callback('globex'), secret: SECRET }));
        expect(acmeSub.cursor).toBe('0');
        expect(globexSub.cursor).toBe('0');

        // One event, changed in each tenant: each is its tenant's first.
        const inAcme = await as(acme, () => store.publish('ticket.changed', { id: 't-acme' }));
        const inGlobex = await as(globex, () => store.publish('ticket.changed', { id: 't-globex' }));
        expect(inAcme.cursor).toBe('1');
        expect(inGlobex.cursor).toBe('1');
        const again = await as(acme, () => store.publish('ticket.changed', { id: 't-acme-2' }));
        expect(again.cursor).toBe('2');

        // Each tenant's poll holds its own occurrences alone.
        const acmePage = await as(acme, () => store.poll(alice, { name: 'ticket.changed', cursor: '0' }));
        expect(acmePage.events.map(e => e.data)).toEqual([{ id: 't-acme' }, { id: 't-acme-2' }]);
        expect(acmePage.cursor).toBe('2');
        const globexPage = await as(globex, () => store.poll(alice, { name: 'ticket.changed', cursor: '0' }));
        expect(globexPage.events.map(e => e.data)).toEqual([{ id: 't-globex' }]);
        expect(globexPage.cursor).toBe('1');
        // A new cursor is the tenant's newest.
        expect((await as(globex, () => store.poll(bob, { name: 'ticket.changed', cursor: null }))).cursor).toBe('1');

        // Each tenant's stream, from the start, yields its own first.
        const controller = new AbortController();
        const streamed = await as(globex, () => firstWithin(store.stream(bob, { name: 'ticket.changed', cursor: '0' }, controller.signal), 5_000));
        controller.abort();
        expect(streamed?.data).toEqual({ id: 't-globex' });

        // The fan-out reached each tenant's subscription alone, under its tenant.
        const messages = await queued(backend);
        const route = messages.map(m => [m.tenantId, hex(m.subscriptionId), m.cursor]).sort();
        expect(route).toEqual(
          [
            [acme.tenantId, wire(acmeSub.subscriptionId), '1'],
            [acme.tenantId, wire(acmeSub.subscriptionId), '2'],
            [globex.tenantId, wire(globexSub.subscriptionId), '1'],
          ].sort()
        );

        // The deliverer runs each delivery in its message's tenant, as the
        // worker restores it: each POST goes to its tenant's subscriber.
        const deliverer = mcpWebhookDeliverer({ db, deliveries, subscriptionTable, fieldKeys: backend.fieldKeys, policy });
        for (const message of messages) {
          const tenant = message.tenantId === acme.tenantId ? acme : globex;
          await as(tenant, () => deliverer.handle({ attempt: 1, message }));
        }
        expect(hooks.paths.sort()).toEqual(['/acme', '/acme', '/globex']);
        // In another tenant a subscription is not there: nothing is POSTed.
        const globexMessage = messages.find(m => m.tenantId === globex.tenantId)!;
        await as(acme, () => deliverer.handle({ attempt: 1, message: globexMessage }));
        expect(hooks.paths.length).toBe(3);
        // lastSeq moved in each tenant's row.
        const seqs = await backend.admin('SELECT CAST(tenant_id AS TEXT) AS tenant_id, last_seq FROM mcp_event_subscription ORDER BY tenant_id');
        expect(seqs.map(row => [String(row.tenant_id), Number(row.last_seq)]).sort()).toEqual([
          [acme.tenantId, 2],
          [globex.tenantId, 1],
        ].sort());

        // A subscription is unsubscribed at its own tenant alone.
        expect(await as(globex, () => store.unsubscribe(alice, acmeSub.subscriptionId))).toEqual({ unsubscribed: false });
        expect(await as(acme, () => store.unsubscribe(alice, acmeSub.subscriptionId))).toEqual({ unsubscribed: true });
        expect(await as(globex, () => store.unsubscribe(bob, globexSub.subscriptionId))).toEqual({ unsubscribed: true });
      } finally {
        await hooks.close();
      }
    });

    test('with no tenant, a publish, a read and a subscription are refused', async () => {
      const store = storeOver(await backend.fresh());
      await expect(store.publish('ticket.changed', { id: 't1' })).rejects.toBeInstanceOf(NoTenantError);
      await expect(store.poll(alice, { name: 'ticket.changed', cursor: '0' })).rejects.toBeInstanceOf(NoTenantError);
      await expect(store.subscribe(alice, { name: 'ticket.changed', callbackUrl: 'http://127.0.0.1:9/a', secret: SECRET })).rejects.toBeInstanceOf(NoTenantError);
      await expect(store.unsubscribe(alice, 'sub_0b8a6c1e3f0d4b8e9a517c2d4e6f8a10')).rejects.toBeInstanceOf(NoTenantError);
      expect(await backend.admin('SELECT COUNT(*) AS n FROM mcp_event_log')).toEqual([{ n: backend.name === 'postgres' ? '0' : 0 }]);
    });

    test("the notifier's bridge writes an occurrence under its transaction's tenant", async () => {
      const db = await backend.fresh();
      const store = storeOver(db);
      await as(globex, () => store.subscribe(bob, { name: 'ticket.changed', callbackUrl: 'http://127.0.0.1:9/b', secret: SECRET }));
      const bridge = mcpEventBridge(store, [{ name: 'ticket.changed', table: 'Ticket', kind: 'ticket.statusChanged' }], {
        record: async (_tx, _table, key) => ({ id: key, status: 'closed' }),
      });
      // The routing transaction, as the notifier's worker runs it in the
      // tenant of its message: the ORM's transaction sets app.tenant_id.
      const sql = mcpSqlOf(db);
      const route = (tenant: TenantContext, key: string) =>
        as(tenant, () =>
          sql.transaction(
            async tx => {
              const orm = Object.assign(
                { query: async (config: { text: string; values: unknown[] }) => ({ rows: (await tx.query(config.text.replace(/\$\d+/g, '?'), config.values as never)).rows, rowCount: 0 }) },
                { [Symbol.for('superschematic.orm.dialect')]: tx.dialect }
              ) as unknown as QueueQueryable;
              await bridge(orm, { id: `evt-${key}`, table: 'Ticket', key, kind: 'ticket.statusChanged', payload: {}, at: Date.now() });
            },
            { tenantId: tenant.tenantId }
          )
        );
      await route(acme, 'a1');
      await route(globex, 'g1');
      const rows = await backend.admin('SELECT CAST(tenant_id AS TEXT) AS tenant_id, seq, subject_key FROM mcp_event_log ORDER BY subject_key');
      expect(rows.map(row => [String(row.tenant_id), Number(row.seq), String(row.subject_key)])).toEqual([
        [acme.tenantId, 1, 'a1'],
        [globex.tenantId, 1, 'g1'],
      ]);
      // Globex's subscriber is sent globex's occurrence alone.
      const messages = await queued(backend);
      expect(messages.map(m => [m.tenantId, (m.payloadJson as { data: { id: string } }).data.id])).toEqual([[globex.tenantId, 'g1']]);
    });

    test("retention keeps each tenant's newest, and prune sweeps every tenant", async () => {
      let now = Date.parse('2026-07-28T00:00:00.000Z');
      const store = new SqlMcpEventStore(await backend.fresh(), { definitions, log, subscriptionTable, now: () => now, retentionSeconds: { 'ticket.changed': 60 } });
      await as(acme, () => store.publish('ticket.changed', { id: 'a1' }));
      await as(acme, () => store.publish('ticket.changed', { id: 'a2' }));
      await as(globex, () => store.publish('ticket.changed', { id: 'g1' }));
      now += 61_000;
      // Acme's publish sweeps acme's old occurrence, never globex's.
      await as(acme, () => store.publish('ticket.changed', { id: 'a3' }));
      const left = async () =>
        (await backend.admin('SELECT CAST(tenant_id AS TEXT) AS tenant_id, seq FROM mcp_event_log')).map(row => `${row.tenant_id === acme.tenantId ? 'acme' : 'globex'}:${Number(row.seq)}`).sort();
      expect(await left()).toEqual(['acme:3', 'globex:1']);
      await as(acme, () => store.publish('ticket.changed', { id: 'a4' }));
      // Past the retention, prune sweeps each tenant and keeps its newest, so its seqs never start again.
      now += 3_600_000;
      expect(await store.prune()).toBe(1);
      expect(await left()).toEqual(['acme:4', 'globex:1']);
      expect((await as(globex, () => store.publish('ticket.changed', { id: 'g2' }))).cursor).toBe('2');
    });
  });
}
