import { describe, expect, test } from 'bun:test';
import { Hono } from 'hono';
import type { Principal } from './auth.js';
import { currentCaller } from './caller.js';
import { mountOperation } from './hono.js';
import { InProcessMemoryStore, disabledMemoryStore } from './memorystore.js';
import {
  MultiplexSubscriptionSession,
  type MultiplexOperationEntry,
  type MultiplexSocket,
} from './multiplex.js';
import type { OperationSpec, RequestContext } from './operation.js';
import { forbidden, notFound, unauthorized } from './problem.js';
import { SingleflightCache } from './singleflight.js';
import {
  attachMemoryStoreSubscriptions,
  createSubscriptionHub,
  serveSubscription,
  subscriptionChangesRef,
  type OperationSubscribable,
  type SubscriptionFrame,
} from './subscribe.js';

interface ParsedSseEvent {
  readonly id?: string;
  readonly event: string;
  readonly data: string;
}

class SseReader {
  readonly #reader: ReadableStreamDefaultReader<Uint8Array>;
  readonly #decoder = new TextDecoder();
  #buffer = '';
  readonly #queue: ParsedSseEvent[] = [];
  #done = false;
  #pendingRead: Promise<ReadableStreamReadResult<Uint8Array>> | undefined;

  constructor(response: Response) {
    if (!response.body) throw new Error('Response has no body');
    this.#reader = response.body.getReader();
  }

  #readOnce(): Promise<ReadableStreamReadResult<Uint8Array>> {
    if (!this.#pendingRead) {
      this.#pendingRead = this.#reader.read().finally(() => {
        this.#pendingRead = undefined;
      });
    }
    return this.#pendingRead;
  }

  #drainFrames(): void {
    while (true) {
      const idx = this.#buffer.indexOf('\n\n');
      if (idx === -1) return;
      const raw = this.#buffer.slice(0, idx);
      this.#buffer = this.#buffer.slice(idx + 2);
      let id: string | undefined;
      let event = 'message';
      const dataLines: string[] = [];
      for (const line of raw.split('\n')) {
        if (line.startsWith('id:')) id = line.slice(3).trim();
        else if (line.startsWith('event:')) event = line.slice(6).trim();
        else if (line.startsWith('data:')) dataLines.push(line.slice(5).trimStart());
      }
      if (dataLines.length > 0 || id !== undefined || event !== 'message') {
        this.#queue.push({ ...(id !== undefined ? { id } : {}), event, data: dataLines.join('\n') });
      }
    }
  }

  async next(timeoutMs = 3000): Promise<ParsedSseEvent | null> {
    this.#drainFrames();
    if (this.#queue.length > 0) return this.#queue.shift()!;
    if (this.#done) return null;

    const deadline = Date.now() + timeoutMs;
    while (this.#queue.length === 0) {
      const remaining = deadline - Date.now();
      if (remaining <= 0) throw new Error('Timed out waiting for SSE event');
      const result = await Promise.race([
        this.#readOnce(),
        new Promise<'timeout'>(resolve => setTimeout(() => resolve('timeout'), remaining)),
      ]);
      if (result === 'timeout') throw new Error('Timed out waiting for SSE event');
      if (result.done) {
        this.#done = true;
        this.#drainFrames();
        return this.#queue.shift() ?? null;
      }
      this.#buffer += this.#decoder.decode(result.value, { stream: true });
      this.#drainFrames();
    }
    return this.#queue.shift()!;
  }

  async close(): Promise<void> {
    await this.#reader.cancel();
  }
}

function makeDeltaSpec(overrides: Partial<OperationSubscribable> = {}): OperationSpec {
  const subscribable: OperationSubscribable = {
    watches: [{ table: 'Issue', sqlTable: 'issue', audienceScoped: true }],
    mode: 'delta',
    cursorField: 'updatedAt',
    maxBackfillRows: 500,
    maxStreamsPerCaller: 200,
    minIntervalMs: 0,
    maxLifetimeSeconds: 300,
    ...overrides,
  };
  return {
    name: 'Issues.listIssues',
    namespace: 'issues',
    method: 'GET',
    path: '/api/issues',
    pathParams: [],
    queryParams: [],
    bodyParams: [],
    auth: { required: true, public: false, permissions: ['issues.read'] },
    manual: false,
    subscribable,
  };
}

function makeRequestContext(principal: Principal | null, headers: Record<string, string> = {}): RequestContext {
  const spec = makeDeltaSpec();
  const h = new Headers(headers);
  return {
    requestId: 'req-1',
    operation: spec,
    method: 'GET',
    path: '/api/issues',
    pathParams: {},
    query: new URLSearchParams(),
    headers: h,
    raw: new Request('http://localhost/api/issues', { headers: h }),
    principal,
    serviceCaller: null,
    signal: new AbortController().signal,
    remoteAddress: '127.0.0.1',
    clientIp: '127.0.0.1',
  };
}

describe('Overlap-safe backfill/live subscriptions (#927)', () => {
  test('overlap race: 100 parallel subscriptions with concurrent writes miss zero writes across backfill/eose/live', async () => {
    const hub = createSubscriptionHub();
    const rows = new Map<string, { id: string; updatedAt: number; seq: number }>();
    let seq = 0;

    // Seed initial historical rows before subscriptions open.
    for (let i = 1; i <= 5; i++) {
      seq += 1;
      rows.set(`init-${i}`, { id: `init-${i}`, updatedAt: 1000 + seq, seq });
    }

    const spec = makeDeltaSpec({ maxStreamsPerCaller: 200, minIntervalMs: 0 });
    const openOne = async (idx: number) => {
      const ac = new AbortController();
      const resp = serveSubscription({
        ctx: makeRequestContext({ subject: `user-${idx}`, permissions: ['issues.read'] }),
        spec,
        subscribable: spec.subscribable!,
        hub,
        signal: ac.signal,
        subId: `sub-${idx}`,
        recheckAuth: async () => {},
        run: async () => {
          // Artificial async delay widens the backfill snapshot window so concurrent
          // writes intentionally land mid-backfill and MUST be caught in Buffering state.
          await new Promise(resolve => setTimeout(resolve, (idx % 5) + 1));
          return [...rows.values()].map(r => ({ ...r }));
        },
      });
      const reader = new SseReader(resp);
      return { ac, reader };
    };

    // Open 100 subscriptions in parallel while concurrently committing 10 writes.
    const openingPromise = Promise.all(Array.from({ length: 100 }, (_, i) => openOne(i)));
    const writerPromise = (async () => {
      for (let w = 1; w <= 10; w++) {
        await new Promise(resolve => setTimeout(resolve, 1));
        seq += 1;
        const id = `live-${w}`;
        rows.set(id, { id, updatedAt: 2000 + seq, seq });
        hub.notify({ table: 'issue', key: id, seq });
      }
    })();

    const [subs] = await Promise.all([openingPromise, writerPromise]);

    // Final write after all opens completed to verify live transition.
    seq += 1;
    rows.set('after-all', { id: 'after-all', updatedAt: 3000 + seq, seq });
    hub.notify({ table: 'issue', key: 'after-all', seq });

    const expectedIds = [...rows.keys()].sort();

    await Promise.all(
      subs.map(async ({ ac, reader }) => {
        const seen = new Set<string>();
        let sawEose = false;
        const deadline = Date.now() + 4000;
        while (seen.size < expectedIds.length || !sawEose) {
          if (Date.now() > deadline) {
            throw new Error(`Missing items: saw ${seen.size}/${expectedIds.length}, sawEose=${sawEose}`);
          }
          const ev = await reader.next(2000);
          if (!ev) break;
          const frame = JSON.parse(ev.data);
          if (ev.event === 'item') {
            seen.add(frame.data.id);
          } else if (ev.event === 'eose') {
            sawEose = true;
          }
        }
        expect(sawEose).toBe(true);
        expect([...seen].sort()).toEqual(expectedIds);
        ac.abort();
        await reader.close();
      })
    );

    hub.close();
  });

  test('audience revocation emits minimal gone frame with zero row payload fields (live and during buffer flush)', async () => {
    const hub = createSubscriptionHub();
    const bob: Principal = { subject: 'bob', permissions: ['issues.read'] };

    // Row 1 visible to Alice & Bob; Row 2 visible to Alice & Bob initially.
    const dbRows: Array<{
      id: string;
      updatedAt: string;
      title: string;
      secretBody: string;
      audience: Set<string>;
    }> = [
      {
        id: 'issue-1',
        updatedAt: '2026-01-01T00:00:01.000Z',
        title: 'Shared Roadmap',
        secretBody: 'TOP SECRET SALARY',
        audience: new Set(['alice', 'bob']),
      },
      {
        id: 'issue-2',
        updatedAt: '2026-01-01T00:00:02.000Z',
        title: 'Downgraded Mid-Backfill',
        secretBody: 'CLASSIFIED',
        audience: new Set(['alice', 'bob']),
      },
    ];

    const app = new Hono();
    const spec = makeDeltaSpec({ minIntervalMs: 0 });
    let readCall = 0;

    mountOperation(
      app,
      spec,
      async () => {
        readCall += 1;
        const subject = currentCaller() ?? '';
        const visible = dbRows
          .filter(r => r.audience.has(subject))
          .map(r => ({ id: r.id, updatedAt: r.updatedAt, title: r.title, secretBody: r.secretBody }));
        if (readCall === 1) {
          // Simulate audience downgrade of issue-2 landing DURING Step 3 backfill!
          // Step 4 buffer flush must emit `gone` for issue-2 immediately after `eose`.
          dbRows[1]!.audience = new Set(['alice']);
          hub.notify({ table: 'issue', key: 'issue-2' });
        }
        return visible;
      },
      {
        subscriptions: hub,
        authenticate: async () => bob,
      }
    );

    const ac = new AbortController();
    const res = await app.fetch(
      new Request('http://localhost/api/issues', {
        headers: { Accept: 'text/event-stream', Authorization: 'Bearer tok-bob' },
        signal: ac.signal,
      })
    );
    expect(res.status).toBe(200);
    const reader = new SseReader(res);

    const ev1 = await reader.next();
    expect(ev1?.event).toBe('item');
    expect(JSON.parse(ev1!.data).data.id).toBe('issue-1');

    const ev2 = await reader.next();
    expect(ev2?.event).toBe('item');
    expect(JSON.parse(ev2!.data).data.id).toBe('issue-2');

    const eose = await reader.next();
    expect(eose?.event).toBe('eose');

    // Step 4 buffer flush catches issue-2 downgrade and emits minimal `gone`.
    const goneDuringFlush = await reader.next();
    expect(goneDuringFlush?.event).toBe('gone');
    const flushPayload = JSON.parse(goneDuringFlush!.data);
    expect(Object.keys(flushPayload).sort()).toEqual(['cursor', 'id', 'subId']);
    expect(flushPayload.id).toBe('issue-2');
    expect(goneDuringFlush!.data).not.toContain('CLASSIFIED');
    expect(goneDuringFlush!.data).not.toContain('Downgraded');

    // Now narrow issue-1 audience to Alice-only while Live!
    dbRows[0]!.audience = new Set(['alice']);
    hub.notify({ table: 'issue', key: 'issue-1' });

    const goneLive = await reader.next();
    expect(goneLive?.event).toBe('gone');
    const livePayload = JSON.parse(goneLive!.data);
    expect(Object.keys(livePayload).sort()).toEqual(['cursor', 'id', 'subId']);
    expect(livePayload.id).toBe('issue-1');
    expect(livePayload.data).toBeUndefined();
    expect(goneLive!.data).not.toContain('TOP SECRET');
    expect(goneLive!.data).not.toContain('Shared Roadmap');

    ac.abort();
    await reader.close();
    hub.close();
  });

  test('expired cursor emits reset("cursor_expired") before bounded resync + eose', async () => {
    const hub = createSubscriptionHub();
    const nowMs = Date.parse('2026-06-01T12:00:00.000Z');
    const spec = makeDeltaSpec({ retentionWindowSeconds: 3600, minIntervalMs: 0 });
    const ac = new AbortController();

    const resp = serveSubscription({
      ctx: makeRequestContext(
        { subject: 'alice', permissions: [] },
        // Cursor from 3 hours ago -> older than 1-hour retention window.
        { 'last-event-id': '2026-06-01T09:00:00.000Z|issue-old' }
      ),
      spec,
      subscribable: spec.subscribable!,
      hub,
      signal: ac.signal,
      now: () => nowMs,
      recheckAuth: async () => {},
      run: async () => [{ id: 'issue-fresh', updatedAt: '2026-06-01T11:59:00.000Z' }],
    });

    const reader = new SseReader(resp);
    const resetEv = await reader.next();
    expect(resetEv?.event).toBe('reset');
    expect(JSON.parse(resetEv!.data)).toEqual({ subId: 'Issues.listIssues', reason: 'cursor_expired' });

    const itemEv = await reader.next();
    expect(itemEv?.event).toBe('item');
    expect(JSON.parse(itemEv!.data).data.id).toBe('issue-fresh');

    const eoseEv = await reader.next();
    expect(eoseEv?.event).toBe('eose');

    ac.abort();
    await reader.close();
    hub.close();
  });

  test('slow consumer backpressure closes stalled connection with closed("slow_consumer")', async () => {
    const hub = createSubscriptionHub();
    const sentFrames: string[] = [];
    let closedCode: number | undefined;
    let closedReason: string | undefined;

    // Socket that always reports backpressure (send returns false) until slow_consumer teardown.
    const stalledSocket: MultiplexSocket = {
      send(data: string) {
        if (data.includes('slow_consumer')) {
          sentFrames.push(data);
          return true;
        }
        return false;
      },
      close(code, reason) {
        closedCode = code;
        closedReason = reason;
      },
    };

    const op: MultiplexOperationEntry = {
      spec: makeDeltaSpec({ minIntervalMs: 0 }),
      subscribable: makeDeltaSpec({ minIntervalMs: 0 }).subscribable!,
      run: async () =>
        Array.from({ length: 10 }, (_, i) => ({
          id: `row-${i}`,
          updatedAt: `2026-06-01T00:00:0${i}.000Z`,
        })),
    };

    const session = new MultiplexSubscriptionSession({
      socket: stalledSocket,
      hub,
      operations: { listIssues: op },
      baseContext: makeRequestContext({ subject: 'alice', permissions: [] }),
      maxQueueFrames: 3,
    });

    await session.handleMessage(JSON.stringify(['SUB', 's1', 'listIssues', {}]));

    expect(closedReason).toBe('slow_consumer');
    expect(closedCode).toBe(1008);
    expect(sentFrames.some(f => JSON.parse(f).code === 'slow_consumer')).toBe(true);
    expect(session.activeCount).toBe(0);
    hub.close();
  });
});

describe('Multiplexed WebSocket subscriptions (#927)', () => {
  test('20 subscriptions over one socket: independent cursors, per-sub UNSUB, and auth expiry closes all', async () => {
    const hub = createSubscriptionHub();
    const frames: SubscriptionFrame[] = [];
    let socketClosed = false;
    let authValid = true;
    const channelData = new Map<string, Array<{ id: string; updatedAt: string; body: string }>>();

    for (let i = 0; i < 20; i++) {
      channelData.set(`ch-${i}`, [
        { id: `msg-${i}-1`, updatedAt: `2026-01-01T00:00:01.${String(i).padStart(3, '0')}Z`, body: `hello ${i}` },
      ]);
    }

    const socket: MultiplexSocket = {
      send(data: string) {
        frames.push(JSON.parse(data) as SubscriptionFrame);
        return true;
      },
      close() {
        socketClosed = true;
      },
    };

    const listMessagesOp: MultiplexOperationEntry = {
      spec: {
        name: 'Messages.listMessages',
        namespace: 'messages',
        method: 'GET',
        path: '/api/channels/{channelId}/messages',
        pathParams: [],
        queryParams: [],
        bodyParams: [],
        auth: { required: true, public: false, permissions: ['messages.read'] },
        manual: false,
      },
      subscribable: {
        watches: [{ table: 'Message', sqlTable: 'message', by: [{ column: 'channel_id', param: 'channelId' }] }],
        mode: 'delta',
        cursorField: 'updatedAt',
        maxBackfillRows: 100,
        maxStreamsPerCaller: 64,
        minIntervalMs: 0,
        maxLifetimeSeconds: 300,
      },
      run: async (_ctx, params) => {
        const ch = String(params.channelId ?? '');
        return (channelData.get(ch) ?? []).map(r => ({ ...r }));
      },
    };

    const session = new MultiplexSubscriptionSession({
      socket,
      hub,
      operations: { listMessages: listMessagesOp },
      baseContext: makeRequestContext({ subject: 'alice', permissions: ['messages.read'] }),
      maxSubsPerConnection: 20,
      recheckConnectionAuth: async () => {
        if (!authValid) throw unauthorized('Session expired');
      },
    });

    // Open 20 independent subscriptions on one connection.
    for (let i = 0; i < 20; i++) {
      await session.handleMessage(JSON.stringify(['SUB', `sub-${i}`, 'listMessages', { channelId: `ch-${i}` }]));
    }
    expect(session.activeCount).toBe(20);

    // 21st subscription exceeds maxSubsPerConnection (20) -> 429 closed frame.
    await session.handleMessage(JSON.stringify(['SUB', 'sub-overflow', 'listMessages', { channelId: 'ch-0' }]));
    const overflowFrame = frames.find(f => f.type === 'closed' && f.subId === 'sub-overflow');
    expect(overflowFrame).toBeDefined();
    expect(overflowFrame?.type === 'closed' && overflowFrame.code).toBe('too_many_subscriptions');
    expect(overflowFrame?.type === 'closed' && overflowFrame.status).toBe(429);

    // Verify independent cursors: push update only to ch-7.
    frames.length = 0;
    channelData.get('ch-7')!.push({
      id: 'msg-7-2',
      updatedAt: '2026-01-01T00:00:02.000Z',
      body: 'second',
    });
    hub.notify({ table: 'message', key: 'msg-7-2', by: { channel_id: 'ch-7' } });
    await new Promise(resolve => setTimeout(resolve, 25));

    expect(frames.filter(f => f.type === 'item')).toHaveLength(1);
    expect(frames[0]?.subId).toBe('sub-7');

    // Per-sub UNSUB stops only sub-7.
    frames.length = 0;
    await session.handleMessage(JSON.stringify(['UNSUB', 'sub-7']));
    expect(session.activeCount).toBe(19);
    expect(frames.find(f => f.type === 'closed' && f.subId === 'sub-7' && f.code === 'unsubscribed')).toBeDefined();

    // Subsequent update to ch-7 is not delivered.
    frames.length = 0;
    channelData.get('ch-7')!.push({
      id: 'msg-7-3',
      updatedAt: '2026-01-01T00:00:03.000Z',
      body: 'ignored',
    });
    hub.notify({ table: 'message', key: 'msg-7-3', by: { channel_id: 'ch-7' } });
    await new Promise(resolve => setTimeout(resolve, 25));
    expect(frames).toHaveLength(0);

    // Auth expiry closes ALL 19 remaining subs cleanly and closes the socket.
    authValid = false;
    hub.notify({ table: 'message', key: 'msg-0-2', by: { channel_id: 'ch-0' } });
    await new Promise(resolve => setTimeout(resolve, 35));

    expect(socketClosed).toBe(true);
    expect(session.activeCount).toBe(0);
    const closedFrames = frames.filter(f => f.type === 'closed' && f.code === 'unauthorized');
    expect(closedFrames).toHaveLength(19);
    hub.close();
  });
});

describe('Fleet resilience: drain jitter, local-echo dedup, and singleflight coalescing (#927)', () => {
  test('drain(jitterMs) spreads 500 concurrent client disconnects across [0, jitterMs]', async () => {
    const hub = createSubscriptionHub();
    const closeTimes: number[] = [];
    const reasons = new Set<string | undefined>();

    const start = Date.now();
    for (let i = 0; i < 500; i++) {
      hub.onClose(reason => {
        closeTimes.push(Date.now() - start);
        reasons.add(reason);
      });
    }

    await hub.drain(80);
    expect(closeTimes).toHaveLength(500);
    expect(reasons.has('server_draining')).toBe(true);

    const minT = Math.min(...closeTimes);
    const maxT = Math.max(...closeTimes);
    // Disconnects are spread rather than firing simultaneously at t=0.
    expect(maxT - minT).toBeGreaterThanOrEqual(30);
  });

  test('MemoryStore pub/sub bridge deduplicates local echoes via replicaId', async () => {
    const store = new InProcessMemoryStore('sub-bus');
    const ref = { declaration: 'changes', name: 'changes:all' };

    const hubA = createSubscriptionHub({ replicaId: 'replica-a' });
    const hubB = createSubscriptionHub({ replicaId: 'replica-b' });

    const seenA: string[] = [];
    const seenB: string[] = [];
    hubA.register(['issue'], n => {
      if (n) seenA.push(n.key);
    });
    hubB.register(['issue'], n => {
      if (n) seenB.push(n.key);
    });

    const detachA = await attachMemoryStoreSubscriptions(store, ref, hubA);
    const detachB = await attachMemoryStoreSubscriptions(store, ref, hubB);

    hubA.notifyLocal({ table: 'issue', key: 'issue-42', eventId: 'evt-1' });
    await new Promise(resolve => setTimeout(resolve, 25));

    // Replica A saw its own local write exactly ONCE (echo from MemoryStore dropped);
    // Replica B received the broadcast once.
    expect(seenA).toEqual(['issue-42']);
    expect(seenB).toEqual(['issue-42']);

    await detachA();
    await detachB();
    hubA.close();
    hubB.close();
  });

  test('a hub attached while its store is down hears the other replicas once the store is up, and a disabled store is no error (#696)', async () => {
    const store = new InProcessMemoryStore('shop-cache');
    store.setAvailable(false);
    const ref = subscriptionChangesRef('shop-db');
    expect(ref).toEqual({ declaration: 'subscription-changes', name: 'subscription-changes:shop-db' });
    const hubA = createSubscriptionHub({ replicaId: 'replica-a' });
    const hubB = createSubscriptionHub({ replicaId: 'replica-b' });
    const seenB: string[] = [];
    hubB.register(['order'], n => {
      if (n) seenB.push(n.key);
    });
    const detachA = await attachMemoryStoreSubscriptions(store, ref, hubA);
    const detachB = await attachMemoryStoreSubscriptions(store, ref, hubB);
    store.setAvailable(true);
    hubA.notifyLocal({ table: 'order', key: 'o-1', eventId: 'evt-1' });
    await new Promise(resolve => setTimeout(resolve, 25));
    expect(seenB).toEqual(['o-1']);

    const detachDisabled = await attachMemoryStoreSubscriptions(disabledMemoryStore('shop-cache'), ref, hubA);
    await detachDisabled();
    await detachA();
    await detachB();
    hubA.close();
    hubB.close();
  });

  test('SingleflightCache coalesces 50 concurrent misses, handles leader error/timeout fallback, checkout timestamping, and cross-replica invalidation', async () => {
    let nowMs = 10_000;
    const cache = new SingleflightCache<string, string[]>({
      ttlMs: 100,
      leaderTimeoutMs: 50,
      now: () => nowMs,
    });

    // 1. 50 concurrent misses coalesce to 1 DB query.
    let dbReads = 0;
    const results = await Promise.all(
      Array.from({ length: 50 }, () =>
        cache.getOrLoad('user:alice', async ctx => {
          dbReads += 1;
          // Simulate 20ms waiting on connection pool BEFORE checkout.
          nowMs += 20;
          ctx.markCheckout(nowMs); // checkedOutAt = 10_020 -> expiresAt = 10_120
          await new Promise(resolve => setTimeout(resolve, 15));
          // Simulate 60ms query execution time.
          nowMs += 60; // nowMs = 10_080
          return ['team-a', 'team-b'];
        })
      )
    );
    expect(dbReads).toBe(1);
    for (const r of results) expect(r).toEqual(['team-a', 'team-b']);

    // 2. Connection-checkout timestamping: at t=10_110 (< 10_120) still cached;
    // at t=10_120 (>= 10_120) expired even though only 40ms passed since query completion!
    nowMs = 10_110;
    await cache.getOrLoad('user:alice', async () => {
      dbReads += 1;
      return ['should-not-run'];
    });
    expect(dbReads).toBe(1);

    nowMs = 10_120;
    const refreshed = await cache.getOrLoad('user:alice', async ctx => {
      dbReads += 1;
      ctx.markCheckout(nowMs);
      return ['team-a'];
    });
    expect(dbReads).toBe(2);
    expect(refreshed).toEqual(['team-a']);

    // 3. Leader timeout triggers automatic fallback read for follower.
    let leaderCalls = 0;
    const slowLeader = cache.getOrLoad('user:slow', async () => {
      leaderCalls += 1;
      await new Promise(resolve => setTimeout(resolve, 120));
      return ['from-slow-leader'];
    });
    const follower = cache.getOrLoad('user:slow', async () => {
      leaderCalls += 1;
      return ['from-fallback'];
    });
    expect(await follower).toEqual(['from-fallback']);
    expect(await slowLeader).toEqual(['from-slow-leader']);
    expect(leaderCalls).toBe(2);

    // 4. Leader error triggers automatic fallback read for follower.
    let errAttempt = 0;
    const failingLeader = cache
      .getOrLoad('user:flaky', async () => {
        errAttempt += 1;
        await new Promise(resolve => setTimeout(resolve, 10));
        throw new Error('transient db blip');
      })
      .catch(err => err as Error);
    const recoveringFollower = cache.getOrLoad('user:flaky', async () => {
      errAttempt += 1;
      return ['recovered'];
    });
    expect(await failingLeader).toBeInstanceOf(Error);
    expect(await recoveringFollower).toEqual(['recovered']);
    expect(errAttempt).toBe(2);

    // 5. Default TTL 0 disables caching (revocation safety).
    const noCache = new SingleflightCache<string, number>();
    expect(noCache.ttlMs).toBe(0);
    let noCacheLoads = 0;
    expect(await noCache.getOrLoad('k', async () => ++noCacheLoads)).toBe(1);
    expect(await noCache.getOrLoad('k', async () => ++noCacheLoads)).toBe(2);

    // 6. Cross-replica MemoryStore invalidation clears cached entry on peer replica.
    const store = new InProcessMemoryStore('auth-inv');
    const ref = { declaration: 'auth-inv', name: 'auth-inv:teams' };
    const rep1 = new SingleflightCache<string, string[]>({
      ttlMs: 10_000,
      invalidationStore: store,
      invalidationRef: ref,
      replicaId: 'r1',
    });
    const rep2 = new SingleflightCache<string, string[]>({
      ttlMs: 10_000,
      invalidationStore: store,
      invalidationRef: ref,
      replicaId: 'r2',
    });
    await rep1.startInvalidationListener();
    await rep2.startInvalidationListener();

    let r2Loads = 0;
    expect(await rep2.getOrLoad('bob', async () => [`v${++r2Loads}`])).toEqual(['v1']);
    expect(await rep2.getOrLoad('bob', async () => [`v${++r2Loads}`])).toEqual(['v1']);
    // Replica 1 revokes bob -> Replica 2 must reload.
    rep1.invalidate('bob');
    await new Promise(resolve => setTimeout(resolve, 20));
    expect(await rep2.getOrLoad('bob', async () => [`v${++r2Loads}`])).toEqual(['v2']);

    await rep1.close();
    await rep2.close();
  });

  test('single-row delta subscription emits gone when row returns 404 (not_found)', async () => {
    const hub = createSubscriptionHub();
    const spec = makeDeltaSpec({ minIntervalMs: 0 });
    let visible = true;
    const ac = new AbortController();

    const resp = serveSubscription({
      ctx: makeRequestContext({ subject: 'bob', permissions: [] }),
      spec,
      subscribable: spec.subscribable!,
      hub,
      signal: ac.signal,
      recheckAuth: async () => {},
      run: async () => {
        if (!visible) throw notFound('Issue not found');
        return { id: 'issue-9', updatedAt: '2026-01-01T00:00:01.000Z', title: 'Private' };
      },
    });

    const reader = new SseReader(resp);
    expect((await reader.next())?.event).toBe('item');
    expect((await reader.next())?.event).toBe('eose');

    visible = false;
    hub.notify({ table: 'issue', key: 'issue-9' });

    const gone = await reader.next();
    expect(gone?.event).toBe('gone');
    const payload = JSON.parse(gone!.data);
    expect(payload.id).toBe('issue-9');
    expect(Object.keys(payload).sort()).toEqual(['cursor', 'id', 'subId']);

    ac.abort();
    await reader.close();
    hub.close();
  });

  test('auth failure during delta fan-out emits closed("forbidden")', async () => {
    const hub = createSubscriptionHub();
    const spec = makeDeltaSpec({ minIntervalMs: 0 });
    let permitted = true;
    const ac = new AbortController();

    const resp = serveSubscription({
      ctx: makeRequestContext({ subject: 'bob', permissions: [] }),
      spec,
      subscribable: spec.subscribable!,
      hub,
      signal: ac.signal,
      recheckAuth: async () => {
        if (!permitted) throw forbidden('Role revoked');
      },
      run: async () => [{ id: 'issue-1', updatedAt: '2026-01-01T00:00:01.000Z' }],
    });

    const reader = new SseReader(resp);
    expect((await reader.next())?.event).toBe('item');
    expect((await reader.next())?.event).toBe('eose');

    permitted = false;
    hub.notify({ table: 'issue', key: 'issue-1' });

    const closed = await reader.next();
    expect(closed?.event).toBe('closed');
    const payload = JSON.parse(closed!.data);
    expect(payload.status).toBe(403);
    expect(payload.code).toBe('forbidden');

    ac.abort();
    await reader.close();
    hub.close();
  });
});
