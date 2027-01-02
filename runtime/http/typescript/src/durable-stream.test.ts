import { Database } from 'bun:sqlite';
import { describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import {
  DurableStreamObject,
  createDurableObjectStreamBroker,
  createMemoryDurableStreamBroker,
  createMemoryStoreDurableStreamBroker,
  parseDurableStreamCursor,
  type DurableObjectNamespaceLike,
  type DurableObjectStateLike,
  type DurableStreamSnapshot,
} from './durable-stream.js';
import { mountManualOperation } from './hono.js';
import { keepHyperdriveAlive, withHyperdrive } from './hyperdrive.js';
import { InProcessMemoryStore } from './memorystore.js';
import type { OperationSpec } from './operation.js';
import { durableStreamBrokerFrom, WorkersBindingError } from './workers.js';

interface ParsedSse {
  readonly id?: string;
  readonly event?: string;
  readonly data?: unknown;
}

function parseSseFrames(raw: string): ParsedSse[] {
  const frames: ParsedSse[] = [];
  for (const block of raw.split(/\r?\n\r?\n/u)) {
    const trimmed = block.trim();
    if (!trimmed || trimmed.startsWith(':')) continue;
    let id: string | undefined;
    let event: string | undefined;
    const dataLines: string[] = [];
    for (const line of trimmed.split(/\r?\n/u)) {
      if (line.startsWith('id:')) id = line.slice(3).trim();
      else if (line.startsWith('event:')) event = line.slice(6).trim();
      else if (line.startsWith('data:')) dataLines.push(line.slice(5).trim());
    }
    const rawData = dataLines.join('\n');
    let data: unknown = rawData;
    try {
      data = rawData ? JSON.parse(rawData) : undefined;
    } catch {
      // Keep string.
    }
    frames.push({ ...(id !== undefined ? { id } : {}), ...(event !== undefined ? { event } : {}), data });
  }
  return frames;
}

/** Creates an in-memory SQLite-backed DurableObjectStateLike matching Cloudflare DO SQLite storage. */
function createSqliteDoState(): {
  readonly state: DurableObjectStateLike;
  readonly db: Database;
  alarmAt: number | null;
  deletedAll: boolean;
} {
  const db = new Database(':memory:');
  const box = {
    alarmAt: null as number | null,
    deletedAll: false,
    db,
    state: null as unknown as DurableObjectStateLike,
  };
  box.state = {
    storage: {
      sql: {
        exec<T = Record<string, unknown>>(query: string, ...bindings: unknown[]) {
          const trimmed = query.trim();
          // Multi-statement DDL in constructor initialization.
          if (bindings.length === 0 && trimmed.includes(';') && /^CREATE\s+TABLE/iu.test(trimmed)) {
            db.exec(trimmed);
            return { toArray: () => [] as T[] };
          }
          const stmt = db.query(trimmed);
          if (/^(SELECT|PRAGMA|WITH)/iu.test(trimmed)) {
            const rows = stmt.all(...(bindings as any[])) as T[];
            return { toArray: () => rows, one: () => rows[0]! };
          }
          stmt.run(...(bindings as any[]));
          return { toArray: () => [] as T[] };
        },
      },
      async setAlarm(scheduledTime) {
        box.alarmAt = scheduledTime instanceof Date ? scheduledTime.getTime() : scheduledTime;
      },
      async deleteAll() {
        box.deletedAll = true;
        db.exec('DROP TABLE IF EXISTS stream_events; DROP TABLE IF EXISTS stream_meta;');
      },
    },
    async blockConcurrencyWhile<T>(callback: () => Promise<T>): Promise<T> {
      return callback();
    },
  };
  return box;
}

describe('durable resumable streaming turns (#793)', () => {
  test('MemoryDurableStreamBroker: leave-and-come-back runDetached survives client disconnect via waitUntil, replays via Last-Event-ID without gaps, and enforces owner auth', async () => {
    const broker = createMemoryDurableStreamBroker();
    const waitUntilPromises: Promise<unknown>[] = [];
    const alice = { subject: 'user-alice', kind: 'user' as const, permissions: [] };
    const bob = { subject: 'user-bob', kind: 'user' as const, permissions: [] };

    let releaseSecondDelta!: () => void;
    const secondDeltaGate = new Promise<void>(resolve => {
      releaseSecondDelta = resolve;
    });

    // Tab 1 starts a detached streaming turn, receives delta 1, then abruptly disconnects.
    const tab1Abort = new AbortController();
    const tab1Req = new Request('https://app.example/api/chat/turn-1', {
      method: 'POST',
      signal: tab1Abort.signal,
    });
    const tab1Res = await broker.runDetached(
      'turn-1',
      tab1Req,
      async writer => {
        await writer.emit('delta', { text: 'Hello ' });
        await secondDeltaGate;
        // Producer signal must NOT abort just because Tab 1 disconnected!
        expect(writer.signal.aborted).toBe(false);
        await writer.emit('delta', { text: 'world!' });
        await writer.done({ fullText: 'Hello world!' });
      },
      {
        principal: alice,
        waitUntil: p => waitUntilPromises.push(p),
        heartbeatMs: 0,
        maxLifetimeSeconds: 0,
      }
    );

    expect(tab1Res.status).toBe(200);
    expect(tab1Res.headers.get('content-type')).toContain('text/event-stream');
    expect(tab1Res.headers.get('x-stream-id')).toBe('turn-1');
    expect(waitUntilPromises.length).toBe(1);

    const reader1 = tab1Res.body!.getReader();
    const firstChunk = await reader1.read();
    const firstFrames = parseSseFrames(new TextDecoder().decode(firstChunk.value));
    expect(firstFrames).toEqual([{ id: '1', event: 'delta', data: { text: 'Hello ' } }]);

    // Tab 1 closes the browser / disconnects mid-turn.
    tab1Abort.abort();
    await reader1.cancel();

    // Unauthorized user (Bob) cannot attach to Alice's stream (403 fail-closed).
    const bobRes = await broker.subscribe('turn-1', new Request('https://app.example/api/chat/turn-1'), { principal: bob });
    expect(bobRes.status).toBe(403);

    // Tab 2 attaches mid-turn with Last-Event-ID: 1 before delta 2 is emitted.
    const tab2Res = await broker.subscribe(
      'turn-1',
      new Request('https://app.example/api/chat/turn-1', { headers: { 'last-event-id': '1' } }),
      { principal: alice, heartbeatMs: 0, maxLifetimeSeconds: 0 }
    );
    expect(tab2Res.status).toBe(200);

    // Release producer to finish delta 2 + done.
    releaseSecondDelta();
    await Promise.all(waitUntilPromises);

    const tab2Frames = parseSseFrames(await tab2Res.text());
    expect(tab2Frames).toEqual([
      { id: '2', event: 'delta', data: { text: 'world!' } },
      { id: '3', event: 'done', data: { fullText: 'Hello world!' } },
    ]);

    // Late reconnect (Tab 3) after completion replays full missed suffix and closes cleanly.
    const tab3Res = await broker.subscribe('turn-1', new Request('https://app.example/api/chat/turn-1?after=0'), {
      principal: alice,
      heartbeatMs: 0,
      maxLifetimeSeconds: 0,
    });
    expect(parseSseFrames(await tab3Res.text())).toEqual([
      { id: '1', event: 'delta', data: { text: 'Hello ' } },
      { id: '2', event: 'delta', data: { text: 'world!' } },
      { id: '3', event: 'done', data: { fullText: 'Hello world!' } },
    ]);
  });

  test('MemoryStoreDurableStreamBroker pushes live deltas across subscribers over MemoryStore pub/sub', async () => {
    const store = new InProcessMemoryStore('stream-hub');
    const broker = createMemoryStoreDurableStreamBroker(store);
    const alice = { subject: 'user-alice', kind: 'user' as const, permissions: [] };

    await broker.create('turn-ms-1', { owner: alice.subject });
    await broker.append('turn-ms-1', 'delta', { text: 'chunk-1' });

    const sub = await broker.subscribe(
      'turn-ms-1',
      new Request('https://app.example/stream', { headers: { 'last-event-id': '0' } }),
      { principal: alice, heartbeatMs: 0, maxLifetimeSeconds: 0 }
    );
    await broker.append('turn-ms-1', 'delta', { text: 'chunk-2' });
    await broker.complete('turn-ms-1', { ok: true });

    const frames = parseSseFrames(await sub.text());
    expect(frames).toEqual([
      { id: '1', event: 'delta', data: { text: 'chunk-1' } },
      { id: '2', event: 'delta', data: { text: 'chunk-2' } },
      { id: '3', event: 'done', data: { ok: true } },
    ]);
    await store.close();
  });

  test('DurableStreamObject + createDurableObjectStreamBroker: SQLite persistence, live multi-tab push, Last-Event-ID replay after eviction, and alarm() TTL cleanup', async () => {
    const objects = new Map<string, { box: ReturnType<typeof createSqliteDoState>; obj: DurableStreamObject }>();
    const namespace: DurableObjectNamespaceLike = {
      getByName(name: string) {
        let entry = objects.get(name);
        if (!entry) {
          const box = createSqliteDoState();
          const obj = new DurableStreamObject(box.state);
          entry = { box, obj };
          objects.set(name, entry);
        }
        return {
          fetch: (input, init) => entry!.obj.fetch(input instanceof Request ? input : new Request(String(input), init)),
        };
      },
    };

    const broker = durableStreamBrokerFrom({ STREAM_HUB: namespace }, 'STREAM_HUB');
    expect(() => durableStreamBrokerFrom({}, 'MISSING')).toThrow(WorkersBindingError);

    const alice = { subject: 'user-alice', kind: 'user' as const, permissions: [] };
    const bob = { subject: 'user-bob', kind: 'user' as const, permissions: [] };

    await broker.create('do-turn-1', { owner: alice.subject, metadata: { chatId: 'c-1' }, ttlSeconds: 120 });
    expect(objects.get('do-turn-1')!.box.alarmAt).not.toBeNull();

    await broker.append('do-turn-1', 'delta', { text: 'Part 1 ' });

    // Unauthorized subscriber refused before DO subscribe.
    const denied = await broker.subscribe('do-turn-1', new Request('https://app.example/s'), { principal: bob });
    expect(denied.status).toBe(403);

    // Live subscriber receives replay (seq 1) + live push (seq 2, 3) without polling.
    const liveRes = await broker.subscribe('do-turn-1', new Request('https://app.example/s'), {
      principal: alice,
      heartbeatMs: 0,
      maxLifetimeSeconds: 0,
    });
    await broker.append('do-turn-1', 'delta', { text: 'Part 2' });
    await broker.complete('do-turn-1', { total: 2 });

    expect(parseSseFrames(await liveRes.text())).toEqual([
      { id: '1', event: 'delta', data: { text: 'Part 1 ' } },
      { id: '2', event: 'delta', data: { text: 'Part 2' } },
      { id: '3', event: 'done', data: { total: 2 } },
    ]);

    // Simulate Durable Object eviction & fresh rehydration over the same SQLite DB.
    const survivingBox = objects.get('do-turn-1')!.box;
    objects.set('do-turn-1', { box: survivingBox, obj: new DurableStreamObject(survivingBox.state) });

    const reattach = await broker.subscribe(
      'do-turn-1',
      new Request('https://app.example/s', { headers: { 'last-event-id': '1' } }),
      { principal: alice, heartbeatMs: 0, maxLifetimeSeconds: 0 }
    );
    expect(parseSseFrames(await reattach.text())).toEqual([
      { id: '2', event: 'delta', data: { text: 'Part 2' } },
      { id: '3', event: 'done', data: { total: 2 } },
    ]);

    // Expire metadata and invoke alarm() -> deletes all DO SQLite state cleanly.
    survivingBox.db.query("UPDATE stream_meta SET expires_at = '2000-01-01T00:00:00.000Z' WHERE id = 1").run();
    await objects.get('do-turn-1')!.obj.alarm();
    expect(survivingBox.deletedAll).toBe(true);
  });

  test('RequestContext.waitUntil propagates into @manualRouteRegistration handlers and keepHyperdriveAlive defers pool shutdown until detached work finishes', async () => {
    const app = new Hono();
    const spec: OperationSpec = {
      name: 'streamChat',
      namespace: 'chat',
      method: 'POST',
      path: '/api/chat/stream',
      pathParams: [],
      queryParams: [],
      bodyParams: [],
      auth: { public: true, required: false, permissions: [] },
      manual: true,
    };

    const recordedWaitUntil: Promise<unknown>[] = [];
    let detachedFinished = false;
    let releaseDetached!: () => void;
    const detachedGate = new Promise<void>(resolve => {
      releaseDetached = resolve;
    });

    mountManualOperation(
      app,
      spec,
      (_c, ctx) => {
        expect(typeof ctx.waitUntil).toBe('function');
        ctx.waitUntil!(
          detachedGate.then(() => {
            detachedFinished = true;
          })
        );
        return new Response('accepted', { status: 202 });
      },
      {}
    );

    const endPromises: Promise<unknown>[] = [];
    let hyperdriveEnded = false;
    const response = await withHyperdrive(
      async () =>
        app.fetch(new Request('http://local/api/chat/stream', { method: 'POST' }), {
          waitUntil: (promise: Promise<unknown>) => {
            keepHyperdriveAlive(promise);
            recordedWaitUntil.push(promise);
          },
        }),
      promise => {
        endPromises.push(
          promise.then(() => {
            hyperdriveEnded = true;
          })
        );
      }
    );

    expect(response.status).toBe(202);
    expect(recordedWaitUntil.length).toBe(1);
    // Flush microtasks: Hyperdrive scope MUST NOT have ended while detached waitUntil work is still pending.
    await new Promise(resolve => setTimeout(resolve, 15));
    expect(detachedFinished).toBe(false);
    expect(hyperdriveEnded).toBe(false);

    releaseDetached();
    await Promise.all([...recordedWaitUntil, ...endPromises]);
    expect(detachedFinished).toBe(true);
    expect(hyperdriveEnded).toBe(true);

    // Cursor parser sanity check.
    expect(parseDurableStreamCursor(new Request('https://x.test/s', { headers: { 'last-event-id': '42:abc' } }))).toBe(42);
    expect(parseDurableStreamCursor(new Request('https://x.test/s?after=17'))).toBe(17);
  });
});

test('live events during a delayed replay arrive once, including completion', async () => {
  const store = new InProcessMemoryStore('delayed');
  let state: DurableStreamSnapshot | null = null;
  let delay = false;
  const replay = Promise.withResolvers<DurableStreamSnapshot | null>();
  const reading = Promise.withResolvers<void>();
  const broker = createMemoryStoreDurableStreamBroker(store, {
    stateStore: {
      async get() {
        if (!delay) return state;
        delay = false;
        reading.resolve();
        return replay.promise;
      },
      async set(_id, snapshot) { state = snapshot; },
    },
  });
  try {
    await broker.create('delayed');
    await broker.append('delayed', 'delta', { n: 1 });
    const sub = await broker.subscribe('delayed', new Request('https://example.test/'), {
      authorize: () => { delay = true; return true; },
      heartbeatMs: 0,
    });
    await reading.promise;
    await broker.append('delayed', 'delta', { n: 2 });
    const overlapping = state;
    await broker.complete('delayed');
    replay.resolve(overlapping);
    expect(parseSseFrames(await sub.text()).map(event => event.id)).toEqual(['1', '2', '3']);
  } finally {
    await store.close();
  }
});

test('abort while a stream subscription is being established releases it once', async () => {
  const attaching = Promise.withResolvers<void>();
  const finish = Promise.withResolvers<void>();
  const detached = Promise.withResolvers<void>();
  const store = new InProcessMemoryStore('cancel');
  let stops = 0;
  store.subscribe = async () => {
    attaching.resolve();
    await finish.promise;
    return { async unsubscribe() { stops++; detached.resolve(); } };
  };
  try {
    const broker = createMemoryStoreDurableStreamBroker(store);
    await broker.create('cancel');
    const controller = new AbortController();
    const sub = await broker.subscribe('cancel', new Request('https://example.test/', { signal: controller.signal }));
    await attaching.promise;
    controller.abort();
    finish.resolve();
    await detached.promise;
    expect(await sub.text()).toBe('');
    expect(stops).toBe(1);
  } finally {
    await store.close();
  }
});
