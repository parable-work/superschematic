// The asynchronous stores (D117, #590): the development layout on D1
// (./d1) and in a Postgres schema (./postgres), held as SqliteStore is in
// test/store.test.ts and test/session.test.ts. rules-dev's store session
// answers as the Rust host's does over each; a unit whose fence does not
// hold applies nothing, a create of an id the table holds is refused as a
// conflict, and a shared table's row is held to its version; the host runs
// its queues after each request and a deadline when it falls due. On D1,
// whose reads run outside the batch that writes, a request whose read
// another writer moved before its batch runs again; on Postgres, a
// request's transaction holds the schema's advisory lock, so a second
// store's request waits for the first's to end.
//
// The Postgres tests run on SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, each
// store in a schema of its own, dropped after; without it they say so and
// pass.
import { afterAll, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { D1Store } from '../dist/d1.js';
import { openDev as openD1Dev } from '../dist/d1.js';
import { AsyncDev, MemoryStore, RefusalError, serveAsync, type AsyncStore, type Caller, type HandlerRequest, type StoreRead, type StoreWrite, type Unit } from '../dist/index.js';
import { connectPostgres, PostgresStore } from '../dist/postgres.js';
import { checkout, d1, handler, postgresUrl, schemaName, scratch } from './support.ts';

const HOUR = 3_600_000;
const caller: Caller = { subject: 'alice', permissions: ['orders'] };
const files = scratch('async-stores');
const opened: PostgresStore[] = [];
afterAll(async () => {
  for (const store of opened) {
    await store.dropSchema();
    await store.close();
  }
  files.remove();
});

if (postgresUrl === undefined) {
  console.warn('SUPERSCHEMATIC_RULES_TEST_DATABASE_URL is not set, so the Postgres store is not tested');
}

async function postgres(schema = schemaName('store')): Promise<PostgresStore> {
  const store = await PostgresStore.open(await connectPostgres(postgresUrl!), schema, handler.layout());
  opened.push(store);
  return store;
}

/** The stores under test, each made fresh: the stores ./d1 and ./postgres open, and MemoryStore. */
const stores: [string, () => Promise<AsyncStore>][] = [
  ['MemoryStore', async () => new MemoryStore()],
  ['D1 in memory', () => D1Store.open(d1(), handler.layout())],
  ['D1 in a file', () => D1Store.open(d1(join(files.dir, `d1-${Math.random()}.db`)), handler.layout())],
  ...(postgresUrl === undefined ? [] : [['Postgres', () => postgres()] as [string, () => Promise<AsyncStore>]]),
];

interface Session {
  caller: Caller;
  now: number;
  steps: { request: HandlerRequest; context: { request: string; id: string }; answer: unknown }[];
}

const session = JSON.parse(readFileSync(join(checkout, 'runtime/engine/testdata/rules-dev/session.json'), 'utf8')) as Session;

const parsed = async (store: AsyncStore, request: StoreRead) => JSON.parse(((await store.read(request)) as { text: string }).text) as Record<string, any>;

for (const [name, open] of stores) {
  test(`the store session answers as the Rust host's over ${name}`, async () => {
    const store = await open();
    for (const [n, step] of session.steps.entries()) {
      const outcome = await serveAsync(handler, store, step.request, { caller: session.caller, now: session.now, ...step.context });
      const answer: unknown = outcome.ok ? { ok: outcome.response } : { refused: outcome.refusal };
      expect({ n, answer }).toEqual({ n, answer: step.answer });
    }
  });

  if (name === 'MemoryStore') continue;

  test(`a unit whose fence does not hold applies nothing over ${name}`, async () => {
    const store = await open();
    await store.begin();
    const insert: Unit = { writes: [{ write: 'insert', type: 'Note', id: 'n1', data: { title: 'a' }, owned: {} }] };
    expect(await store.apply(insert)).toBe(true);
    await store.commit();
    await store.begin();
    let again: unknown;
    try {
      await store.apply(insert);
    } catch (error) {
      again = error;
    }
    expect(again).toBeInstanceOf(RefusalError);
    expect((again as RefusalError).refusal).toMatchObject({ code: 'conflict', message: 'Note n1 already exists' });
    const stale: Unit = {
      writes: [
        { write: 'arm', type: 'Note', id: 'n1', useId: 'Timers', name: 'x', at: 5, payload: null },
        { write: 'update', type: 'Note', id: 'n1', expected: 7, data: { title: 'b' }, owned: {} },
      ],
    };
    expect(await store.apply(stale)).toBe(false);
    expect((await parsed(store, { kind: 'row', type: 'Note', id: 'n1' })).row.data.title).toBe('a');
    expect((await parsed(store, { kind: 'armed', type: 'Note', id: 'n1', useId: 'Timers', name: 'x' })).armed).toBeNull();
    // A version that is not the next one moves the publish.
    expect(await store.apply({ writes: [{ write: 'putVersion', type: 'Note', version: 2, document: { name: 'Note' } }] })).toBe(false);
    expect(await store.apply({ writes: [{ write: 'putVersion', type: 'Note', version: 1, document: { name: 'Note' } }] })).toBe(true);
    expect((await parsed(store, { kind: 'live' })).live).toEqual([{ type: 'Note', version: 1, document: { name: 'Note' } }]);
    await store.commit();
  });

  test(`a shared table's row is held to its version over ${name}`, async () => {
    const store = await open();
    const write = (change: Extract<StoreWrite, { write: 'sharedRow' }>['change']): StoreWrite => ({ write: 'sharedRow', type: 'Invoice', useId: 'number', table: 'counts', key: '*', change });
    const held = async () => (await parsed(store, { kind: 'sharedRow', type: 'Invoice', useId: 'number', table: 'counts', key: '*' })).sharedRow;
    await store.begin();
    expect(await held()).toBeNull();
    const insert: Unit = { writes: [write({ kind: 'insert', values: { last: 1, counting: null } })] };
    expect(await store.apply(insert)).toBe(true);
    expect(await held()).toEqual({ key: '*', values: { last: 1 }, version: 1 });
    expect(await store.apply(insert)).toBe(false);
    const update = (expected: number, last: number): Unit => ({ writes: [write({ kind: 'update', expectedVersion: expected, values: { last } })] });
    expect(await store.apply(update(1, 2))).toBe(true);
    const stale: Unit = { writes: [...update(1, 9).writes, { write: 'insert', type: 'Invoice', id: 'i9', data: { title: 'late' }, owned: {} }] };
    expect(await store.apply(stale)).toBe(false);
    expect(await held()).toEqual({ key: '*', values: { last: 2 }, version: 2 });
    expect((await parsed(store, { kind: 'row', type: 'Invoice', id: 'i9' })).row).toBeNull();
    // A row the unit inserts, then updates and deletes, held to the versions the unit leaves.
    const again: Unit = {
      writes: [
        { write: 'sharedRow', type: 'Invoice', useId: 'number', table: 'counts', key: 'b', change: { kind: 'insert', values: { last: 1 } } },
        { write: 'sharedRow', type: 'Invoice', useId: 'number', table: 'counts', key: 'b', change: { kind: 'update', expectedVersion: 1, values: { last: 5 } } },
      ],
    };
    expect(await store.apply(again)).toBe(true);
    expect((await parsed(store, { kind: 'sharedRow', type: 'Invoice', useId: 'number', table: 'counts', key: 'b' })).sharedRow).toEqual({ key: 'b', values: { last: 5 }, version: 2 });
    expect(await store.apply({ writes: [write({ kind: 'delete', expectedVersion: 1 })] })).toBe(false);
    expect(await store.apply({ writes: [write({ kind: 'delete', expectedVersion: 2 })] })).toBe(true);
    expect(await held()).toBeNull();
    expect(await store.apply({ writes: [{ write: 'dropUse', type: 'Invoice', behavior: 'Numbering', useId: 'number' }] })).toBe(true);
    expect((await parsed(store, { kind: 'sharedRow', type: 'Invoice', useId: 'number', table: 'counts', key: 'b' })).sharedRow).toBeNull();
    await store.commit();
  });

  test(`the host runs its queues after each request and a deadline when it falls due over ${name}`, async () => {
    let now = 1_000_000;
    const store = await open();
    const dev = new AsyncDev(handler, store, { clock: () => now });
    await dev.request(caller, { kind: 'define', document: ticket });
    await dev.request(caller, { kind: 'publish', type: 'Ticket' });
    const id = String((await dev.request(caller, { kind: 'create', type: 'Ticket', data: { title: 't' } })).id);
    expect(await store.queued()).toEqual([]);
    now += HOUR;
    // The next request runs the deadline that fell due, after it answers.
    expect((await dev.request(caller, { kind: 'get', type: 'Ticket', id })).status).toBe('open');
    expect((await dev.request(caller, { kind: 'get', type: 'Ticket', id })).status).toBe('closed');
    expect(await store.due(now)).toEqual([]);
    const timers = (await parsed(store, { kind: 'subRows', type: 'Ticket', id, useId: 'Timers', table: 'deadlines' })).subRows;
    expect(timers[0].values.fired).toBe(true);
    // A namespace of its own keeps its rows apart.
    await dev.request(caller, { kind: 'define', document: ticket }, 'team');
    await dev.request(caller, { kind: 'publish', type: 'Ticket' }, 'team');
    await dev.request(caller, { kind: 'create', type: 'Ticket', data: { title: 'u' } }, 'team');
    expect((await dev.request(caller, { kind: 'list', type: 'Ticket' }, 'team')).items.map(row => row.title)).toEqual(['u']);
    expect((await dev.request(caller, { kind: 'list', type: 'Ticket' })).items.map(row => row.title)).toEqual(['t']);
    expect(await store.namespaces!()).toEqual(['default', 'team']);
  });
}

const ticket = {
  name: 'Ticket',
  behaviors: [
    { name: 'Workflow', field: 'status', config: { states: ['open', 'closed'], transitions: [{ from: 'open', to: 'closed' }] } },
    { name: 'Timers', config: { deadlines: { respond: { start: { create: true }, afterMs: HOUR, then: { transition: 'closed' } } } } },
  ],
  fields: [{ name: 'title', typeRef: { name: 'string' } }],
};

test('on D1, a request whose read another writer moved before its batch runs again', async () => {
  const db = d1();
  const dev = await openD1Dev(db, { handler, clock: () => 1_000_000, drain: 'whenAsked' });
  const store = dev.store as D1Store;
  await dev.request(caller, { kind: 'define', document: ticket });
  await dev.request(caller, { kind: 'publish', type: 'Ticket' });
  const id = String((await dev.request(caller, { kind: 'create', type: 'Ticket', data: { title: 'a' } })).id);
  // Another writer renames the row after the request reads it, and its
  // version moves with it: the request's batch finds its read moved.
  let applied = 0;
  let moved = false;
  const racing: AsyncStore = {
    due: now => store.due(now),
    queued: () => store.queued(),
    events: after => store.events(after),
    begin: () => store.begin(),
    commit: () => store.commit(),
    rollback: () => store.rollback(),
    read: async request => {
      const answer = await store.read(request);
      if (!moved && request.kind === 'row') {
        moved = true;
        await db.batch([db.prepare("UPDATE dev_instances SET data = json_set(data, '$.title', 'b'), version = version + 1 WHERE id = ?1").bind(id)]);
      }
      return answer;
    },
    apply: async unit => {
      const done = await store.apply(unit);
      applied++;
      return done;
    },
  };
  const outcome = await serveAsync(handler, racing, { kind: 'operation', type: 'Ticket', id, use: '', operation: 'transition', params: { to: 'closed' } }, { caller, now: 1_000_000, request: 'r1', id: '00000000-0000-4000-8000-000000000001' });
  expect(outcome).toMatchObject({ ok: true, response: { from: 'open', to: 'closed' } });
  expect(applied).toBe(2);
  const row = await dev.request(caller, { kind: 'get', type: 'Ticket', id });
  // The second run read the other writer's title and kept it.
  expect(row).toMatchObject({ title: 'b', status: 'closed' });
});

test("on D1, a fenced read moves the unit even when the unit writes nothing it read", async () => {
  const db = d1();
  const store = await D1Store.open(db, handler.layout());
  store.begin();
  expect(await store.apply({ writes: [{ write: 'insert', type: 'Note', id: 'n1', data: { title: 'a' }, owned: {} }] })).toBe(true);
  store.commit();
  store.begin();
  await store.read({ kind: 'rows', type: 'Note' });
  await db.batch([db.prepare("INSERT INTO dev_instances (namespace, schema, id, version, data, owned) VALUES ('default', 'Note', 'n2', 1, '{}', '{}')")]);
  expect(await store.apply({ writes: [{ write: 'event', type: 'Note', id: 'n1', useId: 'x', kind: 'seen', at: 1, payload: null }] })).toBe(false);
  expect(await store.events(0)).toEqual([]);
  store.rollback();
});

test.skipIf(postgresUrl === undefined)("on Postgres, a request's transaction holds the schema's advisory lock", async () => {
  const schema = schemaName('lock');
  const first = await postgres(schema);
  const second = await postgres(schema);
  await first.begin();
  let entered = false;
  const waiting = (async () => {
    await second.begin();
    entered = true;
    await second.rollback();
  })();
  await new Promise(resolve => setTimeout(resolve, 200));
  expect(entered).toBe(false);
  await first.commit();
  await waiting;
  expect(entered).toBe(true);
});
