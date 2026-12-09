import { afterAll, describe, expect, test } from 'bun:test';
import { parseFieldKeys } from './fieldcrypt.js';
import {
  SqlMcpEventStore,
  SqlMcpTaskStore,
  mcpTaskCallerOf,
  mcpTaskRunner,
  type McpEventDefinition,
  type McpEventOccurrence,
  type McpToolSet,
  type RouterMcpBridgeContext,
} from './mcp.js';
import { mcpStoreBackends, type McpStoreBackend } from './mcp-sql.testing.js';
import { createPostgresSubscriptionListener } from './postgres.js';
import type { SqliteDatabase } from './sqlite-database.js';
import { attachSqliteSubscriptions, createSubscriptionHub } from './subscribe.js';

/*
The durable MCP task and event sets (#1106) beyond the parity corpus
(mcp-extensions-parity.test.ts), on SQLite, and on Postgres when
SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL names one: two sets over
one database, as two replicas hold them, see each other's tasks and
events, and a stream on one wakes on the other's publish through the
database's change notices with no polling; concurrent calls with one
idempotency key make one task; an expired task is unknown and pruned; a
cursor older than the retention is truncated; a subscription's secret is
sealed; and the work queue's runner runs a task's call as its caller and
records its result, its failure, and keeps a cancellation, on a set
opened again, as after a restart.
*/

const backends: readonly McpStoreBackend[] = await mcpStoreBackends('stores');
afterAll(() => Promise.all(backends.map(backend => backend.close())));

const definitions: McpEventDefinition[] = [
  { name: 'ticket.changed', inputSchema: { type: 'object' }, payloadSchema: { type: 'object' }, deliveryModes: ['poll', 'push', 'webhook'] },
];

const tools = [{ name: 'export.run', operation: 'exports.run', task: { mode: 'optional' as const, cancellable: true } }];

const alice = JSON.stringify(['user:alice', null]);
const alicePrincipal = { subject: 'user:alice', deployable: null, permissions: [] };

/** The first occurrence the stream yields within ms, or undefined. */
async function firstWithin(stream: AsyncIterable<McpEventOccurrence>, ms: number): Promise<McpEventOccurrence | undefined> {
  const iterator = stream[Symbol.asyncIterator]();
  const timeout = new Promise<undefined>(resolve => setTimeout(() => resolve(undefined), ms));
  const next = iterator.next().then(step => (step.done ? undefined : step.value));
  return Promise.race([next, timeout]);
}

for (const backend of backends) {
  describe(`durable MCP sets on ${backend.name}`, () => {
    test('two replicas see one another’s tasks', async () => {
      const a = new SqlMcpTaskStore(await backend.fresh(), { tools });
      const b = new SqlMcpTaskStore(await backend.another(), { tools });
      const created = await a.create({ caller: alice, tool: 'export.run', args: { format: 'csv' } });
      expect(created.taskId).toMatch(/^tsk_[0-9a-f]{32}$/);
      expect((await b.get(alice, created.taskId))?.status).toBe('working');
      expect(await b.get('someone else', created.taskId)).toBeUndefined();
      expect((await b.cancel(alice, created.taskId)).status).toBe('cancelled');
      expect((await a.get(alice, created.taskId))?.status).toBe('cancelled');
      // A worker's result does not overwrite the cancellation.
      expect(await a.complete(created.taskId, { content: [] })).toBeUndefined();
      expect((await a.load(created.taskId))?.operation).toBe('exports.run');
    });

    test('concurrent calls with one idempotency key make one task', async () => {
      const db = await backend.fresh();
      const stores = [new SqlMcpTaskStore(db, { tools }), new SqlMcpTaskStore(await backend.another(), { tools })];
      const made = await Promise.all(
        Array.from({ length: 8 }, (_, i) => stores[i % 2]!.create({ caller: alice, tool: 'export.run', args: { format: 'csv', idempotencyKey: 'k1' }, idempotencyKey: 'k1' }))
      );
      expect(new Set(made.map(task => task.taskId)).size).toBe(1);
      await expect(stores[0]!.create({ caller: alice, tool: 'export.run', args: { format: 'json', idempotencyKey: 'k1' }, idempotencyKey: 'k1' })).rejects.toThrow(
        'already used with different arguments'
      );
      // Another caller's key is its own.
      const bob = await stores[1]!.create({ caller: 'bob', tool: 'export.run', args: { format: 'csv' }, idempotencyKey: 'k1' });
      expect(bob.taskId).not.toBe(made[0]!.taskId);
    });

    test('an expired task is unknown, its key free again, and a prune deletes it', async () => {
      let now = Date.parse('2026-07-28T00:00:00.000Z');
      const store = new SqlMcpTaskStore(await backend.fresh(), { tools, now: () => now });
      const first = await store.create({ caller: alice, tool: 'export.run', args: {}, idempotencyKey: 'k', ttlMs: 1000 });
      expect((await store.get(alice, first.taskId))?.ttlMs).toBe(1000);
      now += 1000;
      expect(await store.get(alice, first.taskId)).toBeUndefined();
      await expect(store.cancel(alice, first.taskId)).rejects.toThrow('Unknown task');
      const second = await store.create({ caller: alice, tool: 'export.run', args: { other: true }, idempotencyKey: 'k', ttlMs: 1000 });
      expect(second.taskId).not.toBe(first.taskId);
      expect(await store.prune(10)).toBe(1);
      expect(await store.load(first.taskId)).toBeUndefined();
      expect(await store.get(alice, 'tsk_not-a-task')).toBeUndefined();
    });

    test('the runner runs a task as its caller and records what it answered, across a restart', async () => {
      const db = await backend.fresh();
      const store = new SqlMcpTaskStore(db, { tools });
      const calls: { principal: string | undefined; args: unknown }[] = [];
      let answer: (args: Readonly<Record<string, unknown>>) => Promise<unknown> = async args => ({ rows: 42, ...args });
      const bridge = (context: RouterMcpBridgeContext): McpToolSet => ({
        list: () => [],
        call: async (_name, args) => {
          calls.push({ principal: context.principal?.subject, args });
          return { result: await answer(args) };
        },
      });
      const principalOf = (caller: string) => {
        const { subject } = mcpTaskCallerOf(caller);
        return subject ? { subject, permissions: [] } : null;
      };
      const created = await store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: { format: 'csv' } });
      // A restart: the worker opens the set again, over another connection.
      const restarted = new SqlMcpTaskStore(await backend.another(), { tools });
      const runner = mcpTaskRunner({ tasks: restarted, tools: bridge, principalOf });
      await runner.handle({ taskId: (await restarted.load(created.taskId))!.key, action: 'start' });
      expect(calls).toEqual([{ principal: 'user:alice', args: { format: 'csv' } }]);
      const done = await store.get(alice, created.taskId);
      expect(done?.status).toBe('completed');
      expect((done?.result as { structuredContent?: unknown })?.structuredContent).toEqual({ rows: 42, format: 'csv' });
      // A repeat of the message finds the task done and runs nothing.
      await runner.handle({ taskId: (await store.load(created.taskId))!.key, action: 'start' });
      expect(calls).toHaveLength(1);

      // A call that throws fails the task.
      answer = async () => {
        throw new Error('the export broke');
      };
      const failing = await store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: { format: 'xml' } });
      await runner.handle({ taskId: (await store.load(failing.taskId))!.key, action: 'start' });
      const failed = await store.get(alice, failing.taskId);
      expect(failed?.status).toBe('failed');
      expect(failed?.error).toEqual({ code: -32603, message: 'the export broke' });

      // A task cancelled while its call runs keeps its cancellation, and the call's request is aborted.
      let aborted = false;
      const slow = mcpTaskRunner({
        tasks: restarted,
        principalOf,
        checkIntervalMs: 20,
        tools: context => ({
          list: () => [],
          call: () =>
            new Promise(resolve => {
              context.request?.signal.addEventListener('abort', () => {
                aborted = true;
                resolve({ result: { late: true } });
              });
            }),
        }),
      });
      const cancelling = await store.create({ caller: alice, callerPrincipal: alicePrincipal, tool: 'export.run', args: { format: 'pdf' } });
      const running = slow.handle({ taskId: (await store.load(cancelling.taskId))!.key, action: 'start' });
      await new Promise(resolve => setTimeout(resolve, 30));
      await store.cancel(alice, cancelling.taskId);
      await running;
      expect(aborted).toBe(true);
      expect((await store.get(alice, cancelling.taskId))?.status).toBe('cancelled');
    });

    test('a stream on one replica wakes on the other’s publish, with no polling', async () => {
      const hub = createSubscriptionHub();
      const db = await backend.fresh();
      let listener: { close(): Promise<void> } | undefined;
      let writer: SqlMcpEventStore;
      if (backend.name === 'postgres') {
        const pg = createPostgresSubscriptionListener({ url: backend.url!() }, hub, { onError: () => {} });
        await pg.start();
        listener = pg;
        writer = new SqlMcpEventStore(await backend.another(), { definitions });
      } else {
        // In one process a SQLite file's commits come through the hub.
        attachSqliteSubscriptions(db as SqliteDatabase, hub);
        writer = new SqlMcpEventStore(db, { definitions });
      }
      try {
        const reader = new SqlMcpEventStore(db, { definitions, subscriptions: hub, wakeIntervalMs: 60_000 });
        const controller = new AbortController();
        const stream = reader.stream(alice, { name: 'ticket.changed', cursor: null }, controller.signal);
        const first = firstWithin(stream, 5_000);
        await new Promise(resolve => setTimeout(resolve, 100));
        const published = await writer.publish('ticket.changed', { id: 't1', status: 'open' });
        const got = await first;
        controller.abort();
        expect(got?.eventId).toBe(published.eventId);
        expect(got?.eventId).toMatch(/^evt_[0-9a-f]{32}$/);
        expect(got?.cursor).toBe('1');
        reader.close();
      } finally {
        await listener?.close();
      }
    });

    test('poll keeps to the subjects a reader may see and truncates a cursor past the retention', async () => {
      let now = Date.parse('2026-07-28T00:00:00.000Z');
      const store = new SqlMcpEventStore(await backend.fresh(), {
        definitions,
        now: () => now,
        retentionSeconds: { 'ticket.changed': 60 },
        authorizeSubject: (caller, subject) => subject.subjectTable === 'Ticket' && (subject.subjectKey === 't1' || caller === alice),
      });
      await store.publish('ticket.changed', { id: 't1' }, { subjectTable: 'Ticket', subjectKey: 't1' });
      await store.publish('ticket.changed', { id: 't2' }, { subjectTable: 'Ticket', subjectKey: 't2' });
      expect((await store.poll('bob', { name: 'ticket.changed', cursor: '0' })).events.map(e => e.data)).toEqual([{ id: 't1' }]);
      expect((await store.poll(alice, { name: 'ticket.changed', cursor: '0' })).events.map(e => e.data)).toEqual([{ id: 't1' }, { id: 't2' }]);
      now += 61_000;
      await store.publish('ticket.changed', { id: 't3' }, { subjectTable: 'Ticket', subjectKey: 't3' });
      const page = await store.poll(alice, { name: 'ticket.changed', cursor: '1' });
      expect(page.truncated).toBe(true);
      expect(page.events.map(e => e.cursor)).toEqual(['3']);
      // The newest occurrence stays past its retention, so seqs never start again.
      now += 3_600_000;
      expect(await store.prune()).toBe(0);
      const next = await store.publish('ticket.changed', { id: 't4' });
      expect(next.cursor).toBe('4');
      expect((await store.poll(alice, { name: 'ticket.changed', cursor: null })).cursor).toBe('4');
    });

    test('a subscription is its caller’s, its secret sealed at rest', async () => {
      const db = await backend.fresh();
      const store = new SqlMcpEventStore(db, { definitions, fieldKeys: backend.fieldKeys });
      const sub = await store.subscribe(alice, { name: 'ticket.changed', callbackUrl: 'https://hooks.example.com/e', secret: 'whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw' });
      expect(sub.subscriptionId).toMatch(/^sub_[0-9a-f]{32}$/);
      const id = sub.subscriptionId.slice(4).replace(/^(.{8})(.{4})(.{4})(.{4})(.{12})$/, '$1-$2-$3-$4-$5');
      const rows =
        backend.name === 'postgres'
          ? ((await (db as { query(config: { text: string; values: unknown[] }): Promise<{ rows: Record<string, unknown>[] }> }).query({ text: 'SELECT secret FROM mcp_event_subscription', values: [] })).rows)
          : (await (db as SqliteDatabase).prepare('SELECT secret FROM mcp_event_subscription').all<Record<string, unknown>>()).results;
      const envelope = String(rows[0]!.secret);
      expect(envelope.startsWith('v1:')).toBe(true);
      expect(parseFieldKeys(backend.fieldKeys).open({ table: 'McpEventSubscription', field: 'secret', row: id }, envelope)).toBe('whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw');
      expect((await store.unsubscribe('bob', sub.subscriptionId)).unsubscribed).toBe(false);
      expect((await store.unsubscribe(alice, sub.subscriptionId)).unsubscribed).toBe(true);
      // Without the keys a subscription is refused rather than kept in the clear.
      const keyless = new SqlMcpEventStore(db, { definitions });
      await expect(keyless.subscribe(alice, { name: 'ticket.changed', callbackUrl: 'https://hooks.example.com/e', secret: 'a secret of sixteen' })).rejects.toThrow('encryption keys');
    });
  });
}
