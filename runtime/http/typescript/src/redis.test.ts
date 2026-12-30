import { afterAll, describe, expect, test } from 'bun:test';
import { createClient, ErrorReply } from '@redis/client';
import { readFileSync } from 'node:fs';
import { createConnection, createServer, type Server, type Socket } from 'node:net';
import { fileURLToPath } from 'node:url';
import {
  Channel,
  Key,
  MAX_MESSAGE_BYTES,
  MemberSet,
  MemoryStoreNameError,
  METRIC_CONNECTION_UP,
  METRIC_DECODE_FAILURE,
  METRIC_KEY,
  METRIC_PUBLISH,
  METRIC_RECEIVE,
  MemoryStoreUnavailableError,
  OP_ADD,
  OP_CLAIM,
  OP_COUNT,
  OP_DELETE,
  OP_INCREMENT,
  OP_MEMBERS,
  OP_REMOVE,
  OUTCOME_ERROR,
  OUTCOME_OK,
  OUTCOME_TOO_LARGE,
  OUTCOME_UNAVAILABLE,
  jsonCodec,
  signal,
  signalChannel,
  type Logger,
  type LogFields,
  type MemoryStore,
} from './index';
import { createRecordingMeterProvider } from './memorystore-metrics.testing.js';
import { MemoryStoreConfigError, metadataTokenSource, openRedisMemoryStore, type RedisMemoryStoreTimings } from './redis';

/*
The Redis implementation of the memory store (D75). The tests that need a
server read SUPERSCHEMATIC_TEST_MEMORY_STORE, a redis:// URL of a loopback
host whose database is not 0, so a test never touches a running stack
dev's keys; unset, they skip. The TLS and IAM tests read
SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS, a rediss:// URL of a loopback server
that requires a password, its CA's PEM file at
SUPERSCHEMATIC_TEST_MEMORY_STORE_CA, and its password at
SUPERSCHEMATIC_TEST_MEMORY_STORE_PASSWORD, which the test changes and
restores. A fake metadata server gives the access tokens.
SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS_CHAIN is a rediss:// URL of a server
that requires no password and whose certificate an intermediate CA signs,
which a root signs; the server sends its own certificate alone, and
SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS_CHAIN_CA is the intermediate's PEM
file, which the store trusts as an anchor, as gcp's managed server CA is
given.
*/

/** Why url may not be a test's server, or undefined: a loopback host, and a database other than 0. */
function testStoreProblem(url: string): string | undefined {
  let u: URL;
  try {
    u = new URL(url);
  } catch {
    return 'it does not parse';
  }
  if (u.protocol !== 'redis:' && u.protocol !== 'rediss:') return 'it is no redis:// or rediss:// URL';
  const host = u.hostname.replace(/^\[(.*)\]$/u, '$1');
  if (!['127.0.0.1', 'localhost', '::1'].includes(host)) return `its host ${host} is not loopback`;
  const db = u.pathname.replace(/^\//u, '');
  if (db === '' || db === '0' || !/^[0-9]+$/u.test(db)) return 'it names database 0, which a running stack dev uses; name another';
  return undefined;
}

function testStore(variable: string): string | undefined {
  const url = process.env[variable];
  if (!url) return undefined;
  const problem = testStoreProblem(url);
  if (problem) throw new Error(`${variable}: ${problem}`);
  return url;
}

const PLAIN = testStore('SUPERSCHEMATIC_TEST_MEMORY_STORE');
const TLS = testStore('SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS');
const TLS_CA = process.env.SUPERSCHEMATIC_TEST_MEMORY_STORE_CA;
const TLS_PASSWORD = process.env.SUPERSCHEMATIC_TEST_MEMORY_STORE_PASSWORD;
const CHAIN = testStore('SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS_CHAIN');
const CHAIN_CA = process.env.SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS_CHAIN_CA;

/** Short timings, so a test of an outage takes a second or two. */
const FAST: Partial<RedisMemoryStoreTimings> = { healthIntervalMs: 100, minBackoffMs: 20, maxBackoffMs: 200, receiveIdleMs: 200 };

/** A logger that keeps every line, to check what a line holds. */
function recording(): Logger & { lines: { level: string; msg: string; fields: LogFields }[] } {
  const lines: { level: string; msg: string; fields: LogFields }[] = [];
  const make = (base: LogFields): Logger => ({
    debug: (msg, fields) => void lines.push({ level: 'debug', msg, fields: { ...base, ...fields } }),
    info: (msg, fields) => void lines.push({ level: 'info', msg, fields: { ...base, ...fields } }),
    warn: (msg, fields) => void lines.push({ level: 'warn', msg, fields: { ...base, ...fields } }),
    error: (msg, fields) => void lines.push({ level: 'error', msg, fields: { ...base, ...fields } }),
    child: fields => make({ ...base, ...fields }),
  });
  return Object.assign(make({}), { lines });
}

async function until(check: () => boolean | Promise<boolean>, ms = 5_000): Promise<void> {
  const deadline = Date.now() + ms;
  while (!(await check())) {
    if (Date.now() > deadline) throw new Error('timed out');
    await Bun.sleep(20);
  }
}

/**
 * store, once it is up. An open whose server does not answer within the
 * ping's bound returns the store down, and the store connects in the
 * background: on a CI runner the first connections to the server can take a
 * second, so a test waits for the store before it calls on it.
 */
async function up<S extends MemoryStore>(store: S): Promise<S> {
  await until(() => store.available());
  return store;
}

const unique = () => `t${Date.now().toString(36)}${Math.random().toString(36).slice(2, 8)}`;

describe('the test server guard', () => {
  test('a test server is loopback and not database 0', () => {
    expect(testStoreProblem('redis://127.0.0.1:6379/1')).toBeUndefined();
    expect(testStoreProblem('redis://[::1]:6379/3')).toBeUndefined();
    expect(testStoreProblem('redis://127.0.0.1:6379/0')).toContain('database 0');
    expect(testStoreProblem('redis://127.0.0.1:6379')).toContain('database 0');
    expect(testStoreProblem('redis://10.1.2.3:6379/1')).toContain('not loopback');
    expect(testStoreProblem('http://127.0.0.1/1')).toContain('no redis');
  });
});

describe('openRedisMemoryStore', () => {
  test('refuses a connection it cannot use', async () => {
    const base = { store: 'shop-cache', url: 'rediss://127.0.0.1:1', auth: 'none' as const };
    await expect(openRedisMemoryStore({ ...base, ca: 'not a certificate' })).rejects.toBeInstanceOf(MemoryStoreConfigError);
    await expect(openRedisMemoryStore({ ...base, url: 'redis://127.0.0.1:1', auth: 'iam' })).rejects.toBeInstanceOf(MemoryStoreConfigError);
    await expect(openRedisMemoryStore({ ...base, store: 'shop:cache' })).rejects.toBeInstanceOf(MemoryStoreConfigError);
    await expect(openRedisMemoryStore({ ...base, url: 'redis://user:secret@127.0.0.1:1' })).rejects.toThrow(/user or a password/);
  });

  test('opens a store on a server that is down within a second, which refuses every call at once', async () => {
    const logger = recording();
    const started = Date.now();
    const url = 'redis://127.0.0.1:1/1';
    const store = await openRedisMemoryStore({ store: 'shop-cache', url, auth: 'none' }, { logger, timings: FAST });
    try {
      expect(Date.now() - started).toBeLessThan(1_500);
      expect(store.available()).toBe(false);
      const t = Date.now();
      await expect(store.count({ declaration: 'views', name: 'views:p1' })).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(store.publish({ declaration: 'a', name: 'a' }, new Uint8Array())).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      const viewers = new MemberSet({ declaration: 'page-viewers', name: 'page-viewers:p1' }, 30_000, 8);
      await expect(viewers.add(store, 'ada')).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(viewers.remove(store, 'ada')).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(viewers.members(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      expect(Date.now() - t).toBeLessThan(50);
      expect(logger.lines.some(l => l.msg === 'memory store unavailable at open; reconnecting in the background')).toBe(true);
      expect(JSON.stringify(logger.lines)).not.toContain(url);
    } finally {
      await store.close();
    }
    await expect(store.count({ declaration: 'views', name: 'views:p1' })).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
  });

  test('records metrics on a down server and unregisters the gauge on close', async () => {
    const provider = createRecordingMeterProvider();
    const store = await openRedisMemoryStore(
      { store: 'shop-cache', member: 'pr-7', url: 'redis://127.0.0.1:1/1', auth: 'none' },
      { timings: FAST, meterProvider: provider }
    );
    try {
      expect(provider.connectionUp('shop-cache@pr-7')).toBe(0);
      const views = new Key({ declaration: 'views', name: 'views:secret-part' }, 60_000);
      const ch = signalChannel({ declaration: 'stock-changed', name: 'stock-changed:secret-part' });
      await expect(views.increment(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(views.count(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(views.claim(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(views.delete(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      await expect(ch.publish(store, signal)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);

      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache@pr-7', declaration: 'views', op: OP_INCREMENT, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache@pr-7', declaration: 'views', op: OP_COUNT, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache@pr-7', declaration: 'views', op: OP_CLAIM, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache@pr-7', declaration: 'views', op: OP_DELETE, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      expect(provider.counterSum(METRIC_PUBLISH, { store: 'shop-cache@pr-7', declaration: 'stock-changed', outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      provider.assertNoPart('secret-part');
    } finally {
      await store.close();
    }
    expect(provider.connectionUp('shop-cache@pr-7')).toBeUndefined();
  });

  test('records ok, error, too_large, receive (once per message), decode_failure and connection gauge against a RESP server', async () => {
    const fake = await startFakeRespServer();
    const provider = createRecordingMeterProvider();
    const store = await openRedisMemoryStore(
      { store: 'shop-cache', member: 'pr-12', url: `redis://127.0.0.1:${fake.port}`, auth: 'none' },
      { timings: FAST, meterProvider: provider }
    );
    try {
      expect(store.available()).toBe(true);
      expect(provider.instruments.get(METRIC_CONNECTION_UP)?.unit).toBe('1');
      expect(provider.instruments.get(METRIC_PUBLISH)?.unit).toBe('{message}');
      expect(provider.instruments.get(METRIC_RECEIVE)?.unit).toBe('{message}');
      expect(provider.instruments.get(METRIC_DECODE_FAILURE)?.unit).toBe('{message}');
      expect(provider.instruments.get(METRIC_KEY)?.unit).toBe('{operation}');
      expect(provider.connectionUp('shop-cache@pr-12')).toBe(1);

      const views = new Key({ declaration: 'views', name: 'views:secret-p1' }, 60_000);
      expect(await views.increment(store)).toBe(1);
      expect(await views.count(store)).toBe(1);
      expect(await views.claim(store)).toBe(true);
      await views.delete(store);

      // Server ErrorReply maps to outcome=error and leaves the store available.
      const oomKey = { declaration: 'oom', name: 'oom:secret-p1' };
      await expect(store.count(oomKey)).rejects.toBeInstanceOf(ErrorReply);
      await expect(store.publish({ declaration: 'oom-ch', name: 'oom-ch:secret-p1' }, new Uint8Array())).rejects.toBeInstanceOf(ErrorReply);
      expect(store.available()).toBe(true);

      // Over 64 KiB maps to outcome=too_large.
      await expect(store.publish({ declaration: 'samples', name: 'samples:secret-p1' }, new Uint8Array(MAX_MESSAGE_BYTES + 1))).rejects.toBeInstanceOf(
        RangeError
      );

      // Two typed subscribers on one channel: receive counts once per message,
      // decode_failure counts once per typed handler dropping a bad message.
      const samples = new Channel(
        { declaration: 'samples', name: 'samples:secret-p1' },
        jsonCodec(value => {
          if (typeof value !== 'object' || value === null || typeof (value as { onHand?: unknown }).onHand !== 'number') {
            throw new Error('bad');
          }
          return value as { onHand: number };
        })
      );
      const got: string[] = [];
      let bad = 0;
      const subA = await samples.subscribe(store, m => void got.push(`a:${m.onHand}`), { onDecodeFailure: () => void bad++ });
      const subB = await samples.subscribe(store, m => void got.push(`b:${m.onHand}`), { onDecodeFailure: () => void bad++ });
      await until(() => fake.subscribedChannels().includes('shop-cache@pr-12:samples:secret-p1'));

      await samples.publish(store, { onHand: 4 });
      await store.publish(samples.ref, new TextEncoder().encode('"not an object"'));
      await until(() => got.length === 2 && bad === 2);
      expect(got.sort()).toEqual(['a:4', 'b:4']);
      await subA.unsubscribe();
      await subB.unsubscribe();

      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache@pr-12', declaration: 'views', op: OP_INCREMENT, outcome: OUTCOME_OK })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache@pr-12', declaration: 'views', op: OP_COUNT, outcome: OUTCOME_OK })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache@pr-12', declaration: 'views', op: OP_CLAIM, outcome: OUTCOME_OK })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache@pr-12', declaration: 'views', op: OP_DELETE, outcome: OUTCOME_OK })).toBe(1);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache@pr-12', declaration: 'oom', op: OP_COUNT, outcome: OUTCOME_ERROR })).toBe(1);
      expect(provider.counterSum(METRIC_PUBLISH, { store: 'shop-cache@pr-12', declaration: 'oom-ch', outcome: OUTCOME_ERROR })).toBe(1);
      expect(provider.counterSum(METRIC_PUBLISH, { store: 'shop-cache@pr-12', declaration: 'samples', outcome: OUTCOME_TOO_LARGE })).toBe(1);
      expect(provider.counterSum(METRIC_PUBLISH, { store: 'shop-cache@pr-12', declaration: 'samples', outcome: OUTCOME_OK })).toBe(2);
      expect(provider.counterSum(METRIC_RECEIVE, { store: 'shop-cache@pr-12', declaration: 'samples' })).toBe(2);
      expect(provider.counterSum(METRIC_DECODE_FAILURE, { store: 'shop-cache@pr-12', declaration: 'samples' })).toBe(2);

      // Stopping the server drops the connection gauge to 0 and records unavailable.
      await fake.stop();
      await until(() => !store.available());
      expect(provider.connectionUp('shop-cache@pr-12')).toBe(0);
      await expect(views.count(store)).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
      expect(provider.counterSum(METRIC_KEY, { store: 'shop-cache@pr-12', declaration: 'views', op: OP_COUNT, outcome: OUTCOME_UNAVAILABLE })).toBe(1);
      provider.assertNoPart('secret-p1');
    } finally {
      await store.close();
      await fake.stop();
    }
    expect(provider.connectionUp('shop-cache@pr-12')).toBeUndefined();
  });
});

/** Minimal loopback RESP2 server for testing RedisMemoryStore metrics without Valkey. */
function startFakeRespServer(): Promise<{ port: number; subscribedChannels: () => string[]; stop: () => Promise<void> }> {
  const sockets = new Set<Socket>();
  const subscribers = new Map<string, Set<Socket>>();
  let server: Server | undefined;
  let stopped = false;

  const parseCommands = (buf: Buffer): { commands: string[][]; rest: Buffer } => {
    const commands: string[][] = [];
    let offset = 0;
    while (offset < buf.length) {
      if (buf[offset] !== 42) break; // '*'
      const crlf = buf.indexOf('\r\n', offset);
      if (crlf < 0) break;
      const count = Number(buf.subarray(offset + 1, crlf).toString('utf8'));
      let pos = crlf + 2;
      const args: string[] = [];
      let complete = true;
      for (let i = 0; i < count; i++) {
        if (pos >= buf.length || buf[pos] !== 36) {
          complete = false;
          break;
        }
        const lenEnd = buf.indexOf('\r\n', pos);
        if (lenEnd < 0) {
          complete = false;
          break;
        }
        const len = Number(buf.subarray(pos + 1, lenEnd).toString('utf8'));
        const argStart = lenEnd + 2;
        if (argStart + len + 2 > buf.length) {
          complete = false;
          break;
        }
        args.push(buf.subarray(argStart, argStart + len).toString('utf8'));
        pos = argStart + len + 2;
      }
      if (!complete) break;
      commands.push(args);
      offset = pos;
    }
    return { commands, rest: buf.subarray(offset) };
  };

  const bulk = (s: string): string => `$${Buffer.byteLength(s)}\r\n${s}\r\n`;

  return new Promise(resolve => {
    server = createServer(socket => {
      sockets.add(socket);
      let pending: Buffer = Buffer.alloc(0);
      let inMulti = false;
      socket.on('data', chunk => {
        pending = Buffer.concat([pending, chunk]);
        const { commands, rest } = parseCommands(pending);
        pending = rest;
        for (const args of commands) {
          const cmd = (args[0] ?? '').toUpperCase();
          if (cmd === 'PING') {
            socket.write('+PONG\r\n');
          } else if (cmd === 'MULTI') {
            inMulti = true;
            socket.write('+OK\r\n');
          } else if (cmd === 'EXEC') {
            inMulti = false;
            socket.write('*2\r\n:1\r\n:1\r\n');
          } else if (inMulti) {
            socket.write('+QUEUED\r\n');
          } else if (cmd === 'GET') {
            if ((args[1] ?? '').includes(':oom:')) socket.write("-ERR OOM command not allowed\r\n");
            else socket.write('$1\r\n1\r\n');
          } else if (cmd === 'SET') {
            socket.write('$-1\r\n');
          } else if (cmd === 'DEL') {
            socket.write(':1\r\n');
          } else if (cmd === 'SUBSCRIBE') {
            for (const ch of args.slice(1)) {
              let set = subscribers.get(ch);
              if (!set) {
                set = new Set();
                subscribers.set(ch, set);
              }
              set.add(socket);
              socket.write(`*3\r\n${bulk('subscribe')}${bulk(ch)}:${set.size}\r\n`);
            }
          } else if (cmd === 'UNSUBSCRIBE') {
            for (const ch of args.slice(1)) {
              subscribers.get(ch)?.delete(socket);
              if (subscribers.get(ch)?.size === 0) subscribers.delete(ch);
              socket.write(`*3\r\n${bulk('unsubscribe')}${bulk(ch)}:0\r\n`);
            }
          } else if (cmd === 'PUBLISH') {
            const ch = args[1] ?? '';
            const payload = args[2] ?? '';
            if (ch.includes(':oom-ch:')) {
              socket.write("-ERR OOM command not allowed\r\n");
              continue;
            }
            const targets = subscribers.get(ch);
            const count = targets?.size ?? 0;
            if (targets) {
              const frame = `*3\r\n${bulk('message')}${bulk(ch)}${bulk(payload)}`;
              for (const sub of targets) sub.write(frame);
            }
            socket.write(`:${count}\r\n`);
          } else {
            socket.write('+OK\r\n');
          }
        }
      });
      const cleanup = () => {
        sockets.delete(socket);
        for (const [ch, set] of subscribers) {
          set.delete(socket);
          if (set.size === 0) subscribers.delete(ch);
        }
      };
      socket.on('close', cleanup).on('error', cleanup);
    });
    server.listen(0, '127.0.0.1', () => {
      const port = (server!.address() as { port: number }).port;
      resolve({
        port,
        subscribedChannels: () => [...subscribers.keys()],
        stop: () =>
          new Promise(done => {
            if (stopped) {
              done();
              return;
            }
            stopped = true;
            for (const s of sockets) s.destroy();
            sockets.clear();
            server?.close(() => done());
          }),
      });
    });
  });
}

describe('metadataTokenSource', () => {
  test('asks the metadata server for the default account token, with Metadata-Flavor', async () => {
    const seen: string[] = [];
    const server = Bun.serve({
      port: 0,
      fetch: request => {
        seen.push(`${new URL(request.url).pathname} ${request.headers.get('metadata-flavor')}`);
        if (request.headers.get('metadata-flavor') !== 'Google') return new Response('no', { status: 403 });
        return Response.json({ access_token: 'tok-1', expires_in: 3599, token_type: 'Bearer' });
      },
    });
    try {
      const previous = process.env.GCE_METADATA_HOST;
      process.env.GCE_METADATA_HOST = `127.0.0.1:${server.port}`;
      try {
        const token = await metadataTokenSource()();
        expect(token.token).toBe('tok-1');
        expect(token.expiresAt).toBeGreaterThan(Date.now() + 3_500_000);
      } finally {
        if (previous === undefined) delete process.env.GCE_METADATA_HOST;
        else process.env.GCE_METADATA_HOST = previous;
      }
      expect(seen).toEqual(['/computeMetadata/v1/instance/service-accounts/default/token Google']);
      await expect(metadataTokenSource({ host: '127.0.0.1:1', timeoutMs: 200 })()).rejects.toThrow(/no access token/);
    } finally {
      server.stop(true);
    }
  });
});

/**
 * A TCP proxy to target that a test stops and starts, to stand for an
 * outage, or black-holes, to stand for a flow a network drops without
 * closing: every connection open then, and every connection accepted
 * while black-holed, drops what it carries from then on and never closes,
 * as a peer whose state is gone; resume forwards new connections again.
 */
function proxy(target: URL): { port: () => number; start: () => Promise<void>; stop: () => Promise<void>; blackhole: () => void; resume: () => void } {
  let server: Server | undefined;
  let port = 0;
  let holing = false;
  const sockets = new Set<Socket>();
  const pairs = new Set<{ dead: boolean }>();
  return {
    port: () => port,
    start: () =>
      new Promise(resolve => {
        server = createServer(client => {
          const upstream = createConnection({ host: target.hostname, port: Number(target.port || 6379) });
          sockets.add(client).add(upstream);
          const pair = { dead: holing };
          pairs.add(pair);
          client.on('data', chunk => void (pair.dead || upstream.write(chunk)));
          upstream.on('data', chunk => void (pair.dead || client.write(chunk)));
          const drop = () => {
            pairs.delete(pair);
            client.destroy();
            upstream.destroy();
          };
          client.on('error', drop).on('close', drop);
          upstream.on('error', drop).on('close', drop);
        });
        server.listen(port, '127.0.0.1', () => {
          port = (server!.address() as { port: number }).port;
          resolve();
        });
      }),
    stop: () =>
      new Promise(resolve => {
        for (const s of sockets) s.destroy();
        sockets.clear();
        server?.close(() => resolve());
      }),
    blackhole: () => {
      holing = true;
      for (const pair of pairs) pair.dead = true;
    },
    resume: () => {
      holing = false;
    },
  };
}

describe.skipIf(!PLAIN)('on a server (SUPERSCHEMATIC_TEST_MEMORY_STORE)', () => {
  const url = PLAIN!;
  const stores: MemoryStore[] = [];
  const open = async (store = 'shop-cache', member?: string, logger?: Logger) => {
    const s = await openRedisMemoryStore({ store, url, auth: 'none', ...(member ? { member } : {}) }, { timings: FAST });
    stores.push(s);
    return up(s);
  };
  const admin = createClient({ url, disableClientInfo: true });
  afterAll(async () => {
    await Promise.allSettled(stores.map(s => s.close()));
    if (admin.isOpen) await admin.close();
  });

  test('counts with a TTL set by the write that creates the key, claims once, and deletes', async () => {
    if (!admin.isOpen) await admin.connect();
    const store = await open();
    const name = `views:${unique()}`;
    const ref = { declaration: 'views', name };
    expect(await store.count(ref)).toBe(0);
    expect(await store.increment(ref, 60_000)).toBe(1);
    await admin.pExpire(`shop-cache:${name}`, 30_000);
    expect(await store.increment(ref, 60_000)).toBe(2);
    const pttl = await admin.pTTL(`shop-cache:${name}`);
    expect(pttl).toBeGreaterThan(29_000);
    expect(pttl).toBeLessThanOrEqual(30_000);
    expect(await store.count(ref)).toBe(2);
    const claim = { declaration: 'receipt-sent', name: `receipt-sent:${unique()}` };
    expect(await store.claim(claim, 600_000)).toBe(true);
    expect(await store.claim(claim, 600_000)).toBe(false);
    expect(await admin.pTTL(`shop-cache:${claim.name}`)).toBeGreaterThan(599_000);
    await store.delete(claim);
    expect(await store.claim(claim, 600_000)).toBe(true);
  });

  test('a message reaches the subscriptions of every replica, and none past 64 KiB is sent', async () => {
    const [a, b] = [await open(), await open()];
    const ch = signalChannel({ declaration: 'stock-changed', name: `stock-changed:${unique()}` });
    let heardA = 0;
    let heardB = 0;
    const subA = await ch.subscribe(a, () => void heardA++);
    await ch.subscribe(b, () => void heardB++);
    await ch.subscribe(b, () => void heardB++);
    await Bun.sleep(100);
    await ch.publish(a, signal);
    await until(() => heardA === 1 && heardB === 2);
    await subA.unsubscribe();
    await ch.publish(b, signal);
    await until(() => heardB === 4);
    expect(heardA).toBe(1);
    await expect(a.publish(ch.ref, new Uint8Array(64 * 1024 + 1))).rejects.toBeInstanceOf(RangeError);
  });

  // The sets of the shared vectors, which each runtime's in-process store
  // runs, on the server: the sorted set answers every read alike (#1036).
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
    test(`a set on the server, by the shared vectors: ${v.name}`, async () => {
      if (!admin.isOpen) await admin.connect();
      let now = 0;
      const store = await openRedisMemoryStore({ store: 'shop-cache', url, auth: 'none' }, { timings: FAST, now: () => now });
      stores.push(store);
      await up(store);
      const at = { declaration: 'page-viewers', name: `page-viewers:${unique()}` };
      const set = new MemberSet(at, v.ttlMs, v.maxMembers);
      for (const [i, step] of v.steps.entries()) {
        now = step.atMs;
        const where = `step ${i}, ${step.op}`;
        if (step.op === 'add' || step.op === 'remove') {
          const call = step.op === 'add' ? set.add(store, step.member!) : set.remove(store, step.member!);
          if (step.refused) await expect(call, where).rejects.toBeInstanceOf(MemoryStoreNameError);
          else await call;
          // The server never holds more than maxMembers, whatever a read asks for.
          expect(await admin.zCard(`shop-cache:${at.name}`), where).toBeLessThanOrEqual(v.maxMembers);
        } else if (step.op === 'delete') {
          await set.delete(store);
          expect(await admin.exists(`shop-cache:${at.name}`), where).toBe(0);
        } else {
          const reader = step.maxMembers === undefined ? set : new MemberSet(at, v.ttlMs, step.maxMembers);
          expect(await reader.members(store), where).toEqual(step.want!);
        }
      }
      await set.delete(store);
    });
  }

  test('a set is one sorted set that expires with its last member, scored by expiry, with no script', async () => {
    if (!admin.isOpen) await admin.connect();
    // The calls the server has run of the commands names holds, their subcommands' (`cmdstat_script|load`) among them.
    const calls = async (names: readonly string[]) => {
      let total = 0;
      for (const line of (await admin.info('commandstats')).split(/\r?\n/u)) {
        const stat = /^cmdstat_([^|:]+)(?:\|[^:]*)?:calls=(\d+)/u.exec(line);
        if (stat && names.includes(stat[1]!)) total += Number(stat[2]);
      }
      return total;
    };
    const scripted = () => calls(['eval', 'evalsha', 'eval_ro', 'evalsha_ro', 'fcall', 'fcall_ro', 'function', 'script']);
    const before = await scripted();
    const provider = createRecordingMeterProvider();
    const store = await openRedisMemoryStore({ store: 'shop-cache', url, auth: 'none' }, { timings: FAST, meterProvider: provider });
    stores.push(store);
    await up(store);
    const name = `page-viewers:${unique()}`;
    const full = `shop-cache:${name}`;
    const viewers = new MemberSet({ declaration: 'page-viewers', name }, 60_000, 3);
    const started = Date.now();
    await viewers.add(store, 'ada-7f3a');
    expect(await admin.type(full)).toBe('zset');
    const score = Number(await admin.zScore(full, 'ada-7f3a'));
    expect(score).toBeGreaterThanOrEqual(started + 60_000);
    expect(score).toBeLessThanOrEqual(Date.now() + 60_000);
    const pttl = await admin.pTTL(full);
    expect(pttl).toBeGreaterThan(55_000);
    expect(pttl).toBeLessThanOrEqual(60_000);
    // A member whose score has passed is no member, and the next add drops it.
    await admin.zAdd(full, { score: started - 1, value: 'gone' });
    expect(await viewers.members(store)).toEqual(['ada-7f3a']);
    await viewers.add(store, 'bob');
    expect(await admin.zScore(full, 'gone')).toBeNull();
    await viewers.remove(store, 'bob');
    expect(await viewers.members(store)).toEqual(['ada-7f3a']);
    // Another replica's set, under the member's prefix, is another key.
    const preview = await open('shop-cache', 'pr-12');
    expect(await viewers.members(preview)).toEqual([]);
    await viewers.add(preview, 'cy');
    expect(await admin.zCard(`shop-cache@pr-12:${name}`)).toBe(1);
    expect(await viewers.members(store)).toEqual(['ada-7f3a']);
    await viewers.delete(preview);
    await viewers.delete(store);
    expect(await admin.exists(full)).toBe(0);
    expect(await scripted()).toBe(before);
    expect(await calls(['zadd'])).toBeGreaterThan(0);
    const attrs = { store: 'shop-cache', declaration: 'page-viewers', outcome: OUTCOME_OK };
    expect(provider.counterSum(METRIC_KEY, { ...attrs, op: OP_ADD })).toBe(2);
    expect(provider.counterSum(METRIC_KEY, { ...attrs, op: OP_REMOVE })).toBe(1);
    expect(provider.counterSum(METRIC_KEY, { ...attrs, op: OP_MEMBERS })).toBe(3);
    for (const value of [name.split(':')[1]!, 'ada-7f3a', 'bob']) provider.assertNoPart(value);
  });

  test('a set member expires by the clock, and the key goes with the last of them', async () => {
    if (!admin.isOpen) await admin.connect();
    const [a, b] = [await open(), await open()];
    const name = `page-viewers:${unique()}`;
    // A second's TTL, so a slow machine still reads both before the first goes.
    const viewers = new MemberSet({ declaration: 'page-viewers', name }, 1_000, 8);
    await viewers.add(a, 'ada');
    await Bun.sleep(300);
    await viewers.add(b, 'bob');
    expect(await viewers.members(a)).toEqual(['ada', 'bob']);
    await until(async () => (await viewers.members(b)).join() === 'bob', 3_000);
    await until(async () => (await viewers.members(a)).length === 0, 3_000);
    await until(async () => (await admin.exists(`shop-cache:${name}`)) === 0, 3_000);
  });

  test('the store prefix keeps a member and another store apart', async () => {
    if (!admin.isOpen) await admin.connect();
    const name = `views:${unique()}`;
    const ref = { declaration: 'views', name };
    await (await open('shop-cache', 'pr-12')).increment(ref, 60_000);
    expect(await (await open('shop-cache')).count(ref)).toBe(0);
    expect(await admin.get(`shop-cache@pr-12:${name}`)).toBe('1');
  });

  test('sends no CLIENT command', async () => {
    if (!admin.isOpen) await admin.connect();
    const calls = async () => {
      const info = await admin.info('commandstats');
      return Number(/cmdstat_client:calls=(\d+)/u.exec(info)?.[1] ?? 0);
    };
    const before = await calls();
    const store = await open();
    const ch = signalChannel({ declaration: 'x', name: `x:${unique()}` });
    await ch.subscribe(store, () => undefined);
    await new Key({ declaration: 'k', name: `k:${unique()}` }, 1000).increment(store);
    await Bun.sleep(200);
    expect(await calls()).toBe(before);
  });

  test('goes unavailable with the server, refuses calls at once, and reconnects and resubscribes when it returns', async () => {
    const p = proxy(new URL(url));
    await p.start();
    const logger = recording();
    const db = new URL(url).pathname;
    const store = await openRedisMemoryStore({ store: 'shop-cache', url: `redis://127.0.0.1:${p.port()}${db}`, auth: 'none' }, { timings: FAST, logger });
    stores.push(store);
    const publisher = await open();
    await up(store);
    const ch = signalChannel({ declaration: 'stock-changed', name: `stock-changed:${unique()}` });
    let heard = 0;
    await ch.subscribe(store, () => void heard++);
    await Bun.sleep(100);
    await ch.publish(publisher, signal);
    await until(() => heard === 1);

    await p.stop();
    await until(() => !store.available());
    const t = Date.now();
    await expect(store.count({ declaration: 'v', name: 'v:1' })).rejects.toBeInstanceOf(MemoryStoreUnavailableError);
    expect(Date.now() - t).toBeLessThan(50);

    await p.start();
    await until(() => store.available());
    // The subscriber connection subscribes again once it is back.
    await until(() => {
      void ch.publish(publisher, signal);
      return heard >= 2;
    });
    expect(logger.lines.map(l => l.msg)).toContain('memory store unavailable');
    expect(logger.lines.map(l => l.msg)).toContain('memory store connected');
    await p.stop();
  });

  /** A store through p, with short pings, that the suite closes. */
  const through = async (p: ReturnType<typeof proxy>) => {
    const s = await openRedisMemoryStore(
      { store: 'shop-cache', url: `redis://127.0.0.1:${p.port()}${new URL(url).pathname}`, auth: 'none' },
      { timings: { ...FAST, pingMs: 300 } }
    );
    stores.push(s);
    return up(s);
  };
  const numsub = async (name: string) => {
    if (!admin.isOpen) await admin.connect();
    const reply = (await admin.sendCommand(['PUBSUB', 'NUMSUB', name])) as unknown[];
    return Number(reply[1]);
  };

  /** Rejects when p has not settled after ms. */
  const bounded = <T>(p: Promise<T>, ms: number) =>
    Promise.race([p, new Promise<never>((_, reject) => setTimeout(() => reject(new Error(`still pending after ${ms} ms`)), ms))]);

  test('replaces a half-open connection: available and heard again once the server is reachable', async () => {
    const p = proxy(new URL(url));
    await p.start();
    const store = await through(p);
    const publisher = await open();
    const ch = signalChannel({ declaration: 'stock-changed', name: `stock-changed:${unique()}` });
    let heard = 0;
    await ch.subscribe(store, () => void heard++);
    await until(() => {
      void ch.publish(publisher, signal);
      return heard >= 1;
    });

    p.blackhole();
    await until(() => !store.available());
    // The connections opened meanwhile die in their handshake.
    await Bun.sleep(500);
    // The flows are dead for good, but the server is reachable again on a
    // new connection.
    p.resume();
    await until(() => store.available());
    const ref = { declaration: 'views', name: `views:${unique()}` };
    expect(await store.increment(ref, 60_000)).toBe(1);
    // The subscriber's ping finds its connection dead, and the new one
    // subscribes again.
    const before = heard;
    await until(() => {
      void ch.publish(publisher, signal);
      return heard > before;
    });
    await p.stop();
  }, 30_000);

  test('close resolves within a bound on a half-open connection', async () => {
    const p = proxy(new URL(url));
    await p.start();
    const store = await through(p);
    await signalChannel({ declaration: 'x', name: `x:${unique()}` }).subscribe(store, () => undefined);
    await Bun.sleep(100);
    p.blackhole();
    // A health ping and a subscriber ping are left pending on the dead flow.
    await Bun.sleep(400);
    const t = Date.now();
    await bounded(store.close(), 2_000);
    expect(Date.now() - t).toBeLessThan(1_500);
    await p.stop();
  }, 30_000);

  test('a subscribe whose channel another subscription leaves while its SUBSCRIBE is in flight still hears', async () => {
    const store = await open();
    const publisher = await open();
    // The subscriber connection is up, so the next SUBSCRIBE goes out.
    const up = signalChannel({ declaration: 'x', name: `x:${unique()}` });
    let ready = false;
    await up.subscribe(store, () => void (ready = true));
    await until(() => {
      void up.publish(publisher, signal);
      return ready;
    });
    const ch = signalChannel({ declaration: 'stock-changed', name: `stock-changed:${unique()}` });
    let first = 0;
    const pending = ch.subscribe(store, () => void first++);
    const second = await ch.subscribe(store, () => undefined);
    await second.unsubscribe();
    await pending;
    await until(() => {
      void ch.publish(publisher, signal);
      return first >= 1;
    });
  }, 15_000);

  test('an unsubscribe while the subscriber connection is down leaves the channel once it returns', async () => {
    const p = proxy(new URL(url));
    await p.start();
    const store = await through(p);
    const publisher = await open();
    const kept = signalChannel({ declaration: 'kept', name: `kept:${unique()}` });
    let heard = 0;
    await kept.subscribe(store, () => void heard++);
    const ch = signalChannel({ declaration: 'stock-changed', name: `stock-changed:${unique()}` });
    const full = `shop-cache:${ch.ref.name}`;
    for (let round = 0; round < 3; round++) {
      const sub = await ch.subscribe(store, () => undefined);
      await until(async () => (await numsub(full)) === 1);
      await p.stop();
      await sub.unsubscribe();
      // A reconnect fails meanwhile, which drops what the client queued.
      await Bun.sleep(150);
      await p.start();
      const before = heard;
      await until(() => {
        void kept.publish(publisher, signal);
        return heard > before;
      });
      await until(async () => (await numsub(full)) === 0);
    }
    await p.stop();
  }, 30_000);
});

describe.skipIf(!(TLS && TLS_CA && TLS_PASSWORD))('over TLS with IAM tokens (SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS)', () => {
  const url = TLS!;
  const ca = TLS_CA ? readFileSync(TLS_CA, 'utf8') : '';
  const password = TLS_PASSWORD!;
  const adminOf = (pass: string) =>
    createClient({ url, password: pass, disableClientInfo: true, socket: { tls: true, ca, host: new URL(url).hostname, port: Number(new URL(url).port) } });

  test('authenticates each new connection with a fresh token from the metadata server, and verifies the server', async () => {
    let token = 'tok-1';
    let asked = 0;
    const metadata = Bun.serve({
      port: 0,
      fetch: request => {
        if (request.headers.get('metadata-flavor') !== 'Google') return new Response('no', { status: 403 });
        asked++;
        // Within the refresh margin, so each new connection fetches again.
        return Response.json({ access_token: token, expires_in: 60, token_type: 'Bearer' });
      },
    });
    const admin = adminOf(password);
    await admin.connect();
    await admin.configSet('requirepass', 'tok-1');
    const logger = recording();
    const store = await openRedisMemoryStore(
      { store: 'shop-cache', url, ca, auth: 'iam' },
      { logger, timings: FAST, tokenSource: metadataTokenSource({ host: `127.0.0.1:${metadata.port}` }) }
    );
    try {
      await up(store);
      const ref = { declaration: 'views', name: `views:${unique()}` };
      expect(await store.increment(ref, 60_000)).toBe(1);
      const before = asked;
      expect(before).toBeGreaterThan(0);

      // The password turns and every connection drops: the next connection
      // fetches the new token, since the one it holds is near its expiry.
      token = 'tok-2';
      await admin.configSet('requirepass', 'tok-2');
      await admin.sendCommand(['CLIENT', 'KILL', 'TYPE', 'normal', 'SKIPME', 'yes']);
      await until(() => asked > before && store.available());
      expect(await store.count(ref)).toBe(1);
      const text = JSON.stringify(logger.lines);
      for (const secret of ['tok-1', 'tok-2', url]) expect(text).not.toContain(secret);
    } finally {
      await store.close();
      await admin.configSet('requirepass', password).catch(() => undefined);
      await admin.close();
      metadata.stop(true);
    }
  });
});

describe.skipIf(!(CHAIN && CHAIN_CA))('a CA that is an intermediate (SUPERSCHEMATIC_TEST_MEMORY_STORE_TLS_CHAIN)', () => {
  test('the store trusts it as an anchor', async () => {
    const ca = readFileSync(CHAIN_CA!, 'utf8');
    const store = await openRedisMemoryStore({ store: 'shop-cache', url: CHAIN!, ca, auth: 'none' }, { timings: FAST });
    try {
      await up(store);
      const ref = { declaration: 'views', name: `views:${unique()}` };
      expect(await store.increment(ref, 60_000)).toBe(1);
    } finally {
      await store.close();
    }
  });

  test.skipIf(!TLS)('a server it does not sign never becomes available', async () => {
    const ca = readFileSync(CHAIN_CA!, 'utf8');
    const store = await openRedisMemoryStore({ store: 'shop-cache', url: TLS!, ca, auth: 'none' }, { timings: FAST });
    try {
      await Bun.sleep(500);
      expect(store.available()).toBe(false);
    } finally {
      await store.close();
    }
  });
});
