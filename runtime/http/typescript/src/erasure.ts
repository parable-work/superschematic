/*
Durable staged cross-store erasure pipeline (@erasureRoot) and heartbeated
ServingWriteGuard runtime primitive (#926).

No node: imports so this module runs identically on Node.js, Bun, and
Cloudflare Workers.
*/

import { ObjectNotFoundError, type Bucket, type BucketBody, type BucketObject, type BucketRead, type ListOptions, type ListPage, type PutOptions, type PutResult, type SignedUrlOptions } from './bucket.js';
import { HttpProblem, conflict, forbidden, notFound } from './problem.js';
import { sha256Hex } from './sha256.js';
import { hyphenateUUID, isHyphenatedUUID, uuidFromDb, uuidValue } from './uuid.js';

export type ErasureStage =
  | 'submitted'
  | 'inventoried'
  | 'approved'
  | 'fenced'
  | 'drained'
  | 'purging'
  | 'verifying'
  | 'deleted'
  | 'aborted';

export type ErasureStoreKind = 'bucket' | 'search' | 'memoryStore' | 'db';

export type ErasureApprovalMode = 'required' | 'owner-automatic';

export const ERASURE_FENCED_SQLSTATE = 'SSE01';
export const ERASURE_DEFAULT_LEASE_TTL_MS = 30_000;
export const ERASURE_DEFAULT_HEARTBEAT_MS = 10_000;
export const ERASURE_DEFAULT_CHUNK_SIZE = 1000;
export const ERASURE_MAX_CHUNK_SIZE = 10_000;
export const ERASURE_DEFAULT_WORK_LEASE_TTL_MS = 60_000;

export const ErasureErrorCode = {
  ROOT_FENCED: 'root_fenced',
  IRREVERSIBLE: 'erasure_irreversible',
  CONFLICT: 'conflict',
  DIGEST_MISMATCH: 'digest_mismatch',
  LEASE_LOST: 'serving_lease_lost',
  WORK_LEASE_LOST: 'work_lease_lost',
} as const;

export class ErasureError extends Error {
  readonly code: string;
  readonly status: number;

  constructor(code: string, status: number, message: string, options?: ErrorOptions) {
    super(message, options);
    this.name = 'ErasureError';
    this.code = code;
    this.status = status;
  }
}

export function rootFencedError(detail = 'root is fenced for erasure', cause?: unknown): ErasureError {
  return new ErasureError(ErasureErrorCode.ROOT_FENCED, 403, detail, cause !== undefined ? { cause } : undefined);
}

export function erasureIrreversibleError(detail = 'erasure has passed the point of no return and cannot be aborted'): ErasureError {
  return new ErasureError(ErasureErrorCode.IRREVERSIBLE, 409, detail);
}

export function erasureConflictError(detail = 'root already has an active erasure request'): ErasureError {
  return new ErasureError(ErasureErrorCode.CONFLICT, 409, detail);
}

export function erasureDigestMismatchError(detail = 'approval inventory digest does not match frozen manifest'): ErasureError {
  return new ErasureError(ErasureErrorCode.DIGEST_MISMATCH, 409, detail);
}

export function servingLeaseLostError(detail = 'serving-write lease lost or expired', cause?: unknown): ErasureError {
  return new ErasureError(ErasureErrorCode.LEASE_LOST, 503, detail, cause !== undefined ? { cause } : undefined);
}

/** Reports whether err is a root_fenced refusal or a Postgres/SQLite SSE01 trigger error. */
export function isRootFencedError(err: unknown): boolean {
  if (err instanceof ErasureError && err.code === ErasureErrorCode.ROOT_FENCED) return true;
  if (err instanceof HttpProblem && err.code === ErasureErrorCode.ROOT_FENCED) return true;
  if (err && typeof err === 'object') {
    const rec = err as Record<string, unknown>;
    if (rec['code'] === ERASURE_FENCED_SQLSTATE || rec['code'] === ErasureErrorCode.ROOT_FENCED) return true;
    const msg = typeof rec['message'] === 'string' ? rec['message'] : '';
    if (msg.includes(ERASURE_FENCED_SQLSTATE) || msg.includes('root_fenced')) return true;
  }
  return false;
}

/** Converts an ErasureError or SSE01 DB error into an RFC 9457 HttpProblem. */
export function toErasureProblem(err: unknown): HttpProblem {
  if (err instanceof HttpProblem) return err;
  if (isRootFencedError(err)) {
    return forbidden('root is fenced for erasure', { code: ErasureErrorCode.ROOT_FENCED, cause: err });
  }
  if (err instanceof ErasureError) {
    if (err.status === 404) return notFound(err.message, { code: err.code, cause: err });
    if (err.status === 409) return conflict(err.message, { code: err.code, cause: err });
    return new HttpProblem(err.status, err.message, { code: err.code, cause: err });
  }
  return new HttpProblem(500, 'erasure operation failed', { cause: err });
}

export interface ErasureRootRef {
  readonly rootType: string;
  readonly rootId: string;
}

export interface ServingWriteLease {
  readonly id: string;
  readonly rootType: string;
  readonly rootId: string;
  readonly operation: string;
  readonly holder: string;
  readonly expiresAt: Date;
  readonly releasedAt?: Date;
  readonly createdAt: Date;
}

export interface ErasureRequest {
  readonly id: string;
  readonly rootType: string;
  readonly rootId: string;
  readonly stage: ErasureStage;
  readonly requestedBy?: string;
  readonly mediatingActor?: string;
  readonly inventoryDigest?: string;
  readonly approvedBy?: string;
  readonly approvedAt?: Date;
  readonly leaseHolder?: string;
  readonly leaseGeneration: number;
  readonly leaseExpiresAt?: Date;
  readonly diagnostic?: string;
  readonly createdAt: Date;
  readonly updatedAt: Date;
  readonly abortedAt?: Date;
  readonly completedAt?: Date;
}

export interface ErasureManifestChunk {
  readonly id: string;
  readonly requestId: string;
  readonly storeKind: ErasureStoreKind;
  readonly chunkSeq: number;
  readonly payload: unknown;
  readonly chunkDigest: string;
  readonly purgedAt?: Date;
  readonly createdAt: Date;
}

export interface ErasureInventory {
  readonly requestId: string;
  readonly rootType: string;
  readonly rootId: string;
  readonly stage: ErasureStage;
  readonly inventoryDigest?: string;
  readonly chunks: readonly ErasureManifestChunk[];
}

export interface WorkLease {
  readonly requestId: string;
  readonly holder: string;
  readonly generation: number;
  readonly expiresAt: Date;
}

/** A hop from a row to its parent: the column that holds the parent's key, and the parent's table and key column (id unless set). */
export interface ErasureTableHop {
  readonly column: string;
  readonly parentTable: string;
  readonly parentPkColumn?: string;
}

export interface ErasureTablePlan {
  readonly typeName: string;
  readonly tableName: string;
  readonly pkColumn?: string;
  /** The hops from the table up to the root; none for the root's own table. */
  readonly path?: readonly ErasureTableHop[];
  readonly retain?: boolean;
  /** The column a retained row lets go of its parent by; the first hop's unless set. */
  readonly clearColumn?: string;
  readonly anonymizeCols?: readonly string[];
  readonly detachCols?: readonly string[];
  readonly versioned?: boolean;
  readonly historyTable?: string;
  readonly searchable?: boolean;
}

export interface ErasureRootConfig {
  readonly rootType: string;
  readonly approval?: ErasureApprovalMode;
  readonly settleDelaySeconds?: number;
  readonly tenant?: boolean;
  readonly tables: readonly ErasureTablePlan[];
  readonly referenceTables?: readonly string[];
  readonly bucketPrefix?: (rootId: string) => string;
  readonly memoryStorePrefix?: (rootId: string) => string;
  readonly maxChunkSize?: number;
}

export interface DBChunkPayload {
  readonly typeName: string;
  readonly tableName: string;
  readonly pkColumn: string;
  readonly keys: readonly string[];
  readonly retain?: boolean;
  readonly clearColumn?: string;
  readonly anonymizeCols?: readonly string[];
  readonly detachCols?: readonly string[];
  readonly versioned?: boolean;
  readonly historyTable?: string;
}

export interface KeysChunkPayload {
  readonly keys: readonly string[];
}

/** Rows of one table of a root that the request's manifest does not list: written after it was frozen. */
export interface ErasureLateRows {
  readonly table: ErasureTablePlan;
  readonly keys: readonly string[];
}

export interface LeaseStore {
  acquireServingLease(root: ErasureRootRef, operation: string, holder: string, ttlMs: number): Promise<ServingWriteLease>;
  renewServingLease(leaseId: string, root: ErasureRootRef, ttlMs: number): Promise<Date>;
  releaseServingLease(leaseId: string): Promise<void>;
  isServingLeaseAlive(leaseId: string, root: ErasureRootRef): Promise<boolean>;
  isRootFenced(root: ErasureRootRef): Promise<boolean>;
  reapExpiredServingLeases(root: ErasureRootRef): Promise<number>;
}

export interface DeletionStore extends LeaseStore {
  submitRequest(requestId: string, root: ErasureRootRef, requestedBy?: string, mediatingActor?: string): Promise<{ request: ErasureRequest; created: boolean }>;
  getRequest(requestId: string): Promise<ErasureRequest | undefined>;
  /** Leaves the request's updatedAt, which the settle delay is measured from. */
  claimWorkLease(requestId: string, holder: string, ttlMs: number): Promise<WorkLease>;
  transitionStage(lease: WorkLease, fromStage: ErasureStage, toStage: ErasureStage, opts?: { inventoryDigest?: string; diagnostic?: string }): Promise<ErasureRequest>;
  /**
   * How many transactions that were writing one of tables when the root was
   * fenced are still open. Such a write passed the fence, and no snapshot
   * shows it before it commits. The first call, after the fence committed,
   * records which they are, so a later writer is not waited for.
   */
  awaitFenceWriters(lease: WorkLease, tables: readonly string[]): Promise<number>;
  /**
   * Adds chunks to the frozen manifest of a request in stage, binds the
   * request to the new digest, and takes back its approval, all in one
   * transaction.
   */
  amendManifest(lease: WorkLease, stage: ErasureStage, chunks: readonly ErasureManifestChunk[], amended: { readonly inventoryDigest: string; readonly diagnostic: string }): Promise<ErasureRequest>;
  writeManifestChunks(lease: WorkLease, chunks: readonly ErasureManifestChunk[]): Promise<void>;
  listManifestChunks(requestId: string): Promise<ErasureManifestChunk[]>;
  markChunkPurged(lease: WorkLease, chunkId: string): Promise<void>;
  recordDiagnostic(lease: WorkLease, diagnostic: string): Promise<void>;
  /** Approves an inventoried request; one whose manifest was amended from fenced on is approved again in its stage. */
  approveRequest(requestId: string, inventoryDigest: string, approvedBy?: string): Promise<ErasureRequest>;
  abortRequest(requestId: string): Promise<ErasureRequest>;
  snapshotTableKeys(table: ErasureTablePlan, rootId: string): Promise<string[]>;
  /**
   * Purges the rows of payload. It first locks them and looks for rows of
   * children, the tables whose first hop is payload's table, that still name
   * one of them and that the request's manifest does not list. When there are
   * any it changes nothing and answers them: a cascade would erase them
   * unapproved.
   */
  purgeDBChunk(requestId: string, payload: DBChunkPayload, referenceTables: readonly string[], children: readonly ErasureTablePlan[]): Promise<readonly ErasureLateRows[]>;
}

export interface ObjectPurger {
  listObjects(root: ErasureRootRef, prefix: string): Promise<string[]>;
  deleteObjects(root: ErasureRootRef, keys: readonly string[]): Promise<void>;
}

export interface SearchPurger {
  listSearchDocs(root: ErasureRootRef, searchableTables: readonly string[]): Promise<string[]>;
  deleteSearchDocs(root: ErasureRootRef, docIds: readonly string[]): Promise<void>;
}

export interface MemoryStorePurger {
  listKeys(root: ErasureRootRef, prefix: string): Promise<string[]>;
  deleteKeys(root: ErasureRootRef, keys: readonly string[]): Promise<void>;
}

export function storeOrder(kind: ErasureStoreKind): number {
  switch (kind) {
    case 'bucket': return 0;
    case 'search': return 1;
    case 'memoryStore': return 2;
    case 'db': return 3;
  }
}

export function normalizeChunkSize(size?: number): number {
  if (!size || size <= 0) return ERASURE_DEFAULT_CHUNK_SIZE;
  return Math.min(size, ERASURE_MAX_CHUNK_SIZE);
}

export function chunkArray<T>(items: readonly T[], chunkSize?: number): T[][] {
  const size = normalizeChunkSize(chunkSize);
  const out: T[][] = [];
  for (let i = 0; i < items.length; i += size) {
    out.push(items.slice(i, i + size));
  }
  return out;
}

/** Deterministic SHA-256 hex digest for one manifest chunk (matches Go and Rust). */
export function computeChunkDigest(storeKind: ErasureStoreKind, chunkSeq: number, canonicalPayloadJson: string): string {
  return sha256Hex(`chunk:v1\x00${storeKind}\x00${chunkSeq}\x00${canonicalPayloadJson}`);
}

/** Deterministic SHA-256 hex digest over all chunks of a frozen inventory (matches Go and Rust). */
export function computeInventoryDigest(chunks: readonly Pick<ErasureManifestChunk, 'storeKind' | 'chunkSeq' | 'chunkDigest'>[]): string {
  const sorted = [...chunks].sort((a, b) => {
    const d = storeOrder(a.storeKind) - storeOrder(b.storeKind);
    return d !== 0 ? d : a.chunkSeq - b.chunkSeq;
  });
  let buf = 'inventory:v1\n';
  for (const c of sorted) {
    buf += `${c.storeKind}:${c.chunkSeq}:${c.chunkDigest}\n`;
  }
  return sha256Hex(buf);
}

export interface ServingWriteOptions {
  readonly ttlMs?: number;
  readonly heartbeatMs?: number;
  readonly holder?: string;
}

/**
 * Heartbeated ServingWriteGuard (#926): checks root is not fenced, acquires a
 * short-TTL lease row in a single quick DB call, runs a background heartbeat
 * extending expiresAt, fires AbortSignal on heartbeat loss or root fencing, and
 * releases the lease on finish.
 */
export class ServingWriteGuard {
  private readonly store: LeaseStore;
  readonly lease: ServingWriteLease;
  readonly root: ErasureRootRef;
  private readonly ttlMs: number;
  private readonly controller = new AbortController();
  private timer: ReturnType<typeof setInterval> | undefined;
  private lostErr: Error | undefined;
  private released = false;

  private constructor(store: LeaseStore, lease: ServingWriteLease, root: ErasureRootRef, ttlMs: number, heartbeatMs: number) {
    this.store = store;
    this.lease = lease;
    this.root = root;
    this.ttlMs = ttlMs;
    this.timer = setInterval(() => {
      void this.tickHeartbeat();
    }, heartbeatMs);
    if (this.timer && typeof (this.timer as { unref?: () => void }).unref === 'function') {
      (this.timer as { unref: () => void }).unref();
    }
  }

  static async acquire(store: LeaseStore, root: ErasureRootRef, operation: string, opts: ServingWriteOptions = {}): Promise<ServingWriteGuard> {
    const ttlMs = opts.ttlMs && opts.ttlMs > 0 ? opts.ttlMs : ERASURE_DEFAULT_LEASE_TTL_MS;
    let heartbeatMs = opts.heartbeatMs && opts.heartbeatMs > 0 ? opts.heartbeatMs : ERASURE_DEFAULT_HEARTBEAT_MS;
    if (heartbeatMs >= ttlMs) {
      heartbeatMs = Math.max(1, Math.floor(ttlMs / 3));
    }
    const holder = opts.holder ?? `replica:${crypto.randomUUID().slice(0, 8)}`;
    const lease = await store.acquireServingLease(root, operation, holder, ttlMs);
    return new ServingWriteGuard(store, lease, root, ttlMs, heartbeatMs);
  }

  get signal(): AbortSignal {
    return this.controller.signal;
  }

  get lost(): boolean {
    return this.lostErr !== undefined;
  }

  private markLost(err: Error): void {
    if (!this.lostErr) this.lostErr = err;
    this.stopTimer();
    if (!this.controller.signal.aborted) {
      this.controller.abort(err);
    }
  }

  private stopTimer(): void {
    if (this.timer !== undefined) {
      clearInterval(this.timer);
      this.timer = undefined;
    }
  }

  private async tickHeartbeat(): Promise<void> {
    if (this.released || this.lostErr) return;
    try {
      await this.store.renewServingLease(this.lease.id, this.root, this.ttlMs);
    } catch (err) {
      if (isRootFencedError(err)) {
        this.markLost(rootFencedError('root entered fenced during serving write', err));
      } else {
        this.markLost(servingLeaseLostError('heartbeat renewal failed', err));
      }
    }
  }

  async verify(): Promise<void> {
    if (this.lostErr) throw this.lostErr;
    const alive = await this.store.isServingLeaseAlive(this.lease.id, this.root);
    if (!alive) {
      const err = servingLeaseLostError();
      this.markLost(err);
      throw err;
    }
  }

  /**
   * Protects an external side effect: verifies lease validity before I/O, races
   * the async function against heartbeat loss via AbortSignal, verifies post-
   * condition, and releases the lease on finish.
   */
  async protect<T>(fn: (signal: AbortSignal) => Promise<T>): Promise<T> {
    try {
      await this.verify();

      const lossPromise = new Promise<never>((_, reject) => {
        if (this.controller.signal.aborted) {
          reject(this.lostErr ?? servingLeaseLostError());
          return;
        }
        this.controller.signal.addEventListener(
          'abort',
          () => reject(this.lostErr ?? servingLeaseLostError()),
          { once: true },
        );
      });

      const result = await Promise.race([fn(this.controller.signal), lossPromise]);
      await this.verify();
      return result;
    } finally {
      await this.release();
    }
  }

  async release(): Promise<void> {
    if (this.released) return;
    this.released = true;
    this.stopTimer();
    await this.store.releaseServingLease(this.lease.id);
  }
}

/** Acquires a heartbeated ServingWriteGuard for root and operation. */
export function acquireServingWrite(
  store: LeaseStore,
  root: ErasureRootRef,
  operation: string,
  opts?: ServingWriteOptions,
): Promise<ServingWriteGuard> {
  return ServingWriteGuard.acquire(store, root, operation, opts);
}

/** Wraps a Bucket so mutating calls (put, delete, PUT/POST signedUrl) acquire ServingWriteGuard. */
export function wrapBucketWithServingWriteGuard(
  base: Bucket,
  store: LeaseStore,
  root: ErasureRootRef,
  opts?: ServingWriteOptions,
): Bucket {
  return {
    get name(): string {
      return base.name;
    },
    async put(name: string, body: BucketBody, options?: PutOptions): Promise<PutResult> {
      const guard = await acquireServingWrite(store, root, `bucket.put:${name}`, opts);
      return guard.protect(() => base.put(name, body, options));
    },
    head(name: string): Promise<BucketObject | undefined> {
      return base.head(name);
    },
    get(name: string): Promise<BucketRead> {
      return base.get(name);
    },
    async delete(name: string): Promise<void> {
      const guard = await acquireServingWrite(store, root, `bucket.delete:${name}`, opts);
      return guard.protect(() => base.delete(name));
    },
    list(options?: ListOptions): Promise<ListPage> {
      return base.list(options);
    },
    async signedUrl(name: string, options: SignedUrlOptions): Promise<string> {
      if (options.method === 'PUT') {
        const guard = await acquireServingWrite(store, root, `bucket.signed_put:${name}`, opts);
        return guard.protect(() => base.signedUrl(name, options));
      }
      return base.signedUrl(name, options);
    },
  };
}

/** Adapts a Bucket to ObjectPurger using paginated list() calls so unlinked uploads are captured. */
export function bucketObjectPurger(bucket: Bucket, pageSize?: number): ObjectPurger {
  return {
    async listObjects(_root: ErasureRootRef, prefix: string): Promise<string[]> {
      const keys: string[] = [];
      let pageToken: string | undefined;
      for (;;) {
        const page = await bucket.list({ prefix, pageToken, pageSize });
        for (const obj of page.objects) {
          keys.push(obj.name);
        }
        if (!page.nextPageToken) break;
        pageToken = page.nextPageToken;
      }
      return keys;
    },
    async deleteObjects(_root: ErasureRootRef, keys: readonly string[]): Promise<void> {
      for (const key of keys) {
        try {
          await bucket.delete(key);
        } catch (err) {
          if (!(err instanceof ObjectNotFoundError)) throw err;
        }
      }
    },
  };
}

export interface ErasureExecutorOptions {
  readonly objects?: ObjectPurger;
  readonly search?: SearchPurger;
  readonly memory?: MemoryStorePurger;
  readonly holder?: string;
  readonly workLeaseTtlMs?: number;
  readonly now?: () => Date;
  readonly afterChunk?: (chunk: ErasureManifestChunk) => Promise<void> | void;
}

export interface StepResult {
  readonly request: ErasureRequest;
  readonly advanced: boolean;
  readonly waitingDrain?: boolean;
  readonly activeLeases?: number;
  readonly waitingSettle?: boolean;
  /** The transactions a drain waits for: open since before the fence, and writing a table of the root's. */
  readonly openWriters?: number;
  /** What was written after the inventory was frozen needs an approval of its own. */
  readonly waitingApproval?: boolean;
}

/** The objects and rows of a root its manifest does not list. */
interface LateItems {
  readonly objects: readonly string[];
  readonly rows: readonly ErasureLateRows[];
}

const isLate = (late: LateItems): boolean => late.objects.length > 0 || late.rows.length > 0;

/** The rows of table as a manifest chunk lists them. */
const dbPayload = (table: ErasureTablePlan, keys: readonly string[]): DBChunkPayload => ({
  typeName: table.typeName,
  tableName: table.tableName,
  pkColumn: table.pkColumn ?? 'id',
  keys,
  retain: table.retain,
  clearColumn: table.clearColumn ?? (table.retain ? table.path?.[0]?.column : undefined),
  anonymizeCols: table.anonymizeCols,
  detachCols: table.detachCols,
  versioned: table.versioned,
  historyTable: table.historyTable,
});

function manifestChunk(requestId: string, storeKind: ErasureStoreKind, chunkSeq: number, payload: KeysChunkPayload | DBChunkPayload, createdAt: Date): ErasureManifestChunk {
  return {
    id: crypto.randomUUID(),
    requestId,
    storeKind,
    chunkSeq,
    payload,
    chunkDigest: computeChunkDigest(storeKind, chunkSeq, JSON.stringify(payload)),
    createdAt,
  };
}

/** The keys a manifest lists, and what of a listing it does not: of the objects, or of a table's rows. */
class ManifestListing {
  private readonly keys = new Map<string, Set<string>>();

  constructor(chunks: readonly ErasureManifestChunk[]) {
    for (const chunk of chunks) {
      const payload = chunk.payload as KeysChunkPayload & Partial<DBChunkPayload>;
      const of = chunk.storeKind === 'db' ? `db.${payload.tableName}` : chunk.storeKind;
      const listed = this.keys.get(of) ?? new Set();
      for (const key of payload.keys) listed.add(key);
      this.keys.set(of, listed);
    }
  }

  private split(of: string, keys: readonly string[]): { listed: string[]; late: string[] } {
    const known = this.keys.get(of);
    return { listed: keys.filter((key) => known?.has(key)), late: keys.filter((key) => !known?.has(key)) };
  }

  objects(keys: readonly string[]): { listed: string[]; late: string[] } {
    return this.split('bucket', keys);
  }

  rows(table: ErasureTablePlan, keys: readonly string[]): { listed: string[]; late: string[] } {
    return this.split(`db.${table.tableName}`, keys);
  }
}

/** The tables of cfg whose rows name a row of tableName. */
const childrenOf = (cfg: ErasureRootConfig, tableName: string): ErasureTablePlan[] => cfg.tables.filter((table) => table.path?.[0]?.parentTable === tableName);

/** Crash-resumable, generation-fenced staged cross-store erasure executor (#926). */
export class ErasureExecutor {
  private readonly store: DeletionStore;
  private readonly roots: Map<string, ErasureRootConfig>;
  private readonly objects?: ObjectPurger;
  private readonly search?: SearchPurger;
  private readonly memory?: MemoryStorePurger;
  private readonly holder: string;
  private readonly workLeaseTtlMs: number;
  private readonly now: () => Date;
  private readonly afterChunk?: (chunk: ErasureManifestChunk) => Promise<void> | void;

  constructor(store: DeletionStore, roots: readonly ErasureRootConfig[], opts: ErasureExecutorOptions = {}) {
    this.store = store;
    this.roots = new Map(roots.map((r) => [r.rootType, r]));
    this.objects = opts.objects;
    this.search = opts.search;
    this.memory = opts.memory;
    this.holder = opts.holder ?? `executor:${crypto.randomUUID().slice(0, 8)}`;
    this.workLeaseTtlMs = opts.workLeaseTtlMs ?? ERASURE_DEFAULT_WORK_LEASE_TTL_MS;
    this.now = opts.now ?? (() => new Date());
    this.afterChunk = opts.afterChunk;
  }

  async submit(requestId: string, root: ErasureRootRef, requestedBy?: string, mediatingActor?: string): Promise<{ request: ErasureRequest; created: boolean }> {
    if (!this.roots.has(root.rootType)) {
      throw new ErasureError('bad_request', 400, `unknown erasure root type: ${root.rootType}`);
    }
    return this.store.submitRequest(requestId || crypto.randomUUID(), root, requestedBy, mediatingActor);
  }

  async status(requestId: string): Promise<ErasureRequest> {
    const req = await this.store.getRequest(requestId);
    if (!req) throw new ErasureError('not_found', 404, `erasure request ${requestId} not found`);
    return req;
  }

  async inventory(requestId: string): Promise<ErasureInventory> {
    const req = await this.status(requestId);
    const chunks = await this.store.listManifestChunks(requestId);
    return {
      requestId: req.id,
      rootType: req.rootType,
      rootId: req.rootId,
      stage: req.stage,
      inventoryDigest: req.inventoryDigest,
      chunks,
    };
  }

  /** Approves an inventory; also of a request that stopped in fenced, purging or verifying over what was written after its first one. */
  approve(requestId: string, inventoryDigest: string, approvedBy?: string): Promise<ErasureRequest> {
    return this.store.approveRequest(requestId, inventoryDigest, approvedBy);
  }

  abort(requestId: string): Promise<ErasureRequest> {
    return this.store.abortRequest(requestId);
  }

  async step(requestId: string): Promise<StepResult> {
    const initial = await this.status(requestId);
    if (initial.stage === 'deleted' || initial.stage === 'aborted') {
      return { request: initial, advanced: false };
    }
    const cfg = this.roots.get(initial.rootType);
    if (!cfg) {
      throw new ErasureError('bad_request', 400, `unknown erasure root type: ${initial.rootType}`);
    }
    const lease = await this.store.claimWorkLease(requestId, this.holder, this.workLeaseTtlMs);
    const req = await this.status(requestId);

    if ((req.stage === 'fenced' || req.stage === 'purging' || req.stage === 'verifying') && !req.approvedAt) {
      return this.reapprove(req, cfg);
    }

    switch (req.stage) {
      case 'submitted':
        return this.stepInventory(lease, req, cfg);
      case 'inventoried':
        if (cfg.approval === 'owner-automatic' && req.inventoryDigest) {
          const approved = await this.store.approveRequest(req.id, req.inventoryDigest, req.requestedBy);
          return { request: approved, advanced: true };
        }
        return { request: req, advanced: false };
      case 'approved': {
        const fenced = await this.store.transitionStage(lease, 'approved', 'fenced');
        return { request: fenced, advanced: true };
      }
      case 'fenced':
        return this.stepDrain(lease, req, cfg);
      case 'drained': {
        const purging = await this.store.transitionStage(lease, 'drained', 'purging');
        return this.stepPurge(lease, purging, cfg);
      }
      case 'purging':
        return this.stepPurge(lease, req, cfg);
      case 'verifying':
        return this.stepVerify(lease, req, cfg);
      default:
        return { request: req, advanced: false };
    }
  }

  /**
   * Takes a request through the stages that need no approval and wait for no
   * serving lease or settle delay. It never waits itself: call it again to go on.
   */
  async advanceAll(requestId: string): Promise<StepResult> {
    let last: StepResult | undefined;
    for (let i = 0; i < 32; i++) {
      const res = await this.step(requestId);
      last = res;
      if (!res.advanced || res.waitingDrain || res.waitingSettle || res.waitingApproval) return res;
      if (res.request.stage === 'deleted' || res.request.stage === 'aborted' || res.request.stage === 'inventoried') {
        return res;
      }
    }
    return last!;
  }

  private bucketPrefix(cfg: ErasureRootConfig, rootId: string): string {
    if (cfg.bucketPrefix) return cfg.bucketPrefix(rootId);
    if (cfg.tenant) return `tenants/${rootId}/`;
    return `${cfg.rootType.toLowerCase()}/${rootId}/`;
  }

  private memoryPrefix(cfg: ErasureRootConfig, rootId: string): string {
    if (cfg.memoryStorePrefix) return cfg.memoryStorePrefix(rootId);
    return `${rootId}:`;
  }

  private async stepInventory(lease: WorkLease, req: ErasureRequest, cfg: ErasureRootConfig): Promise<StepResult> {
    const root: ErasureRootRef = { rootType: req.rootType, rootId: req.rootId };
    const chunkSize = normalizeChunkSize(cfg.maxChunkSize);
    const createdAt = this.now();
    const chunks: ErasureManifestChunk[] = [];

    const addKeyChunks = (storeKind: 'bucket' | 'search' | 'memoryStore', keys: string[]): void => {
      const unique = Array.from(new Set(keys)).sort();
      const batches = chunkArray(unique, chunkSize);
      batches.forEach((batch, seq) => {
        chunks.push(manifestChunk(req.id, storeKind, seq, { keys: batch }, createdAt));
      });
    };

    if (this.objects) {
      addKeyChunks('bucket', await this.objects.listObjects(root, this.bucketPrefix(cfg, req.rootId)));
    }
    if (this.search) {
      const searchable = cfg.tables.filter((t) => t.searchable && !t.retain).map((t) => t.typeName);
      if (searchable.length > 0) {
        addKeyChunks('search', await this.search.listSearchDocs(root, searchable));
      }
    }
    if (this.memory) {
      addKeyChunks('memoryStore', await this.memory.listKeys(root, this.memoryPrefix(cfg, req.rootId)));
    }

    let dbSeq = 0;
    for (const table of cfg.tables) {
      const pks = Array.from(new Set(await this.store.snapshotTableKeys(table, req.rootId))).sort();
      for (const batch of chunkArray(pks, chunkSize)) {
        chunks.push(manifestChunk(req.id, 'db', dbSeq, dbPayload(table, batch), createdAt));
        dbSeq++;
      }
    }

    await this.store.writeManifestChunks(lease, chunks);
    const persisted = await this.store.listManifestChunks(req.id);
    const digest = computeInventoryDigest(persisted);
    const updated = await this.store.transitionStage(lease, 'submitted', 'inventoried', { inventoryDigest: digest });
    if (cfg.approval === 'owner-automatic') {
      const approved = await this.store.approveRequest(updated.id, digest, updated.requestedBy);
      return { request: approved, advanced: true };
    }
    return { request: updated, advanced: true };
  }

  private async stepDrain(lease: WorkLease, req: ErasureRequest, cfg: ErasureRootConfig): Promise<StepResult> {
    const root: ErasureRootRef = { rootType: req.rootType, rootId: req.rootId };
    const active = await this.store.reapExpiredServingLeases(root);
    if (active > 0) {
      await this.store.recordDiagnostic(lease, `waiting for ${active} active serving-write lease(s) to finish or expire`);
      const fresh = await this.status(req.id);
      return { request: fresh, advanced: false, waitingDrain: true, activeLeases: active };
    }
    const openWriters = await this.store.awaitFenceWriters(lease, cfg.tables.map((table) => table.tableName));
    if (openWriters > 0) {
      await this.store.recordDiagnostic(lease, `waiting for ${openWriters} transaction(s) that were writing when the root was fenced`);
      return { request: await this.status(req.id), advanced: false, waitingDrain: true, openWriters };
    }

    // Nothing of the root's is being written any more. What came between the
    // inventory and the fence is not in the manifest the digest covers.
    const chunks = await this.store.listManifestChunks(req.id);
    const listing = new ManifestListing(chunks);
    const objects = this.objects ? listing.objects(await this.objects.listObjects(root, this.bucketPrefix(cfg, req.rootId))).late : [];
    const rows: ErasureLateRows[] = [];
    for (const table of cfg.tables) {
      const { late } = listing.rows(table, await this.store.snapshotTableKeys(table, req.rootId));
      if (late.length > 0) rows.push({ table, keys: late });
    }
    if (isLate({ objects, rows })) return this.amend(lease, req, cfg, chunks, { objects, rows });
    const drained = await this.store.transitionStage(lease, 'fenced', 'drained');
    return { request: drained, advanced: true };
  }

  /**
   * Adds late to the request's manifest and takes back its approval. The
   * request stays in its stage, and so the root stays fenced.
   */
  private async amend(lease: WorkLease, req: ErasureRequest, cfg: ErasureRootConfig, chunks: readonly ErasureManifestChunk[], late: LateItems): Promise<StepResult> {
    const chunkSize = normalizeChunkSize(cfg.maxChunkSize);
    const createdAt = this.now();
    const added: ErasureManifestChunk[] = [];
    const add = (storeKind: 'bucket' | 'db', keys: readonly string[], payload: (batch: string[]) => KeysChunkPayload | DBChunkPayload): void => {
      let seq = [...chunks, ...added].reduce((next, chunk) => (chunk.storeKind === storeKind ? Math.max(next, chunk.chunkSeq + 1) : next), 0);
      for (const batch of chunkArray(Array.from(new Set(keys)).sort(), chunkSize)) added.push(manifestChunk(req.id, storeKind, seq++, payload(batch), createdAt));
    };
    add('bucket', late.objects, (keys) => ({ keys }));
    for (const { table, keys } of late.rows) add('db', keys, (batch) => dbPayload(table, batch));
    const found = [...(late.objects.length > 0 ? [`bucket:${late.objects.length}`] : []), ...late.rows.map(({ table, keys }) => `db.${table.tableName}:${keys.length}`)];
    const amended = await this.store.amendManifest(lease, req.stage, added, {
      inventoryDigest: computeInventoryDigest([...chunks, ...added]),
      diagnostic: `written after the inventory was approved (${found.join(', ')}): the new inventory needs an approval`,
    });
    return this.reapprove(amended, cfg);
  }

  /** Approves an amended manifest of a root whose approval is automatic, and otherwise waits for an operator to. */
  private async reapprove(req: ErasureRequest, cfg: ErasureRootConfig): Promise<StepResult> {
    if (cfg.approval !== 'owner-automatic' || !req.inventoryDigest) return { request: req, advanced: false, waitingApproval: true };
    return { request: await this.store.approveRequest(req.id, req.inventoryDigest, req.requestedBy), advanced: true };
  }

  private async stepPurge(lease: WorkLease, req: ErasureRequest, cfg: ErasureRootConfig): Promise<StepResult> {
    const stopped = await this.purgeManifest(lease, req, cfg);
    if (stopped) return stopped;
    const verifying = await this.store.transitionStage(lease, 'purging', 'verifying');
    return { request: verifying, advanced: true };
  }

  /** Purges every chunk of the approved manifest not purged yet; answers a result when it stopped over rows the manifest does not list. */
  private async purgeManifest(lease: WorkLease, req: ErasureRequest, cfg: ErasureRootConfig): Promise<StepResult | undefined> {
    const root: ErasureRootRef = { rootType: req.rootType, rootId: req.rootId };
    // The rows go leaf to root. An amended manifest lists late rows after the
    // root's own chunk, so a row's place is its table's.
    const place = (chunk: ErasureManifestChunk): number => {
      if (chunk.storeKind !== 'db') return 0;
      const payload = chunk.payload as DBChunkPayload;
      return cfg.tables.findIndex((table) => table.tableName === payload.tableName && Boolean(table.retain) === Boolean(payload.retain));
    };
    const chunks = (await this.store.listManifestChunks(req.id)).sort(
      (a, b) => storeOrder(a.storeKind) - storeOrder(b.storeKind) || place(a) - place(b) || a.chunkSeq - b.chunkSeq,
    );

    for (const ch of chunks) {
      if (ch.purgedAt) continue;
      if (ch.storeKind === 'bucket' && this.objects) {
        const p = ch.payload as KeysChunkPayload;
        if (p.keys.length > 0) await this.objects.deleteObjects(root, p.keys);
      } else if (ch.storeKind === 'search' && this.search) {
        const p = ch.payload as KeysChunkPayload;
        if (p.keys.length > 0) await this.search.deleteSearchDocs(root, p.keys);
      } else if (ch.storeKind === 'memoryStore' && this.memory) {
        const p = ch.payload as KeysChunkPayload;
        if (p.keys.length > 0) await this.memory.deleteKeys(root, p.keys);
      } else if (ch.storeKind === 'db') {
        const p = ch.payload as DBChunkPayload;
        const rows = p.keys.length > 0 ? await this.store.purgeDBChunk(req.id, p, cfg.referenceTables ?? [], childrenOf(cfg, p.tableName)) : [];
        if (rows.length > 0) return this.amend(lease, req, cfg, chunks, { objects: [], rows });
      }
      await this.store.markChunkPurged(lease, ch.id);
      if (this.afterChunk) await this.afterChunk(ch);
    }
    return undefined;
  }

  private async stepVerify(lease: WorkLease, found: ErasureRequest, cfg: ErasureRootConfig): Promise<StepResult> {
    let req = found;
    const chunks = await this.store.listManifestChunks(req.id);
    if (chunks.some((chunk) => !chunk.purgedAt)) {
      // What the last verification found, approved since.
      const stopped = await this.purgeManifest(lease, req, cfg);
      if (stopped) return stopped;
      await this.store.recordDiagnostic(lease, 'purged what was approved since; scheduled retry');
      req = await this.status(req.id);
    }

    // The request was last updated when the purge ended, or when a
    // verification last purged stragglers: a lease claim leaves that time.
    const settled = req.updatedAt.getTime() + (cfg.settleDelaySeconds ?? 30) * 1000;
    if (this.now().getTime() < settled) return { request: req, advanced: false, waitingSettle: true };

    const root: ErasureRootRef = { rootType: req.rootType, rootId: req.rootId };
    const listing = new ManifestListing(chunks);
    const stragglers: string[] = [];
    let objects: readonly string[] = [];
    const rows: ErasureLateRows[] = [];

    if (this.objects) {
      const { listed: rem, late } = listing.objects(await this.objects.listObjects(root, this.bucketPrefix(cfg, req.rootId)));
      objects = late;
      if (rem.length > 0) {
        stragglers.push(`bucket:${rem.length}`);
        await this.objects.deleteObjects(root, rem);
      }
    }
    // Search documents and memory-store keys are copies, or short-lived: any
    // that is left goes, listed or not, and the diagnostic counts them.
    if (this.search) {
      const searchable = cfg.tables.filter((t) => t.searchable && !t.retain).map((t) => t.typeName);
      if (searchable.length > 0) {
        const rem = await this.search.listSearchDocs(root, searchable);
        if (rem.length > 0) {
          stragglers.push(`search:${rem.length}`);
          await this.search.deleteSearchDocs(root, rem);
        }
      }
    }
    if (this.memory) {
      const rem = await this.memory.listKeys(root, this.memoryPrefix(cfg, req.rootId));
      if (rem.length > 0) {
        stragglers.push(`memoryStore:${rem.length}`);
        await this.memory.deleteKeys(root, rem);
      }
    }
    for (const table of cfg.tables) {
      if (table.retain) continue;
      const { listed, late } = listing.rows(table, await this.store.snapshotTableKeys(table, req.rootId));
      if (late.length > 0) rows.push({ table, keys: late });
      if (listed.length > 0) {
        stragglers.push(`db.${table.tableName}:${listed.length}`);
        rows.push(...(await this.store.purgeDBChunk(req.id, dbPayload(table, listed), cfg.referenceTables ?? [], childrenOf(cfg, table.tableName))));
      }
    }

    if (isLate({ objects, rows })) return this.amend(lease, req, cfg, chunks, { objects, rows });
    if (stragglers.length > 0) {
      await this.store.recordDiagnostic(lease, `verification found stragglers (${stragglers.join(', ')}); purged and scheduled retry`);
      const fresh = await this.status(req.id);
      return { request: fresh, advanced: false, waitingSettle: true };
    }

    const deleted = await this.store.transitionStage(lease, 'verifying', 'deleted');
    return { request: deleted, advanced: true };
  }
}

export type ErasureOperationKind =
  | 'submitErasure'
  | 'erasureStatus'
  | 'erasureInventory'
  | 'approveErasure'
  | 'abortErasure'
  | 'drainErasure';

/** Route descriptor emitted by tsrestgen for @erasureOperations(Root) endpoints. */
export interface ErasureOperationDescriptor {
  readonly op: ErasureOperationKind;
  readonly root: string;
}

/** An id of the store's as the wire holds a UUID, in base62. */
const wireId = (id: string): string => (isHyphenatedUUID(id) ? uuidFromDb(id) : id);

/** A request as its routes answer it: the store's lease on it stays the store's. */
function wireRequest({ leaseHolder: _holder, leaseGeneration: _generation, leaseExpiresAt: _expires, ...request }: ErasureRequest): Omit<ErasureRequest, 'leaseHolder' | 'leaseGeneration' | 'leaseExpiresAt'> {
  return {
    ...request,
    id: wireId(request.id),
    rootId: wireId(request.rootId),
    ...(request.requestedBy === undefined ? {} : { requestedBy: wireId(request.requestedBy) }),
    ...(request.mediatingActor === undefined ? {} : { mediatingActor: wireId(request.mediatingActor) }),
    ...(request.approvedBy === undefined ? {} : { approvedBy: wireId(request.approvedBy) }),
  };
}

/** A UUID in either of its forms as a database holds it, hyphenated; undefined for any other value. */
function storedId(value: unknown): string | undefined {
  const uuid = typeof value === 'string' ? uuidValue(value) : undefined;
  return uuid === undefined ? undefined : hyphenateUUID(uuid);
}

const badRequest = (detail: string): HttpProblem => new HttpProblem(400, detail, { code: 'bad_request' });

/**
 * Dispatches one @erasureOperations endpoint against executor, returning
 * status + JSON payload. The ids it takes are UUIDs in either form and those
 * it answers base62; the executor and its store hold them hyphenated. An
 * actor whose id is no UUID is not kept, as the columns that name one are.
 * A request of another root is not found: the set's callers may hold a
 * permission that does not reach that root.
 */
export async function dispatchErasureOperation(
  executor: ErasureExecutor,
  desc: ErasureOperationDescriptor,
  params: { readonly request?: unknown },
  body: Readonly<Record<string, unknown>> | undefined,
  actorId?: string,
): Promise<{ status: number; data: unknown }> {
  const requested = async (): Promise<ErasureRequest> => {
    const id = storedId(params.request);
    const request = id === undefined ? undefined : await executor.status(id);
    if (request?.rootType !== desc.root) throw new ErasureError('not_found', 404, `erasure request ${String(params.request)} not found`);
    return request;
  };
  try {
    switch (desc.op) {
      case 'submitErasure': {
        const requestId = storedId(body?.['requestId']);
        const rootId = storedId(body?.['rootId']);
        if (requestId === undefined || rootId === undefined) throw badRequest('requestId and rootId are required, each a UUID');
        const mediatingActor = storedId(body?.['mediatingActor']);
        if (mediatingActor === undefined && typeof body?.['mediatingActor'] === 'string') throw badRequest('mediatingActor is a UUID');
        const { request } = await executor.submit(requestId, { rootType: desc.root, rootId }, storedId(actorId), mediatingActor);
        return { status: 202, data: wireRequest(request) };
      }
      case 'erasureStatus':
        return { status: 200, data: wireRequest(await requested()) };
      case 'erasureInventory': {
        const inventory = await executor.inventory((await requested()).id);
        return {
          status: 200,
          data: {
            ...inventory,
            requestId: wireId(inventory.requestId),
            rootId: wireId(inventory.rootId),
            chunks: inventory.chunks.map(({ requestId: _request, createdAt: _created, ...chunk }) => ({ ...chunk, id: wireId(chunk.id) })),
          },
        };
      }
      case 'approveErasure': {
        const digest = String(body?.['inventoryDigest'] ?? '');
        if (!digest) throw badRequest('inventoryDigest is required');
        return { status: 200, data: wireRequest(await executor.approve((await requested()).id, digest, storedId(actorId))) };
      }
      case 'abortErasure':
        return { status: 200, data: wireRequest(await executor.abort((await requested()).id)) };
      case 'drainErasure':
        return { status: 200, data: wireRequest((await executor.advanceAll((await requested()).id)).request) };
    }
  } catch (err) {
    throw toErasureProblem(err);
  }
}
