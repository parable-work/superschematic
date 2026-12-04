import type { Principal } from './auth.js';
import { requestIdOf } from './envelope.js';
import { Channel, jsonCodec, type MemoryStore, type Subscription } from './memorystore.js';
import { ErrorCode, HttpProblem, problemResponse } from './problem.js';

/*
Workers-safe durable resumable streaming turns (#793).
Imports nothing from node: or pg so it bundles cleanly for Cloudflare workerd.

Solves leave-and-come-back interactive streaming turns (such as AI chat turns):
  1. `runDetached(...)` decouples the producer from the client's HTTP request
     AbortSignal and hands background execution to `ctx.waitUntil` (on Workers),
     so closing/refreshing the browser tab never cancels the turn.
  2. Every emitted event is appended with a monotonic integer `seq` to an
     append-only event log (in-memory, MemoryStore/Redis pub-sub, or a
     per-stream Cloudflare Durable Object backed by SQLite storage).
  3. Any tab or device can attach or re-attach mid-turn with `Last-Event-ID`
     (or `?after=<seq>`), receiving zero-gap, zero-duplicate replay followed by
     live SSE deltas without DB polling.
  4. Per-stream owner / authorize checks fail closed (403) before replaying
     any event.
*/

/** Default stream retention TTL in seconds (1 hour). */
export const DEFAULT_DURABLE_STREAM_TTL_SECONDS = 3600;

/** Default maximum number of events kept per stream log. */
export const DEFAULT_DURABLE_STREAM_MAX_EVENTS = 10_000;

/** Default SSE keep-alive heartbeat interval in milliseconds. */
export const DEFAULT_DURABLE_STREAM_HEARTBEAT_MS = 15_000;

/** Default SSE connection lifetime in seconds before emitting `event: reconnect`. */
export const DEFAULT_DURABLE_STREAM_MAX_LIFETIME_SECONDS = 55;

/** Lifecycle state of a durable resumable stream. */
export type DurableStreamStatus = 'open' | 'completed' | 'failed' | 'cancelled';

/** One persisted, ordered event in a durable resumable stream. */
export interface DurableStreamEvent {
  readonly seq: number;
  readonly event: string;
  readonly data: unknown;
  readonly at: string;
}

/** Point-in-time snapshot of a durable stream and its events past a cursor. */
export interface DurableStreamSnapshot {
  readonly streamId: string;
  readonly status: DurableStreamStatus;
  readonly owner?: string;
  readonly metadata?: Readonly<Record<string, unknown>>;
  readonly lastSeq: number;
  readonly createdAt: string;
  readonly updatedAt: string;
  readonly expiresAt: string;
  readonly events: readonly DurableStreamEvent[];
}

/** Options when opening a new durable stream log. */
export interface DurableStreamCreateOptions {
  /** Principal subject owning this stream (checked automatically on subscribe unless authorize overrides). */
  readonly owner?: string;
  /** Optional non-secret stream metadata (e.g. conversationId, turnId). */
  readonly metadata?: Readonly<Record<string, unknown>>;
  /** Retention TTL in seconds (default 3600). */
  readonly ttlSeconds?: number;
}

/** Writer handed to the producer function in `runDetached`. */
export interface DurableStreamWriter {
  readonly streamId: string;
  /** Aborts only if `broker.cancel(streamId)` is called — never when an HTTP client disconnects. */
  readonly signal: AbortSignal;
  emit(event: string, data: unknown): Promise<DurableStreamEvent>;
  done(data?: unknown, event?: string): Promise<DurableStreamEvent>;
  fail(error: string | Error, code?: string): Promise<DurableStreamEvent>;
}

/** Options when subscribing an HTTP client to a durable stream over SSE. */
export interface DurableStreamSubscribeOptions {
  /** Authenticated caller principal; compared against `snapshot.owner` when set. */
  readonly principal?: Principal | null;
  /** Custom authorization predicate; returning false responds with 403 Forbidden. */
  readonly authorize?: (
    snapshot: Pick<DurableStreamSnapshot, 'streamId' | 'owner' | 'metadata'>,
    principal: Principal | null | undefined
  ) => boolean | Promise<boolean>;
  /** Explicit cursor override; otherwise parsed from `Last-Event-ID` header or `?after=` query param. */
  readonly afterSeq?: number;
  /** Keep-alive SSE comment interval in milliseconds (0 disables; default 15000). */
  readonly heartbeatMs?: number;
  /** Max SSE connection lifetime in seconds before emitting `event: reconnect` (0 disables; default 55). */
  readonly maxLifetimeSeconds?: number;
  /** Extra HTTP response headers merged onto the SSE response. */
  readonly headers?: HeadersInit;
}

/** Options for `runDetached`: combines creation, subscription, and `waitUntil` handoff. */
export interface DurableStreamDetachedOptions extends DurableStreamCreateOptions, DurableStreamSubscribeOptions {
  /**
   * Background lifetime hook (e.g., `ctx.waitUntil` from `RequestContext.waitUntil` on
   * Cloudflare Workers). Keeps the producer running after client disconnect.
   */
  readonly waitUntil?: (promise: Promise<unknown>) => void;
  /** Optional hook invoked if the producer throws after recording the terminal error event. */
  readonly onError?: (error: unknown) => void;
}

/** Platform-agnostic durable resumable stream broker contract. */
export interface DurableStreamBroker {
  create(streamId: string, options?: DurableStreamCreateOptions): Promise<DurableStreamSnapshot>;
  append(streamId: string, event: string, data: unknown): Promise<DurableStreamEvent>;
  complete(streamId: string, data?: unknown, event?: string): Promise<DurableStreamEvent>;
  fail(streamId: string, error: string | Error, code?: string): Promise<DurableStreamEvent>;
  cancel(streamId: string, reason?: string): Promise<DurableStreamEvent>;
  read(streamId: string, options?: { readonly afterSeq?: number; readonly limit?: number }): Promise<DurableStreamSnapshot | null>;
  subscribe(streamId: string, request: Request, options?: DurableStreamSubscribeOptions): Promise<Response>;
  runDetached(
    streamId: string,
    request: Request,
    producer: (writer: DurableStreamWriter) => Promise<void> | void,
    options?: DurableStreamDetachedOptions
  ): Promise<Response>;
  prune?(now?: Date): Promise<number>;
}

const STREAM_ID_RE = /^[A-Za-z0-9._:-]{1,128}$/u;
const TERMINAL_STATUSES = new Set<DurableStreamStatus>(['completed', 'failed', 'cancelled']);

function validateStreamId(streamId: string): string {
  const trimmed = streamId.trim();
  if (!STREAM_ID_RE.test(trimmed)) {
    throw new HttpProblem(400, `Invalid durable stream id "${streamId}"`, { code: ErrorCode.BAD_REQUEST });
  }
  return trimmed;
}

function isTerminalStatus(status: DurableStreamStatus): boolean {
  return TERMINAL_STATUSES.has(status);
}

/** Parses `afterSeq` from an explicit option, `Last-Event-ID` header, or `?after=` query parameter. */
export function parseDurableStreamCursor(request: Request, explicitAfterSeq?: number): number {
  if (typeof explicitAfterSeq === 'number' && Number.isFinite(explicitAfterSeq) && explicitAfterSeq >= 0) {
    return Math.floor(explicitAfterSeq);
  }
  const header = request.headers.get('last-event-id')?.trim();
  if (header) {
    const colon = header.indexOf(':');
    const raw = colon >= 0 ? header.slice(0, colon) : header;
    const parsed = Number.parseInt(raw, 10);
    if (Number.isFinite(parsed) && parsed >= 0) return parsed;
  }
  try {
    const url = new URL(request.url);
    const q = url.searchParams.get('after')?.trim();
    if (q) {
      const parsed = Number.parseInt(q, 10);
      if (Number.isFinite(parsed) && parsed >= 0) return parsed;
    }
  } catch {
    // Malformed URL falls back to 0.
  }
  return 0;
}

/** Encodes a durable stream event into standard SSE wire framing (`id`, `event`, `data`). */
export function formatDurableSseEvent(ev: DurableStreamEvent): string {
  const eventName = ev.event.replace(/[\r\n]+/gu, ' ').trim() || 'message';
  const payload = JSON.stringify(ev.data ?? null);
  return `id: ${ev.seq}\nevent: ${eventName}\ndata: ${payload}\n\n`;
}

function sseResponseHeaders(streamId: string, extra?: HeadersInit): Headers {
  const headers = new Headers(extra);
  headers.set('content-type', 'text/event-stream; charset=utf-8');
  headers.set('cache-control', 'no-cache, no-transform');
  headers.set('x-accel-buffering', 'no');
  headers.set('x-stream-id', streamId);
  return headers;
}

async function authorizeSnapshot(
  snapshot: Pick<DurableStreamSnapshot, 'streamId' | 'owner' | 'metadata'>,
  options: DurableStreamSubscribeOptions | undefined
): Promise<boolean> {
  if (options?.authorize) {
    return Boolean(await options.authorize(snapshot, options.principal));
  }
  if (snapshot.owner !== undefined && snapshot.owner !== '') {
    return options?.principal?.subject === snapshot.owner;
  }
  return true;
}

function errorDetailOf(error: string | Error): string {
  return error instanceof Error ? error.message || error.name : String(error);
}

/** Shared detached producer runner decoupled from the initiating HTTP request's AbortSignal. */
async function runDetachedOnBroker(
  broker: DurableStreamBroker,
  streamId: string,
  request: Request,
  producer: (writer: DurableStreamWriter) => Promise<void> | void,
  options: DurableStreamDetachedOptions | undefined,
  onCancelController?: { register(id: string, ac: AbortController): () => void }
): Promise<Response> {
  const id = validateStreamId(streamId);
  const owner = options?.owner ?? options?.principal?.subject;
  await broker.create(id, {
    ...(owner ? { owner } : {}),
    ...(options?.metadata ? { metadata: options.metadata } : {}),
    ...(options?.ttlSeconds !== undefined ? { ttlSeconds: options.ttlSeconds } : {}),
  });
  const response = await broker.subscribe(id, request, {
    ...options,
    afterSeq: options?.afterSeq ?? 0,
  });

  const controller = new AbortController();
  const unregister = onCancelController?.register(id, controller);
  let closed = false;
  const writer: DurableStreamWriter = {
    streamId: id,
    signal: controller.signal,
    async emit(event, data) {
      return broker.append(id, event, data);
    },
    async done(data, event) {
      closed = true;
      return broker.complete(id, data, event);
    },
    async fail(error, code) {
      closed = true;
      return broker.fail(id, error, code);
    },
  };

  const work = (async () => {
    try {
      await producer(writer);
      if (!closed && !controller.signal.aborted) {
        closed = true;
        await broker.complete(id, {});
      }
    } catch (err) {
      if (!closed) {
        closed = true;
        await broker.fail(id, err instanceof Error ? err : String(err)).catch(() => undefined);
      }
      options?.onError?.(err);
    } finally {
      unregister?.();
    }
  })();

  if (options?.waitUntil) {
    options.waitUntil(work);
  } else {
    void work;
  }
  return response;
}

interface InternalStreamRecord {
  streamId: string;
  status: DurableStreamStatus;
  owner?: string;
  metadata?: Readonly<Record<string, unknown>>;
  lastSeq: number;
  createdAt: string;
  updatedAt: string;
  expiresAtMs: number;
  events: DurableStreamEvent[];
}

type StreamListener = (event: DurableStreamEvent, status: DurableStreamStatus) => void;

export interface MemoryDurableStreamBrokerOptions {
  readonly defaultTtlSeconds?: number;
  readonly maxEventsPerStream?: number;
  readonly now?: () => Date;
}

/**
 * In-process Workers-safe DurableStreamBroker for local Bun/Node dev,
 * single-instance servers, and tests.
 */
export function createMemoryDurableStreamBroker(options: MemoryDurableStreamBrokerOptions = {}): DurableStreamBroker {
  const defaultTtlSeconds = options.defaultTtlSeconds ?? DEFAULT_DURABLE_STREAM_TTL_SECONDS;
  const maxEvents = options.maxEventsPerStream ?? DEFAULT_DURABLE_STREAM_MAX_EVENTS;
  const now = options.now ?? (() => new Date());
  const streams = new Map<string, InternalStreamRecord>();
  const listeners = new Map<string, Set<StreamListener>>();
  const cancelControllers = new Map<string, Set<AbortController>>();

  const registerCancel = (id: string, ac: AbortController): (() => void) => {
    let set = cancelControllers.get(id);
    if (!set) {
      set = new Set();
      cancelControllers.set(id, set);
    }
    set.add(ac);
    return () => {
      set?.delete(ac);
      if (set && set.size === 0) cancelControllers.delete(id);
    };
  };

  const toSnapshot = (rec: InternalStreamRecord, afterSeq = 0, limit?: number): DurableStreamSnapshot => {
    let events = rec.events.filter(e => e.seq > afterSeq);
    if (limit !== undefined && limit >= 0) events = events.slice(0, limit);
    return {
      streamId: rec.streamId,
      status: rec.status,
      ...(rec.owner ? { owner: rec.owner } : {}),
      ...(rec.metadata ? { metadata: rec.metadata } : {}),
      lastSeq: rec.lastSeq,
      createdAt: rec.createdAt,
      updatedAt: rec.updatedAt,
      expiresAt: new Date(rec.expiresAtMs).toISOString(),
      events,
    };
  };

  const liveRecord = (id: string): InternalStreamRecord | undefined => {
    const rec = streams.get(id);
    if (!rec) return undefined;
    if (rec.expiresAtMs <= now().getTime()) {
      streams.delete(id);
      listeners.delete(id);
      return undefined;
    }
    return rec;
  };

  const notify = (id: string, event: DurableStreamEvent, status: DurableStreamStatus): void => {
    const subs = listeners.get(id);
    if (!subs) return;
    for (const listener of [...subs]) {
      try {
        listener(event, status);
      } catch {
        // One failing subscriber never blocks fan-out to other tabs.
      }
    }
  };

  const pushEvent = (id: string, event: string, data: unknown, nextStatus?: DurableStreamStatus): DurableStreamEvent => {
    const rec = liveRecord(id);
    if (!rec) {
      throw new HttpProblem(404, `Durable stream "${id}" not found`, { code: ErrorCode.NOT_FOUND });
    }
    if (isTerminalStatus(rec.status)) {
      throw new HttpProblem(409, `Durable stream "${id}" is already ${rec.status}`, { code: ErrorCode.CONFLICT });
    }
    const at = now().toISOString();
    const seq = rec.lastSeq + 1;
    const ev: DurableStreamEvent = { seq, event, data, at };
    rec.lastSeq = seq;
    rec.updatedAt = at;
    if (nextStatus) rec.status = nextStatus;
    rec.events.push(ev);
    if (rec.events.length > maxEvents) {
      rec.events.splice(0, rec.events.length - maxEvents);
    }
    notify(id, ev, rec.status);
    return ev;
  };

  const broker: DurableStreamBroker = {
    async create(streamId, opts) {
      const id = validateStreamId(streamId);
      const existing = liveRecord(id);
      if (existing) return toSnapshot(existing, 0);
      const createdAtDate = now();
      const ttl = Math.max(1, Math.floor(opts?.ttlSeconds ?? defaultTtlSeconds));
      const iso = createdAtDate.toISOString();
      const rec: InternalStreamRecord = {
        streamId: id,
        status: 'open',
        ...(opts?.owner ? { owner: opts.owner } : {}),
        ...(opts?.metadata ? { metadata: opts.metadata } : {}),
        lastSeq: 0,
        createdAt: iso,
        updatedAt: iso,
        expiresAtMs: createdAtDate.getTime() + ttl * 1000,
        events: [],
      };
      streams.set(id, rec);
      return toSnapshot(rec, 0);
    },

    async append(streamId, event, data) {
      return pushEvent(validateStreamId(streamId), event, data);
    },

    async complete(streamId, data = {}, event = 'done') {
      return pushEvent(validateStreamId(streamId), event, data, 'completed');
    },

    async fail(streamId, error, code) {
      const detail = errorDetailOf(error);
      return pushEvent(validateStreamId(streamId), 'error', { error: detail, ...(code ? { code } : {}) }, 'failed');
    },

    async cancel(streamId, reason = 'cancelled') {
      const id = validateStreamId(streamId);
      const ctrls = cancelControllers.get(id);
      if (ctrls) {
        for (const ac of [...ctrls]) ac.abort(reason);
      }
      return pushEvent(id, 'cancelled', { reason }, 'cancelled');
    },

    async read(streamId, opts) {
      const rec = liveRecord(validateStreamId(streamId));
      if (!rec) return null;
      return toSnapshot(rec, opts?.afterSeq ?? 0, opts?.limit);
    },

    async subscribe(streamId, request, opts) {
      const id = validateStreamId(streamId);
      const rec = liveRecord(id);
      if (!rec) {
        return problemResponse(new HttpProblem(404, `Durable stream "${id}" not found`, { code: ErrorCode.NOT_FOUND }), requestIdOf(request));
      }
      const allowed = await authorizeSnapshot(toSnapshot(rec, 0, 0), opts);
      if (!allowed) {
        return problemResponse(new HttpProblem(403, 'Not authorized to read this stream', { code: ErrorCode.FORBIDDEN }), requestIdOf(request));
      }
      const afterSeq = parseDurableStreamCursor(request, opts?.afterSeq);
      const heartbeatMs = opts?.heartbeatMs ?? DEFAULT_DURABLE_STREAM_HEARTBEAT_MS;
      const maxLifetimeSeconds = opts?.maxLifetimeSeconds ?? DEFAULT_DURABLE_STREAM_MAX_LIFETIME_SECONDS;
      const encoder = new TextEncoder();

      let unsubscribe: (() => void) | undefined;
      let heartbeatTimer: ReturnType<typeof setInterval> | undefined;
      let lifetimeTimer: ReturnType<typeof setTimeout> | undefined;
      let closed = false;

      const cleanup = () => {
        if (closed) return;
        closed = true;
        unsubscribe?.();
        if (heartbeatTimer !== undefined) clearInterval(heartbeatTimer);
        if (lifetimeTimer !== undefined) clearTimeout(lifetimeTimer);
      };

      const body = new ReadableStream<Uint8Array>({
        start(controller) {
          let sentSeq = afterSeq;
          const sendText = (text: string) => {
            if (closed) return;
            try {
              controller.enqueue(encoder.encode(text));
            } catch {
              cleanup();
            }
          };
          const closeStream = () => {
            if (closed) return;
            cleanup();
            try {
              controller.close();
            } catch {
              // Already closed.
            }
          };

          // Subscribe before reading replay to guarantee zero-gap, zero-duplicate delivery.
          let replaying = true;
          const buffered: { event: DurableStreamEvent; status: DurableStreamStatus }[] = [];
          const onEvent: StreamListener = (event, status) => {
            if (closed) return;
            if (replaying) {
              buffered.push({ event, status });
              return;
            }
            if (event.seq <= sentSeq) return;
            sentSeq = event.seq;
            sendText(formatDurableSseEvent(event));
            if (isTerminalStatus(status)) closeStream();
          };
          let set = listeners.get(id);
          if (!set) {
            set = new Set();
            listeners.set(id, set);
          }
          set.add(onEvent);
          unsubscribe = () => {
            set?.delete(onEvent);
            if (set && set.size === 0) listeners.delete(id);
          };

          const current = liveRecord(id);
          if (!current) {
            closeStream();
            return;
          }
          for (const ev of current.events) {
            if (ev.seq <= sentSeq) continue;
            sentSeq = ev.seq;
            sendText(formatDurableSseEvent(ev));
          }
          replaying = false;
          let latestStatus: DurableStreamStatus = current.status;
          for (const item of buffered) {
            latestStatus = item.status;
            if (item.event.seq <= sentSeq) continue;
            sentSeq = item.event.seq;
            sendText(formatDurableSseEvent(item.event));
          }
          if (isTerminalStatus(latestStatus)) {
            closeStream();
            return;
          }

          const onAbort = () => closeStream();
          if (request.signal.aborted) {
            closeStream();
            return;
          }
          request.signal.addEventListener('abort', onAbort, { once: true });
          const origUnsub = unsubscribe;
          unsubscribe = () => {
            request.signal.removeEventListener('abort', onAbort);
            origUnsub?.();
          };

          if (heartbeatMs > 0) {
            heartbeatTimer = setInterval(() => sendText(': keepalive\n\n'), heartbeatMs);
          }
          if (maxLifetimeSeconds > 0) {
            lifetimeTimer = setTimeout(() => {
              sendText(`event: reconnect\ndata: ${JSON.stringify({ afterSeq: sentSeq })}\n\n`);
              closeStream();
            }, maxLifetimeSeconds * 1000);
          }
        },
        cancel() {
          cleanup();
        },
      });

      return new Response(body, { status: 200, headers: sseResponseHeaders(id, opts?.headers) });
    },

    async runDetached(streamId, request, producer, opts) {
      return runDetachedOnBroker(broker, streamId, request, producer, opts, { register: registerCancel });
    },

    async prune(at = now()) {
      const cutoff = at.getTime();
      let removed = 0;
      for (const [id, rec] of streams.entries()) {
        if (rec.expiresAtMs <= cutoff) {
          streams.delete(id);
          listeners.delete(id);
          removed++;
        }
      }
      return removed;
    },
  };

  return broker;
}

/** Pluggable backing persistence for `createMemoryStoreDurableStreamBroker` (e.g. Bucket, DB, KV, or default Map). */
export interface DurableStreamStateStore {
  get(streamId: string): Promise<DurableStreamSnapshot | null>;
  set(streamId: string, state: DurableStreamSnapshot, ttlMs: number): Promise<void>;
  delete?(streamId: string): Promise<void>;
}

export interface MemoryStoreDurableStreamBrokerOptions {
  /** MemoryStore pub/sub channel declaration prefix (default 'durable-stream'). */
  readonly prefix?: string;
  /** Optional persistent log store shared across replicas (defaults to in-process Map). */
  readonly stateStore?: DurableStreamStateStore;
  readonly defaultTtlSeconds?: number;
  readonly maxEventsPerStream?: number;
  readonly now?: () => Date;
}

interface PublishedMemoryStreamDelta {
  readonly event: DurableStreamEvent;
  readonly status: DurableStreamStatus;
}

const deltaCodec = jsonCodec<PublishedMemoryStreamDelta>(raw => {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) throw new Error('invalid durable stream delta');
  const obj = raw as Record<string, unknown>;
  if (!obj.event || typeof obj.event !== 'object' || typeof obj.status !== 'string') {
    throw new Error('invalid durable stream delta payload');
  }
  return { event: obj.event as DurableStreamEvent, status: obj.status as DurableStreamStatus };
});

function createInProcessStateStore(): DurableStreamStateStore {
  const map = new Map<string, { state: DurableStreamSnapshot; expiresAtMs: number }>();
  return {
    async get(streamId) {
      const hit = map.get(streamId);
      if (!hit) return null;
      if (hit.expiresAtMs <= Date.now()) {
        map.delete(streamId);
        return null;
      }
      return hit.state;
    },
    async set(streamId, state, ttlMs) {
      map.set(streamId, { state, expiresAtMs: Date.now() + Math.max(1000, ttlMs) });
    },
    async delete(streamId) {
      map.delete(streamId);
    },
  };
}

/**
 * Multi-replica DurableStreamBroker backed by `superschematic`'s MemoryStore
 * pub/sub `Channel` (Redis or InProcess) and a pluggable `DurableStreamStateStore`:
 * persists each event FIRST, then fans out live deltas across replicas over the
 * MemoryStore channel with zero DB polling.
 */
export function createMemoryStoreDurableStreamBroker(
  store: MemoryStore,
  options: MemoryStoreDurableStreamBrokerOptions = {}
): DurableStreamBroker {
  const prefix = options.prefix ?? 'durable-stream';
  const stateStore = options.stateStore ?? createInProcessStateStore();
  const defaultTtlSeconds = options.defaultTtlSeconds ?? DEFAULT_DURABLE_STREAM_TTL_SECONDS;
  const maxEvents = options.maxEventsPerStream ?? DEFAULT_DURABLE_STREAM_MAX_EVENTS;
  const now = options.now ?? (() => new Date());
  const channelFor = (id: string) => new Channel<PublishedMemoryStreamDelta>({ declaration: prefix, name: `${prefix}:${id}` }, deltaCodec);
  const cancelControllers = new Map<string, Set<AbortController>>();

  const registerCancel = (id: string, ac: AbortController): (() => void) => {
    let set = cancelControllers.get(id);
    if (!set) {
      set = new Set();
      cancelControllers.set(id, set);
    }
    set.add(ac);
    return () => {
      set?.delete(ac);
      if (set && set.size === 0) cancelControllers.delete(id);
    };
  };

  const remainingTtlMs = (expiresAtIso: string): number => Math.max(1000, new Date(expiresAtIso).getTime() - now().getTime());

  const mutate = async (
    streamId: string,
    event: string,
    data: unknown,
    nextStatus?: DurableStreamStatus
  ): Promise<DurableStreamEvent> => {
    const id = validateStreamId(streamId);
    const current = await stateStore.get(id);
    if (!current || new Date(current.expiresAt).getTime() <= now().getTime()) {
      throw new HttpProblem(404, `Durable stream "${id}" not found`, { code: ErrorCode.NOT_FOUND });
    }
    if (isTerminalStatus(current.status)) {
      throw new HttpProblem(409, `Durable stream "${id}" is already ${current.status}`, { code: ErrorCode.CONFLICT });
    }
    const at = now().toISOString();
    const seq = current.lastSeq + 1;
    const ev: DurableStreamEvent = { seq, event, data, at };
    const status = nextStatus ?? current.status;
    const events = [...current.events, ev];
    if (events.length > maxEvents) events.splice(0, events.length - maxEvents);
    const next: DurableStreamSnapshot = {
      ...current,
      status,
      lastSeq: seq,
      updatedAt: at,
      events,
    };
    await stateStore.set(id, next, remainingTtlMs(current.expiresAt));
    await channelFor(id).publish(store, { event: ev, status }).catch(() => undefined);
    return ev;
  };

  const broker: DurableStreamBroker = {
    async create(streamId, opts) {
      const id = validateStreamId(streamId);
      const existing = await stateStore.get(id);
      if (existing && new Date(existing.expiresAt).getTime() > now().getTime()) {
        return existing;
      }
      const createdAtDate = now();
      const ttl = Math.max(1, Math.floor(opts?.ttlSeconds ?? defaultTtlSeconds));
      const iso = createdAtDate.toISOString();
      const expiresAt = new Date(createdAtDate.getTime() + ttl * 1000).toISOString();
      const initial: DurableStreamSnapshot = {
        streamId: id,
        status: 'open',
        ...(opts?.owner ? { owner: opts.owner } : {}),
        ...(opts?.metadata ? { metadata: opts.metadata } : {}),
        lastSeq: 0,
        createdAt: iso,
        updatedAt: iso,
        expiresAt,
        events: [],
      };
      await stateStore.set(id, initial, ttl * 1000);
      return initial;
    },

    async append(streamId, event, data) {
      return mutate(streamId, event, data);
    },

    async complete(streamId, data = {}, event = 'done') {
      return mutate(streamId, event, data, 'completed');
    },

    async fail(streamId, error, code) {
      return mutate(streamId, 'error', { error: errorDetailOf(error), ...(code ? { code } : {}) }, 'failed');
    },

    async cancel(streamId, reason = 'cancelled') {
      const id = validateStreamId(streamId);
      const ctrls = cancelControllers.get(id);
      if (ctrls) {
        for (const ac of [...ctrls]) ac.abort(reason);
      }
      return mutate(id, 'cancelled', { reason }, 'cancelled');
    },

    async read(streamId, opts) {
      const id = validateStreamId(streamId);
      const state = await stateStore.get(id);
      if (!state || new Date(state.expiresAt).getTime() <= now().getTime()) return null;
      const afterSeq = opts?.afterSeq ?? 0;
      let events = state.events.filter(e => e.seq > afterSeq);
      if (opts?.limit !== undefined && opts.limit >= 0) events = events.slice(0, opts.limit);
      return { ...state, events };
    },

    async subscribe(streamId, request, opts) {
      const id = validateStreamId(streamId);
      const initial = await broker.read(id, { afterSeq: 0, limit: 0 });
      if (!initial) {
        return problemResponse(new HttpProblem(404, `Durable stream "${id}" not found`, { code: ErrorCode.NOT_FOUND }), requestIdOf(request));
      }
      if (!(await authorizeSnapshot(initial, opts))) {
        return problemResponse(new HttpProblem(403, 'Not authorized to read this stream', { code: ErrorCode.FORBIDDEN }), requestIdOf(request));
      }
      const afterSeq = parseDurableStreamCursor(request, opts?.afterSeq);
      const heartbeatMs = opts?.heartbeatMs ?? DEFAULT_DURABLE_STREAM_HEARTBEAT_MS;
      const maxLifetimeSeconds = opts?.maxLifetimeSeconds ?? DEFAULT_DURABLE_STREAM_MAX_LIFETIME_SECONDS;
      const encoder = new TextEncoder();

      let closed = false;
      let subscription: Subscription | undefined;
      let heartbeatTimer: ReturnType<typeof setInterval> | undefined;
      let lifetimeTimer: ReturnType<typeof setTimeout> | undefined;
      let abortCleanup: (() => void) | undefined;

      const cleanup = () => {
        if (closed) return;
        closed = true;
        abortCleanup?.();
        if (heartbeatTimer !== undefined) clearInterval(heartbeatTimer);
        if (lifetimeTimer !== undefined) clearTimeout(lifetimeTimer);
        void subscription?.unsubscribe().catch(() => undefined);
      };

      const body = new ReadableStream<Uint8Array>({
        async start(controller) {
          let sentSeq = afterSeq;
          const sendText = (text: string) => {
            if (closed) return;
            try {
              controller.enqueue(encoder.encode(text));
            } catch {
              cleanup();
            }
          };
          const closeStream = () => {
            if (closed) return;
            cleanup();
            try {
              controller.close();
            } catch {
              // Already closed.
            }
          };

          let replaying = true;
          const buffered: PublishedMemoryStreamDelta[] = [];
          subscription = await channelFor(id).subscribe(store, msg => {
            if (closed) return;
            if (replaying) {
              buffered.push(msg);
              return;
            }
            if (msg.event.seq <= sentSeq) return;
            sentSeq = msg.event.seq;
            sendText(formatDurableSseEvent(msg.event));
            if (isTerminalStatus(msg.status)) closeStream();
          });

          const snap = await broker.read(id, { afterSeq });
          if (!snap) {
            closeStream();
            return;
          }
          for (const ev of snap.events) {
            if (ev.seq <= sentSeq) continue;
            sentSeq = ev.seq;
            sendText(formatDurableSseEvent(ev));
          }
          replaying = false;
          let latestStatus: DurableStreamStatus = snap.status;
          for (const msg of buffered) {
            latestStatus = msg.status;
            if (msg.event.seq <= sentSeq) continue;
            sentSeq = msg.event.seq;
            sendText(formatDurableSseEvent(msg.event));
          }
          if (isTerminalStatus(latestStatus)) {
            closeStream();
            return;
          }

          const onAbort = () => closeStream();
          if (request.signal.aborted) {
            closeStream();
            return;
          }
          request.signal.addEventListener('abort', onAbort, { once: true });
          abortCleanup = () => request.signal.removeEventListener('abort', onAbort);

          if (heartbeatMs > 0) {
            heartbeatTimer = setInterval(() => sendText(': keepalive\n\n'), heartbeatMs);
          }
          if (maxLifetimeSeconds > 0) {
            lifetimeTimer = setTimeout(() => {
              sendText(`event: reconnect\ndata: ${JSON.stringify({ afterSeq: sentSeq })}\n\n`);
              closeStream();
            }, maxLifetimeSeconds * 1000);
          }
        },
        cancel() {
          cleanup();
        },
      });

      return new Response(body, { status: 200, headers: sseResponseHeaders(id, opts?.headers) });
    },

    async runDetached(streamId, request, producer, opts) {
      return runDetachedOnBroker(broker, streamId, request, producer, opts, { register: registerCancel });
    },
  };

  return broker;
}

// ---- Cloudflare Durable Object SQLite Stream Hub (#793) ----

/** Structural subset of Cloudflare Durable Object SQLite cursor (avoids hard @cloudflare/workers-types dep). */
export interface DurableObjectSqlCursor<T = Record<string, unknown>> {
  toArray(): T[];
  one?(): T;
}

/** Structural subset of Cloudflare Durable Object `ctx.storage`. */
export interface DurableObjectStorageLike {
  readonly sql: {
    exec<T = Record<string, unknown>>(query: string, ...bindings: unknown[]): DurableObjectSqlCursor<T>;
  };
  setAlarm(scheduledTime: number | Date): Promise<void>;
  deleteAll(): Promise<void>;
}

/** Structural subset of Cloudflare Durable Object `ctx` (`DurableObjectState`). */
export interface DurableObjectStateLike {
  readonly storage: DurableObjectStorageLike;
  blockConcurrencyWhile<T>(callback: () => Promise<T>): Promise<T>;
}

/** Structural subset of a Cloudflare Durable Object stub. */
export interface DurableObjectStubLike {
  fetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response>;
}

/** Structural subset of a Cloudflare `DurableObjectNamespace` binding. */
export interface DurableObjectNamespaceLike {
  getByName?(name: string): DurableObjectStubLike;
  idFromName?(name: string): unknown;
  get?(id: unknown): DurableObjectStubLike;
}

interface SqlMetaRow {
  stream_id: string;
  status: string;
  owner: string | null;
  metadata: string | null;
  last_seq: number;
  created_at: string;
  updated_at: string;
  expires_at: string;
}

interface SqlEventRow {
  seq: number;
  event: string;
  data: string;
  at: string;
}

/**
 * Per-stream Cloudflare Durable Object backed by SQLite storage (`new_sqlite_classes`)
 * and automatic `alarm()` TTL cleanup (#793).
 *
 * One instance coordinates one `streamId` via `env.DURABLE_STREAMS.getByName(streamId)`.
 * All writes commit to SQLite FIRST before notifying live SSE subscribers (persist first,
 * fan out second), so tabs/devices attaching later with `Last-Event-ID` get exact
 * zero-gap replay even across Worker evictions.
 *
 * Export directly from a Cloudflare Worker entrypoint:
 * `export { DurableStreamObject } from '@superschematic/http-runtime/workers';`
 */
export class DurableStreamObject {
  readonly #ctx: DurableObjectStateLike;
  readonly #listeners = new Set<StreamListener>();
  readonly #ready: Promise<void>;

  constructor(ctx: DurableObjectStateLike, _env?: unknown) {
    this.#ctx = ctx;
    this.#ready = ctx.blockConcurrencyWhile(async () => {
      this.#ctx.storage.sql.exec(`
        CREATE TABLE IF NOT EXISTS stream_meta (
          id INTEGER PRIMARY KEY CHECK (id = 1),
          stream_id TEXT NOT NULL,
          status TEXT NOT NULL,
          owner TEXT,
          metadata TEXT,
          last_seq INTEGER NOT NULL,
          created_at TEXT NOT NULL,
          updated_at TEXT NOT NULL,
          expires_at TEXT NOT NULL
        );
        CREATE TABLE IF NOT EXISTS stream_events (
          seq INTEGER PRIMARY KEY,
          event TEXT NOT NULL,
          data TEXT NOT NULL,
          at TEXT NOT NULL
        );
      `);
    });
  }

  #readMeta(): SqlMetaRow | null {
    const rows = this.#ctx.storage.sql
      .exec<SqlMetaRow>('SELECT stream_id, status, owner, metadata, last_seq, created_at, updated_at, expires_at FROM stream_meta WHERE id = 1')
      .toArray();
    const row = rows[0];
    if (!row) return null;
    if (new Date(row.expires_at).getTime() <= Date.now()) return null;
    return row;
  }

  #readEvents(afterSeq: number, limit?: number): DurableStreamEvent[] {
    const rows =
      limit !== undefined && limit >= 0
        ? this.#ctx.storage.sql
            .exec<SqlEventRow>('SELECT seq, event, data, at FROM stream_events WHERE seq > ? ORDER BY seq ASC LIMIT ?', afterSeq, limit)
            .toArray()
        : this.#ctx.storage.sql
            .exec<SqlEventRow>('SELECT seq, event, data, at FROM stream_events WHERE seq > ? ORDER BY seq ASC', afterSeq)
            .toArray();
    return rows.map(r => ({
      seq: Number(r.seq),
      event: String(r.event),
      data: JSON.parse(String(r.data)),
      at: String(r.at),
    }));
  }

  #metaToSnapshot(meta: SqlMetaRow, events: readonly DurableStreamEvent[]): DurableStreamSnapshot {
    return {
      streamId: String(meta.stream_id),
      status: meta.status as DurableStreamStatus,
      ...(meta.owner ? { owner: String(meta.owner) } : {}),
      ...(meta.metadata ? { metadata: JSON.parse(String(meta.metadata)) as Record<string, unknown> } : {}),
      lastSeq: Number(meta.last_seq),
      createdAt: String(meta.created_at),
      updatedAt: String(meta.updated_at),
      expiresAt: String(meta.expires_at),
      events,
    };
  }

  #notify(event: DurableStreamEvent, status: DurableStreamStatus): void {
    for (const listener of [...this.#listeners]) {
      try {
        listener(event, status);
      } catch {
        // Ignore individual listener failures.
      }
    }
  }

  async alarm(): Promise<void> {
    await this.#ready;
    const rows = this.#ctx.storage.sql.exec<{ expires_at: string }>('SELECT expires_at FROM stream_meta WHERE id = 1').toArray();
    const row = rows[0];
    if (!row || new Date(row.expires_at).getTime() <= Date.now()) {
      this.#listeners.clear();
      await this.#ctx.storage.deleteAll();
    } else {
      await this.#ctx.storage.setAlarm(new Date(row.expires_at).getTime());
    }
  }

  async fetch(request: Request): Promise<Response> {
    await this.#ready;
    const url = new URL(request.url);
    const path = url.pathname;

    if (request.method === 'POST' && path === '/create') {
      const body = (await request.json().catch(() => ({}))) as {
        streamId?: string;
        owner?: string;
        metadata?: Record<string, unknown>;
        ttlSeconds?: number;
      };
      const existing = this.#readMeta();
      if (existing) {
        return Response.json(this.#metaToSnapshot(existing, this.#readEvents(0)));
      }
      const streamId = validateStreamId(body.streamId ?? 'stream');
      const nowMs = Date.now();
      const iso = new Date(nowMs).toISOString();
      const ttl = Math.max(1, Math.floor(body.ttlSeconds ?? DEFAULT_DURABLE_STREAM_TTL_SECONDS));
      const expiresAtMs = nowMs + ttl * 1000;
      const expiresAt = new Date(expiresAtMs).toISOString();
      this.#ctx.storage.sql.exec('DELETE FROM stream_events');
      this.#ctx.storage.sql.exec('DELETE FROM stream_meta');
      this.#ctx.storage.sql.exec(
        'INSERT INTO stream_meta (id, stream_id, status, owner, metadata, last_seq, created_at, updated_at, expires_at) VALUES (1, ?, ?, ?, ?, 0, ?, ?, ?)',
        streamId,
        'open',
        body.owner ?? null,
        body.metadata ? JSON.stringify(body.metadata) : null,
        iso,
        iso,
        expiresAt
      );
      await this.#ctx.storage.setAlarm(expiresAtMs);
      const created = this.#readMeta()!;
      return Response.json(this.#metaToSnapshot(created, []));
    }

    if (request.method === 'POST' && (path === '/append' || path === '/complete' || path === '/fail' || path === '/cancel')) {
      const meta = this.#readMeta();
      if (!meta) return Response.json({ error: 'not_found' }, { status: 404 });
      if (isTerminalStatus(meta.status as DurableStreamStatus)) {
        return Response.json({ error: 'conflict', status: meta.status }, { status: 409 });
      }
      const body = (await request.json().catch(() => ({}))) as {
        event?: string;
        data?: unknown;
        maxEvents?: number;
      };
      const nextStatus: DurableStreamStatus =
        path === '/complete' ? 'completed' : path === '/fail' ? 'failed' : path === '/cancel' ? 'cancelled' : 'open';
      const eventName =
        body.event ?? (path === '/complete' ? 'done' : path === '/fail' ? 'error' : path === '/cancel' ? 'cancelled' : 'message');
      const seq = Number(meta.last_seq) + 1;
      const at = new Date().toISOString();
      const serialized = JSON.stringify(body.data ?? null);
      // Persist first (SQLite), notify second.
      this.#ctx.storage.sql.exec('INSERT INTO stream_events (seq, event, data, at) VALUES (?, ?, ?, ?)', seq, eventName, serialized, at);
      this.#ctx.storage.sql.exec('UPDATE stream_meta SET status = ?, last_seq = ?, updated_at = ? WHERE id = 1', nextStatus, seq, at);
      const cap = typeof body.maxEvents === 'number' && body.maxEvents > 0 ? Math.floor(body.maxEvents) : DEFAULT_DURABLE_STREAM_MAX_EVENTS;
      if (seq > cap) {
        this.#ctx.storage.sql.exec('DELETE FROM stream_events WHERE seq <= ?', seq - cap);
      }
      const ev: DurableStreamEvent = { seq, event: eventName, data: body.data ?? null, at };
      this.#notify(ev, nextStatus);
      return Response.json(ev);
    }

    if (request.method === 'GET' && path === '/read') {
      const meta = this.#readMeta();
      if (!meta) return Response.json({ error: 'not_found' }, { status: 404 });
      const afterSeq = parseDurableStreamCursor(request);
      const rawLimit = url.searchParams.get('limit');
      const limit = rawLimit !== null ? Number.parseInt(rawLimit, 10) : undefined;
      const events = this.#readEvents(afterSeq, limit !== undefined && Number.isFinite(limit) ? limit : undefined);
      return Response.json(this.#metaToSnapshot(meta, events));
    }

    if (request.method === 'GET' && path === '/subscribe') {
      const meta = this.#readMeta();
      if (!meta) return Response.json({ error: 'not_found' }, { status: 404 });
      const afterSeq = parseDurableStreamCursor(request);
      const heartbeatMs = Number.parseInt(url.searchParams.get('heartbeatMs') ?? String(DEFAULT_DURABLE_STREAM_HEARTBEAT_MS), 10);
      const maxLifetimeSeconds = Number.parseInt(
        url.searchParams.get('maxLifetimeSeconds') ?? String(DEFAULT_DURABLE_STREAM_MAX_LIFETIME_SECONDS),
        10
      );
      const encoder = new TextEncoder();
      let closed = false;
      let listener: StreamListener | undefined;
      let heartbeatTimer: ReturnType<typeof setInterval> | undefined;
      let lifetimeTimer: ReturnType<typeof setTimeout> | undefined;

      const cleanup = () => {
        if (closed) return;
        closed = true;
        if (listener) this.#listeners.delete(listener);
        if (heartbeatTimer !== undefined) clearInterval(heartbeatTimer);
        if (lifetimeTimer !== undefined) clearTimeout(lifetimeTimer);
      };

      const streamBody = new ReadableStream<Uint8Array>({
        start: controller => {
          let sentSeq = afterSeq;
          const sendText = (text: string) => {
            if (closed) return;
            try {
              controller.enqueue(encoder.encode(text));
            } catch {
              cleanup();
            }
          };
          const closeStream = () => {
            if (closed) return;
            cleanup();
            try {
              controller.close();
            } catch {
              // Already closed.
            }
          };

          listener = (ev, status) => {
            if (closed || ev.seq <= sentSeq) return;
            sentSeq = ev.seq;
            sendText(formatDurableSseEvent(ev));
            if (isTerminalStatus(status)) closeStream();
          };
          this.#listeners.add(listener);

          const replay = this.#readEvents(afterSeq);
          for (const ev of replay) {
            if (ev.seq <= sentSeq) continue;
            sentSeq = ev.seq;
            sendText(formatDurableSseEvent(ev));
          }
          const latestMeta = this.#readMeta();
          if (!latestMeta || isTerminalStatus(latestMeta.status as DurableStreamStatus)) {
            closeStream();
            return;
          }

          if (Number.isFinite(heartbeatMs) && heartbeatMs > 0) {
            heartbeatTimer = setInterval(() => sendText(': keepalive\n\n'), heartbeatMs);
          }
          if (Number.isFinite(maxLifetimeSeconds) && maxLifetimeSeconds > 0) {
            lifetimeTimer = setTimeout(() => {
              sendText(`event: reconnect\ndata: ${JSON.stringify({ afterSeq: sentSeq })}\n\n`);
              closeStream();
            }, maxLifetimeSeconds * 1000);
          }
        },
        cancel() {
          cleanup();
        },
      });

      return new Response(streamBody, { status: 200, headers: sseResponseHeaders(String(meta.stream_id)) });
    }

    return Response.json({ error: 'not_found' }, { status: 404 });
  }
}

export interface DurableObjectStreamBrokerOptions {
  readonly defaultTtlSeconds?: number;
  readonly maxEventsPerStream?: number;
}

/**
 * DurableStreamBroker backed by a Cloudflare Durable Object namespace (`DurableStreamObject`).
 * Routes each `streamId` deterministically via `namespace.getByName(streamId)` (one DO per stream).
 */
export function createDurableObjectStreamBroker(
  namespace: DurableObjectNamespaceLike,
  options: DurableObjectStreamBrokerOptions = {}
): DurableStreamBroker {
  const defaultTtlSeconds = options.defaultTtlSeconds ?? DEFAULT_DURABLE_STREAM_TTL_SECONDS;
  const maxEvents = options.maxEventsPerStream ?? DEFAULT_DURABLE_STREAM_MAX_EVENTS;
  const cancelControllers = new Map<string, Set<AbortController>>();

  const registerCancel = (id: string, ac: AbortController): (() => void) => {
    let set = cancelControllers.get(id);
    if (!set) {
      set = new Set();
      cancelControllers.set(id, set);
    }
    set.add(ac);
    return () => {
      set?.delete(ac);
      if (set && set.size === 0) cancelControllers.delete(id);
    };
  };

  const stubFor = (streamId: string): DurableObjectStubLike => {
    const id = validateStreamId(streamId);
    if (typeof namespace.getByName === 'function') return namespace.getByName(id);
    if (typeof namespace.idFromName === 'function' && typeof namespace.get === 'function') {
      return namespace.get(namespace.idFromName(id));
    }
    throw new Error('createDurableObjectStreamBroker: DurableObjectNamespace must implement getByName or idFromName+get');
  };

  const doPost = async <T>(streamId: string, path: string, body: unknown): Promise<T> => {
    const res = await stubFor(streamId).fetch(`https://durable-stream.internal${path}`, {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify(body),
    });
    if (res.status === 404) throw new HttpProblem(404, `Durable stream "${streamId}" not found`, { code: ErrorCode.NOT_FOUND });
    if (res.status === 409) throw new HttpProblem(409, `Durable stream "${streamId}" is already closed`, { code: ErrorCode.CONFLICT });
    if (!res.ok) throw new HttpProblem(502, `Durable stream operation failed (${res.status})`, { code: ErrorCode.INTERNAL_ERROR });
    return (await res.json()) as T;
  };

  const broker: DurableStreamBroker = {
    async create(streamId, opts) {
      const id = validateStreamId(streamId);
      return doPost<DurableStreamSnapshot>(id, '/create', {
        streamId: id,
        ...(opts?.owner ? { owner: opts.owner } : {}),
        ...(opts?.metadata ? { metadata: opts.metadata } : {}),
        ttlSeconds: opts?.ttlSeconds ?? defaultTtlSeconds,
      });
    },

    async append(streamId, event, data) {
      return doPost<DurableStreamEvent>(validateStreamId(streamId), '/append', { event, data, maxEvents });
    },

    async complete(streamId, data = {}, event = 'done') {
      return doPost<DurableStreamEvent>(validateStreamId(streamId), '/complete', { event, data, maxEvents });
    },

    async fail(streamId, error, code) {
      return doPost<DurableStreamEvent>(validateStreamId(streamId), '/fail', {
        event: 'error',
        data: { error: errorDetailOf(error), ...(code ? { code } : {}) },
        maxEvents,
      });
    },

    async cancel(streamId, reason = 'cancelled') {
      const id = validateStreamId(streamId);
      const ctrls = cancelControllers.get(id);
      if (ctrls) {
        for (const ac of [...ctrls]) ac.abort(reason);
      }
      return doPost<DurableStreamEvent>(id, '/cancel', { event: 'cancelled', data: { reason }, maxEvents });
    },

    async read(streamId, opts) {
      const id = validateStreamId(streamId);
      const qs = new URLSearchParams();
      if (opts?.afterSeq !== undefined) qs.set('after', String(Math.max(0, Math.floor(opts.afterSeq))));
      if (opts?.limit !== undefined) qs.set('limit', String(Math.max(0, Math.floor(opts.limit))));
      const suffix = qs.size > 0 ? `?${qs.toString()}` : '';
      const res = await stubFor(id).fetch(`https://durable-stream.internal/read${suffix}`, { method: 'GET' });
      if (res.status === 404) return null;
      if (!res.ok) throw new HttpProblem(502, `Durable stream read failed (${res.status})`, { code: ErrorCode.INTERNAL_ERROR });
      return (await res.json()) as DurableStreamSnapshot;
    },

    async subscribe(streamId, request, opts) {
      const id = validateStreamId(streamId);
      const meta = await broker.read(id, { afterSeq: 0, limit: 0 });
      if (!meta) {
        return problemResponse(new HttpProblem(404, `Durable stream "${id}" not found`, { code: ErrorCode.NOT_FOUND }), requestIdOf(request));
      }
      if (!(await authorizeSnapshot(meta, opts))) {
        return problemResponse(new HttpProblem(403, 'Not authorized to read this stream', { code: ErrorCode.FORBIDDEN }), requestIdOf(request));
      }
      const afterSeq = parseDurableStreamCursor(request, opts?.afterSeq);
      const qs = new URLSearchParams({
        after: String(afterSeq),
        heartbeatMs: String(opts?.heartbeatMs ?? DEFAULT_DURABLE_STREAM_HEARTBEAT_MS),
        maxLifetimeSeconds: String(opts?.maxLifetimeSeconds ?? DEFAULT_DURABLE_STREAM_MAX_LIFETIME_SECONDS),
      });
      const res = await stubFor(id).fetch(`https://durable-stream.internal/subscribe?${qs.toString()}`, {
        method: 'GET',
        headers: { accept: 'text/event-stream', 'last-event-id': String(afterSeq) },
      });
      if (!res.ok) {
        return problemResponse(new HttpProblem(res.status === 404 ? 404 : 502, `Durable stream subscribe failed (${res.status})`), requestIdOf(request));
      }
      return new Response(res.body, { status: 200, headers: sseResponseHeaders(id, opts?.headers) });
    },

    async runDetached(streamId, request, producer, opts) {
      return runDetachedOnBroker(broker, streamId, request, producer, opts, { register: registerCancel });
    },
  };

  return broker;
}
