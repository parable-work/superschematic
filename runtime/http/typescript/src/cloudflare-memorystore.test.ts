import { Database } from 'bun:sqlite';
import { describe, expect, mock, setSystemTime, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import {
  Channel,
  jsonCodec,
  Key,
  MAX_MESSAGE_BYTES,
  MemberSet,
  MemoryStoreNameError,
  MemoryStoreUnavailableError,
  memoryStoreConfirmationStore,
  type MeterProvider,
  type Ref,
} from './index';
import { McpConfirmations } from './mcp';
import {
  METRIC_CONNECTION_UP,
  METRIC_DECODE_FAILURE,
  METRIC_KEY,
  METRIC_PUBLISH,
  METRIC_RECEIVE,
  OP_ADD,
  OP_CLAIM,
  OP_COUNT,
  OP_DELETE,
  OP_INCREMENT,
  OP_MEMBERS,
  OP_REMOVE,
  OUTCOME_OK,
  OUTCOME_TOO_LARGE,
  OUTCOME_UNAVAILABLE,
} from './memorystore-metrics';
import {
  isDurableObjectNamespace,
  MemoryStoreObject,
  openDurableObjectMemoryStore,
  type DurableObjectNamespaceBinding,
  type DurableObjectState,
} from './cloudflare-memorystore';

/*
Tests for the Cloudflare Workers Durable Object MemoryStore runtime (D75, #652)
using real in-memory bun:sqlite databases behind a DurableObjectState/Namespace
harness so every SQL statement, TTL expiration, alarm(), SSE pub/sub fan-out,
single-use MCP confirmation claim, and D75 OTel metric runs end to end.
*/

/** What the harness drives of a Durable Object: the runtime's class, or the module the cloudflare extension deploys. */
type StoreObject = Pick<MemoryStoreObject, 'fetch' | 'alarm'>;

interface HarnessInstance {
  readonly obj: StoreObject;
  readonly db: Database;
  getAlarm(): number | null;
}

function createDurableObjectHarness(
  now: () => number,
  make: (state: DurableObjectState) => StoreObject = state => new MemoryStoreObject(state, {}, { now })
): {
  readonly namespace: DurableObjectNamespaceBinding;
  readonly instances: Map<string, HarnessInstance>;
  close(): void;
} {
  const instances = new Map<string, HarnessInstance>();

  function getOrCreate(name: string): HarnessInstance {
    const existing = instances.get(name);
    if (existing) return existing;
    const db = new Database(':memory:');
    let alarmAt: number | null = null;
    const state: DurableObjectState = {
      storage: {
        sql: {
          exec<T = Record<string, unknown>>(query: string, ...bindings: unknown[]) {
            const stmt = db.query(query);
            const isSelect = /^\s*SELECT\b/i.test(query);
            const rows = isSelect ? (stmt.all(...(bindings as any[])) as T[]) : (stmt.run(...(bindings as any[])), [] as T[]);
            return { toArray: () => rows };
          },
        },
        getAlarm: async () => alarmAt,
        setAlarm: async scheduledTime => {
          alarmAt = scheduledTime instanceof Date ? scheduledTime.getTime() : scheduledTime;
        },
      },
      blockConcurrencyWhile: async fn => fn(),
    };
    const obj = make(state);
    const entry: HarnessInstance = { obj, db, getAlarm: () => alarmAt };
    instances.set(name, entry);
    return entry;
  }

  const namespace: DurableObjectNamespaceBinding = {
    idFromName: name => name,
    get: id => ({
      fetch: (input, init) => {
        const req = input instanceof Request ? input : new Request(input, init);
        return getOrCreate(String(id)).obj.fetch(req);
      },
    }),
  };

  return {
    namespace,
    instances,
    close() {
      for (const inst of instances.values()) {
        inst.db.close();
      }
      instances.clear();
    },
  };
}

function createRecordingMeterProvider() {
  const counters = new Map<string, { value: number; attrs: Record<string, string> }[]>();
  const gauges = new Map<string, Set<(result: { observe(v: number, attrs?: Record<string, string>): void }) => void>>();

  const provider: MeterProvider = {
    getMeter: () => ({
      createCounter: name => ({
        add: (value, attrs = {}) => {
          let list = counters.get(name);
          if (!list) {
            list = [];
            counters.set(name, list);
          }
          list.push({ value, attrs: attrs as Record<string, string> });
        },
      }),
      createObservableGauge: name => {
        let callbacks = gauges.get(name);
        if (!callbacks) {
          callbacks = new Set();
          gauges.set(name, callbacks);
        }
        return {
          addCallback: cb => callbacks!.add(cb as any),
          removeCallback: cb => callbacks!.delete(cb as any),
        };
      },
    }),
  };

  const sum = (name: string, match: Record<string, string>): number =>
    (counters.get(name) ?? [])
      .filter(entry => Object.entries(match).every(([k, v]) => entry.attrs[k] === v))
      .reduce((acc, entry) => acc + entry.value, 0);

  const gaugeValue = (name: string, store: string): number | undefined => {
    let found: number | undefined;
    for (const cb of gauges.get(name) ?? []) {
      cb({
        observe: (v, attrs) => {
          if (attrs?.store === store) found = v;
        },
      });
    }
    return found;
  };

  return { provider, sum, gaugeValue };
}

const ref = (name: string): Ref => ({ declaration: name.split(':')[0]!, name });
const conn = {
  store: 'shop-cache',
  durableObject: { binding: 'SHOP_CACHE_MEMORY_STORE', className: 'MemoryStoreObject', scriptName: 'acme-staging-shop-cache' },
};

describe('Cloudflare Durable Object MemoryStore (#652)', () => {
  test('isDurableObjectNamespace recognizes DO bindings and rejects plain values', () => {
    const h = createDurableObjectHarness(() => 1_000);
    expect(isDurableObjectNamespace(h.namespace)).toBe(true);
    expect(isDurableObjectNamespace(null)).toBe(false);
    expect(isDurableObjectNamespace({})).toBe(false);
    expect(isDurableObjectNamespace({ idFromName: () => 'x' })).toBe(false);
    h.close();
  });

  test('increment preserves initial-write TTL, count returns live value, and expiry resets', async () => {
    let now = 10_000;
    const h = createDurableObjectHarness(() => now);
    const store = openDurableObjectMemoryStore(h.namespace, conn);
    try {
      const counter = ref('views:p1');
      expect(await store.count(counter)).toBe(0);
      expect(await store.increment(counter, 5_000)).toBe(1);
      expect(h.instances.get('shop-cache:views:p1')?.getAlarm()).toBe(15_000);

      // Subsequent increment within window keeps original expiry (15_000), does not extend to 17_000.
      now = 12_000;
      expect(await store.increment(counter, 5_000)).toBe(2);
      expect(await store.count(counter)).toBe(2);
      expect(h.instances.get('shop-cache:views:p1')?.getAlarm()).toBe(15_000);

      // Once expired, count returns 0 and next increment resets to 1 with new expiry.
      now = 15_000;
      expect(await store.count(counter)).toBe(0);
      expect(await store.increment(counter, 5_000)).toBe(1);
      expect(h.instances.get('shop-cache:views:p1')?.getAlarm()).toBe(20_000);
    } finally {
      await store.close();
      h.close();
    }
  });

  test('claim is single-use until TTL expiry or delete, and backs cross-isolate MCP confirmations', async () => {
    let now = 1_800_000_000_000;
    const h = createDurableObjectHarness(() => now);
    // Two separate isolate MemoryStore handles sharing the same DO namespace.
    const isolateA = openDurableObjectMemoryStore(h.namespace, conn);
    const isolateB = openDurableObjectMemoryStore(h.namespace, conn);
    try {
      const lock = ref('receipt:o1');
      expect(await isolateA.claim(lock, 10_000)).toBe(true);
      expect(await isolateB.claim(lock, 10_000)).toBe(false);
      await isolateB.delete(lock);
      expect(await isolateA.claim(lock, 10_000)).toBe(true);

      // Expiry allows re-claim.
      now += 10_000;
      expect(await isolateB.claim(lock, 10_000)).toBe(true);

      // Cross-isolate MCP confirmation store (mint on A, redeem on B, replay refused on A, release allows retry).
      const key = 'k'.repeat(32);
      const binding = { tool: 'delete_order', caller: '["ada",null]', args: { id: 'o1' } };
      const confA = new McpConfirmations({ key, scope: 'orders', now: () => now, store: memoryStoreConfirmationStore(isolateA, 'orders') });
      const confB = new McpConfirmations({ key, scope: 'orders', now: () => now, store: memoryStoreConfirmationStore(isolateB, 'orders') });
      const { token } = await confA.mint('token', binding);
      expect(await confB.redeem(token, 'token', binding)).toBeUndefined();
      expect(await confA.redeem(token, 'token', binding)).toBe('used');
      // Release frees the claim across isolates (#675 + #652).
      await confB.release(token);
      expect(await confA.redeem(token, 'token', binding)).toBeUndefined();
    } finally {
      await isolateA.close();
      await isolateB.close();
      h.close();
    }
  });

  test('alarm() purges expired rows from SQLite and reschedules for the earliest remaining expiry', async () => {
    let now = 1_000;
    const h = createDurableObjectHarness(() => now);
    const store = openDurableObjectMemoryStore(h.namespace, conn);
    try {
      // Use direct shard fetch with two keys inside one DO to exercise multi-row alarm cleanup.
      const stub = h.namespace.get(h.namespace.idFromName('shared-shard'));
      await stub.fetch('https://memorystore.internal/increment', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ key: 'k-soon', ttlMs: 1_000 }),
      });
      await stub.fetch('https://memorystore.internal/claim', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ key: 'k-later', ttlMs: 5_000 }),
      });
      const inst = h.instances.get('shared-shard')!;
      expect(inst.getAlarm()).toBe(2_000);

      // Fire alarm at t=2_000: k-soon purged, alarm rescheduled to k-later's 6_000.
      now = 2_000;
      await inst.obj.alarm();
      expect(inst.db.query('SELECT key FROM ms_counters').all()).toEqual([]);
      expect(inst.db.query('SELECT key FROM ms_claims').all()).toEqual([{ key: 'k-later' }]);
      expect(inst.getAlarm()).toBe(6_000);

      // Fire alarm at t=6_000: k-later purged too.
      now = 6_000;
      await inst.obj.alarm();
      expect(inst.db.query('SELECT key FROM ms_claims').all()).toEqual([]);
    } finally {
      await store.close();
      h.close();
    }
  });

  // The sets of the shared vectors, which each runtime's in-process store
  // runs, on the Durable Object: its SQLite answers every read alike (#1036).
  const sets = (
    JSON.parse(readFileSync(fileURLToPath(new URL('../../testdata/memorystore_parity.json', import.meta.url)), 'utf8')) as {
      sets: {
        name: string;
        ttlMs: number;
        maxMembers: number;
        steps: { atMs: number; op: string; member?: string; maxMembers?: number; refused?: boolean; want?: string[] }[];
      }[];
    }
  ).sets;
  for (const v of sets) {
    test(`a set, by the shared vectors: ${v.name}`, async () => {
      let now = 0;
      const h = createDurableObjectHarness(() => now);
      const store = openDurableObjectMemoryStore(h.namespace, conn);
      try {
        const at = ref('page-viewers:p1');
        const set = new MemberSet(at, v.ttlMs, v.maxMembers);
        for (const [i, step] of v.steps.entries()) {
          now = step.atMs;
          const where = `step ${i}, ${step.op}`;
          if (step.op === 'add' || step.op === 'remove') {
            const call = step.op === 'add' ? set.add(store, step.member!) : set.remove(store, step.member!);
            if (step.refused) await expect(call, where).rejects.toBeInstanceOf(MemoryStoreNameError);
            else await call;
            const held = h.instances.get('shop-cache:page-viewers:p1')?.db.query('SELECT COUNT(*) AS n FROM ms_set_members').get() as { n: number } | undefined;
            expect(held?.n ?? 0, where).toBeLessThanOrEqual(v.maxMembers);
          } else if (step.op === 'delete') {
            await set.delete(store);
          } else {
            const reader = step.maxMembers === undefined ? set : new MemberSet(at, v.ttlMs, step.maxMembers);
            expect(await reader.members(store), where).toEqual(step.want!);
          }
        }
      } finally {
        await store.close();
        h.close();
      }
    });
  }

  test('a set is shared across isolates, its alarm purges expired members, and the object refuses what the client would', async () => {
    let now = 50_000;
    const h = createDurableObjectHarness(() => now);
    const isolateA = openDurableObjectMemoryStore(h.namespace, conn);
    const isolateB = openDurableObjectMemoryStore(h.namespace, conn);
    try {
      const viewers = new MemberSet(ref('page-viewers:p1'), 5_000, 8);
      await viewers.add(isolateA, 'ada');
      const inst = h.instances.get('shop-cache:page-viewers:p1')!;
      expect(inst.getAlarm()).toBe(55_000);
      now = 52_000;
      await viewers.add(isolateB, 'bob');
      expect(await viewers.members(isolateA)).toEqual(['ada', 'bob']);
      expect(inst.getAlarm()).toBe(55_000);

      // The alarm at ada's expiry purges her row and waits for bob's.
      now = 55_000;
      expect(await viewers.members(isolateB)).toEqual(['bob']);
      expect(inst.db.query('SELECT member FROM ms_set_members ORDER BY member').all()).toEqual([{ member: 'ada' }, { member: 'bob' }]);
      await inst.obj.alarm();
      expect(inst.db.query('SELECT member FROM ms_set_members').all()).toEqual([{ member: 'bob' }]);
      expect(inst.getAlarm()).toBe(57_000);

      await viewers.remove(isolateA, 'bob');
      expect(await viewers.members(isolateB)).toEqual([]);
      await viewers.add(isolateB, 'cy');
      await viewers.delete(isolateA);
      expect(inst.db.query('SELECT member FROM ms_set_members').all()).toEqual([]);

      // The object checks a request as the client does.
      const post = (path: string, body: unknown) =>
        inst.obj.fetch(new Request(`https://memorystore.internal${path}`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) }));
      const key = 'shop-cache:page-viewers:p1';
      for (const body of [
        { key, member: 'a:b', ttlMs: 5_000, maxMembers: 8 },
        { key, member: '', ttlMs: 5_000, maxMembers: 8 },
        { key, member: 'ada', ttlMs: 0, maxMembers: 8 },
        { key, member: 'ada', ttlMs: 5_000, maxMembers: 0 },
        { key, member: 'ada', ttlMs: 5_000, maxMembers: 1025 },
        { key, member: 'ada', ttlMs: 5_000 },
        { key: '', member: 'ada', ttlMs: 5_000, maxMembers: 8 },
      ]) {
        expect((await post('/set-add', body)).status).toBe(400);
      }
      expect((await post('/set-remove', { key, member: 'a*b' })).status).toBe(400);
      expect((await post('/set-members', { key, maxMembers: 0 })).status).toBe(400);
      expect(inst.db.query('SELECT member FROM ms_set_members').all()).toEqual([]);
    } finally {
      await isolateA.close();
      await isolateB.close();
      h.close();
    }
  });

  // The module the cloudflare extension deploys is this class's twin, written
  // by hand in JavaScript over cloudflare:workers. It runs here over the same
  // SQLite, its clock the system's, which the test sets.
  test('the deployed module (extensions/cloudflare/memorystore-object.js) answers every set of the shared vectors', async () => {
    mock.module('cloudflare:workers', () => ({
      DurableObject: class {
        constructor(
          readonly ctx: DurableObjectState,
          readonly env: unknown
        ) {}
      },
    }));
    const deployed = (await import('../../../../extensions/cloudflare/memorystore-object.js')) as {
      MemoryStoreObject: new (ctx: DurableObjectState, env: unknown) => StoreObject;
    };
    try {
      for (const v of sets) {
        const h = createDurableObjectHarness(Date.now, state => new deployed.MemoryStoreObject(state, {}));
        const store = openDurableObjectMemoryStore(h.namespace, conn);
        try {
          const at = ref('page-viewers:p1');
          const set = new MemberSet(at, v.ttlMs, v.maxMembers);
          for (const [i, step] of v.steps.entries()) {
            setSystemTime(new Date(step.atMs));
            const where = `${v.name}: step ${i}, ${step.op}`;
            if (step.op === 'add' || step.op === 'remove') {
              const call = step.op === 'add' ? set.add(store, step.member!) : set.remove(store, step.member!);
              if (step.refused) await expect(call, where).rejects.toBeInstanceOf(MemoryStoreNameError);
              else await call;
              const held = h.instances.get('shop-cache:page-viewers:p1')?.db.query('SELECT COUNT(*) AS n FROM ms_set_members').get() as { n: number } | undefined;
              expect(held?.n ?? 0, where).toBeLessThanOrEqual(v.maxMembers);
            } else if (step.op === 'delete') {
              await set.delete(store);
            } else {
              const reader = step.maxMembers === undefined ? set : new MemberSet(at, v.ttlMs, step.maxMembers);
              expect(await reader.members(store), where).toEqual(step.want!);
            }
          }
        } finally {
          await store.close();
          h.close();
        }
      }

      // It refuses what the runtime's class refuses, and its alarm purges a set's expired members.
      setSystemTime(new Date(50_000));
      const h = createDurableObjectHarness(Date.now, state => new deployed.MemoryStoreObject(state, {}));
      const store = openDurableObjectMemoryStore(h.namespace, conn);
      try {
        const viewers = new MemberSet(ref('page-viewers:p1'), 5_000, 8);
        await viewers.add(store, 'ada');
        const inst = h.instances.get('shop-cache:page-viewers:p1')!;
        expect(inst.getAlarm()).toBe(55_000);
        const post = (path: string, body: unknown) =>
          inst.obj.fetch(new Request(`https://memorystore.internal${path}`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) }));
        const key = 'shop-cache:page-viewers:p1';
        for (const body of [
          { key, member: 'a:b', ttlMs: 5_000, maxMembers: 8 },
          { key, member: '', ttlMs: 5_000, maxMembers: 8 },
          { key, member: 7, ttlMs: 5_000, maxMembers: 8 },
          { key, member: 'm'.repeat(129), ttlMs: 5_000, maxMembers: 8 },
          { key, member: 'ada', ttlMs: 0, maxMembers: 8 },
          { key, member: 'ada', ttlMs: 5_000, maxMembers: 0 },
          { key, member: 'ada', ttlMs: 5_000, maxMembers: 1025 },
          { key, member: 'ada', ttlMs: 5_000 },
        ]) {
          expect((await post('/set-add', body)).status).toBe(400);
        }
        expect((await post('/set-remove', { key, member: 'a*b' })).status).toBe(400);
        expect((await post('/set-members', { key, maxMembers: 0 })).status).toBe(400);
        setSystemTime(new Date(55_000));
        await inst.obj.alarm();
        expect(inst.db.query('SELECT member FROM ms_set_members').all()).toEqual([]);
      } finally {
        await store.close();
        h.close();
      }
    } finally {
      setSystemTime();
    }
  });

  test('set operations record add, remove and members by declaration alone, and a closed store refuses them', async () => {
    const h = createDurableObjectHarness(() => 1_000);
    const { provider, sum } = createRecordingMeterProvider();
    const store = openDurableObjectMemoryStore(h.namespace, conn, { meterProvider: provider });
    const viewers = new MemberSet(ref('page-viewers:p1'), 5_000, 8);
    try {
      await viewers.add(store, 'ada');
      await viewers.remove(store, 'ada');
      expect(await viewers.members(store)).toEqual([]);
      const attrs = { store: 'shop-cache', declaration: 'page-viewers', outcome: OUTCOME_OK };
      expect(sum(METRIC_KEY, { ...attrs, op: OP_ADD })).toBe(1);
      expect(sum(METRIC_KEY, { ...attrs, op: OP_REMOVE })).toBe(1);
      expect(sum(METRIC_KEY, { ...attrs, op: OP_MEMBERS })).toBe(1);
    } finally {
      await store.close();
      h.close();
    }
    await expect(viewers.add(store, 'ada')).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    await expect(viewers.remove(store, 'ada')).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    await expect(viewers.members(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    expect(sum(METRIC_KEY, { store: 'shop-cache', declaration: 'page-viewers', outcome: OUTCOME_UNAVAILABLE })).toBe(3);
  });

  test('publish and subscribe deliver messages over SSE across isolates and unsubscribe cleanly', async () => {
    const h = createDurableObjectHarness(() => 1_000);
    const publisher = openDurableObjectMemoryStore(h.namespace, conn);
    const subscriber = openDurableObjectMemoryStore(h.namespace, conn);
    try {
      const channel = ref('stock:p1');
      const received: string[] = [];
      let resolveTwo!: () => void;
      const gotTwo = new Promise<void>(resolve => {
        resolveTwo = resolve;
      });
      const sub = await subscriber.subscribe(channel, data => {
        received.push(new TextDecoder().decode(data));
        if (received.length === 2) resolveTwo();
      });
      await publisher.publish(channel, new TextEncoder().encode('first'));
      await publisher.publish(channel, new TextEncoder().encode('second'));
      await gotTwo;
      await sub.unsubscribe();
      await publisher.publish(channel, new TextEncoder().encode('after-unsub'));
      await new Promise(r => setTimeout(r, 20));
      expect(received).toEqual(['first', 'second']);
    } finally {
      await publisher.close();
      await subscriber.close();
      h.close();
    }
  });

  test('records all five D75 OTel metrics and marks closed store unavailable', async () => {
    const h = createDurableObjectHarness(() => 1_000);
    const metrics = createRecordingMeterProvider();
    const store = openDurableObjectMemoryStore(h.namespace, conn, { meterProvider: metrics.provider });
    try {
      expect(metrics.gaugeValue(METRIC_CONNECTION_UP, 'shop-cache')).toBe(1);

      const views = new Key(ref('views:p1'), 60_000);
      const lock = new Key(ref('lock:o1'), 60_000);
      expect(await views.increment(store)).toBe(1);
      expect(await views.count(store)).toBe(1);
      expect(await lock.claim(store)).toBe(true);
      await lock.delete(store);

      const channel = new Channel(
        ref('events:p1'),
        jsonCodec(v => {
          if (typeof v !== 'object' || v === null || typeof (v as { n?: unknown }).n !== 'number') {
            throw new Error('bad payload');
          }
          return v as { n: number };
        })
      );
      const decoded: number[] = [];
      let doneDecode!: () => void;
      const decodeDone = new Promise<void>(r => {
        doneDecode = r;
      });
      const sub = await channel.subscribe(store, msg => {
        decoded.push(msg.n);
        if (decoded.length === 1) doneDecode();
      });
      await channel.publish(store, { n: 42 });
      await decodeDone;
      // Publish malformed payload to exercise decodeFailure metric.
      await store.publish(channel.ref, new TextEncoder().encode('{"wrong":true}'));
      // Wait briefly for SSE delivery & decode failure callback.
      await new Promise(r => setTimeout(r, 20));
      await sub.unsubscribe();

      // Oversized message rejected with RangeError and records too_large.
      await expect(store.publish(channel.ref, new Uint8Array(MAX_MESSAGE_BYTES + 1))).rejects.toBeInstanceOf(RangeError);

      expect(metrics.sum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', op: OP_INCREMENT, outcome: OUTCOME_OK })).toBe(1);
      expect(metrics.sum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', op: OP_COUNT, outcome: OUTCOME_OK })).toBe(1);
      expect(metrics.sum(METRIC_KEY, { store: 'shop-cache', declaration: 'lock', op: OP_CLAIM, outcome: OUTCOME_OK })).toBe(1);
      expect(metrics.sum(METRIC_KEY, { store: 'shop-cache', declaration: 'lock', op: OP_DELETE, outcome: OUTCOME_OK })).toBe(1);
      expect(metrics.sum(METRIC_PUBLISH, { store: 'shop-cache', declaration: 'events', outcome: OUTCOME_OK })).toBe(2);
      expect(metrics.sum(METRIC_PUBLISH, { store: 'shop-cache', declaration: 'events', outcome: OUTCOME_TOO_LARGE })).toBe(1);
      expect(metrics.sum(METRIC_RECEIVE, { store: 'shop-cache', declaration: 'events' })).toBe(2);
      expect(metrics.sum(METRIC_DECODE_FAILURE, { store: 'shop-cache', declaration: 'events' })).toBe(1);

      await store.close();
      expect(store.available()).toBe(false);
      expect(metrics.gaugeValue(METRIC_CONNECTION_UP, 'shop-cache')).toBeUndefined();
      await expect(store.count(views.ref)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      expect(metrics.sum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', op: OP_COUNT, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
    } finally {
      await store.close();
      h.close();
    }
  });
});
