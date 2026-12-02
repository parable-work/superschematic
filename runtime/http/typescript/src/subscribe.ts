import { hasAnyPermission, type PermissionMatcher, type Principal } from './auth.js';
import { withCaller } from './caller.js';
import { OperationResult } from './envelope.js';
import type { OperationSpec, RequestContext } from './operation.js';
import { ErrorCode, HttpProblem } from './problem.js';

/*
Workers-safe Server-Sent Events (SSE) subscription engine for @subscribable
read operations (#696). Imports nothing from node: or pg so it passes
scripts/workers-check.mjs cleanly.

A subscribable GET route keeps its normal JSON response for callers whose
Accept header does not ask for text/event-stream. When Accept includes
text/event-stream, serveSubscription:
  1. Enforces maxStreamsPerCaller per caller (429 Too Many Requests when full).
  2. Runs the handler as the authenticated caller initially and on each matching
     change notice from the SubscriptionHub.
  3. Re-checks authentication, permissions, and grant validity on EVERY re-run,
     emitting a terminal `event: error` and closing on failure.
  4. Emits `id: <seq>:<hash>\nevent: data\ndata: <json>\n\n` ONLY when the
     canonical JSON result actually changed (and honors Last-Event-ID on
     reconnect to skip resending unchanged data).
  5. Coalesces bursts to at most one re-run per minIntervalMs and cleanly closes
     with `event: reconnect` when maxLifetimeSeconds elapses or the hub closes.
*/

/** Postgres LISTEN/NOTIFY channel carrying @notifyChanges notices. */
export const SUBSCRIPTION_NOTIFY_CHANNEL = 'superschematic_changes';

/** Default per-caller cap on concurrent SSE streams. */
export const DEFAULT_MAX_STREAMS_PER_CALLER = 8;

/** Default minimum interval in ms between re-runs of one subscription stream. */
export const DEFAULT_MIN_INTERVAL_MS = 250;

/** Default maximum lifetime in seconds of one SSE stream before reconnect. */
export const DEFAULT_MAX_LIFETIME_SECONDS = 300;

/** One database change notice emitted by a @notifyChanges trigger. */
export interface SubscriptionNotice {
  readonly table: string;
  readonly key: string;
  readonly by?: Readonly<Record<string, string | null>>;
}

/** One column filter narrowing a subscription watch by path param or caller subject. */
export interface SubscriptionWatchFilter {
  /** SQL column name carried in the notice's `by` object. */
  readonly column: string;
  /** Route path parameter name, or absent when matching the authenticated caller's subject. */
  readonly param?: string;
}

/** One watched database table of a @subscribable operation. */
export interface SubscriptionWatchSpec {
  /** Schema table type name (e.g. "Order"). */
  readonly table: string;
  /** SQL table name carried in pg_notify notices (e.g. "order"). */
  readonly sqlTable: string;
  /** Path parameter name holding the row key for single-row reads, if narrowed. */
  readonly key?: string;
  /** Optional column filters matching path params (AND) and caller subjects (OR). */
  readonly by?: readonly SubscriptionWatchFilter[];
  /** Optional row-rule override permission that bypasses caller-scoped `by` filters. */
  readonly overridePermission?: string;
}

/** Subscription configuration attached to OperationSpec for @subscribable routes. */
export interface OperationSubscribable {
  readonly watches: readonly SubscriptionWatchSpec[];
  readonly maxStreamsPerCaller: number;
  readonly minIntervalMs: number;
  readonly maxLifetimeSeconds: number;
}

/** Listener notified on a table change notice, or undefined for a broadcast wakeup. */
export type SubscriptionNoticeListener = (notice: SubscriptionNotice | undefined) => void;

/**
 * In-process fan-out hub and per-caller stream registry shared by all
 * subscribable routes on a server. Backed by Postgres LISTEN in generated
 * Node/Bun servers (createPostgresSubscriptionListener in ./postgres.ts).
 */
export interface SubscriptionHub {
  /** Dispatches a single database change notice to matching active streams. */
  notify(notice: SubscriptionNotice): void;
  /** Wakes every active stream (used after a LISTEN reconnect to prevent stale state). */
  notifyAll(): void;
  /** Subscribes to change notices; returns an unsubscribe function. */
  subscribe(listener: SubscriptionNoticeListener): () => void;
  /** Registers a callback invoked when the hub shuts down; returns an unregister function. */
  onClose(listener: () => void): () => void;
  /**
   * Reserves one concurrent stream slot for callerKey under maxStreams.
   * Throws 429 Too Many Requests when the caller is already at or above the cap.
   * Returns an idempotent release function.
   */
  acquireSlot(callerKey: string, maxStreams: number): () => void;
  /** Current number of open streams (total, or for one callerKey). */
  openStreamCount(callerKey?: string): number;
  /** Cleanly ends all active streams with a reconnect event (for graceful shutdown). */
  close(): void;
}

/** Creates an in-process SubscriptionHub. */
export function createSubscriptionHub(): SubscriptionHub {
  const listeners = new Set<SubscriptionNoticeListener>();
  const closeListeners = new Set<() => void>();
  const slots = new Map<string, number>();

  return {
    notify(notice: SubscriptionNotice): void {
      for (const listener of [...listeners]) {
        try {
          listener(notice);
        } catch {
          // A failing listener never blocks delivery to other streams.
        }
      }
    },
    notifyAll(): void {
      for (const listener of [...listeners]) {
        try {
          listener(undefined);
        } catch {
          // Ignore individual listener errors.
        }
      }
    },
    subscribe(listener: SubscriptionNoticeListener): () => void {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    onClose(listener: () => void): () => void {
      closeListeners.add(listener);
      return () => {
        closeListeners.delete(listener);
      };
    },
    acquireSlot(callerKey: string, maxStreams: number): () => void {
      const cap = Math.max(1, maxStreams);
      const current = slots.get(callerKey) ?? 0;
      if (current >= cap) {
        throw new HttpProblem(429, `Too many concurrent subscription streams (limit ${cap})`, {
          code: ErrorCode.TOO_MANY_REQUESTS,
        });
      }
      slots.set(callerKey, current + 1);
      let released = false;
      return () => {
        if (released) return;
        released = true;
        const count = slots.get(callerKey) ?? 0;
        if (count <= 1) slots.delete(callerKey);
        else slots.set(callerKey, count - 1);
      };
    },
    openStreamCount(callerKey?: string): number {
      if (callerKey !== undefined) return slots.get(callerKey) ?? 0;
      let total = 0;
      for (const count of slots.values()) total += count;
      return total;
    },
    close(): void {
      for (const listener of [...closeListeners]) {
        try {
          listener();
        } catch {
          // Ignore individual close errors.
        }
      }
      closeListeners.clear();
      listeners.clear();
    },
  };
}

/**
 * Minimal observable interface implemented by in-process SQLite databases
 * (openSqlite / openNodeSqlite) for SSE subscription notifications (#696).
 */
export interface SqliteCommitObservable {
  onCommit(listener: (tables: readonly string[]) => void): () => void;
}

/**
 * Bridges committed writes on an in-process SQLite database into a
 * SubscriptionHub without importing any Node/Bun built-ins (Workers-safe).
 * Returns an unsubscribe function.
 */
export function attachSqliteSubscriptions(
  db: SqliteCommitObservable,
  hub: SubscriptionHub
): () => void {
  return db.onCommit(tables => {
    if (tables.length === 0 || tables.includes('*')) {
      hub.notifyAll();
      return;
    }
    for (const table of tables) {
      hub.notify({ table, key: '' });
    }
  });
}

/** Reports whether the request Accept header asks for text/event-stream. */
export function acceptsEventStream(headers: Headers): boolean {
  const accept = headers.get('accept');
  if (!accept) return false;
  for (const rawRange of accept.split(',')) {
    const parts = rawRange.trim().split(';');
    const mediaType = (parts[0] ?? '').trim().toLowerCase();
    if (mediaType !== 'text/event-stream') continue;
    let q = 1;
    for (let i = 1; i < parts.length; i++) {
      const [k, v] = parts[i]!.split('=');
      if (k?.trim().toLowerCase() === 'q' && v !== undefined) {
        const parsed = Number.parseFloat(v.trim());
        if (!Number.isNaN(parsed)) q = parsed;
      }
    }
    if (q > 0) return true;
  }
  return false;
}

/** Parses one JSON payload emitted by a @notifyChanges trigger. */
export function parseSubscriptionNotice(payload: string): SubscriptionNotice | undefined {
  let raw: unknown;
  try {
    raw = JSON.parse(payload);
  } catch {
    return undefined;
  }
  if (typeof raw !== 'object' || raw === null || Array.isArray(raw)) return undefined;
  const obj = raw as Record<string, unknown>;
  if (typeof obj.table !== 'string' || obj.table === '' || typeof obj.key !== 'string') return undefined;
  let by: Record<string, string | null> | undefined;
  if (obj.by !== undefined) {
    if (typeof obj.by !== 'object' || obj.by === null || Array.isArray(obj.by)) return undefined;
    by = {};
    for (const [k, v] of Object.entries(obj.by as Record<string, unknown>)) {
      if (v === null || typeof v === 'string') by[k] = v;
      else if (typeof v === 'number' || typeof v === 'boolean') by[k] = String(v);
      else return undefined;
    }
  }
  return by ? { table: obj.table, key: obj.key, by } : { table: obj.table, key: obj.key };
}

/** Reports whether a database change notice can affect a subscription watch. */
export function matchesWatch(
  notice: SubscriptionNotice,
  watch: SubscriptionWatchSpec,
  pathParams: Readonly<Record<string, string>>,
  principal: Principal | null,
  permissionMatcher: PermissionMatcher = hasAnyPermission
): boolean {
  if (notice.table !== watch.sqlTable && notice.table !== watch.table) {
    return false;
  }
  if (watch.key) {
    const expectedKey = pathParams[watch.key];
    // An empty notice.key acts as a conservative table-level invalidation (e.g., SQLite commits).
    if (expectedKey !== undefined && notice.key !== '' && notice.key !== expectedKey) {
      return false;
    }
  }
  if (!watch.by || watch.by.length === 0) {
    return true;
  }

  const paramFilters: SubscriptionWatchFilter[] = [];
  const callerFilters: SubscriptionWatchFilter[] = [];
  for (const filter of watch.by) {
    if (filter.param) paramFilters.push(filter);
    else callerFilters.push(filter);
  }

  // Parent path parameter filters are ANDed.
  for (const filter of paramFilters) {
    const expected = pathParams[filter.param!];
    if (expected === undefined) continue;
    if (notice.by && Object.prototype.hasOwnProperty.call(notice.by, filter.column)) {
      if (notice.by[filter.column] !== expected) return false;
    }
  }

  // Caller row-rule filters are ORed, and bypassed when the caller holds overridePermission.
  if (callerFilters.length > 0) {
    if (watch.overridePermission && principal && permissionMatcher(principal.permissions, [watch.overridePermission])) {
      return true;
    }
    if (!principal) return false;
    let allPresent = true;
    for (const filter of callerFilters) {
      if (!notice.by || !Object.prototype.hasOwnProperty.call(notice.by, filter.column)) {
        allPresent = false;
        break;
      }
      if (notice.by[filter.column] === principal.subject) {
        return true;
      }
    }
    if (allPresent) return false;
  }

  return true;
}

/** Produces a canonical JSON string with deterministically sorted object keys. */
export function canonicalJson(value: unknown): string {
  return JSON.stringify(canonicalizeValue(value));
}

function canonicalizeValue(value: unknown): unknown {
  if (value === null || typeof value !== 'object') return value;
  const withToJson = value as { toJSON?: () => unknown };
  if (typeof withToJson.toJSON === 'function') {
    return canonicalizeValue(withToJson.toJSON());
  }
  if (Array.isArray(value)) {
    return value.map(item => (item === undefined ? null : canonicalizeValue(item)));
  }
  const sorted: Record<string, unknown> = {};
  for (const key of Object.keys(value as Record<string, unknown>).sort()) {
    const entry = (value as Record<string, unknown>)[key];
    if (entry !== undefined) {
      sorted[key] = canonicalizeValue(entry);
    }
  }
  return sorted;
}

/** Deterministic 64-bit FNV-1a hex digest (pure JS, Workers-safe). */
export function hashResult(canonical: string): string {
  let hash = 0xcbf29ce484222325n;
  const prime = 0x100000001b3n;
  const mask = 0xffffffffffffffffn;
  for (let i = 0; i < canonical.length; i++) {
    const code = canonical.charCodeAt(i);
    hash ^= BigInt(code & 0xff);
    hash = (hash * prime) & mask;
    if (code > 0xff) {
      hash ^= BigInt((code >> 8) & 0xff);
      hash = (hash * prime) & mask;
    }
  }
  return hash.toString(16).padStart(16, '0');
}

/** Extracts the result hash from an opaque `<seq>:<hash>` Last-Event-ID value. */
export function parseLastEventIdHash(lastEventId: string | null): string | undefined {
  if (!lastEventId) return undefined;
  const colon = lastEventId.indexOf(':');
  if (colon <= 0) return undefined;
  const hash = lastEventId.slice(colon + 1).trim();
  return hash.length > 0 ? hash : undefined;
}

/** Extracts the monotonic sequence counter from a `<seq>:<hash>` Last-Event-ID value. */
export function parseLastEventIdSeq(lastEventId: string | null): number {
  if (!lastEventId) return 0;
  const colon = lastEventId.indexOf(':');
  const seqStr = (colon > 0 ? lastEventId.slice(0, colon) : lastEventId).trim();
  const parsed = Number.parseInt(seqStr, 10);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : 0;
}

/** Encodes one Server-Sent Events frame. */
export function formatSseEvent(event: string, data: string, id?: string): string {
  let out = '';
  if (id !== undefined) out += `id: ${id}\n`;
  out += `event: ${event}\n`;
  for (const line of data.split('\n')) {
    out += `data: ${line}\n`;
  }
  out += '\n';
  return out;
}

/** Error payload emitted on terminal SSE `event: error` frames. */
export interface SubscriptionErrorEvent {
  readonly status: number;
  readonly code: string;
  readonly message: string;
}

function shapeResult(result: unknown, spec: OperationSpec): unknown {
  const unwrapped = result instanceof OperationResult ? result.data : result;
  if (spec.outputIsArrayOfArrays) {
    if (unwrapped === undefined || unwrapped === null) return [];
    return Array.isArray(unwrapped) ? unwrapped.map((row: unknown) => row ?? []) : unwrapped;
  }
  return unwrapped ?? null;
}

async function toErrorEvent(
  error: unknown,
  ctx: RequestContext,
  onError?: (error: unknown, ctx: RequestContext) => HttpProblem | Response | undefined | Promise<HttpProblem | Response | undefined>
): Promise<SubscriptionErrorEvent> {
  if (error instanceof HttpProblem) {
    return {
      status: error.status,
      code: error.code ?? 'error',
      message: error.message,
    };
  }
  if (onError) {
    const mapped = await onError(error, ctx);
    if (mapped instanceof HttpProblem) {
      return {
        status: mapped.status,
        code: mapped.code ?? 'error',
        message: mapped.message,
      };
    }
    if (mapped instanceof Response) {
      return {
        status: mapped.status,
        code: 'error',
        message: mapped.statusText || 'Request failed',
      };
    }
  }
  return {
    status: 500,
    code: 'internal_error',
    message: 'An unexpected error occurred',
  };
}

export interface ServeSubscriptionParams {
  readonly ctx: RequestContext;
  readonly spec: OperationSpec;
  readonly subscribable: OperationSubscribable;
  readonly hub: SubscriptionHub;
  readonly signal: AbortSignal;
  readonly permissionMatcher?: PermissionMatcher;
  /** Re-runs service and end-user authentication + permission checks on every re-run. */
  readonly recheckAuth: () => Promise<void>;
  /** Executes the underlying read handler as ctx.principal and returns the view value. */
  readonly run: () => Promise<unknown>;
  readonly onError?: (error: unknown, ctx: RequestContext) => HttpProblem | Response | undefined | Promise<HttpProblem | Response | undefined>;
  readonly now?: () => number;
}

/**
 * Serves one @subscribable GET request as a Server-Sent Events stream.
 * Throws 429 Too Many Requests before returning a Response if the caller
 * exceeds subscribable.maxStreamsPerCaller.
 */
export function serveSubscription(params: ServeSubscriptionParams): Response {
  const { ctx, spec, subscribable, hub, signal, recheckAuth, run, onError } = params;
  const permissionMatcher = params.permissionMatcher ?? hasAnyPermission;
  const now = params.now ?? Date.now;

  const callerKey =
    ctx.principal?.subject ??
    (ctx.serviceCaller ? `service:${ctx.serviceCaller.deployable}` : ctx.clientIp ?? ctx.remoteAddress ?? 'anonymous');

  const releaseSlot = hub.acquireSlot(callerKey, subscribable.maxStreamsPerCaller);

  const lastEventId = ctx.headers.get('last-event-id');
  let lastHash = parseLastEventIdHash(lastEventId);
  let seq = parseLastEventIdSeq(lastEventId);

  const encoder = new TextEncoder();
  let closed = false;
  let running = false;
  let pending = false;
  let lastRunAt = 0;
  let debounceTimer: ReturnType<typeof setTimeout> | undefined;
  let lifetimeTimer: ReturnType<typeof setTimeout> | undefined;
  let unsubscribeNotice: (() => void) | undefined;
  let unregisterClose: (() => void) | undefined;
  let streamController: ReadableStreamDefaultController<Uint8Array> | undefined;

  const cleanup = (closeController: boolean): void => {
    if (closed) return;
    closed = true;
    if (debounceTimer !== undefined) {
      clearTimeout(debounceTimer);
      debounceTimer = undefined;
    }
    if (lifetimeTimer !== undefined) {
      clearTimeout(lifetimeTimer);
      lifetimeTimer = undefined;
    }
    unsubscribeNotice?.();
    unsubscribeNotice = undefined;
    unregisterClose?.();
    unregisterClose = undefined;
    signal.removeEventListener('abort', onAbort);
    releaseSlot();
    if (closeController && streamController) {
      try {
        streamController.close();
      } catch {
        // Stream already closed or errored.
      }
    }
  };

  const enqueueFrame = (event: string, data: string, id?: string): boolean => {
    if (closed || !streamController) return false;
    try {
      streamController.enqueue(encoder.encode(formatSseEvent(event, data, id)));
      return true;
    } catch {
      cleanup(false);
      return false;
    }
  };

  const onAbort = (): void => {
    cleanup(true);
  };

  const execute = async (isInitial: boolean): Promise<void> => {
    if (closed || signal.aborted) {
      cleanup(true);
      return;
    }
    running = true;
    pending = false;
    try {
      if (!isInitial) {
        await recheckAuth();
        if (closed || signal.aborted) {
          cleanup(true);
          return;
        }
      }
      const raw = await withCaller(ctx.principal, () => run());
      if (closed || signal.aborted) {
        cleanup(true);
        return;
      }
      const shaped = shapeResult(raw, spec);
      const payload = canonicalJson(shaped);
      const hash = hashResult(payload);
      if (hash !== lastHash) {
        lastHash = hash;
        seq += 1;
        enqueueFrame('data', payload, `${seq}:${hash}`);
      }
      lastRunAt = now();
    } catch (error) {
      if (!closed && !signal.aborted) {
        const event = await toErrorEvent(error, ctx, onError);
        enqueueFrame('error', JSON.stringify(event));
      }
      cleanup(true);
      return;
    } finally {
      running = false;
    }

    if (pending && !closed && !signal.aborted) {
      scheduleRun();
    }
  };

  const scheduleRun = (): void => {
    if (closed || signal.aborted) return;
    if (running) {
      pending = true;
      return;
    }
    const minInterval = Math.max(0, subscribable.minIntervalMs);
    const elapsed = now() - lastRunAt;
    if (minInterval === 0 || elapsed >= minInterval) {
      if (debounceTimer !== undefined) {
        clearTimeout(debounceTimer);
        debounceTimer = undefined;
      }
      void execute(false);
      return;
    }
    if (debounceTimer === undefined) {
      debounceTimer = setTimeout(() => {
        debounceTimer = undefined;
        void execute(false);
      }, minInterval - elapsed);
    }
  };

  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      streamController = controller;
      if (signal.aborted) {
        cleanup(true);
        return;
      }
      signal.addEventListener('abort', onAbort, { once: true });

      unsubscribeNotice = hub.subscribe(notice => {
        if (closed) return;
        if (notice === undefined) {
          scheduleRun();
          return;
        }
        for (const watch of subscribable.watches) {
          if (matchesWatch(notice, watch, ctx.pathParams, ctx.principal, permissionMatcher)) {
            scheduleRun();
            return;
          }
        }
      });

      unregisterClose = hub.onClose(() => {
        enqueueFrame('reconnect', '{}');
        cleanup(true);
      });

      const maxLifetimeMs = Math.max(1, subscribable.maxLifetimeSeconds) * 1000;
      lifetimeTimer = setTimeout(() => {
        enqueueFrame('reconnect', '{}');
        cleanup(true);
      }, maxLifetimeMs);

      void execute(true);
    },
    cancel() {
      cleanup(false);
    },
  });

  return new Response(stream, {
    status: 200,
    headers: {
      'content-type': 'text/event-stream; charset=utf-8',
      'cache-control': 'no-cache, no-transform',
      connection: 'keep-alive',
      'x-accel-buffering': 'no',
    },
  });
}
