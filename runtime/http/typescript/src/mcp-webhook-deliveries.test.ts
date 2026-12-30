import { afterAll, describe, expect, test } from 'bun:test';
import { createServer, type IncomingHttpHeaders, type Server } from 'node:http';
import type { AddressInfo } from 'node:net';
import type { GrantReach, Principal } from './auth.js';
import type { SqlDatabase } from './d1.js';
import { identityEventSubscriberPrincipal, type IdentityStore } from './identity/index.js';
import {
  DeadLetter,
  SqlMcpEventStore,
  mcpEventBridge,
  mcpEventAuthorizer,
  mcpEventRowId,
  mcpWebhookDeliverer,
  verifyStandardWebhook,
  type McpEventDefinition,
  type McpEventDeliveryMessage,
  type McpPgPool,
  type McpRaisedEvent,
} from './mcp.js';
import { mcpSqlOf } from './mcp-sql.js';
import { mcpStoreBackends, type McpStoreBackend } from './mcp-sql.testing.js';
import type { QueueDefinition } from './queue-core.js';
import type { QueueQueryable } from './queue-orm.js';

/*
The MCP events out of the database (#1106), on SQLite, and on Postgres
when SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL names one: a publish
with an eventId the log holds writes nothing; a publish in a transaction
that rolls back leaves neither the occurrence nor its deliveries; the
notifier's bridge writes an event it routes with its row as the subject,
once; a publish fans out one delivery per unexpired subscription whose
filter matches and whose caller reads the subject; and the deliverer
POSTs a delivery signed by Standard Webhooks, moves lastSeq, retries a
5xx, buries a 4xx, never connects to a name that resolves to a refused
address, and disables a subscription whose deliveries keep dying.
*/

const backends: readonly McpStoreBackend[] = await mcpStoreBackends('deliveries');
afterAll(() => Promise.all(backends.map(backend => backend.close())));

const definitions: McpEventDefinition[] = [
  { name: 'ticket.changed', inputSchema: { type: 'object' }, payloadSchema: { type: 'object' }, deliveryModes: ['poll', 'push', 'webhook'] },
  { name: 'ticket.seen', inputSchema: { type: 'object' }, payloadSchema: { type: 'object' }, deliveryModes: ['poll'] },
];

const alice = JSON.stringify(['user:alice', null]);
const bob = JSON.stringify(['user:bob', null]);
const SECRET = 'whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw';

/** The deliveries queue's table, as sqlgen writes a queue's. */
const DELIVERIES_SQLITE = `CREATE TABLE mcp_event_delivery_queue (
  id TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL PRIMARY KEY, subscription_id TEXT NOT NULL, event_id TEXT NOT NULL, event_name TEXT NOT NULL,
  payload_json TEXT NOT NULL, "cursor" TEXT NOT NULL, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, claim_expires_at TEXT, claim_token TEXT, last_error TEXT,
  created_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, updated_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL)`;
const DELIVERIES_POSTGRES = `CREATE TABLE mcp_event_delivery_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY, subscription_id UUID NOT NULL, event_id UUID NOT NULL, event_name TEXT NOT NULL,
  payload_json JSONB NOT NULL, "cursor" TEXT NOT NULL, state TEXT DEFAULT 'ready' NOT NULL, attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT now() NOT NULL, claim_expires_at TIMESTAMPTZ, claim_token UUID, last_error TEXT,
  created_at TIMESTAMPTZ DEFAULT now() NOT NULL, updated_at TIMESTAMPTZ DEFAULT now() NOT NULL)`;

const deliveries: QueueDefinition<McpEventDeliveryMessage> = {
  name: 'McpEventDelivery',
  table: 'mcp_event_delivery_queue',
  retries: 2,
  backoffSeconds: 1,
  maxBackoffSeconds: 60,
  leaseSeconds: 30,
  retainSeconds: 0,
  fields: [
    { name: 'subscriptionId', column: 'subscription_id', uuid: true },
    { name: 'eventId', column: 'event_id', uuid: true },
    { name: 'eventName', column: 'event_name' },
    { name: 'payloadJson', column: 'payload_json', json: true },
    { name: 'cursor', column: '"cursor"' },
  ],
  // Only the insert runs here: the worker's statements are the queue's own tests'.
  statements: { insert: 'INSERT INTO mcp_event_delivery_queue', expire: '', claim: '', complete: '', fail: '', extend: '', release: '', prune: '' },
  sqliteStatements: { insert: 'INSERT INTO mcp_event_delivery_queue', expire: '', claim: '', complete: '', fail: '', extend: '', release: '', prune: '' },
};

interface Received {
  readonly path: string;
  readonly headers: IncomingHttpHeaders;
  readonly body: string;
}

/** A receiver on 127.0.0.1 that answers status (by path) and records each request. */
async function receiver(statusOf: (path: string) => number): Promise<{ readonly port: number; readonly received: Received[]; close(): Promise<void> }> {
  const received: Received[] = [];
  const server: Server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on('data', chunk => chunks.push(chunk as Buffer));
    req.on('end', () => {
      received.push({ path: req.url ?? '', headers: req.headers, body: Buffer.concat(chunks).toString('utf8') });
      res.statusCode = statusOf(req.url ?? '');
      res.end();
    });
  });
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve));
  return {
    port: (server.address() as AddressInfo).port,
    received,
    close: () => new Promise<void>(resolve => server.close(() => resolve())),
  };
}

const policy = { allowCidrs: ['127.0.0.1/32'], allowHttp: true };

async function freshWithDeliveries(backend: McpStoreBackend): Promise<McpPgPool | SqlDatabase> {
  const db = await backend.fresh();
  await mcpSqlOf(db).query(backend.name === 'sqlite' ? DELIVERIES_SQLITE : DELIVERIES_POSTGRES, []);
  return db;
}

async function queued(db: McpPgPool | SqlDatabase): Promise<McpEventDeliveryMessage[]> {
  const rows = (await mcpSqlOf(db).query('SELECT subscription_id, event_id, event_name, CAST(payload_json AS TEXT) AS payload_json, "cursor" FROM mcp_event_delivery_queue ORDER BY "cursor"', [])).rows;
  return rows.map(row => ({
    subscriptionId: String(row.subscription_id),
    eventId: String(row.event_id),
    eventName: String(row.event_name),
    payloadJson: JSON.parse(String(row.payload_json)),
    cursor: String(row.cursor),
  }));
}

/** An ORM transaction's queries over db, as the notifier's route hands its onRouted one. */
function ormTxOver(client: { query(config: { text: string; values: unknown[] }): Promise<{ rows: unknown[]; rowCount?: number | null }> }, dialect: 'postgres' | 'sqlite'): QueueQueryable {
  return Object.assign(client, { [Symbol.for('superschematic.orm.dialect')]: dialect }) as unknown as QueueQueryable;
}

for (const backend of backends) {
  describe(`MCP events out of the database on ${backend.name}`, () => {
    test('a retried publish writes one occurrence, and a rolled-back one none', async () => {
      const db = await freshWithDeliveries(backend);
      const store = new SqlMcpEventStore(db, { definitions, deliveries, fieldKeys: backend.fieldKeys, webhookPolicy: policy });
      const first = await store.publish('ticket.changed', { id: 't1' }, { eventId: '0b0c8f7e-6a2b-4f4c-9e57-6f3e0d7b7a10' });
      const again = await store.publish('ticket.changed', { id: 'other' }, { eventId: '0b0c8f7e-6a2b-4f4c-9e57-6f3e0d7b7a10' });
      expect(again.cursor).toBe(first.cursor);
      expect(again.data).toEqual({ id: 't1' });
      const page = await store.poll(alice, { name: 'ticket.changed', cursor: '0' });
      expect(page.events.map(e => e.eventId)).toEqual([first.eventId]);

      const sql = mcpSqlOf(db);
      await expect(
        sql.transaction(async tx => {
          const orm = ormTxOver({ query: async config => ({ rows: (await tx.query(config.text.replace(/\$\d+/g, '?'), config.values as never)).rows }) }, tx.dialect);
          await store.publishIn(orm, 'ticket.changed', { id: 't2' });
          throw new Error('the change failed');
        })
      ).rejects.toThrow('the change failed');
      expect((await store.poll(alice, { name: 'ticket.changed', cursor: '0' })).events).toHaveLength(1);
    });

    test('the bridge writes a routed event with its row as the subject, once', async () => {
      const db = await freshWithDeliveries(backend);
      const store = new SqlMcpEventStore(db, {
        definitions,
        deliveries,
        // Bob reads ticket t1 alone.
        authorizeSubject: (caller, subject) => subject.subjectTable === 'Ticket' && (caller === alice || subject.subjectKey === 't1'),
      });
      // The rows the system reads; t9 is gone by the time its event routes.
      const tickets: Record<string, Record<string, unknown>> = { t2: { id: 't2', status: 'open', secretNote: 'kept back' } };
      const bridge = mcpEventBridge(store, [{ name: 'ticket.changed', table: 'Ticket', kind: 'ticket.changed', project: row => ({ id: row.id, status: row.status }) }], {
        record: async (_tx, table, key) => (table === 'Ticket' ? (tickets[key] ?? null) : null),
      });
      const sql = mcpSqlOf(db);
      const route = (event: McpRaisedEvent) =>
        sql.transaction(async tx => {
          const orm = ormTxOver({ query: async config => ({ rows: (await tx.query(config.text.replace(/\$\d+/g, '?'), config.values as never)).rows }) }, tx.dialect);
          await bridge(orm, event);
        });
      const event: McpRaisedEvent = { id: 'evt-1', table: 'Ticket', key: 't2', kind: 'ticket.changed', payload: { id: 't2' }, at: Date.now() };
      await route(event);
      // The notifier routes a step again after a crash: one occurrence.
      await route(event);
      // A kind no event projects, and a table none does, write nothing.
      await route({ ...event, id: 'evt-2', kind: 'ticket.closed' });
      await route({ ...event, id: 'evt-3', table: 'Order' });
      // A row that is gone writes nothing.
      await route({ ...event, id: 'evt-4', key: 't9' });
      const rows = (await sql.query('SELECT name, subject_table, subject_key, CAST(event_id AS TEXT) AS event_id FROM mcp_event_log', [])).rows;
      // The eventId is the Go runtime's: UUID v5 of the event's id and the MCP event's name.
      expect(rows).toEqual([{ name: 'ticket.changed', subject_table: 'Ticket', subject_key: 't2', event_id: '58872888-b3a2-51e2-9ffd-7a14323ff28f' }]);
      expect(await mcpEventRowId('evt-1/ticket.changed')).toBe('58872888-b3a2-51e2-9ffd-7a14323ff28f');
      expect((await store.poll(alice, { name: 'ticket.changed', cursor: '0' })).events.map(e => e.data)).toEqual([{ id: 't2', status: 'open' }]);
      expect((await store.poll(bob, { name: 'ticket.changed', cursor: '0' })).events).toEqual([]);
    });

    test('a publish fans out to the subscriptions whose filter and subject admit it', async () => {
      const db = await freshWithDeliveries(backend);
      const store = new SqlMcpEventStore(db, {
        definitions,
        deliveries,
        fieldKeys: backend.fieldKeys,
        webhookPolicy: policy,
        authorizeSubject: (caller, subject) => caller === alice || subject.subjectKey !== 'secret',
      });
      const all = await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: 'http://127.0.0.1:9/all', secret: SECRET });
      const open = await store.subscribe(bob, { name: 'ticket.changed', callbackUrl: 'http://127.0.0.1:9/open', secret: SECRET, arguments: { status: 'open' } });
      // The policy refuses a callback it does not allow up front.
      await expect(store.subscribe(alice, { name: 'ticket.changed', callbackUrl: 'http://10.1.2.3/hook', secret: SECRET })).rejects.toThrow();
      await expect(store.subscribe(alice, { name: 'ticket.changed', callbackUrl: 'https://localhost/hook', secret: SECRET })).rejects.toThrow();
      await store.publish('ticket.changed', { status: 'open' }, { subjectTable: 'Ticket', subjectKey: 'public' });
      await store.publish('ticket.changed', { status: 'closed' }, { subjectTable: 'Ticket', subjectKey: 'public' });
      await store.publish('ticket.changed', { status: 'open' }, { subjectTable: 'Ticket', subjectKey: 'secret' });
      // An event without webhook delivery fans out to none.
      await store.publish('ticket.seen', { status: 'open' });
      const wire = (id: string) => id.slice('sub_'.length);
      const got = (await queued(db)).map(m => [m.cursor, m.subscriptionId.replaceAll('-', '') === wire(all.subscriptionId) ? 'all' : m.subscriptionId.replaceAll('-', '') === wire(open.subscriptionId) ? 'open' : '?']);
      expect(got.sort()).toEqual([
        ['1', 'all'],
        ['1', 'open'],
        ['2', 'all'],
        ['3', 'all'],
      ]);
      const first = (await queued(db)).find(m => m.cursor === '1' && m.subscriptionId.replaceAll('-', '') === wire(all.subscriptionId))!;
      // The POST's body: the occurrence, and the subscription it goes to.
      const page = await store.poll(alice, { name: 'ticket.changed', cursor: '0' });
      expect(first.payloadJson).toEqual({ subscriptionId: all.subscriptionId, ...page.events[0]! });
      expect(first.eventName).toBe('ticket.changed');
    });

    test('the deliverer signs and POSTs, retries a 5xx, buries a 4xx, and disables a failing subscription', async () => {
      const db = await freshWithDeliveries(backend);
      const store = new SqlMcpEventStore(db, { definitions, deliveries, fieldKeys: backend.fieldKeys, webhookPolicy: policy });
      const hooks = await receiver(path => (path === '/ok' ? 204 : path === '/busy' ? 503 : 410));
      try {
        const ok = await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: `http://127.0.0.1:${hooks.port}/ok`, secret: SECRET });
        await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: `http://127.0.0.1:${hooks.port}/busy`, secret: SECRET });
        await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: `http://127.0.0.1:${hooks.port}/gone`, secret: SECRET });
        const occurrence = await store.publish('ticket.changed', { id: 't1' });
        const deliverer = mcpWebhookDeliverer({ db, deliveries, fieldKeys: backend.fieldKeys, policy, maxDeadLetters: 2 });
        const messages = await queued(db);
        const by = async (path: string) => {
          const want = (await mcpSqlOf(db).query('SELECT id FROM mcp_event_subscription WHERE callback_url LIKE ?', [`%${path}`])).rows[0]!.id;
          return messages.find(m => m.subscriptionId === String(want))!;
        };

        await mcpSqlOf(db).query('UPDATE mcp_event_subscription SET updated_at = ?', ['2026-01-01T00:00:00.000Z']);
        await deliverer.handle({ attempt: 1, message: await by('/ok') });
        const post = hooks.received.find(r => r.path === '/ok')!;
        expect(post.headers['webhook-id']).toBe(occurrence.eventId);
        expect(JSON.parse(post.body)).toEqual({ subscriptionId: ok.subscriptionId, ...occurrence });
        const headers = Object.fromEntries(['webhook-id', 'webhook-timestamp', 'webhook-signature'].map(h => [h, String(post.headers[h])]));
        expect(await verifyStandardWebhook(SECRET, headers, post.body)).toBe(true);
        expect(await verifyStandardWebhook('whsec_' + Buffer.alloc(24, 1).toString('base64'), headers, post.body)).toBe(false);
        const delivered = (await mcpSqlOf(db).query('SELECT last_seq, updated_at FROM mcp_event_subscription WHERE callback_url LIKE ?', ['%/ok'])).rows[0]!;
        expect(Number(delivered.last_seq)).toBe(Number(occurrence.cursor));
        // A client's subscription is marked by its delivery, as a webhook endpoint is not (#821).
        expect(new Date(String(delivered.updated_at)).getTime()).toBeGreaterThan(Date.parse('2026-01-01T00:00:00.000Z'));
        expect(ok.subscriptionId).toMatch(/^sub_/);

        // 503 is transient: an Error the queue retries, not a DeadLetter.
        const busy = await deliverer.handle({ attempt: 1, message: await by('/busy') }).catch((e: unknown) => e);
        expect(busy).toBeInstanceOf(Error);
        expect(busy).not.toBeInstanceOf(DeadLetter);
        // 410 is permanent: a DeadLetter, which the worker buries.
        const gone = await deliverer.handle({ attempt: 1, message: await by('/gone') }).catch((e: unknown) => e);
        expect(gone).toBeInstanceOf(DeadLetter);
        expect(String((gone as Error).message)).toContain('410');

        // A second death since the last delivered occurrence disables it.
        const goneMessage = await by('/gone');
        await mcpSqlOf(db).query(`UPDATE mcp_event_delivery_queue SET state = 'dead' WHERE subscription_id = ${backend.name === 'postgres' ? '?::uuid' : '?'}`, [goneMessage.subscriptionId]);
        const second = await store.publish('ticket.changed', { id: 't2' });
        const next = (await queued(db)).find(m => m.cursor === second.cursor && m.subscriptionId === goneMessage.subscriptionId)!;
        const disabled = await deliverer.handle({ attempt: 1, message: next }).catch((e: unknown) => e);
        expect(String((disabled as Error).message)).toContain('the subscription is disabled');
        // A disabled subscription takes no more deliveries.
        const third = await store.publish('ticket.changed', { id: 't3' });
        expect((await queued(db)).filter(m => m.cursor === third.cursor && m.subscriptionId === goneMessage.subscriptionId)).toEqual([]);
        // The last retry of a transient failure counts toward disabling too.
        const busyMessage = await by('/busy');
        await mcpSqlOf(db).query(`UPDATE mcp_event_delivery_queue SET state = 'dead' WHERE subscription_id = ${backend.name === 'postgres' ? '?::uuid' : '?'}`, [busyMessage.subscriptionId]);
        const lastTry = await deliverer.handle({ attempt: deliveries.retries + 1, message: (await queued(db)).find(m => m.cursor === third.cursor && m.subscriptionId === busyMessage.subscriptionId)! }).catch((e: unknown) => e);
        expect(lastTry).not.toBeInstanceOf(DeadLetter);
        expect(String((lastTry as Error).message)).toContain('the subscription is disabled');
      } finally {
        await hooks.close();
      }
    });

    test('callerSubject records the subscriber, and unsubscribe matches its caller, an old row too', async () => {
      const db = await freshWithDeliveries(backend);
      const store = new SqlMcpEventStore(db, { definitions, deliveries, fieldKeys: backend.fieldKeys, webhookPolicy: policy });
      const principal = { subject: 'b1f0c8e2-7d4a-4a51-9a3c-1f6e2d8c4b70', permissions: ['tickets.read'] };
      const sub = await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: 'http://127.0.0.1:9/a', secret: SECRET }, { principal });
      const sql = mcpSqlOf(db);
      const recorded = (await sql.query('SELECT caller_subject FROM mcp_event_subscription', [])).rows[0]!.caller_subject;
      expect(JSON.parse(String(recorded))).toEqual({ caller: alice, subject: principal.subject, kind: 'user', permissions: ['tickets.read'] });
      expect(await store.unsubscribe(bob, sub.subscriptionId)).toEqual({ unsubscribed: false });
      expect(await store.unsubscribe(alice, sub.subscriptionId)).toEqual({ unsubscribed: true });
      // A row written before holds the caller alone.
      const old = await store.subscribe(bob, { name: 'ticket.changed', callbackUrl: 'http://127.0.0.1:9/b', secret: SECRET });
      await sql.query('UPDATE mcp_event_subscription SET caller_subject = ?', [bob]);
      expect(await store.unsubscribe(alice, old.subscriptionId)).toEqual({ unsubscribed: false });
      expect(await store.unsubscribe(bob, old.subscriptionId)).toEqual({ unsubscribed: true });
    });

    test('a subscriber is narrowed to what it holds now: a role revoked, or a user disabled, gets no delivery', async () => {
      const db = await freshWithDeliveries(backend);
      const user = 'b1f0c8e2-7d4a-4a51-9a3c-1f6e2d8c4b70';
      // The roles the user holds now, as the identity store reads them.
      let roles = [{ id: 'r1', name: 'reader', permissions: ['tickets.read', 'tickets.write'] }];
      let disabled = false;
      const identity = {
        store: {
          getUser: async (id: string) => ({ id, login: 'reader', name: 'Reader', roles, disabled, pending: false }),
        } as unknown as IdentityStore,
      };
      const store = new SqlMcpEventStore(db, {
        definitions,
        deliveries,
        fieldKeys: backend.fieldKeys,
        webhookPolicy: policy,
        authorizeEvent: mcpEventAuthorizer({ 'ticket.changed': { required: true, permissions: ['tickets.read'] } }),
        subscriberPrincipal: identityEventSubscriberPrincipal(identity),
      });
      // Subscribed through an API key that names tickets.read alone.
      await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: 'http://127.0.0.1:9/a', secret: SECRET }, { principal: { subject: user, permissions: ['tickets.read'] } });
      const count = async () => (await queued(db)).length;
      await store.publish('ticket.changed', { id: 't1' });
      expect(await count()).toBe(1);
      // The role is taken away: the next event goes nowhere.
      roles = [{ id: 'r2', name: 'writer', permissions: ['tickets.write'] }];
      await store.publish('ticket.changed', { id: 't2' });
      expect(await count()).toBe(1);
      // Given back, it delivers again; a role gives no more than the key named.
      roles = [{ id: 'r1', name: 'reader', permissions: ['tickets'] }];
      await store.publish('ticket.changed', { id: 't3' });
      expect(await count()).toBe(2);
      // A user since disabled gets none.
      disabled = true;
      await store.publish('ticket.changed', { id: 't4' });
      expect(await count()).toBe(2);
      // Without a lookup, what it subscribed with stands.
      const recorded = new SqlMcpEventStore(db, { definitions, deliveries, fieldKeys: backend.fieldKeys, webhookPolicy: policy, authorizeEvent: mcpEventAuthorizer({ 'ticket.changed': { required: true, permissions: ['tickets.read'] } }) });
      await recorded.publish('ticket.changed', { id: 't5' });
      expect(await count()).toBe(3);
    });

    test("a subscriber reads the row with the teams it is in at the fan-out, read in the fan-out's transaction (#1167)", async () => {
      const db = await freshWithDeliveries(backend);
      const team = '7a1e2c3d-4b5f-4a6e-8d9c-0b1a2c3d4e5f';
      const member = 'b1f0c8e2-7d4a-4a51-9a3c-1f6e2d8c4b70';
      const other = 'c2e1d9f3-8e5b-4b62-8a4d-2f7e3d9c5a81';
      // The @teamMembers table, as teamsOf reads it: the teams of the ids.
      const membership = new Map<string, Set<string>>([[team, new Set([member])]]);
      const reads: string[] = [];
      // An ORM, or a transaction of one, with a @teamMembers table, whose
      // Ticket "open" anyone reads and "named" a member of the team alone,
      // as an audience that names the team admits it.
      const teamsStatement = 'SELECT team_id AS id FROM team_member WHERE member_id = ANY($1)';
      const ormNamed = (label: string, run?: QueueQueryable['query']) => ({
        teamMembers: { def: { name: 'TeamMember', key: 'id', access: 'teamMembers', teams: teamsStatement } },
        query: async (text: string | Parameters<QueueQueryable['query']>[0], values: readonly unknown[] = []) => {
          // publishIn's own statements, in a transaction.
          if (typeof text !== 'string') return run!(text);
          expect(text).toBe(teamsStatement);
          reads.push(label);
          // SQLite's statement takes the ids as JSON text.
          const ids = (typeof values[0] === 'string' ? JSON.parse(values[0]) : values[0]) as string[];
          return { rows: [...membership].filter(([, held]) => ids.some(id => held.has(id))).map(([id]) => ({ id })) };
        },
        as: (principal: Principal) => ({
          tickets: {
            def: { name: 'Ticket', key: 'id' },
            findOne: async (filter: { id: { eq: string } }) => (filter.id.eq === 'open' || (principal.teams ?? []).includes(team) ? { id: filter.id.eq } : null),
          },
        }),
      });
      // Who a subscriber is now, as the identity store answers it: roles, no teams.
      let lookup = (sub: { readonly subject?: string }): Principal | null => ({ subject: sub.subject!, permissions: ['tickets.read'] });
      const store = new SqlMcpEventStore(db, {
        definitions,
        deliveries,
        fieldKeys: backend.fieldKeys,
        webhookPolicy: policy,
        subjects: ormNamed('orm'),
        authorizeEvent: mcpEventAuthorizer({ 'ticket.changed': { required: true, permissions: ['tickets.read'] } }),
        subscriberPrincipal: sub => lookup(sub),
      });
      const subOf = async (subject: string, path: string) =>
        wire((await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: `http://127.0.0.1:9/${path}`, secret: SECRET }, { principal: { subject, permissions: ['tickets.read'] } })).subscriptionId);
      const wire = (id: string) => id.slice('sub_'.length);
      const subs = { [await subOf(member, 'member')]: 'member', [await subOf(other, 'other')]: 'other' };
      const sentFor = async (cursor: string) => (await queued(db)).filter(m => m.cursor === cursor).map(m => subs[m.subscriptionId.replaceAll('-', '')]).sort();

      // A ticket anyone reads goes to both; one the team reads, to its member alone.
      const open = await store.publish('ticket.changed', { id: 'open' }, { subjectTable: 'Ticket', subjectKey: 'open' });
      expect(await sentFor(open.cursor)).toEqual(['member', 'other']);
      const named = await store.publish('ticket.changed', { id: 'named' }, { subjectTable: 'Ticket', subjectKey: 'named' });
      expect(await sentFor(named.cursor)).toEqual(['member']);
      expect(reads.every(label => label === 'orm')).toBe(true);

      // In a transaction (the notifier's route), the teams are read in it.
      reads.length = 0;
      const sql = mcpSqlOf(db);
      const inTx = await sql.transaction(async tx => {
        const over = ormTxOver({ query: async config => ({ rows: (await tx.query(config.text.replace(/\$\d+/g, '?'), config.values as never)).rows }) }, tx.dialect);
        const orm = Object.assign(over, ormNamed('tx', over.query.bind(over)));
        return store.publishIn(orm, 'ticket.changed', { id: 'named' }, { subjectTable: 'Ticket', subjectKey: 'named' });
      });
      expect(await sentFor(inTx.cursor)).toEqual(['member']);
      expect(reads.length).toBeGreaterThan(0);
      expect(reads.every(label => label === 'tx')).toBe(true);

      // A member removed from the team before the event is sent none.
      membership.get(team)!.delete(member);
      const after = await store.publish('ticket.changed', { id: 'named' }, { subjectTable: 'Ticket', subjectKey: 'named' });
      expect(await sentFor(after.cursor)).toEqual([]);

      // A lookup that answers its own teams keeps them: none here, though the
      // membership holds the member again.
      membership.get(team)!.add(member);
      lookup = sub => ({ subject: sub.subject!, permissions: ['tickets.read'], teams: [] });
      const own = await store.publish('ticket.changed', { id: 'named' }, { subjectTable: 'Ticket', subjectKey: 'named' });
      expect(await sentFor(own.cursor)).toEqual([]);
    });

    test('a party subscriber reads the row through the grants it holds now', async () => {
      const db = await freshWithDeliveries(backend);
      const party = 'c2e1d9f3-8e5b-4b62-8a4d-2f7e3d9c5a81';
      const reached: (readonly unknown[] | undefined)[] = [];
      // An ORM whose Ticket a principal reads only through a grant.
      const orm = {
        as: (principal: Principal) => {
          reached.push(principal.grants);
          return { tickets: { def: { name: 'Ticket', key: 'id' }, findOne: async () => ((principal.grants ?? []).length > 0 ? { id: 't1' } : null) } };
        },
        asSystem: () => ({}),
      };
      let grants: GrantReach[] = [{ id: 'g1', targetType: 'Ticket', targetId: 't1', reaches: {} }];
      const store = new SqlMcpEventStore(db, {
        definitions,
        deliveries,
        fieldKeys: backend.fieldKeys,
        webhookPolicy: policy,
        subjects: orm,
        subscriberPrincipal: sub => (sub.kind === 'party' ? { subject: sub.subject!, kind: 'party', permissions: [], grants } : null),
      });
      await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: 'http://127.0.0.1:9/p', secret: SECRET }, { principal: { subject: party, kind: 'party', permissions: [] } });
      await store.publish('ticket.changed', { id: 't1' }, { subjectTable: 'Ticket', subjectKey: 't1' });
      expect((await queued(db)).length).toBe(1);
      grants = [];
      await store.publish('ticket.changed', { id: 't1' }, { subjectTable: 'Ticket', subjectKey: 't1' });
      expect((await queued(db)).length).toBe(1);
      // Without a lookup, the grants are read from the ORM's @accessGrants: none here.
      const bare = new SqlMcpEventStore(db, { definitions, deliveries, fieldKeys: backend.fieldKeys, webhookPolicy: policy, subjects: orm });
      await bare.publish('ticket.changed', { id: 't1' }, { subjectTable: 'Ticket', subjectKey: 't1' });
      expect((await queued(db)).length).toBe(1);
      expect(reached.at(-1)).toEqual([]);
    });

    test('a secret that cannot sign is dead at once, and one the keys cannot open is retried', async () => {
      const db = await freshWithDeliveries(backend);
      const store = new SqlMcpEventStore(db, { definitions, deliveries, fieldKeys: backend.fieldKeys, webhookPolicy: policy });
      const hooks = await receiver(() => 204);
      try {
        await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: `http://127.0.0.1:${hooks.port}/bad`, secret: 'whsec_%%%%%%%%%%%%%%%%' });
        await store.publish('ticket.changed', { id: 't1' });
        const deliverer = mcpWebhookDeliverer({ db, deliveries, fieldKeys: backend.fieldKeys, policy });
        const [message] = await queued(db);
        const bad = await deliverer.handle({ attempt: 1, message: message! }).catch((e: unknown) => e);
        expect(bad).toBeInstanceOf(DeadLetter);
        expect(String((bad as Error).message)).toContain('signing secret');
        await mcpSqlOf(db).query('UPDATE mcp_event_subscription SET secret = ?', ['not sealed']);
        const unopened = await deliverer.handle({ attempt: 1, message: message! }).catch((e: unknown) => e);
        expect(unopened).toBeInstanceOf(Error);
        expect(unopened).not.toBeInstanceOf(DeadLetter);
        expect(hooks.received).toEqual([]);
      } finally {
        await hooks.close();
      }
    });

    test('a callback whose name resolves to a refused address is never contacted', async () => {
      const db = await freshWithDeliveries(backend);
      const store = new SqlMcpEventStore(db, { definitions, deliveries, fieldKeys: backend.fieldKeys });
      const hooks = await receiver(() => 204);
      try {
        // Public when it subscribed; loopback when the worker connects.
        await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: `https://hooks.example.com:${hooks.port}/e`, secret: SECRET });
        await store.publish('ticket.changed', { id: 't1' });
        const [message] = await queued(db);
        const deliverer = mcpWebhookDeliverer({ db, deliveries, fieldKeys: backend.fieldKeys, resolve: async () => ['127.0.0.1'] });
        const refused = await deliverer.handle({ attempt: 1, message: message! }).catch((e: unknown) => e);
        expect(refused).toBeInstanceOf(DeadLetter);
        expect(String((refused as Error).message)).toContain('refused');
        expect(hooks.received).toEqual([]);
      } finally {
        await hooks.close();
      }
    });

    test('a delivery of a subscription gone or expired is dropped', async () => {
      const db = await freshWithDeliveries(backend);
      let posts = 0;
      const deliverer = mcpWebhookDeliverer({
        db,
        deliveries,
        fieldKeys: backend.fieldKeys,
        post: async () => {
          posts++;
          return { status: 204, headers: {}, body: '' };
        },
      });
      await deliverer.handle({
        attempt: 1,
        message: { subscriptionId: '6f9619ff-8b86-4d01-b42d-00cf4fc964ff', eventId: '6f9619ff-8b86-4d01-b42d-00cf4fc964fe', eventName: 'ticket.changed', payloadJson: {}, cursor: '1' },
      });
      expect(posts).toBe(0);
    });
  });
}
