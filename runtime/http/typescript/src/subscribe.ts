import type { BehaviorSignalHook } from './behavior-signal.js';
import { hasAnyPermission, type PermissionMatcher, type Principal } from './auth.js';
import { withCaller } from './caller.js';
import { canonicalJson as canonicalJsonOf } from './canonicaljson.js';
import { OperationResult } from './envelope.js';
import { failureSiteOf, logInternalError } from './internal-error.js';
import type { Logger } from './logger.js';
import { MemoryStoreUnavailableError, memoryStoreName, type MemoryStore, type Ref, type Subscription } from './memorystore.js';
import type { OperationSpec, RequestContext } from './operation.js';
import { ErrorCode, HttpProblem } from './problem.js';
import { currentTenant, withTenant } from './tenancy.js';
import { isHyphenatedUUID, uuidToDb, uuidValue } from './uuid.js';

/*
Workers-safe Server-Sent Events (SSE) and registry subscription engine for
@subscribable read operations (#696, #927). Imports nothing from node: or pg
so it passes scripts/workers-check.mjs cleanly.

Supports two modes:
  - "snapshot" (default, #696): emits canonical JSON `event: data` frames with
    `id: <seq>:<hash>` when the serialized view changes, `event: reconnect` on
    max lifetime or shutdown, and `event: error` on terminal failures. Uses the
    overlap-safe Buffering -> Live open sequence so concurrent writes during
    initial load are never missed.
  - "delta" (#927): 4-step overlap-safe open sequence with explicit wire frames:
      1. Authenticate caller (re-checked periodically and on fan-out batches).
      2. Register subscription in SubscriptionRegistry in `buffering` state
         BEFORE executing the backfill query.
      3. Execute backfill (cursor -> latest, capped at maxBackfillRows), emit
         `reset` ("cursor_expired") if cursor predates retentionWindowSeconds,
         otherwise emit `item` frames and `eose` with the watermark cursor.
      4. Drain buffered notices newer than the watermark (re-reading rows as
         the caller and emitting minimal `gone` `{ subId, cursor, id }` frames
         with zero row fields when a previously visible row leaves the caller's
         @audience, grant reach, filter predicate, or is deleted), then
         transition to `live` state.

Also provides:
  - Table-indexed SubscriptionRegistry (scopeId + table -> listeners) with
    local-echo deduplication (origin replicaId) and MemoryStore pub/sub bridge.
  - Strictly bounded per-connection outbound queue closing stalled consumers
    with `closed("slow_consumer")`.
  - Graceful drain close jitter (`hub.drain(drainJitterMs)`) spreading
    `server_draining` disconnects uniformly over `[0, drainJitterMs]`.
*/

/** Postgres LISTEN/NOTIFY channel carrying @notifyChanges notices. */
export const SUBSCRIPTION_NOTIFY_CHANNEL = 'superschematic_changes';

/** Default per-caller cap on concurrent SSE streams. */
export const DEFAULT_MAX_STREAMS_PER_CALLER = 8;

/** Default minimum interval in ms between re-runs of one subscription stream. */
export const DEFAULT_MIN_INTERVAL_MS = 250;

/** Default maximum lifetime in seconds of one SSE stream before reconnect. */
export const DEFAULT_MAX_LIFETIME_SECONDS = 300;

/** The shortest rerun interval, in seconds, a stream runs on the clock at (#1053). */
export const MIN_RERUN_INTERVAL_SECONDS = 1;

/** Default maximum backfill rows emitted before eose in delta mode (#927). */
export const DEFAULT_MAX_BACKFILL_ROWS = 500;

/** Default maximum concurrent subscriptions on one multiplexed WebSocket (#927). */
export const DEFAULT_MAX_SUBS_PER_CONNECTION = 64;

/** Default maximum queued outbound frames per connection before slow_consumer close (#927). */
export const DEFAULT_MAX_QUEUE_FRAMES = 256;

/** Default maximum queued outbound bytes per connection before slow_consumer close (#927). */
export const DEFAULT_MAX_QUEUE_BYTES = 1024 * 1024;

/** Default cap on tracked visible IDs per delta subscription (#927). */
export const DEFAULT_MAX_TRACKED_VISIBLE_IDS = 10_000;

/**
 * How often an SSE stream sends a `: keepalive` comment, well under a
 * generated server's idle timeout (Bun's, 10 seconds): a stream with no
 * change to report is not closed as idle.
 */
export const SUBSCRIPTION_KEEPALIVE_MS = 5_000;

/** Delivery mode of a @subscribable operation (#696, #927). */
export type SubscribableMode = 'snapshot' | 'delta';

/** Lifecycle phase of one registered subscription (#927). */
export type SubscriptionPhase = 'buffering' | 'draining' | 'live' | 'closed';

/** A behavior signal carried on a SubscriptionNotice (D77, #697). */
export interface SubscriptionSignal {
  readonly useId: string;
  readonly name: string;
  readonly data: unknown;
  /** When true (e.g. ephemeral presence), deliver directly without triggering a DB re-query. */
  readonly ephemeral?: boolean;
}

/** One database change notice emitted by a @notifyChanges trigger or MemoryStore bridge. */
export interface SubscriptionNotice {
  readonly table: string;
  readonly key: string;
  readonly by?: Readonly<Record<string, string | null>>;
  /** Optional monotonic sequence / transaction ID for overlap deduplication (#927). */
  readonly seq?: number;
  /** Optional originating replica ID for local-echo deduplication (#927). */
  readonly origin?: string;
  /** Optional scope partition for `(scopeId, table)` registry fan-out indexing (#927). */
  readonly scopeId?: string;
  /** Optional unique event identifier for cross-transport deduplication (#927). */
  readonly eventId?: string;
  /** Optional behavior signal delivered directly to open streams on this row (D77, #697). */
  readonly signal?: SubscriptionSignal;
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
  /** True when the watched table declares @audience (#927). */
  readonly audienceScoped?: boolean;
}

/** Subscription configuration attached to OperationSpec for @subscribable routes. */
export interface OperationSubscribable {
  readonly watches: readonly SubscriptionWatchSpec[];
  readonly mode?: SubscribableMode;
  readonly cursorField?: string;
  readonly maxBackfillRows?: number;
  readonly retentionWindowSeconds?: number;
  readonly maxStreamsPerCaller: number;
  readonly minIntervalMs: number;
  readonly maxLifetimeSeconds: number;
  /**
   * Runs the operation again on the clock (#1053): a stream whose last run
   * is this many seconds old runs once more, through the same gate as a run
   * a notice asks for. Absent or 0, a stream runs only on a notice.
   */
  readonly rerunIntervalSeconds?: number;
}

/**
 * The time a stream waits after a run before it runs again on the clock
 * (#1053), in milliseconds, or 0 when the operation declares no rerun
 * interval. The interval is held to MIN_RERUN_INTERVAL_SECONDS, the floor
 * the build holds a schema to, so a spec built by hand cannot ask for a
 * busy loop either.
 */
export function rerunIntervalMsOf(subscribable: Pick<OperationSubscribable, 'rerunIntervalSeconds'>): number {
  const seconds = subscribable.rerunIntervalSeconds;
  if (seconds === undefined || !Number.isFinite(seconds) || seconds <= 0) return 0;
  return Math.max(MIN_RERUN_INTERVAL_SECONDS, seconds) * 1000;
}

/** Wire frames shared by SSE delta mode and multiplexed WebSocket transport (#927). */
export type SubscriptionFrame<T = unknown> =
  | { readonly type: 'item'; readonly subId: string; readonly cursor: string; readonly data: T }
  | { readonly type: 'snapshot'; readonly subId: string; readonly cursor: string; readonly data: T }
  | { readonly type: 'signal'; readonly subId: string; readonly signal: SubscriptionSignal }
  | { readonly type: 'gone'; readonly subId: string; readonly cursor: string; readonly id: string }
  | { readonly type: 'eose'; readonly subId: string; readonly cursor: string }
  | { readonly type: 'reset'; readonly subId: string; readonly reason: string }
  | {
      readonly type: 'closed';
      readonly subId: string;
      readonly code: string;
      readonly status?: number;
      readonly message?: string;
    };

/** Listener notified on a table change notice, or undefined for a broadcast wakeup. */
export type SubscriptionNoticeListener = (notice: SubscriptionNotice | undefined) => void;

/** Callback invoked when the hub shuts down or drains (reason is e.g. 'server_draining'). */
export type SubscriptionCloseListener = (reason?: string) => void;

/** Options for createSubscriptionHub / createSubscriptionRegistry. */
export interface SubscriptionHubOptions {
  /** Stable replica ID used for local-echo deduplication; auto-generated when omitted. */
  readonly replicaId?: string;
  /** Optional random source in [0, 1) for deterministic drain jitter tests. */
  readonly random?: () => number;
  /** Maximum recent eventIds retained for cross-transport deduplication. Defaults to 4096. */
  readonly dedupRingSize?: number;
}

/**
 * In-process fan-out registry and per-caller stream slot coordinator shared by
 * all subscribable routes on a server (#696, #927). Indexed by `(scopeId, table)`
 * for O(matching subscribers) fan-out, with local-echo deduplication and
 * jittered drain on shutdown.
 */
export interface SubscriptionHub {
  /** Unique replica identifier used to suppress local pub/sub echoes (#927). */
  readonly replicaId: string;
  /** Dispatches a single database change notice to matching active streams (drops local echo). */
  notify(notice: SubscriptionNotice): void;
  /**
   * Dispatches a locally committed notice to matching active streams and
   * notifies any attached remote pub/sub publisher tagged with `origin: replicaId`.
   */
  notifyLocal(notice: Omit<SubscriptionNotice, 'origin'>): void;
  /** Wakes every active stream (used after a LISTEN reconnect to prevent stale state). */
  notifyAll(): void;
  /** Subscribes a wildcard listener to all notices; returns an unsubscribe function. */
  subscribe(listener: SubscriptionNoticeListener): () => void;
  /**
   * Registers a listener indexed by `(scopeId, table)` for efficient fan-out (#927).
   * Returns an idempotent unsubscribe function.
   */
  register(tables: readonly string[], listener: SubscriptionNoticeListener, scopeId?: string): () => void;
  /** Registers a publisher hook invoked on `notifyLocal` (used by MemoryStore bridge). */
  onPublish(listener: (notice: SubscriptionNotice) => void): () => void;
  /** Registers a callback invoked when the hub shuts down or drains; returns an unregister function. */
  onClose(listener: SubscriptionCloseListener): () => void;
  /**
   * Reserves one concurrent stream slot for callerKey under maxStreams.
   * Throws 429 Too Many Requests when the caller is already at or above the cap.
   * Returns an idempotent release function.
   */
  acquireSlot(callerKey: string, maxStreams: number): () => void;
  /** Current number of open streams (total, or for one callerKey). */
  openStreamCount(callerKey?: string): number;
  /**
   * Gracefully drains all active streams by spreading `server_draining` close
   * notifications uniformly over `[0, jitterMs]` (#927). Resolves once every
   * active stream has been notified.
   */
  drain(jitterMs?: number): Promise<void>;
  /** Cleanly ends all active streams immediately (for tests or zero-jitter shutdown). */
  close(): void;
}

/** Alias highlighting the table-indexed registry role (#927). */
export type SubscriptionRegistry = SubscriptionHub;

function generateReplicaId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `rep-${Math.random().toString(36).slice(2)}-${Date.now().toString(36)}`;
}

function indexKey(scopeId: string, table: string): string {
  return `${scopeId}\u0000${table}`;
}

/** Creates an in-process table-indexed SubscriptionHub / SubscriptionRegistry (#696, #927). */
export function createSubscriptionHub(options: SubscriptionHubOptions = {}): SubscriptionHub {
  const replicaId = options.replicaId ?? generateReplicaId();
  const random = options.random ?? Math.random;
  const dedupRingSize = Math.max(64, options.dedupRingSize ?? 4096);

  const wildcardListeners = new Set<SubscriptionNoticeListener>();
  const indexedListeners = new Map<string, Set<SubscriptionNoticeListener>>();
  const allRegistered = new Set<SubscriptionNoticeListener>();
  const publishListeners = new Set<(notice: SubscriptionNotice) => void>();
  const closeListeners = new Set<SubscriptionCloseListener>();
  const slots = new Map<string, number>();

  const seenEventIds = new Set<string>();
  const seenEventRing: string[] = [];

  const rememberEventId = (eventId: string | undefined): boolean => {
    if (!eventId) return true;
    if (seenEventIds.has(eventId)) return false;
    seenEventIds.add(eventId);
    seenEventRing.push(eventId);
    if (seenEventRing.length > dedupRingSize) {
      const oldest = seenEventRing.shift();
      if (oldest !== undefined) seenEventIds.delete(oldest);
    }
    return true;
  };

  const dispatchNotice = (notice: SubscriptionNotice): void => {
    const targets = new Set<SubscriptionNoticeListener>();
    for (const l of wildcardListeners) targets.add(l);
    const scope = notice.scopeId ?? '';
    const exact = indexedListeners.get(indexKey(scope, notice.table));
    if (exact) {
      for (const l of exact) targets.add(l);
    }
    if (scope !== '') {
      const globalForTable = indexedListeners.get(indexKey('', notice.table));
      if (globalForTable) {
        for (const l of globalForTable) targets.add(l);
      }
    }
    for (const listener of targets) {
      try {
        listener(notice);
      } catch {
        // A failing listener never blocks delivery to other streams.
      }
    }
  };

  return {
    replicaId,
    notify(notice: SubscriptionNotice): void {
      // Local-echo deduplication: drop notices echoed back from our own replica (#927).
      if (notice.origin !== undefined && notice.origin === replicaId) {
        return;
      }
      if (!rememberEventId(notice.eventId)) {
        return;
      }
      dispatchNotice(notice);
    },
    notifyLocal(notice: Omit<SubscriptionNotice, 'origin'>): void {
      if (!rememberEventId(notice.eventId)) {
        return;
      }
      const tagged: SubscriptionNotice = { ...notice, origin: replicaId };
      dispatchNotice(tagged);
      for (const pub of [...publishListeners]) {
        try {
          pub(tagged);
        } catch {
          // Ignore individual publisher errors.
        }
      }
    },
    notifyAll(): void {
      const targets = new Set<SubscriptionNoticeListener>();
      for (const l of wildcardListeners) targets.add(l);
      for (const l of allRegistered) targets.add(l);
      for (const listener of targets) {
        try {
          listener(undefined);
        } catch {
          // Ignore individual listener errors.
        }
      }
    },
    subscribe(listener: SubscriptionNoticeListener): () => void {
      wildcardListeners.add(listener);
      return () => {
        wildcardListeners.delete(listener);
      };
    },
    register(tables: readonly string[], listener: SubscriptionNoticeListener, scopeId = ''): () => void {
      if (tables.length === 0) {
        return this.subscribe(listener);
      }
      allRegistered.add(listener);
      const keys: string[] = [];
      for (const table of tables) {
        const key = indexKey(scopeId, table);
        keys.push(key);
        let bucket = indexedListeners.get(key);
        if (!bucket) {
          bucket = new Set();
          indexedListeners.set(key, bucket);
        }
        bucket.add(listener);
      }
      let removed = false;
      return () => {
        if (removed) return;
        removed = true;
        allRegistered.delete(listener);
        for (const key of keys) {
          const bucket = indexedListeners.get(key);
          if (!bucket) continue;
          bucket.delete(listener);
          if (bucket.size === 0) indexedListeners.delete(key);
        }
      };
    },
    onPublish(listener: (notice: SubscriptionNotice) => void): () => void {
      publishListeners.add(listener);
      return () => {
        publishListeners.delete(listener);
      };
    },
    onClose(listener: SubscriptionCloseListener): () => void {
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
    async drain(jitterMs = 0): Promise<void> {
      const listeners = [...closeListeners];
      closeListeners.clear();
      wildcardListeners.clear();
      indexedListeners.clear();
      allRegistered.clear();
      const spreadMs = Math.max(0, jitterMs);
      if (listeners.length === 0) return;
      if (spreadMs <= 0) {
        for (const listener of listeners) {
          try {
            listener('server_draining');
          } catch {
            // Ignore individual close errors.
          }
        }
        return;
      }
      await Promise.all(
        listeners.map(listener => {
          const raw = random();
          const fraction = Number.isFinite(raw) ? Math.min(1, Math.max(0, raw)) : 0;
          const delayMs = Math.floor(fraction * spreadMs);
          if (delayMs <= 0) {
            try {
              listener('server_draining');
            } catch {
              // Ignore individual close errors.
            }
            return Promise.resolve();
          }
          return new Promise<void>(resolve => {
            setTimeout(() => {
              try {
                listener('server_draining');
              } catch {
                // Ignore individual close errors.
              }
              resolve();
            }, delayMs);
          });
        })
      );
    },
    close(): void {
      const listeners = [...closeListeners];
      closeListeners.clear();
      wildcardListeners.clear();
      indexedListeners.clear();
      allRegistered.clear();
      for (const listener of listeners) {
        try {
          listener('server_draining');
        } catch {
          // Ignore individual close errors.
        }
      }
    },
  };
}

/** Alias for createSubscriptionHub emphasizing the table-indexed registry role (#927). */
export const createSubscriptionRegistry = createSubscriptionHub;

/** The core's reserved channel of subscription notices in every memory store (#696). */
export const SUBSCRIPTION_CHANGES_DECLARATION = 'subscription-changes';

/**
 * The ref of the channel on which the subscription hubs over database share
 * their notices through a memory store (#696): the core's reserved
 * subscription-changes declaration, whose one part is the database's service.
 */
export function subscriptionChangesRef(database: string): Ref {
  return { declaration: SUBSCRIPTION_CHANGES_DECLARATION, name: memoryStoreName(SUBSCRIPTION_CHANGES_DECLARATION, database) };
}

/**
 * Bridges a MemoryStore pub/sub channel into a SubscriptionHub with automatic
 * local-echo deduplication (via hub.replicaId) (#927).
 * Returns an async teardown function.
 *
 * It subscribes whether or not the store is up yet, since a store that is
 * connecting subscribes once it is (D75); a notice the hub hears while the
 * store is down reaches this replica alone. A disabled store refuses the
 * subscription, which is no error: the hub keeps to its own replica.
 */
export async function attachMemoryStoreSubscriptions(
  store: MemoryStore,
  ref: Ref,
  hub: SubscriptionHub
): Promise<() => Promise<void>> {
  const encoder = new TextEncoder();
  const decoder = new TextDecoder();

  const unregisterPublish = hub.onPublish(notice => {
    if (!store.available()) return;
    const payload = encoder.encode(JSON.stringify(notice));
    void store.publish(ref, payload).catch(() => {
      // Best-effort fan-out; local delivery already ran.
    });
  });

  let sub: Subscription | undefined;
  try {
    sub = await store.subscribe(ref, data => {
      const notice = parseSubscriptionNotice(decoder.decode(data));
      if (notice) {
        hub.notify(notice);
      }
    });
  } catch (error) {
    if (!(error instanceof MemoryStoreUnavailableError)) {
      unregisterPublish();
      throw error;
    }
  }

  return async () => {
    unregisterPublish();
    if (sub) {
      await sub.unsubscribe().catch(() => {});
    }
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

/** Parses one JSON payload emitted by a @notifyChanges trigger or MemoryStore bridge. */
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
  const seq = typeof obj.seq === 'number' && Number.isFinite(obj.seq) ? obj.seq : undefined;
  const origin = typeof obj.origin === 'string' && obj.origin !== '' ? obj.origin : undefined;
  const scopeId = typeof obj.scopeId === 'string' && obj.scopeId !== '' ? obj.scopeId : undefined;
  const eventId = typeof obj.eventId === 'string' && obj.eventId !== '' ? obj.eventId : undefined;
  let signal: SubscriptionSignal | undefined;
  if (obj.signal !== undefined) {
    if (typeof obj.signal !== 'object' || obj.signal === null || Array.isArray(obj.signal)) return undefined;
    const rawSig = obj.signal as Record<string, unknown>;
    if (typeof rawSig.useId !== 'string' || typeof rawSig.name !== 'string') return undefined;
    signal = {
      useId: rawSig.useId,
      name: rawSig.name,
      data: rawSig.data,
      ...(typeof rawSig.ephemeral === 'boolean' ? { ephemeral: rawSig.ephemeral } : {}),
    };
  }
  return {
    table: obj.table,
    key: obj.key,
    ...(by ? { by } : {}),
    ...(seq !== undefined ? { seq } : {}),
    ...(origin !== undefined ? { origin } : {}),
    ...(scopeId !== undefined ? { scopeId } : {}),
    ...(eventId !== undefined ? { eventId } : {}),
    ...(signal !== undefined ? { signal } : {}),
  };
}

/**
 * The path parameters a subscription's watches compare with a notice
 * (#1078): each one as the request named it, except a UUID parameter
 * (`kind: 'uuid'`), which is its hyphenated text. The trigger's notice
 * holds a key or `by` column as `<column>::text`, so a UUID column's value
 * is hyphenated, while a client names a row by the id a response wrote,
 * in base62. ctx.pathParams keeps the raw value the operation runs with.
 */
export function subscriptionWatchParams(
  specParams: OperationSpec['pathParams'] | undefined,
  pathParams: Readonly<Record<string, string>>
): Readonly<Record<string, string>> {
  let out: Record<string, string> | undefined;
  for (const param of specParams ?? []) {
    if (param.kind !== 'uuid') continue;
    const value = pathParams[param.name];
    if (value === undefined || uuidValue(value.trim()) === undefined) continue;
    out ??= { ...pathParams };
    out[param.name] = uuidToDb(value.trim());
  }
  return out ?? pathParams;
}

/**
 * Whether a notice's `by` value is the caller's subject: the same text, or,
 * for a UUID column, whose notice value is hyphenated, the same UUID as the
 * subject, which a UUID subject holds in base62 (#1078).
 */
function isCallerValue(value: string | null | undefined, subject: string): boolean {
  if (value === null || value === undefined) return false;
  if (value === subject) return true;
  if (!isHyphenatedUUID(value)) return false;
  const id = uuidValue(subject);
  return id !== undefined && id === uuidValue(value);
}

/**
 * Reports whether a database change notice can affect a subscription watch.
 * pathParams are the ones subscriptionWatchParams returns, a UUID
 * parameter in its hyphenated form, as the notice holds it.
 */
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

  // @audience tables must never skip wakeups via caller-only filters because
  // removing a caller from audienceNamed must still trigger a `gone` frame (#927).
  if (watch.audienceScoped) {
    return true;
  }

  // Caller row-rule filters are ORed, and bypassed when the caller holds overridePermission.
  if (callerFilters.length > 0) {
    if (watch.overridePermission && principal && permissionMatcher(principal.permissions, [watch.overridePermission])) {
      return true;
    }
    // A share link alone is nobody a row's columns name (#1360).
    if (!principal || principal.kind === 'link') return false;
    let allPresent = true;
    for (const filter of callerFilters) {
      if (!notice.by || !Object.prototype.hasOwnProperty.call(notice.by, filter.column)) {
        allPresent = false;
        break;
      }
      if (isCallerValue(notice.by[filter.column], principal.subject)) {
        return true;
      }
    }
    if (allPresent) return false;
  }

  return true;
}

/**
 * value as canonical JSON in the ECMAScript profile (canonicaljson.ts),
 * which the Go and Rust runtimes write too, so a result hashes alike in
 * every runtime and a client that reconnects to another is not sent a
 * result it holds.
 */
export function canonicalJson(value: unknown): string {
  return canonicalJsonOf(value);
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

/** One normalized row extracted from a delta subscription result (#927). */
export interface DeltaItemRecord {
  readonly id: string;
  readonly cursor: string;
  readonly cursorValue: string;
  readonly data: unknown;
  readonly hash: string;
}

/**
 * Extracts normalized delta items from a shaped operation result (array of rows,
 * `{ items: [...] }` paged response, or single row object) (#927).
 */
export function extractDeltaItems(
  shaped: unknown,
  cursorField: string,
  maxRows?: number
): DeltaItemRecord[] {
  let rows: unknown[];
  if (Array.isArray(shaped)) {
    rows = shaped;
  } else if (
    shaped !== null &&
    typeof shaped === 'object' &&
    Array.isArray((shaped as { items?: unknown }).items)
  ) {
    rows = (shaped as { items: unknown[] }).items;
  } else if (shaped !== null && typeof shaped === 'object') {
    rows = [shaped];
  } else {
    return [];
  }

  const limit = maxRows !== undefined && maxRows > 0 ? Math.min(rows.length, maxRows) : rows.length;
  const out: DeltaItemRecord[] = [];
  for (let i = 0; i < limit; i++) {
    const row = rows[i];
    if (row === null || typeof row !== 'object') continue;
    const obj = row as Record<string, unknown>;
    const rawId = obj.id ?? obj.key ?? obj._id;
    const canonical = canonicalJson(row);
    const hash = hashResult(canonical);
    const id = rawId !== undefined && rawId !== null ? String(rawId) : hash;
    const rawCursor = cursorField ? obj[cursorField] : undefined;
    const cursorValue = normalizeCursorValue(rawCursor);
    const cursor = cursorValue ? `${cursorValue}|${id}` : `0|${id}`;
    out.push({ id, cursor, cursorValue, data: row, hash });
  }
  return out;
}

function normalizeCursorValue(val: unknown): string {
  if (val === undefined || val === null) return '';
  if (val instanceof Date) return val.toISOString();
  if (typeof val === 'number' && Number.isFinite(val)) return String(val).padStart(20, '0');
  if (typeof val === 'bigint') return val.toString().padStart(20, '0');
  return String(val);
}

/**
 * Compares two delta cursors (`<value>|<id>`). Returns < 0 if a < b, 0 if equal, > 0 if a > b.
 */
export function compareDeltaCursors(a: string, b: string): number {
  if (a === b) return 0;
  return a < b ? -1 : 1;
}

/**
 * Checks whether a client's resume cursor is older than `retentionWindowSeconds`
 * relative to `nowMs` (#927). Recognizes ISO-8601 timestamps and numeric epoch
 * millisecond prefixes before `|`.
 */
export function isDeltaCursorExpired(
  cursor: string,
  retentionWindowSeconds: number,
  nowMs: number
): boolean {
  if (!cursor || retentionWindowSeconds <= 0) return false;
  const sep = cursor.indexOf('|');
  const head = (sep >= 0 ? cursor.slice(0, sep) : cursor).trim();
  if (!head) return false;
  let tsMs: number | undefined;
  if (/^\d{10,20}$/u.test(head)) {
    const parsed = Number.parseInt(head, 10);
    if (Number.isFinite(parsed)) {
      tsMs = parsed < 10_000_000_000 ? parsed * 1000 : parsed;
    }
  } else {
    const parsed = Date.parse(head);
    if (Number.isFinite(parsed)) {
      tsMs = parsed;
    }
  }
  if (tsMs === undefined) return false;
  const cutoff = nowMs - retentionWindowSeconds * 1000;
  return tsMs < cutoff;
}

function shapeResult(result: unknown, spec: OperationSpec): unknown {
  const unwrapped = result instanceof OperationResult ? result.data : result;
  if (spec.outputIsArrayOfArrays) {
    if (unwrapped === undefined || unwrapped === null) return [];
    return Array.isArray(unwrapped) ? unwrapped.map((row: unknown) => row ?? []) : unwrapped;
  }
  return unwrapped ?? null;
}

/**
 * Whom a subscription's slot is counted for: the principal, the calling
 * service, or the client's address. A share link alone is counted by the
 * address too (#1360), since everyone who holds the link is one subject.
 */
export function subscriberKey(ctx: RequestContext): string {
  const address = ctx.clientIp ?? ctx.remoteAddress ?? 'anonymous';
  const { principal } = ctx;
  if (principal?.kind === 'link') return `link:${principal.subject}:${address}`;
  return principal?.subject ?? (ctx.serviceCaller ? `service:${ctx.serviceCaller.deployable}` : address);
}

/**
 * The terminal event a stream's failure sends: an HttpProblem's status and
 * code, a NoTenantError's 403 as a route answers it, what onError maps the
 * failure to, or 500 internal_error, which is logged through logger with
 * the error behind it (#1124) and sends nothing of the error.
 */
export async function toSubscriptionErrorEvent(
  error: unknown,
  ctx: RequestContext,
  onError?: (error: unknown, ctx: RequestContext) => HttpProblem | Response | undefined | Promise<HttpProblem | Response | undefined>,
  logger?: Logger
): Promise<SubscriptionErrorEvent> {
  if (error instanceof HttpProblem) {
    return {
      status: error.status,
      code: error.code ?? 'error',
      message: error.message,
    };
  }
  if (error instanceof Error && error.name === 'NoTenantError') {
    // As a route answers it (#1121).
    return { status: 403, code: ErrorCode.FORBIDDEN, message: 'Tenant context is required' };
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
  logInternalError(logger, failureSiteOf(ctx), error, 'internal error in a subscription');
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
  /** Where a terminal internal_error is logged (#1124); createLogger()'s JSON lines on stdout when absent. */
  readonly logger?: Logger;
  readonly now?: () => number;
  /** Optional subscription identifier included in delta frames; auto-generated if absent. */
  readonly subId?: string;
  /** Optional explicit resume cursor overriding Last-Event-ID / ?cursor=. */
  readonly cursor?: string;
  /** Optional scope partition used to index this subscription in SubscriptionRegistry. */
  readonly scopeId?: string;
  /** Optional maximum queued outbound frames before closing with slow_consumer (#927). */
  readonly maxQueueFrames?: number;
  /** Optional maximum queued outbound bytes before closing with slow_consumer (#927). */
  readonly maxQueueBytes?: number;
  /** Optional custom retention check overriding timestamp-based expiry (#927). */
  readonly isCursorExpired?: (cursor: string) => boolean;
  /** How often a `: keepalive` comment is sent, in ms; SUBSCRIPTION_KEEPALIVE_MS when absent, 0 for none. */
  readonly keepaliveMs?: number;
}

/**
 * Serves one @subscribable GET request as a Server-Sent Events stream (#696, #927).
 * Throws 429 Too Many Requests before returning a Response if the caller
 * exceeds subscribable.maxStreamsPerCaller.
 */
export function serveSubscription(params: ServeSubscriptionParams): Response {
  const { ctx, spec, subscribable, hub, signal, onError, logger } = params;
  // The tenant the request resolved (#1121). A re-run is started by a
  // notice the hub delivers from its listener, or by a timer that notice or
  // the clock set, outside the request's scope; each runs inside the
  // tenant, as it runs as the request's caller, so a tenant-scoped read
  // reads the stream's tenant and the caller's membership is checked in it.
  const tenant = currentTenant();
  const inTenant = <T>(fn: () => Promise<T>): Promise<T> => (tenant ? withTenant(tenant, fn) : fn());
  const recheckAuth = (): Promise<void> => inTenant(() => params.recheckAuth());
  const run = (): Promise<unknown> => inTenant(() => withCaller(ctx.principal, () => params.run()));
  const permissionMatcher = params.permissionMatcher ?? hasAnyPermission;
  const now = params.now ?? Date.now;
  const isDelta = subscribable.mode === 'delta';
  const cursorField = subscribable.cursorField ?? 'updatedAt';
  const maxBackfillRows = Math.max(1, subscribable.maxBackfillRows ?? DEFAULT_MAX_BACKFILL_ROWS);
  const retentionWindowSeconds = Math.max(0, subscribable.retentionWindowSeconds ?? 0);
  const maxQueueFrames = Math.max(1, params.maxQueueFrames ?? DEFAULT_MAX_QUEUE_FRAMES);
  const maxQueueBytes = Math.max(256, params.maxQueueBytes ?? DEFAULT_MAX_QUEUE_BYTES);
  const subId = params.subId ?? spec.name ?? 'sub-1';

  const callerKey = subscriberKey(ctx);

  const releaseSlot = hub.acquireSlot(callerKey, subscribable.maxStreamsPerCaller);

  const lastEventId = params.cursor ?? ctx.headers.get('last-event-id') ?? ctx.query?.get('cursor') ?? null;
  let lastHash = parseLastEventIdHash(lastEventId);
  let seq = parseLastEventIdSeq(lastEventId);
  let currentCursor = lastEventId ?? '';

  const encoder = new TextEncoder();
  let phase: SubscriptionPhase = 'buffering';
  let closed = false;
  let running = false;
  let pending = false;
  let lastRunAt = 0;
  let debounceTimer: ReturnType<typeof setTimeout> | undefined;
  let lifetimeTimer: ReturnType<typeof setTimeout> | undefined;
  let rerunTimer: ReturnType<typeof setTimeout> | undefined;
  let keepaliveTimer: ReturnType<typeof setInterval> | undefined;
  const keepaliveMs = Math.max(0, params.keepaliveMs ?? SUBSCRIPTION_KEEPALIVE_MS);
  const rerunIntervalMs = rerunIntervalMsOf(subscribable);
  let unsubscribeNotice: (() => void) | undefined;
  let unregisterClose: (() => void) | undefined;
  let streamController: ReadableStreamDefaultController<Uint8Array> | undefined;

  // Bounded overlap buffer capturing notices that arrive while backfill runs (#927).
  const bufferedNotices: (SubscriptionNotice | undefined)[] = [];
  const MAX_BUFFERED_NOTICES = 1024;
  let bufferOverflowed = false;

  // Tracked visible row IDs -> canonical hash for explicit `gone` redaction (#927).
  const visibleRows = new Map<string, string>();
  const maxTrackedVisibleIds = Math.max(DEFAULT_MAX_TRACKED_VISIBLE_IDS, maxBackfillRows * 4);

  // Bounded outbound queue for slow-consumer backpressure (#927).
  const outboundQueue: Uint8Array[] = [];
  let queuedBytes = 0;

  const cleanup = (closeController: boolean): void => {
    if (closed) return;
    closed = true;
    phase = 'closed';
    if (debounceTimer !== undefined) {
      clearTimeout(debounceTimer);
      debounceTimer = undefined;
    }
    if (lifetimeTimer !== undefined) {
      clearTimeout(lifetimeTimer);
      lifetimeTimer = undefined;
    }
    if (rerunTimer !== undefined) {
      clearTimeout(rerunTimer);
      rerunTimer = undefined;
    }
    if (keepaliveTimer !== undefined) {
      clearInterval(keepaliveTimer);
      keepaliveTimer = undefined;
    }
    unsubscribeNotice?.();
    unsubscribeNotice = undefined;
    unregisterClose?.();
    unregisterClose = undefined;
    signal.removeEventListener('abort', onAbort);
    outboundQueue.length = 0;
    queuedBytes = 0;
    releaseSlot();
    if (closeController && streamController) {
      try {
        streamController.close();
      } catch {
        // Stream already closed or errored.
      }
    }
  };

  const flushQueue = (): void => {
    if (closed || !streamController) return;
    while (outboundQueue.length > 0 && (streamController.desiredSize === null || streamController.desiredSize > 0)) {
      const next = outboundQueue.shift()!;
      queuedBytes -= next.byteLength;
      try {
        streamController.enqueue(next);
      } catch {
        cleanup(false);
        return;
      }
    }
  };

  const enqueueFrame = (event: string, data: string, id?: string, isTerminal = false): boolean => {
    if (closed || !streamController) return false;
    const encoded = encoder.encode(formatSseEvent(event, data, id));
    if (outboundQueue.length === 0 && (streamController.desiredSize === null || streamController.desiredSize > 0)) {
      try {
        streamController.enqueue(encoded);
        return true;
      } catch {
        cleanup(false);
        return false;
      }
    }
    if (!isTerminal && (outboundQueue.length >= maxQueueFrames || queuedBytes + encoded.byteLength > maxQueueBytes)) {
      // Stalled slow consumer: drop backlog, emit closed("slow_consumer"), and close (#927).
      outboundQueue.length = 0;
      queuedBytes = 0;
      const slowFrame = encoder.encode(
        formatSseEvent('closed', JSON.stringify({ subId, code: 'slow_consumer' }))
      );
      try {
        streamController.enqueue(slowFrame);
      } catch {
        // Ignore enqueue failure during slow-consumer teardown.
      }
      cleanup(true);
      return false;
    }
    outboundQueue.push(encoded);
    queuedBytes += encoded.byteLength;
    return true;
  };

  // A comment line, which a client's EventSource ignores, so a quiet stream
  // is not closed as idle. Frames still queued for a slow reader are output
  // enough: nothing is added behind them.
  const sendKeepalive = (): void => {
    if (closed || !streamController || outboundQueue.length > 0) return;
    if (streamController.desiredSize !== null && streamController.desiredSize <= 0) return;
    try {
      streamController.enqueue(encoder.encode(': keepalive\n\n'));
    } catch {
      cleanup(false);
    }
  };

  const onAbort = (): void => {
    cleanup(true);
  };

  const recordVisible = (id: string, hash: string): void => {
    if (visibleRows.size >= maxTrackedVisibleIds && !visibleRows.has(id)) {
      const oldest = visibleRows.keys().next().value;
      if (oldest !== undefined) visibleRows.delete(oldest);
    }
    visibleRows.set(id, hash);
  };

  const nextDeltaCursor = (candidate?: string): string => {
    seq += 1;
    if (candidate && candidate > currentCursor) {
      currentCursor = candidate;
      return currentCursor;
    }
    if (!currentCursor) {
      currentCursor = `${now()}|${seq}`;
    } else if (candidate) {
      currentCursor = candidate;
    }
    return currentCursor;
  };

  const emitDeltaDiff = (items: DeltaItemRecord[], isBackfill: boolean, resumeFrom?: string): boolean => {
    const presentIds = new Set<string>();
    let watermark = currentCursor;

    for (const item of items) {
      presentIds.add(item.id);
      if (item.cursor > watermark) {
        watermark = item.cursor;
      }
      const prevHash = visibleRows.get(item.id);
      recordVisible(item.id, item.hash);

      if (isBackfill) {
        if (resumeFrom && compareDeltaCursors(item.cursor, resumeFrom) <= 0) {
          continue;
        }
        const frame = { subId, cursor: item.cursor, data: item.data };
        if (!enqueueFrame('item', JSON.stringify(frame), item.cursor)) {
          return false;
        }
      } else if (prevHash === undefined || prevHash !== item.hash) {
        const frame = { subId, cursor: item.cursor, data: item.data };
        if (!enqueueFrame('item', JSON.stringify(frame), item.cursor)) {
          return false;
        }
      }
    }

    if (!isBackfill) {
      // Emit explicit `gone` redaction frames (ZERO row fields) for any previously
      // visible ID that exited the caller's @audience, grant reach, filter, or was deleted (#927).
      for (const prevId of [...visibleRows.keys()]) {
        if (!presentIds.has(prevId)) {
          visibleRows.delete(prevId);
          const goneCursor = nextDeltaCursor(watermark || undefined);
          const goneFrame = { subId, cursor: goneCursor, id: prevId };
          if (!enqueueFrame('gone', JSON.stringify(goneFrame), goneCursor)) {
            return false;
          }
        }
      }
    }

    if (watermark) {
      currentCursor = watermark;
    }
    return true;
  };

  const executeDelta = async (isBackfill: boolean): Promise<void> => {
    if (closed || signal.aborted) {
      cleanup(true);
      return;
    }
    running = true;
    pending = false;
    try {
      if (!isBackfill) {
        await recheckAuth();
        if (closed || signal.aborted) {
          cleanup(true);
          return;
        }
      }

      let resumeFrom = isBackfill ? currentCursor || undefined : undefined;
      if (isBackfill && resumeFrom) {
        const expired =
          params.isCursorExpired !== undefined
            ? params.isCursorExpired(resumeFrom)
            : isDeltaCursorExpired(resumeFrom, retentionWindowSeconds, now());
        if (expired) {
          if (!enqueueFrame('reset', JSON.stringify({ subId, reason: 'cursor_expired' }))) {
            return;
          }
          visibleRows.clear();
          currentCursor = '';
          resumeFrom = undefined;
        }
      }

      let raw: unknown;
      try {
        raw = await run();
      } catch (err) {
        // Single-row subscription whose target left @audience or was deleted returns 404:
        // emit `gone` with zero row fields instead of leaking or erroring (#927).
        if (!isBackfill && err instanceof HttpProblem && err.status === 404 && visibleRows.size > 0) {
          for (const prevId of [...visibleRows.keys()]) {
            visibleRows.delete(prevId);
            const goneCursor = nextDeltaCursor();
            enqueueFrame('gone', JSON.stringify({ subId, cursor: goneCursor, id: prevId }), goneCursor);
          }
          lastRunAt = now();
          return;
        }
        throw err;
      }

      if (closed || signal.aborted) {
        cleanup(true);
        return;
      }

      const shaped = shapeResult(raw, spec);
      const items = extractDeltaItems(shaped, cursorField, isBackfill ? maxBackfillRows : undefined);
      if (!emitDeltaDiff(items, isBackfill, resumeFrom)) {
        return;
      }

      if (isBackfill) {
        const watermark = currentCursor || `${now()}|0`;
        currentCursor = watermark;
        if (!enqueueFrame('eose', JSON.stringify({ subId, cursor: watermark }), watermark)) {
          return;
        }
      }
      lastRunAt = now();
    } catch (error) {
      if (!closed && !signal.aborted) {
        const ev = await toSubscriptionErrorEvent(error, ctx, onError, logger);
        const closedFrame = { subId, code: ev.code, status: ev.status, message: ev.message };
        enqueueFrame('closed', JSON.stringify(closedFrame), undefined, true);
      }
      cleanup(true);
      return;
    } finally {
      running = false;
    }

    if (isBackfill && !closed && !signal.aborted) {
      // Step 4: Drain notices buffered during backfill before transitioning to live (#927).
      phase = 'draining';
      const hadBuffered = bufferedNotices.length > 0 || bufferOverflowed;
      bufferedNotices.length = 0;
      bufferOverflowed = false;
      phase = 'live';
      if (hadBuffered || pending) {
        pending = false;
        await executeDelta(false);
        return;
      }
    }

    if (pending && !closed && !signal.aborted) {
      scheduleRun();
    }
  };

  const executeSnapshot = async (isInitial: boolean): Promise<void> => {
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
      const raw = await run();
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
        const event = await toSubscriptionErrorEvent(error, ctx, onError, logger);
        enqueueFrame('error', JSON.stringify(event), undefined, true);
      }
      cleanup(true);
      return;
    } finally {
      running = false;
    }

    if (isInitial && !closed && !signal.aborted) {
      // Step 4 (overlap-safe drain even in snapshot mode, #927).
      phase = 'draining';
      const hadBuffered = bufferedNotices.length > 0 || bufferOverflowed;
      bufferedNotices.length = 0;
      bufferOverflowed = false;
      phase = 'live';
      if (hadBuffered || pending) {
        pending = false;
        await executeSnapshot(false);
        return;
      }
    }

    if (pending && !closed && !signal.aborted) {
      scheduleRun();
    }
  };

  // The run on the clock (#1053): each run that ends starts the wait again,
  // so the timer fires only on a stream whose last run is a whole interval
  // old. It asks for a run as a notice does, through scheduleRun, so it
  // checks the caller again, never runs beside another run, and keeps
  // minIntervalMs.
  const armRerun = (): void => {
    if (rerunIntervalMs <= 0) return;
    if (rerunTimer !== undefined) {
      clearTimeout(rerunTimer);
      rerunTimer = undefined;
    }
    if (closed || signal.aborted) return;
    rerunTimer = setTimeout(() => {
      rerunTimer = undefined;
      scheduleRun();
    }, rerunIntervalMs);
  };

  const execute = async (isInitial: boolean): Promise<void> => {
    try {
      await (isDelta ? executeDelta(isInitial) : executeSnapshot(isInitial));
    } finally {
      armRerun();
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
    const remaining = minInterval - elapsed;
    // Guard against zero-delay / clock-skew edge cases (#927).
    if (minInterval === 0 || remaining <= 0) {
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
      }, remaining);
    }
  };

  // A notice holds a UUID key or column hyphenated; the request, as the client wrote it (#1078).
  const watchParams = subscriptionWatchParams(spec.pathParams, ctx.pathParams);
  const watchTableNames = Array.from(
    new Set(subscribable.watches.flatMap(w => (w.sqlTable === w.table ? [w.sqlTable] : [w.sqlTable, w.table])))
  );

  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      streamController = controller;
      if (signal.aborted) {
        cleanup(true);
        return;
      }
      signal.addEventListener('abort', onAbort, { once: true });

      // Step 2: Register in SubscriptionRegistry in `buffering` state BEFORE backfill (#927).
      phase = 'buffering';
      unsubscribeNotice = hub.register(
        watchTableNames,
        notice => {
          if (closed) return;
          if (notice !== undefined) {
            let matched = false;
            for (const watch of subscribable.watches) {
              if (matchesWatch(notice, watch, watchParams, ctx.principal, permissionMatcher)) {
                matched = true;
                break;
              }
            }
            if (!matched) return;
          }
          if (phase === 'buffering' || phase === 'draining') {
            if (bufferedNotices.length < MAX_BUFFERED_NOTICES) {
              bufferedNotices.push(notice);
            } else {
              bufferOverflowed = true;
            }
            return;
          }
          if (notice?.signal !== undefined) {
            enqueueFrame('signal', JSON.stringify(notice.signal));
            if (notice.signal.ephemeral) return;
          }
          scheduleRun();
        },
        params.scopeId ?? ''
      );

      unregisterClose = hub.onClose(reason => {
        if (isDelta) {
          enqueueFrame('closed', JSON.stringify({ subId, code: reason ?? 'server_draining' }), undefined, true);
        } else {
          enqueueFrame('reconnect', '{}', undefined, true);
        }
        cleanup(true);
      });

      const maxLifetimeMs = Math.max(1, subscribable.maxLifetimeSeconds) * 1000;
      lifetimeTimer = setTimeout(() => {
        if (isDelta) {
          enqueueFrame('closed', JSON.stringify({ subId, code: 'max_lifetime' }), undefined, true);
        } else {
          enqueueFrame('reconnect', '{}', undefined, true);
        }
        cleanup(true);
      }, maxLifetimeMs);

      if (keepaliveMs > 0) keepaliveTimer = setInterval(sendKeepalive, keepaliveMs);

      // Step 3: Execute backfill query AFTER registering listener (#927).
      void execute(true);
    },
    pull() {
      flushQueue();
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

/** Minimal shape of a behavior signal emitted by the pure core (D77, #697). */
export interface BehaviorSignalLike {
  readonly row: { readonly type: string; readonly key?: string };
  readonly useId: string;
  readonly name: string;
  readonly data: unknown;
}

/**
 * Publishes committed behavior signals (D77, #697) onto a SubscriptionHub so
 * open draft/row streams receive them locally and across replicas via any
 * attached MemoryStore bridge.
 */
export function publishBehaviorSignals(
  hub: SubscriptionHub,
  signals: readonly BehaviorSignalLike[],
  options: {
    readonly tableName?: (type: string) => string;
    readonly scopeId?: string;
    readonly ephemeralSignals?: ReadonlySet<string>;
  } = {}
): void {
  const ephemeralNames = options.ephemeralSignals ?? new Set(['presence', 'typing', 'viewing']);
  for (const sig of signals) {
    if (!sig.row.key) continue;
    const table = options.tableName ? options.tableName(sig.row.type) : sig.row.type;
    hub.notifyLocal({
      table,
      key: sig.row.key,
      ...(options.scopeId ? { scopeId: options.scopeId } : {}),
      signal: {
        useId: sig.useId,
        name: sig.name,
        data: sig.data,
        ...(ephemeralNames.has(sig.name) ? { ephemeral: true } : {}),
      },
    });
  }
}

/**
 * Returns an OrmOptions.onBehaviorSignals hook that publishes committed
 * behavior signals directly onto a SubscriptionHub (#697).
 */
export function behaviorSignalHook(
  hub: SubscriptionHub,
  options: { readonly scopeId?: string } = {}
): BehaviorSignalHook {
  return signals => {
    for (const sig of signals) {
      if (sig.key === undefined || sig.key === null) continue;
      hub.notifyLocal({
        table: sig.table,
        key: String(sig.key),
        ...(options.scopeId ? { scopeId: options.scopeId } : {}),
        signal: {
          useId: sig.useId,
          name: sig.name,
          data: sig.data,
          ...(sig.ephemeral ? { ephemeral: true } : {}),
        },
      });
    }
  };
}
