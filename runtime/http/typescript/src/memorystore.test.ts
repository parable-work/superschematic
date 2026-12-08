import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import {
  Channel,
  InProcessMemoryStore,
  Key,
  MAX_MESSAGE_BYTES,
  MAX_SET_MEMBERS,
  MAX_TTL_MS,
  METRIC_CONNECTION_UP,
  METRIC_DECODE_FAILURE,
  METRIC_KEY,
  METRIC_PUBLISH,
  METRIC_RECEIVE,
  MemberSet,
  MemoryRateLimitStore,
  MemoryStoreNameError,
  MemoryStoreRateLimitStore,
  MemoryStoreUnavailableError,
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
  compareUtf8,
  createTestTenantContext,
  disabledMemoryStore,
  jsonCodec,
  memoryStoreName,
  memoryStorePrefix,
  rateLimitKeyName,
  rateLimitWindow,
  signal,
  signalChannel,
  tenantMemoryStore,
  type MemoryStore,
  type RateLimitStore,
} from './index';
import { setDefaultMeterProvider } from './memorystore-metrics.js';
import { createRecordingMeterProvider } from './memorystore-metrics.testing.js';

/*
The memory store parity vectors (D75), which ir writes (`cd ir && go test
-run TestWriteMemoryStoreParityVectors -update`) and the
Go, TypeScript and Rust runtimes each run: names, the shared rate
limit's window and key names, and a set's adds, removes and reads over the
in-process store (#1036).
*/

const CORPUS = fileURLToPath(new URL('../../testdata/memorystore_parity.json', import.meta.url));

interface NameVector {
  readonly name: string;
  readonly declaration: string;
  readonly parts: readonly string[];
  readonly store?: string;
  readonly member?: string;
  readonly want: string | null;
  readonly fullName?: string;
}

interface WindowVector {
  readonly name: string;
  readonly limit: number;
  readonly windowMs: number;
  readonly nowMs: number;
  readonly prevCount: number;
  readonly currCount: number;
  readonly want: ReturnType<typeof rateLimitWindow>;
}

interface KeyVector {
  readonly name: string;
  readonly service: string;
  readonly operation: string;
  readonly windowStart: number;
  readonly clientKey: string;
  readonly want: string | null;
}

interface SetStep {
  readonly atMs: number;
  readonly op: 'add' | 'remove' | 'members' | 'delete';
  readonly member?: string;
  readonly maxMembers?: number;
  readonly refused?: boolean;
  readonly want?: readonly string[];
}

interface SetVector {
  readonly name: string;
  readonly ttlMs: number;
  readonly maxMembers: number;
  readonly steps: readonly SetStep[];
}

const corpus = JSON.parse(readFileSync(CORPUS, 'utf8')) as {
  readonly names: readonly NameVector[];
  readonly rateLimit: { readonly windows: readonly WindowVector[]; readonly keys: readonly KeyVector[] };
  readonly sets: readonly SetVector[];
};

/** The name and the full name of v, or null where either is refused. */
function nameOf(v: NameVector): { name: string | null; fullName: string | null } {
  let name: string | null;
  try {
    name = memoryStoreName(v.declaration, ...v.parts);
  } catch (error) {
    expect(error).toBeInstanceOf(MemoryStoreNameError);
    return { name: null, fullName: null };
  }
  if (v.store === undefined) return { name, fullName: null };
  try {
    return { name, fullName: `${memoryStorePrefix(v.store, v.member)}:${name}` };
  } catch (error) {
    expect(error).toBeInstanceOf(MemoryStoreNameError);
    return { name: null, fullName: null };
  }
}

describe('memory store parity vectors', () => {
  test('the corpus has every section', () => {
    expect(corpus.names.length).toBeGreaterThan(0);
    expect(corpus.rateLimit.windows.length).toBeGreaterThan(0);
    expect(corpus.rateLimit.keys.length).toBeGreaterThan(0);
    expect(corpus.sets.length).toBeGreaterThan(0);
  });

  for (const v of corpus.names) {
    test(`names: ${v.name}`, () => {
      const got = nameOf(v);
      expect(got.name).toBe(v.want);
      if (v.fullName !== undefined) expect(got.fullName).toBe(v.fullName);
    });
  }

  for (const v of corpus.rateLimit.windows) {
    test(`rateLimit.windows: ${v.name}`, () => {
      expect(rateLimitWindow(v.limit, v.windowMs, v.nowMs, v.prevCount, v.currCount)).toEqual(v.want);
    });
  }

  for (const v of corpus.rateLimit.keys) {
    test(`rateLimit.keys: ${v.name}`, () => {
      let got: string | null;
      try {
        got = rateLimitKeyName(v.service, v.operation, v.windowStart, v.clientKey);
      } catch (error) {
        expect(error).toBeInstanceOf(MemoryStoreNameError);
        got = null;
      }
      expect(got).toBe(v.want);
    });
  }

  for (const v of corpus.sets) {
    test(`sets: ${v.name}`, async () => {
      let now = 0;
      const store = new InProcessMemoryStore('shop-cache', { now: () => now });
      const at = { declaration: 'page-viewers', name: 'page-viewers:p1' };
      const set = new MemberSet(at, v.ttlMs, v.maxMembers);
      for (const [i, step] of v.steps.entries()) {
        now = step.atMs;
        const where = `step ${i}, ${step.op}`;
        switch (step.op) {
          case 'add':
          case 'remove': {
            const call = step.op === 'add' ? set.add(store, step.member!) : set.remove(store, step.member!);
            if (step.refused) await expect(call, where).rejects.toBeInstanceOf(MemoryStoreNameError);
            else await call;
            break;
          }
          case 'delete':
            await set.delete(store);
            break;
          case 'members': {
            const reader = step.maxMembers === undefined ? set : new MemberSet(at, v.ttlMs, step.maxMembers);
            expect(await reader.members(store), where).toEqual([...step.want!]);
            break;
          }
          default:
            throw new Error(`${where}: an op this runtime does not run`);
        }
      }
    });
  }
});

/** A clock a test moves. */
function clock(start = 1_761_350_400_000): { now: () => number; advance: (ms: number) => void } {
  let t = start;
  return { now: () => t, advance: ms => void (t += ms) };
}

const ref = (name: string) => ({ declaration: name.split(':')[0]!, name });

describe('InProcessMemoryStore', () => {
  test('a counter expires its TTL after the write that creates it, and later writes keep it', async () => {
    const c = clock();
    const store = new InProcessMemoryStore('shop-cache', { now: c.now });
    const views = ref('views:p1');
    expect(await store.count(views)).toBe(0);
    expect(await store.increment(views, 1_000)).toBe(1);
    c.advance(600);
    expect(await store.increment(views, 1_000)).toBe(2);
    expect(store.ttlOf(views)).toBe(400);
    c.advance(400);
    expect(await store.count(views)).toBe(0);
    expect(await store.increment(views, 1_000)).toBe(1);
  });

  test('a claim is taken once until it expires or is deleted', async () => {
    const c = clock();
    const store = new InProcessMemoryStore('shop-cache', { now: c.now });
    const receipt = ref('receipt-sent:o1');
    expect(await store.claim(receipt, 600_000)).toBe(true);
    expect(await store.claim(receipt, 600_000)).toBe(false);
    await store.delete(receipt);
    expect(await store.claim(receipt, 600_000)).toBe(true);
    c.advance(600_000);
    expect(await store.claim(receipt, 600_000)).toBe(true);
  });

  test('a TTL outside 1 ms to seven days is refused', async () => {
    const store = new InProcessMemoryStore('shop-cache');
    await expect(store.increment(ref('views:p1'), 0)).rejects.toBeInstanceOf(RangeError);
    await expect(store.claim(ref('views:p1'), 8 * 24 * 3600 * 1000)).rejects.toBeInstanceOf(RangeError);
  });

  test('a message reaches every subscription of its channel and no other', async () => {
    const store = new InProcessMemoryStore('shop-cache');
    const got: string[] = [];
    const a = await store.subscribe(ref('stock-changed:p1'), data => void got.push(`a ${new TextDecoder().decode(data)}`));
    await store.subscribe(ref('stock-changed:p1'), data => void got.push(`b ${new TextDecoder().decode(data)}`));
    await store.subscribe(ref('stock-changed:p2'), () => void got.push('other'));
    await store.publish(ref('stock-changed:p1'), new TextEncoder().encode('{}'));
    await Bun.sleep(0);
    expect(got.sort()).toEqual(['a {}', 'b {}']);
    await a.unsubscribe();
    await store.publish(ref('stock-changed:p1'), new TextEncoder().encode('{}'));
    await Bun.sleep(0);
    expect(got.length).toBe(3);
  });

  test('a message past 64 KiB is refused before it is sent', async () => {
    const store = new InProcessMemoryStore('shop-cache');
    await expect(store.publish(ref('stock-changed:p1'), new Uint8Array(MAX_MESSAGE_BYTES + 1))).rejects.toBeInstanceOf(RangeError);
    await store.publish(ref('stock-changed:p1'), new Uint8Array(MAX_MESSAGE_BYTES));
  });

  test('while down every call is refused at once, and a subscription holds through it', async () => {
    const store = new InProcessMemoryStore('shop-cache');
    let heard = 0;
    await store.subscribe(ref('stock-changed:p1'), () => void heard++);
    store.setAvailable(false);
    expect(store.available()).toBe(false);
    for (const call of [
      () => store.publish(ref('stock-changed:p1'), new Uint8Array()),
      () => store.increment(ref('views:p1'), 1000),
      () => store.count(ref('views:p1')),
      () => store.claim(ref('receipt-sent:o1'), 1000),
      () => store.delete(ref('receipt-sent:o1')),
    ]) {
      await expect(call()).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    }
    store.setAvailable(true);
    await store.publish(ref('stock-changed:p1'), new Uint8Array());
    await Bun.sleep(0);
    expect(heard).toBe(1);
    await store.close();
    expect(store.available()).toBe(false);
    await expect(store.subscribe(ref('stock-changed:p1'), () => undefined)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
  });

  test('a set holds each member for its TTL from the add that wrote it, and an add renews it', async () => {
    const c = clock();
    const store = new InProcessMemoryStore('shop-cache', { now: c.now });
    const viewers = new MemberSet(ref('page-viewers:p1'), 30_000, 8);
    expect(await viewers.members(store)).toEqual([]);
    await viewers.add(store, 'ada');
    c.advance(20_000);
    await viewers.add(store, 'bob');
    expect(await viewers.members(store)).toEqual(['ada', 'bob']);
    c.advance(9_999);
    expect(await viewers.members(store)).toEqual(['ada', 'bob']);
    c.advance(1);
    expect(await viewers.members(store)).toEqual(['bob']);
    await viewers.add(store, 'bob');
    c.advance(29_999);
    expect(await viewers.members(store)).toEqual(['bob']);
    c.advance(1);
    expect(await viewers.members(store)).toEqual([]);
  });

  test('a full set drops the member that expires soonest, and never holds more than maxMembers', async () => {
    const c = clock();
    const store = new InProcessMemoryStore('shop-cache', { now: c.now });
    const viewers = new MemberSet(ref('page-viewers:p1'), 30_000, 3);
    for (const member of ['a', 'b', 'c']) {
      await viewers.add(store, member);
      c.advance(1_000);
    }
    await viewers.add(store, 'a');
    c.advance(1_000);
    await viewers.add(store, 'd');
    expect(await viewers.members(store)).toEqual(['a', 'c', 'd']);
    for (let i = 0; i < 20; i++) {
      c.advance(10);
      await viewers.add(store, `m${i}`);
      expect((await viewers.members(store)).length).toBeLessThanOrEqual(3);
    }
    expect(await viewers.members(store)).toEqual(['m17', 'm18', 'm19']);
  });

  test('members answer in the byte order of their UTF-8, not in the order of JavaScript strings', async () => {
    const store = new InProcessMemoryStore('shop-cache', { now: clock().now });
    const viewers = new MemberSet(ref('page-viewers:p1'), 30_000, 8);
    const members = ['\u{1F600}', '\uFF5E', 'b', 'a', 'B', '\u00e9'];
    for (const member of members) await viewers.add(store, member);
    const want = ['B', 'a', 'b', '\u00e9', '\uFF5E', '\u{1F600}'];
    expect(await viewers.members(store)).toEqual(want);
    expect([...members].sort()).not.toEqual(want);
    expect([...members].sort(compareUtf8)).toEqual(want);
    const bytes = (s: string) => Buffer.from(s, 'utf8');
    for (const a of [...members, '', 'ab', 'a\u{10000}', 'a\uE000', '\u{10FFFF}', '\uFFFF']) {
      for (const b of [...members, '', 'ab', 'a\u{10000}', 'a\uE000', '\u{10FFFF}', '\uFFFF']) {
        expect(Math.sign(compareUtf8(a, b)), `${JSON.stringify(a)} and ${JSON.stringify(b)}`).toBe(Math.sign(Buffer.compare(bytes(a), bytes(b))));
      }
    }
  });

  test('remove takes one member out, and delete the whole set', async () => {
    const store = new InProcessMemoryStore('shop-cache', { now: clock().now });
    const viewers = new MemberSet(ref('page-viewers:p1'), 30_000, 8);
    const other = new MemberSet(ref('page-viewers:p2'), 30_000, 8);
    await viewers.add(store, 'ada');
    await viewers.add(store, 'bob');
    await other.add(store, 'cy');
    await viewers.remove(store, 'ada');
    await viewers.remove(store, 'nobody');
    expect(await viewers.members(store)).toEqual(['bob']);
    await viewers.delete(store);
    expect(await viewers.members(store)).toEqual([]);
    expect(await other.members(store)).toEqual(['cy']);
  });

  test('a member that is no segment, a TTL and a maxMembers out of range are refused', async () => {
    const store = new InProcessMemoryStore('shop-cache', { now: clock().now });
    const viewers = new MemberSet(ref('page-viewers:p1'), 30_000, 8);
    for (const member of ['', 'a:b', 'a*b', 'a@b', 'a\\b', 'a\nb', 'm'.repeat(129)]) {
      await expect(viewers.add(store, member)).rejects.toBeInstanceOf(MemoryStoreNameError);
      await expect(viewers.remove(store, member)).rejects.toBeInstanceOf(MemoryStoreNameError);
      await expect(store.add(viewers.ref, member, 30_000, 8)).rejects.toBeInstanceOf(MemoryStoreNameError);
      await expect(store.remove(viewers.ref, member)).rejects.toBeInstanceOf(MemoryStoreNameError);
    }
    // The refusal names the declaration and never the member.
    const refusal = await viewers.add(store, 'ada:secret').catch(error => error as Error);
    expect(refusal.message).toContain('page-viewers member');
    expect(refusal.message).not.toContain('secret');
    expect(await viewers.members(store)).toEqual([]);
    for (const maxMembers of [0, -1, 1.5, MAX_SET_MEMBERS + 1, Number.NaN]) {
      expect(() => new MemberSet(viewers.ref, 30_000, maxMembers)).toThrow(RangeError);
      await expect(store.add(viewers.ref, 'ada', 30_000, maxMembers)).rejects.toBeInstanceOf(RangeError);
      await expect(store.members(viewers.ref, maxMembers)).rejects.toBeInstanceOf(RangeError);
    }
    for (const ttlMs of [0, 1.5, MAX_TTL_MS + 1]) {
      expect(() => new MemberSet(viewers.ref, ttlMs, 8)).toThrow(RangeError);
      await expect(store.add(viewers.ref, 'ada', ttlMs, 8)).rejects.toBeInstanceOf(RangeError);
    }
    expect(new MemberSet(viewers.ref, MAX_TTL_MS, MAX_SET_MEMBERS).maxMembers).toBe(1024);
  });

  test('a set is refused at once while the store is down, kept through it, and kept apart by store and tenant', async () => {
    const c = clock();
    const store = new InProcessMemoryStore('shop-cache', { now: c.now });
    const viewers = new MemberSet(ref('page-viewers:p1'), 30_000, 8);
    await viewers.add(store, 'ada');
    store.setAvailable(false);
    for (const call of [() => viewers.add(store, 'bob'), () => viewers.remove(store, 'ada'), () => viewers.members(store), () => viewers.delete(store)]) {
      await expect(call()).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    }
    store.setAvailable(true);
    expect(await viewers.members(store)).toEqual(['ada']);

    const preview = new InProcessMemoryStore(memoryStorePrefix('shop-cache', 'pr-12'), { now: c.now });
    expect(await viewers.members(preview)).toEqual([]);
    const acme = tenantMemoryStore(store, createTestTenantContext('acme'));
    const globex = tenantMemoryStore(store, createTestTenantContext('globex'));
    await viewers.add(acme, 'cy');
    expect(await viewers.members(acme)).toEqual(['cy']);
    expect(await viewers.members(globex)).toEqual([]);
    expect(await viewers.members(store)).toEqual(['ada']);
    await viewers.remove(acme, 'cy');
    expect(await viewers.members(acme)).toEqual([]);
    await acme.close();
    await expect(viewers.members(acme)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);

    await store.close();
    await expect(viewers.members(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
  });

  test('keys carry the store prefix, so two stores in one process do not meet', async () => {
    const a = new InProcessMemoryStore(memoryStorePrefix('shop-cache'));
    const b = new InProcessMemoryStore(memoryStorePrefix('shop-cache', 'pr-12'));
    expect(b.name).toBe('shop-cache@pr-12');
    await a.increment(ref('views:p1'), 1000);
    expect(await b.count(ref('views:p1'))).toBe(0);
  });
});

describe('disabledMemoryStore', () => {
  test('refuses every call and is never available', async () => {
    const store = disabledMemoryStore('shop-cache');
    expect(store.available()).toBe(false);
    await expect(store.publish(ref('a'), new Uint8Array())).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    await expect(store.subscribe(ref('a'), () => undefined)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    await expect(store.increment(ref('a'), 1)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    await expect(store.count(ref('a'))).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    await expect(store.claim(ref('a'), 1)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    await expect(store.delete(ref('a'))).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    await expect(store.add(ref('a'), 'ada', 1, 1)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    await expect(store.remove(ref('a'), 'ada')).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    await expect(store.members(ref('a'), 1)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    // A member that is no segment is refused before the store is asked.
    await expect(new MemberSet(ref('a'), 1, 1).add(store, 'a:b')).rejects.toBeInstanceOf(MemoryStoreNameError);
    await store.close();
  });
});

describe('the typed layer', () => {
  test('a signal encodes as {} and any message decodes to it', async () => {
    const store = new InProcessMemoryStore('shop-cache');
    const ch = signalChannel(ref('stock-changed:p1'));
    const heard: unknown[] = [];
    await ch.subscribe(store, m => void heard.push(m));
    await ch.publish(store, signal);
    await store.publish(ch.ref, new TextEncoder().encode('{"from":"a later release"}'));
    await store.publish(ch.ref, new Uint8Array([0xff]));
    await Bun.sleep(0);
    expect(heard).toEqual([signal, signal, signal]);
  });

  test('a message that does not decode is dropped and counted', async () => {
    const store = new InProcessMemoryStore('shop-cache');
    const ch = new Channel(
      ref('stock-samples:p1'),
      jsonCodec(value => {
        if (typeof (value as { onHand?: unknown }).onHand !== 'number') throw new Error('no onHand');
        return value as { onHand: number };
      })
    );
    const heard: number[] = [];
    let failures = 0;
    await ch.subscribe(store, m => void heard.push(m.onHand), { onDecodeFailure: () => void failures++ });
    await ch.publish(store, { onHand: 3 });
    await store.publish(ch.ref, new TextEncoder().encode('not json'));
    await store.publish(ch.ref, new TextEncoder().encode('{"onHand":"3"}'));
    await Bun.sleep(0);
    expect(heard).toEqual([3]);
    expect(ch.decodeFailures).toBe(2);
    expect(failures).toBe(2);
  });

  test('a key counts and claims through the store with its TTL', async () => {
    // A fixed clock: on Date.now a millisecond can pass between the claim and ttlOf.
    const store = new InProcessMemoryStore('shop-cache', { now: clock().now });
    const key = new Key(ref('views:p1'), 5000);
    expect(await key.increment(store)).toBe(1);
    expect(await key.count(store)).toBe(1);
    await key.delete(store);
    expect(await key.claim(store)).toBe(true);
    expect(store.ttlOf(key.ref)).toBe(5000);
    expect(() => new Key(ref('views:p1'), 0)).toThrow(RangeError);
  });
});

/** A store whose calls fail as a connection that dropped would. */
function failing(base: MemoryStore): MemoryStore {
  return { ...base, available: () => true, count: () => Promise.reject(new Error('read ECONNRESET')) };
}

describe('MemoryStoreRateLimitStore', () => {
  const now = 1_761_350_430_000; // 30 s into a window

  test('every replica draws on one budget', async () => {
    const shared = new InProcessMemoryStore('shop-cache', { now: () => now });
    const replicas = [new MemoryStoreRateLimitStore(shared, 'shop-api'), new MemoryStoreRateLimitStore(shared, 'shop-api')];
    const decisions = [];
    for (let i = 0; i < 4; i++) decisions.push(await replicas[i % 2]!.take('products.getProduct:203.0.113.7', 3, now));
    expect(decisions.map(d => d.allowed)).toEqual([true, true, true, false]);
    expect(decisions[3]!.retryAfterSeconds).toBe(60);
    // Another client, and another operation, have budgets of their own.
    expect((await replicas[0]!.take('getProduct:203.0.113.8', 3, now)).allowed).toBe(true);
    expect((await replicas[0]!.take('listProducts:203.0.113.7', 3, now)).allowed).toBe(true);
    const name = rateLimitKeyName('shop-api', 'products.getProduct', 1_761_350_400, '203.0.113.7');
    expect(await shared.count({ declaration: 'rate-limit', name })).toBe(3);
    expect(shared.ttlOf({ declaration: 'rate-limit', name })).toBe(125_000);
  });

  test('the previous window weighs in by the part of it still in the window', async () => {
    const shared = new InProcessMemoryStore('shop-cache', { now: () => now });
    const prev = rateLimitKeyName('shop-api', 'getProduct', 1_761_350_340, '2001:db8::1');
    for (let i = 0; i < 30; i++) await shared.increment({ declaration: 'rate-limit', name: prev }, 125_000);
    const limiter = new MemoryStoreRateLimitStore(shared, 'shop-api');
    // 30 * 0.5 + 0 = 15, over a limit of 10.
    expect((await limiter.take('getProduct:2001:db8::1', 10, now)).allowed).toBe(false);
    expect((await limiter.take('getProduct:2001:db8::1', 16, now)).allowed).toBe(true);
  });

  test('while the store is unavailable, or a call fails, each replica limits in process', async () => {
    const calls: string[] = [];
    const fallback: RateLimitStore = {
      take: (key, limit, at) => {
        calls.push(key);
        return new MemoryRateLimitStore().take(key, limit, at);
      },
    };
    const errors: unknown[] = [];
    const down = new MemoryStoreRateLimitStore(disabledMemoryStore('shop-cache'), 'shop-api', { fallback });
    expect((await down.take('getProduct:a', 1, now)).allowed).toBe(true);
    const broken = new MemoryStoreRateLimitStore(failing(new InProcessMemoryStore('shop-cache')), 'shop-api', {
      fallback,
      onError: e => void errors.push(e),
    });
    expect((await broken.take('getProduct:b', 1, now)).allowed).toBe(true);
    expect(calls).toEqual(['getProduct:a', 'getProduct:b']);
    expect(errors.length).toBe(1);
  });

  test('an operation that is no segment falls back', async () => {
    const limiter = new MemoryStoreRateLimitStore(new InProcessMemoryStore('shop-cache'), 'shop-api', { onError: () => undefined });
    expect((await limiter.take('get*Product:a', 1, now)).allowed).toBe(true);
    expect((await limiter.take('get*Product:a', 1, now)).allowed).toBe(false);
  });
});

describe('memory store metrics', () => {
  test('channels record publish, single receive per message across handlers, decode failures, too_large, and no part values', async () => {
    const provider = createRecordingMeterProvider();
    const store = new InProcessMemoryStore('shop-cache', { meterProvider: provider });
    try {
      expect(provider.instruments.get(METRIC_CONNECTION_UP)?.unit).toBe('1');
      expect(provider.instruments.get(METRIC_PUBLISH)?.unit).toBe('{message}');
      expect(provider.instruments.get(METRIC_RECEIVE)?.unit).toBe('{message}');
      expect(provider.instruments.get(METRIC_DECODE_FAILURE)?.unit).toBe('{message}');
      expect(provider.instruments.get(METRIC_KEY)?.unit).toBe('{operation}');

      const samples = new Channel(
        ref('stock-samples:p1'),
        jsonCodec(value => {
          if (typeof value !== 'object' || value === null || typeof (value as { onHand?: unknown }).onHand !== 'number') {
            throw new Error('bad stock level');
          }
          return value as { productId: string; onHand: number };
        })
      );
      const got: string[] = [];
      const first = await samples.subscribe(store, m => void got.push(`a:${m.onHand}`));
      const second = await samples.subscribe(store, m => void got.push(`b:${m.onHand}`));

      await samples.publish(store, { productId: 'p1', onHand: 4 });
      await store.publish(samples.ref, new TextEncoder().encode('{"productId":"p1","onHand":5,"extra":true}'));
      await store.publish(samples.ref, new TextEncoder().encode('"not an object"'));
      await Bun.sleep(0);
      expect(got).toEqual(['a:4', 'b:4', 'a:5', 'b:5']);
      // Each of the two typed handlers dropped the undecodable message.
      expect(provider.counterSum(METRIC_DECODE_FAILURE, { store: 'shop-cache', declaration: 'stock-samples' })).toBe(2);

      await first.unsubscribe();
      await samples.publish(store, { productId: 'p1', onHand: 6 });
      await Bun.sleep(0);
      expect(got).toEqual(['a:4', 'b:4', 'a:5', 'b:5', 'b:6']);
      await second.unsubscribe();

      // Publish with no subscribers counts publish ok, not receive.
      await samples.publish(store, { productId: 'p1', onHand: 7 });
      await Bun.sleep(0);

      // Signal channel with two subscribers (typed + raw): 2 messages => 2 receives, not 4.
      const changed = signalChannel(ref('stock-changed:p1'));
      let woke = 0;
      const sub = await changed.subscribe(store, () => void woke++);
      const rawSub = await store.subscribe(changed.ref, () => void woke++);
      await changed.publish(store, signal);
      await Bun.sleep(0);
      await rawSub.unsubscribe();
      await store.publish(changed.ref, new TextEncoder().encode('{"any":"thing"}'));
      await Bun.sleep(0);
      await sub.unsubscribe();
      expect(woke).toBe(3);

      // Over 64 KiB is refused with outcome=too_large.
      await expect(store.publish(samples.ref, new Uint8Array(MAX_MESSAGE_BYTES + 1))).rejects.toBeInstanceOf(RangeError);

      expect(provider.counterSum(METRIC_PUBLISH, { store: 'shop-cache', declaration: 'stock-samples', outcome: OUTCOME_TOO_LARGE })).toBe(1);
      expect(provider.counterSum(METRIC_PUBLISH, { store: 'shop-cache', declaration: 'stock-samples', outcome: OUTCOME_OK })).toBe(5);
      // 4 messages delivered while at least one subscriber was active; 5th had none.
      expect(provider.counterSum(METRIC_RECEIVE, { store: 'shop-cache', declaration: 'stock-samples' })).toBe(4);
      expect(provider.counterSum(METRIC_RECEIVE, { store: 'shop-cache', declaration: 'stock-changed' })).toBe(2);
      provider.assertNoPart('p1');
    } finally {
      await store.close();
    }
  });

  test('key operations record ok and unavailable outcomes, and disabledMemoryStore records nothing', async () => {
    const provider = createRecordingMeterProvider();
    const store = new InProcessMemoryStore('shop-cache', { meterProvider: provider });
    const views = new Key(ref('views:p1'), 60_000);
    const receipt = new Key(ref('receipt-sent:o1'), 60_000);
    try {
      expect(await views.increment(store)).toBe(1);
      expect(await views.count(store)).toBe(1);
      expect(await receipt.claim(store)).toBe(true);
      expect(await receipt.claim(store)).toBe(false);
      await receipt.delete(store);

      // Invalid TTL records nothing.
      await expect(store.increment(views.ref, 0)).rejects.toBeInstanceOf(RangeError);

      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', op: OP_INCREMENT, outcome: OUTCOME_OK })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', op: OP_COUNT, outcome: OUTCOME_OK })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'receipt-sent', op: OP_CLAIM, outcome: OUTCOME_OK })).toBe(2);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'receipt-sent', op: OP_DELETE, outcome: OUTCOME_OK })).toBe(1);

      // While down, every key op and Channel.publish records outcome=unavailable.
      store.setAvailable(false);
      const ch = signalChannel(ref('stock-changed:p1'));
      await expect(views.increment(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(views.count(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(views.claim(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(views.delete(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(ch.publish(store, signal)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);

      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', outcome: OUTCOME_UNAVAILABLE })).toBe(4);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', op: OP_INCREMENT, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', op: OP_COUNT, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', op: OP_CLAIM, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', op: OP_DELETE, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      expect(provider.counterSum(METRIC_PUBLISH, { store: 'shop-cache', declaration: 'stock-changed', outcome: OUTCOME_UNAVAILABLE })).toBe(1);

      provider.assertNoPart('p1');
      provider.assertNoPart('o1');
    } finally {
      await store.close();
    }

    // Disabled store records nothing even when a default meter provider is installed.
    const disabledProvider = createRecordingMeterProvider();
    setDefaultMeterProvider(() => disabledProvider);
    try {
      const disabled = disabledMemoryStore('shop-cache');
      const ch = signalChannel(ref('stock-changed:p1'));
      await expect(views.increment(disabled)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(views.count(disabled)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(views.claim(disabled)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(views.delete(disabled)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(ch.publish(disabled, signal)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(ch.subscribe(disabled, () => undefined)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      expect(disabledProvider.counterPoints).toHaveLength(0);
      expect(disabledProvider.collectGauges()).toHaveLength(0);
    } finally {
      setDefaultMeterProvider(undefined);
    }
  });

  test('set operations record add, remove and members by declaration alone, never a member', async () => {
    const provider = createRecordingMeterProvider();
    const store = new InProcessMemoryStore('shop-cache', { meterProvider: provider });
    const viewers = new MemberSet(ref('page-viewers:p1'), 60_000, 8);
    try {
      await viewers.add(store, 'ada-7f3a');
      await viewers.add(store, 'bob-91c2');
      await viewers.remove(store, 'bob-91c2');
      expect(await viewers.members(store)).toEqual(['ada-7f3a']);
      await viewers.delete(store);
      // A refused member records nothing.
      await expect(viewers.add(store, 'cy:5d')).rejects.toBeInstanceOf(MemoryStoreNameError);
      const attrs = { store: 'shop-cache', declaration: 'page-viewers', outcome: OUTCOME_OK };
      expect(provider.counterSum(METRIC_KEY, { ...attrs, op: OP_ADD })).toBe(2);
      expect(provider.counterSum(METRIC_KEY, { ...attrs, op: OP_REMOVE })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { ...attrs, op: OP_MEMBERS })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { ...attrs, op: OP_DELETE })).toBe(1);

      store.setAvailable(false);
      await expect(viewers.add(store, 'ada-7f3a')).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(viewers.remove(store, 'ada-7f3a')).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(viewers.members(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      for (const op of [OP_ADD, OP_REMOVE, OP_MEMBERS]) {
        expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'page-viewers', op, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      }
      for (const value of ['p1', 'ada-7f3a', 'bob-91c2', 'cy:5d']) provider.assertNoPart(value);
    } finally {
      await store.close();
    }
  });

  test('connection gauge reports 1 while up, 0 while down, and stops observing after close', async () => {
    const provider = createRecordingMeterProvider();
    const store = new InProcessMemoryStore('shop-cache@pr-12', { meterProvider: provider });
    expect(provider.connectionUp('shop-cache@pr-12')).toBe(1);
    store.setAvailable(false);
    expect(provider.connectionUp('shop-cache@pr-12')).toBe(0);
    store.setAvailable(true);
    expect(provider.connectionUp('shop-cache@pr-12')).toBe(1);
    await store.close();
    expect(provider.connectionUp('shop-cache@pr-12')).toBeUndefined();
  });

  test('uses the default meter provider hook when no meterProvider option is passed', async () => {
    const provider = createRecordingMeterProvider();
    setDefaultMeterProvider(() => provider);
    try {
      const store = new InProcessMemoryStore('shop-cache');
      try {
        expect(provider.connectionUp('shop-cache')).toBe(1);
        await store.count(ref('views:p1'));
        expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache', declaration: 'views', op: OP_COUNT, outcome: OUTCOME_OK })).toBe(1);
      } finally {
        await store.close();
      }
      expect(provider.connectionUp('shop-cache')).toBeUndefined();
    } finally {
      setDefaultMeterProvider(undefined);
    }
  });
});
