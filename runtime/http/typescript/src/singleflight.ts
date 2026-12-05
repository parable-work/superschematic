import type { MemoryStore, Ref, Subscription } from './memorystore.js';

/*
Singleflight cache with connection-checkout timestamping and revocation
invalidation (#927).

Designed for hot connect/auth lookups during fleet reconnect storms (for
example TeamAuthenticator recursive CTEs or session/grant validation when
opted in via outputs.api.subscriptions.singleflightAuthCacheMs):
  1. Concurrent cache misses for the same key share one in-flight leader load.
  2. Followers wait at most leaderTimeoutMs; if the leader errors or times out,
     the follower automatically falls back to its own direct load.
  3. Entry expiry is computed from checkedOutAt + ttlMs where checkedOutAt is
     stamped when the DB connection is checked out from the pool (not before
     waiting on the pool and not after query completion), bounding staleness
     under pool contention.
  4. ttlMs defaults to 0 (disabled) so revocation invariants hold by default.
     Explicit invalidate(key) / invalidateAll() clears local state immediately,
     prevents stale in-flight writes via per-key generation counters, and
     publishes an invalidation signal on MemoryStore when configured.

Workers-safe: imports nothing from node:.
*/

/** Default maximum time in ms a follower waits on an in-flight leader before falling back. */
export const DEFAULT_SINGLEFLIGHT_LEADER_TIMEOUT_MS = 2_000;

/** Default cap on cached entries before evicting the oldest entry. */
export const DEFAULT_SINGLEFLIGHT_MAX_ENTRIES = 4_096;

/** Context passed to a SingleflightCache loader so it can stamp DB connection checkout time. */
export interface SingleflightLoadContext {
  /**
   * Stamps the instant the database connection was checked out from the pool.
   * Entry expiry is dated from this timestamp (`checkedOutAt + ttlMs`).
   * Safe to call once; subsequent calls are ignored.
   */
  markCheckout(atMs?: number): void;
}

export interface SingleflightCacheOptions {
  /**
   * Cache TTL in milliseconds. Defaults to 0 (disabled: misses are still
   * coalesced in-flight, but results are not stored after completion).
   */
  readonly ttlMs?: number;
  /** Maximum time in ms a follower waits for an in-flight leader before running a fallback load. */
  readonly leaderTimeoutMs?: number;
  /** Maximum number of cached keys retained in memory. Defaults to 4096. */
  readonly maxEntries?: number;
  /** Clock override for deterministic tests; defaults to Date.now. */
  readonly now?: () => number;
  /** Optional MemoryStore used to broadcast revocations across replicas. */
  readonly invalidationStore?: MemoryStore;
  /** Optional MemoryStore channel ref for revocation broadcasts. */
  readonly invalidationRef?: Ref;
  /** Optional replica identifier for local-echo deduplication on MemoryStore invalidations. */
  readonly replicaId?: string;
}

interface CacheEntry<V> {
  readonly value: V;
  readonly expiresAt: number;
  readonly checkedOutAt: number;
}

interface InFlight<V> {
  readonly promise: Promise<V>;
  readonly generation: number;
}

interface InvalidationMessage {
  readonly origin: string;
  readonly key?: string;
  readonly all?: boolean;
}

function randomReplicaId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `sf-${Math.random().toString(36).slice(2)}-${Date.now().toString(36)}`;
}

/**
 * Coalescing singleflight cache with bounded leader wait, fallback read on
 * leader failure/timeout, connection-checkout expiry stamping, and
 * generation-fenced invalidation (#927).
 */
export class SingleflightCache<K extends string, V> {
  readonly #ttlMs: number;
  readonly #leaderTimeoutMs: number;
  readonly #maxEntries: number;
  readonly #now: () => number;
  readonly #invalidationStore: MemoryStore | undefined;
  readonly #invalidationRef: Ref | undefined;
  readonly #replicaId: string;

  readonly #entries = new Map<K, CacheEntry<V>>();
  readonly #inFlight = new Map<K, InFlight<V>>();
  readonly #generations = new Map<K, number>();
  #globalEpoch = 0;
  #invalidationSub: Subscription | undefined;

  constructor(options: SingleflightCacheOptions = {}) {
    this.#ttlMs = Math.max(0, options.ttlMs ?? 0);
    this.#leaderTimeoutMs = Math.max(1, options.leaderTimeoutMs ?? DEFAULT_SINGLEFLIGHT_LEADER_TIMEOUT_MS);
    this.#maxEntries = Math.max(1, options.maxEntries ?? DEFAULT_SINGLEFLIGHT_MAX_ENTRIES);
    this.#now = options.now ?? Date.now;
    this.#invalidationStore = options.invalidationStore;
    this.#invalidationRef = options.invalidationRef;
    this.#replicaId = options.replicaId ?? randomReplicaId();
  }

  /** Configured TTL in milliseconds (0 means caching disabled). */
  get ttlMs(): number {
    return this.#ttlMs;
  }

  /** Current number of live entries stored in the cache. */
  get size(): number {
    return this.#entries.size;
  }

  /**
   * Returns a cached value if fresh, joins an in-flight leader for key (up to
   * leaderTimeoutMs, falling back to a direct read if the leader errors or
   * times out), or becomes the leader for key.
   */
  async getOrLoad(key: K, load: (ctx: SingleflightLoadContext) => Promise<V>): Promise<V> {
    if (this.#ttlMs > 0) {
      const cached = this.#entries.get(key);
      if (cached !== undefined) {
        if (this.#now() < cached.expiresAt) {
          return cached.value;
        }
        this.#entries.delete(key);
      }
    }

    const existing = this.#inFlight.get(key);
    if (existing !== undefined) {
      return this.#followLeader(key, existing, load);
    }

    return this.#runAsLeader(key, load);
  }

  /**
   * Immediately removes key from the local cache, fences any in-flight leader
   * from populating stale state, and publishes an invalidation signal on
   * MemoryStore when configured.
   */
  invalidate(key: K): void {
    this.#invalidateLocal(key);
    this.#publishInvalidation({ origin: this.#replicaId, key });
  }

  /**
   * Immediately clears all cached entries, fences all in-flight leaders, and
   * publishes a wildcard invalidation signal on MemoryStore when configured.
   */
  invalidateAll(): void {
    this.#invalidateAllLocal();
    this.#publishInvalidation({ origin: this.#replicaId, all: true });
  }

  /**
   * Subscribes to remote invalidation messages on the configured MemoryStore.
   * Safe to call once; no-op if no MemoryStore was configured.
   */
  async startInvalidationListener(): Promise<void> {
    if (!this.#invalidationStore || !this.#invalidationRef || this.#invalidationSub) return;
    if (!this.#invalidationStore.available()) return;
    const decoder = new TextDecoder();
    this.#invalidationSub = await this.#invalidationStore.subscribe(this.#invalidationRef, data => {
      try {
        const msg = JSON.parse(decoder.decode(data)) as InvalidationMessage;
        if (msg.origin === this.#replicaId) return;
        if (msg.all) {
          this.#invalidateAllLocal();
        } else if (typeof msg.key === 'string') {
          this.#invalidateLocal(msg.key as K);
        }
      } catch {
        // Ignore malformed invalidation payloads.
      }
    });
  }

  /** Stops listening for remote invalidations and clears local state. */
  async close(): Promise<void> {
    const sub = this.#invalidationSub;
    this.#invalidationSub = undefined;
    if (sub) {
      await sub.unsubscribe().catch(() => {});
    }
    this.#invalidateAllLocal();
  }

  #generationOf(key: K): number {
    return (this.#generations.get(key) ?? 0) + this.#globalEpoch;
  }

  #invalidateLocal(key: K): void {
    this.#entries.delete(key);
    this.#inFlight.delete(key);
    this.#generations.set(key, (this.#generations.get(key) ?? 0) + 1);
  }

  #invalidateAllLocal(): void {
    this.#entries.clear();
    this.#inFlight.clear();
    this.#globalEpoch += 1;
  }

  #publishInvalidation(msg: InvalidationMessage): void {
    if (!this.#invalidationStore || !this.#invalidationRef) return;
    if (!this.#invalidationStore.available()) return;
    const encoded = new TextEncoder().encode(JSON.stringify(msg));
    void this.#invalidationStore.publish(this.#invalidationRef, encoded).catch(() => {
      // Best-effort broadcast; local invalidation already succeeded.
    });
  }

  async #runAsLeader(key: K, load: (ctx: SingleflightLoadContext) => Promise<V>): Promise<V> {
    const startEpoch = this.#generationOf(key);
    const startTime = this.#now();
    let checkedOutAt: number | undefined;
    const ctx: SingleflightLoadContext = {
      markCheckout: (atMs?: number) => {
        if (checkedOutAt === undefined) {
          checkedOutAt = atMs ?? this.#now();
        }
      },
    };

    let entry: InFlight<V> | undefined;
    const promise = (async () => {
      try {
        const value = await load(ctx);
        if (this.#ttlMs > 0 && this.#generationOf(key) === startEpoch) {
          const checkout = checkedOutAt ?? startTime;
          const expiresAt = checkout + this.#ttlMs;
          // Only cache if still fresh relative to checkout time; guards against
          // pool-wait contention producing already-stale cache entries.
          if (expiresAt > this.#now()) {
            this.#storeEntry(key, { value, expiresAt, checkedOutAt: checkout });
          }
        }
        return value;
      } finally {
        const current = this.#inFlight.get(key);
        if (current && current === entry) {
          this.#inFlight.delete(key);
        }
      }
    })();

    entry = { promise, generation: startEpoch };
    this.#inFlight.set(key, entry);
    return promise;
  }

  async #followLeader(
    key: K,
    leader: InFlight<V>,
    load: (ctx: SingleflightLoadContext) => Promise<V>
  ): Promise<V> {
    let timer: ReturnType<typeof setTimeout> | undefined;
    const timeoutSentinel = Symbol('singleflight-timeout');
    const leaderFailedSentinel = Symbol('singleflight-leader-failed');
    try {
      const outcome = await Promise.race<V | typeof timeoutSentinel | typeof leaderFailedSentinel>([
        leader.promise.catch(() => leaderFailedSentinel),
        new Promise<typeof timeoutSentinel>(resolve => {
          timer = setTimeout(() => resolve(timeoutSentinel), this.#leaderTimeoutMs);
        }),
      ]);
      if (outcome !== timeoutSentinel && outcome !== leaderFailedSentinel) {
        if (this.#generationOf(key) === leader.generation) {
          return outcome;
        }
      }
    } finally {
      if (timer !== undefined) clearTimeout(timer);
    }

    // Leader errored, timed out, or was invalidated while in-flight: fallback to direct read.
    return this.#runDirectFallback(key, load);
  }

  async #runDirectFallback(key: K, load: (ctx: SingleflightLoadContext) => Promise<V>): Promise<V> {
    const startEpoch = this.#generationOf(key);
    const startTime = this.#now();
    let checkedOutAt: number | undefined;
    const value = await load({
      markCheckout: (atMs?: number) => {
        if (checkedOutAt === undefined) {
          checkedOutAt = atMs ?? this.#now();
        }
      },
    });
    if (this.#ttlMs > 0 && this.#generationOf(key) === startEpoch) {
      const checkout = checkedOutAt ?? startTime;
      const expiresAt = checkout + this.#ttlMs;
      if (expiresAt > this.#now()) {
        this.#storeEntry(key, { value, expiresAt, checkedOutAt: checkout });
      }
    }
    return value;
  }

  #storeEntry(key: K, entry: CacheEntry<V>): void {
    if (this.#entries.size >= this.#maxEntries && !this.#entries.has(key)) {
      const oldestKey = this.#entries.keys().next().value;
      if (oldestKey !== undefined) {
        this.#entries.delete(oldestKey);
      }
    }
    this.#entries.set(key, entry);
  }
}
