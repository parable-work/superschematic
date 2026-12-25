import { describe, expect, test } from 'bun:test';
import {
  ErasureError,
  ErasureErrorCode,
  ErasureExecutor,
  acquireServingWrite,
  computeChunkDigest,
  computeInventoryDigest,
  dispatchErasureOperation,
  isRootFencedError,
  rootFencedError,
  erasureConflictError,
  erasureDigestMismatchError,
  erasureIrreversibleError,
  servingLeaseLostError,
  toErasureProblem,
  wrapBucketWithServingWriteGuard,
  type DBChunkPayload,
  type DeletionStore,
  type ErasureOperationDescriptor,
  type ErasureLateRows,
  type ErasureManifestChunk,
  type ErasureRequest,
  type ErasureRootRef,
  type ErasureStage,
  type ErasureTablePlan,
  type ServingWriteLease,
  type WorkLease,
} from './erasure.js';
import { uuidFromDb } from './uuid.js';
import type { Bucket, BucketObject, BucketRead, ListPage, PutResult } from './bucket.js';

class InMemoryDeletionStore implements DeletionStore {
  readonly requests = new Map<string, ErasureRequest>();
  readonly chunks = new Map<string, ErasureManifestChunk[]>();
  readonly leases = new Map<string, ServingWriteLease>();
  readonly rows = new Map<string, Map<string, { rootId: string; note?: string | null }>>();
  renewals = 0;
  failNextHeartbeat = false;

  private rootKey(r: ErasureRootRef): string {
    return `${r.rootType}:${r.rootId}`;
  }

  async isRootFenced(root: ErasureRootRef): Promise<boolean> {
    for (const r of this.requests.values()) {
      if (r.rootType === root.rootType && r.rootId === root.rootId && ['fenced', 'drained', 'purging', 'verifying'].includes(r.stage)) {
        return true;
      }
    }
    return false;
  }

  async acquireServingLease(root: ErasureRootRef, operation: string, holder: string, ttlMs: number): Promise<ServingWriteLease> {
    if (await this.isRootFenced(root)) throw rootFencedError();
    const now = new Date();
    const lease: ServingWriteLease = {
      id: crypto.randomUUID(),
      rootType: root.rootType,
      rootId: root.rootId,
      operation,
      holder,
      expiresAt: new Date(now.getTime() + ttlMs),
      createdAt: now,
    };
    this.leases.set(lease.id, lease);
    return lease;
  }

  async renewServingLease(leaseId: string, root: ErasureRootRef, ttlMs: number): Promise<Date> {
    if (await this.isRootFenced(root)) throw rootFencedError();
    if (this.failNextHeartbeat) throw new Error('simulated partition');
    const existing = this.leases.get(leaseId);
    if (!existing || existing.releasedAt || existing.expiresAt.getTime() <= Date.now()) {
      throw servingLeaseLostError();
    }
    const next = new Date(Date.now() + ttlMs);
    this.leases.set(leaseId, { ...existing, expiresAt: next });
    this.renewals++;
    return next;
  }

  async releaseServingLease(leaseId: string): Promise<void> {
    const existing = this.leases.get(leaseId);
    if (existing && !existing.releasedAt) {
      this.leases.set(leaseId, { ...existing, releasedAt: new Date() });
    }
  }

  async isServingLeaseAlive(leaseId: string, root: ErasureRootRef): Promise<boolean> {
    if (await this.isRootFenced(root)) return false;
    const existing = this.leases.get(leaseId);
    return Boolean(existing && !existing.releasedAt && existing.expiresAt.getTime() > Date.now());
  }

  async reapExpiredServingLeases(root: ErasureRootRef): Promise<number> {
    const now = Date.now();
    let active = 0;
    for (const [id, lease] of this.leases) {
      if (lease.rootType !== root.rootType || lease.rootId !== root.rootId || lease.releasedAt) continue;
      if (lease.expiresAt.getTime() <= now) {
        this.leases.set(id, { ...lease, releasedAt: new Date(now) });
      } else {
        active++;
      }
    }
    return active;
  }

  async submitRequest(requestId: string, root: ErasureRootRef, requestedBy?: string, mediatingActor?: string): Promise<{ request: ErasureRequest; created: boolean }> {
    const existing = this.requests.get(requestId);
    if (existing) {
      if (existing.rootType === root.rootType && existing.rootId === root.rootId) {
        return { request: existing, created: false };
      }
      throw erasureConflictError();
    }
    for (const r of this.requests.values()) {
      if (r.rootType === root.rootType && r.rootId === root.rootId && r.stage !== 'aborted' && r.stage !== 'deleted') {
        throw erasureConflictError();
      }
    }
    const now = new Date();
    const req: ErasureRequest = {
      id: requestId,
      rootType: root.rootType,
      rootId: root.rootId,
      stage: 'submitted',
      requestedBy,
      mediatingActor,
      leaseGeneration: 0,
      createdAt: now,
      updatedAt: now,
    };
    this.requests.set(requestId, req);
    void this.rootKey(root);
    return { request: req, created: true };
  }

  async getRequest(requestId: string): Promise<ErasureRequest | undefined> {
    return this.requests.get(requestId);
  }

  async claimWorkLease(requestId: string, holder: string, ttlMs: number): Promise<WorkLease> {
    const req = this.requests.get(requestId);
    if (!req) throw new ErasureError('not_found', 404, 'not found');
    const gen = req.leaseGeneration + 1;
    const expiresAt = new Date(Date.now() + ttlMs);
    this.requests.set(requestId, { ...req, leaseHolder: holder, leaseGeneration: gen, leaseExpiresAt: expiresAt });
    return { requestId, holder, generation: gen, expiresAt };
  }

  async transitionStage(lease: WorkLease, fromStage: ErasureStage, toStage: ErasureStage, opts?: { inventoryDigest?: string; diagnostic?: string }): Promise<ErasureRequest> {
    const req = this.requests.get(lease.requestId);
    if (!req || req.stage !== fromStage || req.leaseGeneration !== lease.generation) {
      throw new ErasureError(ErasureErrorCode.WORK_LEASE_LOST, 409, 'work lease lost');
    }
    const now = new Date();
    const updated: ErasureRequest = {
      ...req,
      stage: toStage,
      inventoryDigest: opts?.inventoryDigest ?? req.inventoryDigest,
      diagnostic: opts?.diagnostic ?? req.diagnostic,
      completedAt: toStage === 'deleted' ? now : req.completedAt,
      updatedAt: now,
    };
    this.requests.set(req.id, updated);
    return updated;
  }

  async awaitFenceWriters(): Promise<number> {
    return 0;
  }

  async amendManifest(lease: WorkLease, stage: ErasureStage, chunks: readonly ErasureManifestChunk[], amended: { inventoryDigest: string; diagnostic: string }): Promise<ErasureRequest> {
    const req = await this.transitionStage(lease, stage, stage, amended);
    await this.writeManifestChunks(lease, chunks);
    const updated: ErasureRequest = { ...req, approvedBy: undefined, approvedAt: undefined };
    this.requests.set(req.id, updated);
    return updated;
  }

  async writeManifestChunks(lease: WorkLease, chunks: readonly ErasureManifestChunk[]): Promise<void> {
    const existing = this.chunks.get(lease.requestId) ?? [];
    for (const c of chunks) {
      if (!existing.some((e) => e.storeKind === c.storeKind && e.chunkSeq === c.chunkSeq)) {
        existing.push(c);
      }
    }
    this.chunks.set(lease.requestId, existing);
  }

  async listManifestChunks(requestId: string): Promise<ErasureManifestChunk[]> {
    return [...(this.chunks.get(requestId) ?? [])];
  }

  async markChunkPurged(lease: WorkLease, chunkId: string): Promise<void> {
    const list = this.chunks.get(lease.requestId) ?? [];
    this.chunks.set(
      lease.requestId,
      list.map((c) => (c.id === chunkId ? { ...c, purgedAt: new Date() } : c)),
    );
  }

  async recordDiagnostic(lease: WorkLease, diagnostic: string): Promise<void> {
    const req = this.requests.get(lease.requestId);
    if (req) this.requests.set(req.id, { ...req, diagnostic, updatedAt: new Date() });
  }

  async approveRequest(requestId: string, inventoryDigest: string, approvedBy?: string): Promise<ErasureRequest> {
    const req = this.requests.get(requestId);
    if (!req || !req.inventoryDigest) throw erasureConflictError();
    if (req.inventoryDigest !== inventoryDigest) throw erasureDigestMismatchError();
    if (req.stage === 'approved') return req;
    const again = ['fenced', 'purging', 'verifying'].includes(req.stage) && !req.approvedAt;
    if (req.stage !== 'inventoried' && !again) throw erasureConflictError();
    const now = new Date();
    const updated: ErasureRequest = { ...req, stage: again ? req.stage : 'approved', approvedBy, approvedAt: now, updatedAt: now };
    this.requests.set(req.id, updated);
    return updated;
  }

  async abortRequest(requestId: string): Promise<ErasureRequest> {
    const req = this.requests.get(requestId);
    if (!req) throw new ErasureError('not_found', 404, 'not found');
    if (req.stage === 'aborted') return req;
    if (!['submitted', 'inventoried', 'approved', 'fenced'].includes(req.stage)) {
      throw erasureIrreversibleError();
    }
    const now = new Date();
    const updated: ErasureRequest = { ...req, stage: 'aborted', abortedAt: now, updatedAt: now };
    this.requests.set(req.id, updated);
    return updated;
  }

  async snapshotTableKeys(table: ErasureTablePlan, rootId: string): Promise<string[]> {
    const tbl = this.rows.get(table.tableName) ?? new Map();
    return Array.from(tbl.entries())
      .filter(([, v]) => v.rootId === rootId)
      .map(([k]) => k);
  }

  async purgeDBChunk(_requestId: string, payload: DBChunkPayload): Promise<readonly ErasureLateRows[]> {
    const tbl = this.rows.get(payload.tableName);
    if (!tbl) return [];
    for (const k of payload.keys) {
      if (payload.retain) {
        const existing = tbl.get(k);
        if (existing) tbl.set(k, { rootId: '', note: null });
      } else {
        tbl.delete(k);
      }
    }
    return [];
  }
}

describe('ServingWriteGuard', () => {
  test('renews heartbeat while external work is in flight and releases on finish', async () => {
    const store = new InMemoryDeletionStore();
    const root: ErasureRootRef = { rootType: 'Workspace', rootId: crypto.randomUUID() };
    const guard = await acquireServingWrite(store, root, 'bucket.put', { ttlMs: 120, heartbeatMs: 25 });
    const initialExpiry = guard.lease.expiresAt.getTime();

    const value = await guard.protect(async (signal) => {
      await new Promise((r) => setTimeout(r, 90));
      expect(signal.aborted).toBe(false);
      return 'ok';
    });

    expect(value).toBe('ok');
    expect(store.renewals).toBeGreaterThanOrEqual(2);
    const saved = store.leases.get(guard.lease.id)!;
    expect(saved.expiresAt.getTime()).toBeGreaterThan(initialExpiry);
    expect(saved.releasedAt).toBeDefined();
  });

  test('fires AbortSignal and aborts protect() on heartbeat loss', async () => {
    const store = new InMemoryDeletionStore();
    const root: ErasureRootRef = { rootType: 'Workspace', rootId: crypto.randomUUID() };
    const guard = await acquireServingWrite(store, root, 'bucket.upload', { ttlMs: 200, heartbeatMs: 20 });

    let aborted = false;
    const promise = guard.protect(
      (signal) =>
        new Promise<void>((resolve) => {
          signal.addEventListener('abort', () => {
            aborted = true;
            resolve();
          });
        }),
    );

    store.failNextHeartbeat = true;
    await expect(promise).rejects.toThrow();
    expect(aborted).toBe(true);
    expect(guard.lost).toBe(true);
  });

  test('immediately refuses acquisition and GuardedBucket writes when fenced', async () => {
    const store = new InMemoryDeletionStore();
    const root: ErasureRootRef = { rootType: 'Workspace', rootId: crypto.randomUUID() };
    const reqId = crypto.randomUUID();
    await store.submitRequest(reqId, root);
    const lease = await store.claimWorkLease(reqId, 'w1', 1000);
    await store.transitionStage(lease, 'submitted', 'fenced');

    let caught: unknown;
    try {
      await acquireServingWrite(store, root, 'attachments.beginUpload');
    } catch (e) {
      caught = e;
    }
    expect(isRootFencedError(caught)).toBe(true);
    const problem = toErasureProblem(caught);
    expect(problem.status).toBe(403);
    expect(problem.code).toBe('root_fenced');

    const fakeBucket: Bucket = {
      name: 'uploads',
      put: async () => ({ name: 'a', size: 1, created: true }) as PutResult,
      head: async () => undefined as BucketObject | undefined,
      get: async () => ({}) as BucketRead,
      delete: async () => {},
      list: async () => ({ objects: [] }) as ListPage,
      signedUrl: async () => 'https://example.test/put',
    };
    const guarded = wrapBucketWithServingWriteGuard(fakeBucket, store, root);
    await expect(guarded.put('tenants/x/a.txt', 'data')).rejects.toThrow();
    await expect(guarded.signedUrl('tenants/x/a.txt', { method: 'PUT', expiresInSeconds: 60 })).rejects.toThrow();
  });
});

describe('ErasureExecutor', () => {
  test('runs full lifecycle, blocks drain on in-flight lease, resumes mid-purge crash, and enforces abort window', async () => {
    const store = new InMemoryDeletionStore();
    const wsA = crypto.randomUUID();
    const wsB = crypto.randomUUID();
    store.rows.set('project', new Map([
      ['p1', { rootId: wsA }],
      ['p2', { rootId: wsA }],
      ['pB', { rootId: wsB }],
    ]));
    store.rows.set('access_entry', new Map([
      ['a1', { rootId: wsA, note: 'secret' }],
      ['aB', { rootId: wsB, note: 'keep' }],
    ]));

    const objects = new Set([`tenants/${wsA}/f1.bin`, `tenants/${wsA}/pending.bin`, `tenants/${wsB}/keep.bin`]);
    const objPurger = {
      listObjects: async (_r: ErasureRootRef, prefix: string) => [...objects].filter((k) => k.startsWith(prefix)),
      deleteObjects: async (_r: ErasureRootRef, keys: readonly string[]) => {
        for (const k of keys) objects.delete(k);
      },
    };

    const config = {
      rootType: 'Workspace',
      approval: 'required' as const,
      settleDelaySeconds: 0,
      tenant: true,
      maxChunkSize: 1,
      tables: [
        { typeName: 'Project', tableName: 'project' },
        { typeName: 'AccessEntry', tableName: 'access_entry', retain: true, anonymizeCols: ['note'] },
      ],
    };

    const exec = new ErasureExecutor(store, [config], { objects: objPurger });
    const rootA: ErasureRootRef = { rootType: 'Workspace', rootId: wsA };

    // Hold an in-flight lease before fencing.
    const inflight = await acquireServingWrite(store, rootA, 'attachments.beginUpload', { ttlMs: 5000, heartbeatMs: 2000 });

    const reqId = crypto.randomUUID();
    await exec.submit(reqId, rootA);
    const invStep = await exec.step(reqId);
    expect(invStep.request.stage).toBe('inventoried');
    const digest = invStep.request.inventoryDigest!;

    // Verify digest determinism helper.
    const inv = await exec.inventory(reqId);
    expect(computeInventoryDigest(inv.chunks)).toBe(digest);
    expect(computeChunkDigest('bucket', 0, '{"keys":["a"]}')).toHaveLength(64);

    // Wrong digest rejected 409 digest_mismatch.
    await expect(exec.approve(reqId, 'bad-digest')).rejects.toMatchObject({ status: 409, code: 'digest_mismatch' });
    await exec.approve(reqId, digest);

    // Advances to fenced, then waits on drain because inflight lease is active!
    const drainWait = await exec.advanceAll(reqId);
    expect(drainWait.request.stage).toBe('fenced');
    expect(drainWait.waitingDrain).toBe(true);
    expect(drainWait.activeLeases).toBe(1);

    // Release lease, crash executor after 1 chunk, verify abort returns 409 in purging, then resume!
    await inflight.release();
    let count = 0;
    const crashingExec = new ErasureExecutor(store, [config], {
      objects: objPurger,
      afterChunk: () => {
        count++;
        if (count === 1) throw new Error('crash mid-purge');
      },
    });
    await expect(crashingExec.advanceAll(reqId)).rejects.toThrow('crash mid-purge');
    expect((await exec.status(reqId)).stage).toBe('purging');
    await expect(exec.abort(reqId)).rejects.toMatchObject({ status: 409, code: 'erasure_irreversible' });

    const resumed = await exec.advanceAll(reqId);
    expect(resumed.request.stage).toBe('deleted');
    expect(objects.has(`tenants/${wsA}/f1.bin`)).toBe(false);
    expect(objects.has(`tenants/${wsA}/pending.bin`)).toBe(false);
    expect(objects.has(`tenants/${wsB}/keep.bin`)).toBe(true);
    expect(store.rows.get('project')!.has('p1')).toBe(false);
    expect(store.rows.get('project')!.has('pB')).toBe(true);
    expect(store.rows.get('access_entry')!.get('a1')!.note).toBeNull();
    expect(store.rows.get('access_entry')!.get('aB')!.note).toBe('keep');
  });
});

describe('dispatchErasureOperation', () => {
  const hyphenated = '123e4567-e89b-12d3-a456-426614174000';
  const base62 = uuidFromDb(hyphenated);
  const root = (rootType: string) => ({ rootType, approval: 'required' as const, settleDelaySeconds: 0, tables: [] });

  test('takes a UUID in either form, answers base62, and keeps to its root', async () => {
    const executor = new ErasureExecutor(new InMemoryDeletionStore(), [root('Workspace'), root('Person')]);
    const call = (op: ErasureOperationDescriptor['op'], name: string, request?: string, body?: Record<string, unknown>, actor?: string) =>
      dispatchErasureOperation(executor, { op, root: name }, { request }, body, actor) as Promise<{ status: number; data: Record<string, unknown> }>;

    const { data: submitted } = await call('submitErasure', 'Workspace', undefined, { requestId: hyphenated, rootId: base62 }, base62);
    expect(submitted).toMatchObject({ id: base62, rootId: base62, requestedBy: base62, stage: 'submitted' });
    expect(submitted).not.toHaveProperty('leaseGeneration');
    expect((await executor.status(hyphenated))?.requestedBy).toBe(hyphenated);
    for (const id of [hyphenated, base62]) expect((await call('erasureStatus', 'Workspace', id)).data.id).toBe(base62);
    const { data: other } = await call('submitErasure', 'Person', undefined, { requestId: crypto.randomUUID(), rootId: base62 }, 'a-service');
    expect(other.requestedBy).toBeUndefined();

    for (const op of ['erasureStatus', 'erasureInventory', 'approveErasure', 'abortErasure', 'drainErasure'] as const) {
      for (const id of [base62, 'no uuid']) {
        await expect(call(op, 'Person', id, { inventoryDigest: 'digest' })).rejects.toMatchObject({ status: 404, code: 'not_found' });
      }
    }
    for (const body of [
      { requestId: '', rootId: base62 },
      { requestId: base62, rootId: 'no uuid' },
      { requestId: base62, rootId: base62, mediatingActor: 'no uuid' },
    ]) {
      await expect(call('submitErasure', 'Workspace', undefined, body)).rejects.toMatchObject({ status: 400, code: 'bad_request' });
    }
    const { data: drained } = await call('drainErasure', 'Workspace', base62);
    expect(drained.stage).toBe('inventoried');
    const { data: inventory } = await call('erasureInventory', 'Workspace', base62);
    expect(inventory).toMatchObject({ requestId: base62, inventoryDigest: drained.inventoryDigest, chunks: [] });
  });
});
