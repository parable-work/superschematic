/*
Cloudflare Workers Durable Object memory store (D75, #652).

Unlike Workers KV (which lacks atomic increment, single-use claim, and pub/sub),
a SQLite-backed Durable Object provides single-threaded linearizable atomicity
for every D75 primitive:

- increment(ref, ttlMs): atomic counter increment with initial-write TTL
- count(ref): returns live counter value or 0 when absent/expired
- claim(ref, ttlMs): atomic set-if-absent-or-expired for distributed locks
  and cross-isolate single-use MCP confirmation claims (#668)
- delete(ref): deletes counter or claim key, or a whole set
- add(ref, member, ttlMs, maxMembers) / remove(ref, member) /
  members(ref, maxMembers): a set whose members each expire (#1036), read
  by the Durable Object's clock; an add drops the expired members, then
  the ones that expire soonest past maxMembers
- publish(ref, data) / subscribe(ref, handler): cross-isolate pub/sub via
  SSE fan-out inside the key/channel's Durable Object shard
- alarm(): automatic TTL expiration cleanup of ms_counters, ms_claims and
  ms_set_members

Zero node:* imports so this module bundles cleanly for workerd and needs no
@cloudflare/workers-types or nodejs_compat.
*/

import type { DurableObjectSqlCursor } from './durable-stream.js';
import { createLogger, type Logger } from './logger.js';
import {
  checkMaxMembers,
  checkMember,
  checkMessage,
  checkTtl,
  formatMemoryStoreKey,
  MAX_MESSAGE_BYTES,
  MAX_SET_MEMBERS,
  MAX_TTL_MS,
  memoryStorePrefix,
  MemoryStoreUnavailableError,
  segmentProblem,
  type MemoryStore,
  type MessageHandler,
  type Ref,
  type Subscription,
} from './memorystore.js';
import {
  createMemoryStoreMetrics,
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
  type MemoryStoreKeyOp,
  type MemoryStoreMetrics,
  type MeterProvider,
} from './memorystore-metrics.js';
import type { DurableObjectMemoryStoreConnection, MemoryStoreConnection } from './stackconfig.js';

export type { DurableObjectSqlCursor };

/** Minimal Cloudflare Durable Object SQLite storage interface (`ctx.storage.sql`). */
export interface DurableObjectSqlStorage {
  exec<T = Record<string, unknown>>(query: string, ...bindings: unknown[]): DurableObjectSqlCursor<T>;
}

/** Minimal Cloudflare Durable Object storage interface (`ctx.storage`). */
export interface DurableObjectStorage {
  readonly sql: DurableObjectSqlStorage;
  getAlarm?(): Promise<number | null>;
  setAlarm?(scheduledTime: number | Date): Promise<void>;
}

/** Minimal Cloudflare Durable Object state interface (`ctx`). */
export interface DurableObjectState {
  readonly storage: DurableObjectStorage;
  blockConcurrencyWhile?<T>(callback: () => Promise<T>): Promise<T>;
}

/** Minimal Cloudflare Durable Object stub interface. */
export interface DurableObjectStub {
  fetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response>;
}

/** Minimal Cloudflare Durable Object namespace binding interface. */
export interface DurableObjectNamespaceBinding {
  idFromName(name: string): unknown;
  get(id: unknown): DurableObjectStub;
}

/** Whether value is a Cloudflare Durable Object namespace binding. */
export function isDurableObjectNamespace(value: unknown): value is DurableObjectNamespaceBinding {
  return (
    typeof value === 'object' &&
    value !== null &&
    typeof (value as Record<string, unknown>).idFromName === 'function' &&
    typeof (value as Record<string, unknown>).get === 'function'
  );
}

/** Options for MemoryStoreObject (mainly test clock injection). */
export interface MemoryStoreObjectOptions {
  /** Clock in milliseconds; Date.now by default. */
  readonly now?: () => number;
}

/** Options for openDurableObjectMemoryStore. */
export interface DurableObjectMemoryStoreOptions {
  /** Logger for subscriber handler errors; silent by default. */
  readonly logger?: Logger;
  /** Called with a subscription handler error before dropping the message. */
  readonly onHandlerError?: (error: unknown, ref: Ref) => void;
  /** OpenTelemetry meter provider for the five D75 memorystore metrics. */
  readonly meterProvider?: MeterProvider;
}

const DO_ORIGIN = 'https://memorystore.internal';
const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();

function bytesToBase64(bytes: Uint8Array): string {
  let binary = '';
  for (let i = 0; i < bytes.length; i += 0x8000) {
    binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  }
  return btoa(binary);
}

function base64ToBytes(encoded: string): Uint8Array {
  const binary = atob(encoded);
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i);
  }
  return out;
}

function jsonBody(data: unknown, status = 200): Response {
  return new Response(JSON.stringify(data), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

/**
 * SQLite-backed Cloudflare Durable Object implementing D75 MemoryStore
 * counters, claims, TTL alarm cleanup, and cross-isolate SSE pub/sub (#652).
 *
 * Deployed as the `MemoryStoreObject` class by `cloudflare.memorystore`
 * (`extensions/cloudflare/memorystore.go`).
 */
export class MemoryStoreObject {
  private readonly ctx: DurableObjectState;
  private readonly now: () => number;
  private readonly subscribers = new Map<string, Set<ReadableStreamDefaultController<Uint8Array>>>();
  private schemaReady = false;
  private readonly initPromise: Promise<void>;

  constructor(ctx: DurableObjectState, _env?: Record<string, unknown>, options: MemoryStoreObjectOptions = {}) {
    this.ctx = ctx;
    this.now = options.now ?? Date.now;
    const init = async (): Promise<void> => {
      this.ensureSchema();
    };
    this.initPromise = ctx.blockConcurrencyWhile ? ctx.blockConcurrencyWhile(init) : init();
  }

  private ensureSchema(): void {
    if (this.schemaReady) return;
    this.ctx.storage.sql.exec(
      `CREATE TABLE IF NOT EXISTS ms_counters (
        key TEXT PRIMARY KEY,
        value INTEGER NOT NULL,
        expires_at INTEGER NOT NULL
      )`
    );
    this.ctx.storage.sql.exec(
      `CREATE TABLE IF NOT EXISTS ms_claims (
        key TEXT PRIMARY KEY,
        expires_at INTEGER NOT NULL
      )`
    );
    // A set's members, each with its own expiry. SQLite orders TEXT by the
    // bytes of its UTF-8, the order a set's members are answered in.
    this.ctx.storage.sql.exec(
      `CREATE TABLE IF NOT EXISTS ms_set_members (
        key TEXT NOT NULL,
        member TEXT NOT NULL,
        expires_at INTEGER NOT NULL,
        PRIMARY KEY (key, member)
      )`
    );
    this.schemaReady = true;
  }

  private async scheduleAlarmFor(expiresAt: number, now: number): Promise<void> {
    if (!this.ctx.storage.setAlarm) return;
    const current = this.ctx.storage.getAlarm ? await this.ctx.storage.getAlarm() : null;
    if (current === null || current <= now || expiresAt < current) {
      await this.ctx.storage.setAlarm(expiresAt);
    }
  }

  private async rescheduleNextAlarm(): Promise<void> {
    if (!this.ctx.storage.setAlarm) return;
    const cRows = this.ctx.storage.sql.exec<{ next_exp: number | null }>('SELECT MIN(expires_at) AS next_exp FROM ms_counters').toArray();
    const kRows = this.ctx.storage.sql.exec<{ next_exp: number | null }>('SELECT MIN(expires_at) AS next_exp FROM ms_claims').toArray();
    const sRows = this.ctx.storage.sql.exec<{ next_exp: number | null }>('SELECT MIN(expires_at) AS next_exp FROM ms_set_members').toArray();
    const candidates = [cRows[0]?.next_exp, kRows[0]?.next_exp, sRows[0]?.next_exp].filter(
      (v): v is number => typeof v === 'number' && Number.isFinite(v)
    );
    if (candidates.length > 0) {
      await this.ctx.storage.setAlarm(Math.min(...candidates));
    }
  }

  async alarm(): Promise<void> {
    await this.initPromise;
    const now = this.now();
    this.ctx.storage.sql.exec('DELETE FROM ms_counters WHERE expires_at <= ?', now);
    this.ctx.storage.sql.exec('DELETE FROM ms_claims WHERE expires_at <= ?', now);
    this.ctx.storage.sql.exec('DELETE FROM ms_set_members WHERE expires_at <= ?', now);
    await this.rescheduleNextAlarm();
  }

  async fetch(request: Request): Promise<Response> {
    await this.initPromise;
    const url = new URL(request.url);
    const method = request.method.toUpperCase();

    if (method === 'GET' && url.pathname === '/subscribe') {
      const channel = url.searchParams.get('channel') ?? '';
      if (!channel) return jsonBody({ error: 'missing channel' }, 400);
      let controllerRef: ReadableStreamDefaultController<Uint8Array> | undefined;
      const stream = new ReadableStream<Uint8Array>({
        start: controller => {
          controllerRef = controller;
          let set = this.subscribers.get(channel);
          if (!set) {
            set = new Set();
            this.subscribers.set(channel, set);
          }
          set.add(controller);
          // Send initial SSE comment frame so fetch() headers flush immediately.
          controller.enqueue(textEncoder.encode(': ok\n\n'));
        },
        cancel: () => {
          if (controllerRef) {
            const set = this.subscribers.get(channel);
            set?.delete(controllerRef);
            if (set && set.size === 0) this.subscribers.delete(channel);
          }
        },
      });
      return new Response(stream, {
        status: 200,
        headers: {
          'content-type': 'text/event-stream',
          'cache-control': 'no-cache, no-transform',
        },
      });
    }

    if (method !== 'POST') {
      return jsonBody({ error: 'method not allowed' }, 405);
    }

    let body: Record<string, unknown>;
    try {
      body = (await request.json()) as Record<string, unknown>;
    } catch {
      return jsonBody({ error: 'invalid json' }, 400);
    }

    if (url.pathname === '/increment') {
      const key = typeof body.key === 'string' ? body.key : '';
      const ttlMs = typeof body.ttlMs === 'number' ? body.ttlMs : NaN;
      if (!key || !Number.isInteger(ttlMs) || ttlMs < 1 || ttlMs > MAX_TTL_MS) {
        return jsonBody({ error: 'invalid key or ttlMs' }, 400);
      }
      const now = this.now();
      const rows = this.ctx.storage.sql
        .exec<{ value: number; expires_at: number }>('SELECT value, expires_at FROM ms_counters WHERE key = ?', key)
        .toArray();
      const existing = rows[0];
      if (!existing || existing.expires_at <= now) {
        const expiresAt = now + ttlMs;
        this.ctx.storage.sql.exec(
          'INSERT INTO ms_counters (key, value, expires_at) VALUES (?, ?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value, expires_at = excluded.expires_at',
          key,
          1,
          expiresAt
        );
        await this.scheduleAlarmFor(expiresAt, now);
        return jsonBody({ value: 1 });
      }
      const next = existing.value + 1;
      this.ctx.storage.sql.exec('UPDATE ms_counters SET value = ? WHERE key = ?', next, key);
      return jsonBody({ value: next });
    }

    if (url.pathname === '/count') {
      const key = typeof body.key === 'string' ? body.key : '';
      if (!key) return jsonBody({ error: 'missing key' }, 400);
      const now = this.now();
      const rows = this.ctx.storage.sql
        .exec<{ value: number; expires_at: number }>('SELECT value, expires_at FROM ms_counters WHERE key = ?', key)
        .toArray();
      const existing = rows[0];
      if (!existing || existing.expires_at <= now) {
        if (existing) this.ctx.storage.sql.exec('DELETE FROM ms_counters WHERE key = ?', key);
        return jsonBody({ value: 0 });
      }
      return jsonBody({ value: existing.value });
    }

    if (url.pathname === '/claim') {
      const key = typeof body.key === 'string' ? body.key : '';
      const ttlMs = typeof body.ttlMs === 'number' ? body.ttlMs : NaN;
      if (!key || !Number.isInteger(ttlMs) || ttlMs < 1 || ttlMs > MAX_TTL_MS) {
        return jsonBody({ error: 'invalid key or ttlMs' }, 400);
      }
      const now = this.now();
      const rows = this.ctx.storage.sql
        .exec<{ expires_at: number }>('SELECT expires_at FROM ms_claims WHERE key = ?', key)
        .toArray();
      const existing = rows[0];
      if (existing && existing.expires_at > now) {
        return jsonBody({ claimed: false });
      }
      const expiresAt = now + ttlMs;
      this.ctx.storage.sql.exec(
        'INSERT INTO ms_claims (key, expires_at) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET expires_at = excluded.expires_at',
        key,
        expiresAt
      );
      await this.scheduleAlarmFor(expiresAt, now);
      return jsonBody({ claimed: true });
    }

    if (url.pathname === '/delete') {
      const key = typeof body.key === 'string' ? body.key : '';
      if (!key) return jsonBody({ error: 'missing key' }, 400);
      this.ctx.storage.sql.exec('DELETE FROM ms_counters WHERE key = ?', key);
      this.ctx.storage.sql.exec('DELETE FROM ms_claims WHERE key = ?', key);
      this.ctx.storage.sql.exec('DELETE FROM ms_set_members WHERE key = ?', key);
      return new Response(null, { status: 204 });
    }

    if (url.pathname === '/set-add') {
      const key = typeof body.key === 'string' ? body.key : '';
      const member = typeof body.member === 'string' ? body.member : '';
      const ttlMs = typeof body.ttlMs === 'number' ? body.ttlMs : NaN;
      const maxMembers = typeof body.maxMembers === 'number' ? body.maxMembers : NaN;
      if (!key || segmentProblem(member) !== undefined || !Number.isInteger(ttlMs) || ttlMs < 1 || ttlMs > MAX_TTL_MS) {
        return jsonBody({ error: 'invalid key, member or ttlMs' }, 400);
      }
      if (!Number.isInteger(maxMembers) || maxMembers < 1 || maxMembers > MAX_SET_MEMBERS) {
        return jsonBody({ error: 'invalid maxMembers' }, 400);
      }
      const now = this.now();
      const expiresAt = now + ttlMs;
      this.ctx.storage.sql.exec('DELETE FROM ms_set_members WHERE key = ? AND expires_at <= ?', key, now);
      this.ctx.storage.sql.exec(
        'INSERT INTO ms_set_members (key, member, expires_at) VALUES (?, ?, ?) ON CONFLICT(key, member) DO UPDATE SET expires_at = excluded.expires_at',
        key,
        member,
        expiresAt
      );
      // Past maxMembers, the ones that expire soonest go, of those the
      // lowest members: what is left is the first maxMembers by expiry,
      // then by member, both descending.
      this.ctx.storage.sql.exec(
        `DELETE FROM ms_set_members WHERE key = ? AND member IN (
          SELECT member FROM ms_set_members WHERE key = ? ORDER BY expires_at DESC, member DESC LIMIT -1 OFFSET ?
        )`,
        key,
        key,
        maxMembers
      );
      await this.scheduleAlarmFor(expiresAt, now);
      return new Response(null, { status: 204 });
    }

    if (url.pathname === '/set-remove') {
      const key = typeof body.key === 'string' ? body.key : '';
      const member = typeof body.member === 'string' ? body.member : '';
      if (!key || segmentProblem(member) !== undefined) return jsonBody({ error: 'invalid key or member' }, 400);
      this.ctx.storage.sql.exec('DELETE FROM ms_set_members WHERE key = ? AND member = ?', key, member);
      return new Response(null, { status: 204 });
    }

    if (url.pathname === '/set-members') {
      const key = typeof body.key === 'string' ? body.key : '';
      const maxMembers = typeof body.maxMembers === 'number' ? body.maxMembers : NaN;
      if (!key || !Number.isInteger(maxMembers) || maxMembers < 1 || maxMembers > MAX_SET_MEMBERS) {
        return jsonBody({ error: 'invalid key or maxMembers' }, 400);
      }
      const rows = this.ctx.storage.sql
        .exec<{ member: string }>(
          `SELECT member FROM (
            SELECT member FROM ms_set_members WHERE key = ? AND expires_at > ? ORDER BY expires_at DESC, member DESC LIMIT ?
          ) ORDER BY member`,
          key,
          this.now(),
          maxMembers
        )
        .toArray();
      return jsonBody({ members: rows.map(row => row.member) });
    }

    if (url.pathname === '/publish') {
      const channel = typeof body.channel === 'string' ? body.channel : '';
      const dataBase64 = typeof body.dataBase64 === 'string' ? body.dataBase64 : '';
      if (!channel) return jsonBody({ error: 'missing channel' }, 400);
      let decoded: Uint8Array;
      try {
        decoded = base64ToBytes(dataBase64);
      } catch {
        return jsonBody({ error: 'invalid dataBase64' }, 400);
      }
      if (decoded.byteLength > MAX_MESSAGE_BYTES) {
        return jsonBody({ error: 'message too large' }, 413);
      }
      const set = this.subscribers.get(channel);
      let delivered = 0;
      if (set && set.size > 0) {
        const frame = textEncoder.encode(`data: ${dataBase64}\n\n`);
        for (const controller of [...set]) {
          try {
            controller.enqueue(frame);
            delivered++;
          } catch {
            set.delete(controller);
          }
        }
        if (set.size === 0) this.subscribers.delete(channel);
      }
      return jsonBody({ delivered });
    }

    return jsonBody({ error: 'not found' }, 404);
  }
}

/**
 * Opens a Cloudflare Workers Durable Object MemoryStore (D75, #652).
 *
 * Each key or channel is sharded to its own Durable Object instance named
 * `<prefix>:<ref.name>` so concurrent keys never contend while all isolates
 * sharing a key or channel hit the same strongly consistent SQLite DO.
 */
export function openDurableObjectMemoryStore(
  namespace: DurableObjectNamespaceBinding,
  connection: Pick<DurableObjectMemoryStoreConnection, 'store' | 'member'> | MemoryStoreConnection,
  options: DurableObjectMemoryStoreOptions = {}
): MemoryStore {
  return new DurableObjectMemoryStore(namespace, connection.store, connection.member, options);
}

class DurableObjectMemoryStore implements MemoryStore {
  readonly name: string;
  private readonly logger: Logger;
  private readonly metrics: MemoryStoreMetrics;
  private readonly onHandlerError: (error: unknown, ref: Ref) => void;
  private readonly activeControllers = new Set<AbortController>();
  private closed = false;

  constructor(
    private readonly namespace: DurableObjectNamespaceBinding,
    store: string,
    member: string | undefined,
    options: DurableObjectMemoryStoreOptions
  ) {
    this.name = memoryStorePrefix(store, member);
    this.logger = (options.logger ?? createLogger({ memoryStore: this.name })).child({ memoryStore: this.name });
    this.onHandlerError =
      options.onHandlerError ??
      ((error, ref) => {
        this.logger.warn('memory store subscriber handler failed', { declaration: ref.declaration, error });
      });
    this.metrics = createMemoryStoreMetrics(options.meterProvider, this.name, () => this.available());
  }

  available(): boolean {
    return !this.closed;
  }

  recordDecodeFailure(declaration: string): void {
    this.metrics.decodeFailure(declaration);
  }

  private fullKey(ref: Ref): string {
    return formatMemoryStoreKey(this.name, ref);
  }

  private stubFor(fullKey: string): DurableObjectStub {
    return this.namespace.get(this.namespace.idFromName(fullKey));
  }

  private async postJson<T>(path: string, ref: Ref, payload: Record<string, unknown>, op?: MemoryStoreKeyOp): Promise<T> {
    if (this.closed) {
      if (op) this.metrics.key(ref.declaration, op, OUTCOME_UNAVAILABLE);
      throw new MemoryStoreUnavailableError(this.name, 'closed');
    }
    const full = this.fullKey(ref);
    let response: Response;
    try {
      response = await this.stubFor(full).fetch(`${DO_ORIGIN}${path}`, {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify(payload),
      });
    } catch (error) {
      if (op) this.metrics.key(ref.declaration, op, OUTCOME_UNAVAILABLE);
      throw new MemoryStoreUnavailableError(this.name, 'unavailable', { cause: error });
    }
    if (!response.ok) {
      const outcome = response.status >= 500 ? OUTCOME_UNAVAILABLE : OUTCOME_ERROR;
      if (op) this.metrics.key(ref.declaration, op, outcome);
      throw new MemoryStoreUnavailableError(this.name, `returned ${response.status}`);
    }
    if (op) this.metrics.key(ref.declaration, op, OUTCOME_OK);
    if (response.status === 204) return undefined as T;
    return (await response.json()) as T;
  }

  async publish(ref: Ref, data: Uint8Array): Promise<void> {
    try {
      checkMessage(data);
    } catch (error) {
      this.metrics.publish(ref.declaration, OUTCOME_TOO_LARGE);
      throw error;
    }
    if (this.closed) {
      this.metrics.publish(ref.declaration, OUTCOME_UNAVAILABLE);
      throw new MemoryStoreUnavailableError(this.name, 'closed');
    }
    const full = this.fullKey(ref);
    try {
      const response = await this.stubFor(full).fetch(`${DO_ORIGIN}/publish`, {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ channel: full, dataBase64: bytesToBase64(data) }),
      });
      if (!response.ok) {
        this.metrics.publish(ref.declaration, response.status === 413 ? OUTCOME_TOO_LARGE : OUTCOME_UNAVAILABLE);
        if (response.status === 413) {
          throw new RangeError(`a message of ${data.byteLength} bytes is refused; a memory store message holds at most ${MAX_MESSAGE_BYTES}`);
        }
        throw new MemoryStoreUnavailableError(this.name, `returned ${response.status}`);
      }
      this.metrics.publish(ref.declaration, OUTCOME_OK);
    } catch (error) {
      if (error instanceof RangeError || error instanceof MemoryStoreUnavailableError) throw error;
      this.metrics.publish(ref.declaration, OUTCOME_UNAVAILABLE);
      throw new MemoryStoreUnavailableError(this.name, 'unavailable', { cause: error });
    }
  }

  async subscribe(ref: Ref, handler: MessageHandler): Promise<Subscription> {
    if (this.closed) {
      throw new MemoryStoreUnavailableError(this.name, 'closed');
    }
    const full = this.fullKey(ref);
    const abort = new AbortController();
    this.activeControllers.add(abort);
    let response: Response;
    try {
      response = await this.stubFor(full).fetch(`${DO_ORIGIN}/subscribe?channel=${encodeURIComponent(full)}`, {
        method: 'GET',
        headers: { accept: 'text/event-stream' },
        signal: abort.signal,
      });
    } catch (error) {
      this.activeControllers.delete(abort);
      throw new MemoryStoreUnavailableError(this.name, 'unavailable', { cause: error });
    }
    if (!response.ok || !response.body) {
      this.activeControllers.delete(abort);
      throw new MemoryStoreUnavailableError(this.name, `returned ${response.status}`);
    }
    const reader = response.body.getReader();
    let active = true;

    const pump = (async () => {
      let buffer = '';
      try {
        while (active && !abort.signal.aborted) {
          const { done, value } = await reader.read();
          if (done) break;
          buffer += textDecoder.decode(value, { stream: true });
          let split = buffer.indexOf('\n\n');
          while (split >= 0) {
            const frame = buffer.slice(0, split);
            buffer = buffer.slice(split + 2);
            for (const line of frame.split('\n')) {
              if (!line.startsWith('data:')) continue;
              const payload = line.slice(5).trim();
              if (!payload) continue;
              try {
                const bytes = base64ToBytes(payload);
                this.metrics.receive(ref.declaration);
                await handler(bytes);
              } catch (error) {
                this.onHandlerError(error, ref);
              }
            }
            split = buffer.indexOf('\n\n');
          }
        }
      } catch {
        // Stream aborted or closed.
      } finally {
        active = false;
        this.activeControllers.delete(abort);
        try {
          reader.releaseLock();
        } catch {
          // Ignore lock release errors.
        }
      }
    })();

    return {
      unsubscribe: async () => {
        if (!active) return;
        active = false;
        abort.abort();
        this.activeControllers.delete(abort);
        try {
          await reader.cancel();
        } catch {
          // Ignore cancel errors.
        }
        await pump;
      },
    };
  }

  async increment(ref: Ref, ttlMs: number): Promise<number> {
    checkTtl(ttlMs);
    const full = this.fullKey(ref);
    const res = await this.postJson<{ value: number }>('/increment', ref, { key: full, ttlMs }, OP_INCREMENT);
    return res.value;
  }

  async count(ref: Ref): Promise<number> {
    const full = this.fullKey(ref);
    const res = await this.postJson<{ value: number }>('/count', ref, { key: full }, OP_COUNT);
    return res.value;
  }

  async claim(ref: Ref, ttlMs: number): Promise<boolean> {
    checkTtl(ttlMs);
    const full = this.fullKey(ref);
    const res = await this.postJson<{ claimed: boolean }>('/claim', ref, { key: full, ttlMs }, OP_CLAIM);
    return res.claimed;
  }

  async delete(ref: Ref): Promise<void> {
    const full = this.fullKey(ref);
    await this.postJson<void>('/delete', ref, { key: full }, OP_DELETE);
  }

  async add(ref: Ref, member: string, ttlMs: number, maxMembers: number): Promise<void> {
    checkMember(ref.declaration, member);
    checkTtl(ttlMs);
    checkMaxMembers(maxMembers);
    await this.postJson<void>('/set-add', ref, { key: this.fullKey(ref), member, ttlMs, maxMembers }, OP_ADD);
  }

  async remove(ref: Ref, member: string): Promise<void> {
    checkMember(ref.declaration, member);
    await this.postJson<void>('/set-remove', ref, { key: this.fullKey(ref), member }, OP_REMOVE);
  }

  async members(ref: Ref, maxMembers: number): Promise<string[]> {
    checkMaxMembers(maxMembers);
    const res = await this.postJson<{ members: string[] }>('/set-members', ref, { key: this.fullKey(ref), maxMembers }, OP_MEMBERS);
    return res.members;
  }

  async close(): Promise<void> {
    if (this.closed) return;
    this.closed = true;
    for (const controller of this.activeControllers) {
      controller.abort();
    }
    this.activeControllers.clear();
    this.metrics.close();
  }
}
