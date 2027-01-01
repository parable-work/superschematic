/*
The Postgres store of the staged erasure pipeline (#926): ErasureExecutor's
DeletionStore over the repositories a database's TypeScript types export,
with the statements of the Go runtime's PostgresStore, on the tables sqlgen
writes for a schema's @erasure classes. It acts as the system, so an erasure
reaches every tenant's rows its root owns.

An id it takes for a UUID column is hyphenated, as the column holds it, and
so are the ids it answers; dispatchErasureOperation converts at the route.
*/

import {
  erasureConflictError,
  erasureDigestMismatchError,
  erasureIrreversibleError,
  ErasureError,
  isRootFencedError,
  rootFencedError,
  servingLeaseLostError,
  type DBChunkPayload,
  type DeletionStore,
  type ErasureLateRows,
  type ErasureManifestChunk,
  type ErasureRequest,
  type ErasureRootRef,
  type ErasureStage,
  type ErasureStoreKind,
  type ErasureTablePlan,
  type ServingWriteLease,
  type WorkLease,
} from './erasure.js';
import { ormDialect } from './orm.js';
import { TENANT_BYPASS_LOCAL } from './schema-binding.js';

/** The SQL tables a database keeps its erasures in: its @erasure classes'. */
export interface ErasureTables {
  readonly requests: string;
  readonly manifests: string;
  readonly servingLeases: string;
}

type Row = Record<string, unknown>;

interface ErasureTransaction {
  query(text: string, values?: readonly unknown[]): Promise<{ readonly rows: Row[]; readonly rowCount?: number | null }>;
}

/** What the store reads of an ORM: the system's transactions. */
interface ErasureOrm {
  asSystem(): { transaction<T>(fn: (tx: ErasureTransaction) => Promise<T>): Promise<T> };
}

const ident = (name: string): string => `"${name.replaceAll('"', '""')}"`;

const text = (value: unknown): string | undefined => (value === null || value === undefined ? undefined : String(value));

const date = (value: unknown): Date => (value instanceof Date ? value : new Date(String(value)));

const optionalDate = (value: unknown): Date | undefined => (value === null || value === undefined ? undefined : date(value));

const isUniqueViolation = (error: unknown): boolean => (error as { code?: unknown } | null)?.code === '23505';

const workLeaseLost = (): ErasureError => erasureConflictError('executor work lease lost to another generation');

const REQUEST_COLUMNS =
  'id::text AS id, root_type, root_id::text AS root_id, stage, requested_by::text AS requested_by, mediating_actor::text AS mediating_actor, inventory_digest, approved_by::text AS approved_by, approved_at, lease_holder, lease_generation, lease_expires_at, diagnostic, created_at, updated_at, aborted_at, completed_at';

function requestOf(row: Row): ErasureRequest {
  return {
    id: String(row.id),
    rootType: String(row.root_type),
    rootId: String(row.root_id),
    stage: String(row.stage) as ErasureStage,
    requestedBy: text(row.requested_by),
    mediatingActor: text(row.mediating_actor),
    inventoryDigest: text(row.inventory_digest),
    approvedBy: text(row.approved_by),
    approvedAt: optionalDate(row.approved_at),
    leaseHolder: text(row.lease_holder),
    leaseGeneration: Number(row.lease_generation),
    leaseExpiresAt: optionalDate(row.lease_expires_at),
    diagnostic: text(row.diagnostic),
    createdAt: date(row.created_at),
    updatedAt: date(row.updated_at),
    abortedAt: optionalDate(row.aborted_at),
    completedAt: optionalDate(row.completed_at),
  };
}

/** The statement that selects what of table's rows whose path ends at the root row $1. */
function rowsOfRoot(table: ErasureTablePlan, select: string): string {
  const path = table.path ?? [];
  const last = path[path.length - 1];
  if (last === undefined) return `SELECT ${select} FROM ${ident(table.tableName)} t0 WHERE t0.${ident(table.pkColumn ?? 'id')} = $1::uuid`;
  const joins = path
    .slice(0, -1)
    .map((hop, i) => ` JOIN ${ident(hop.parentTable)} t${i + 1} ON t${i}.${ident(hop.column)} = t${i + 1}.${ident(hop.parentPkColumn ?? 'id')}`);
  return `SELECT ${select} FROM ${ident(table.tableName)} t0${joins.join('')} WHERE t${path.length - 1}.${ident(last.column)} = $1::uuid`;
}

/** ErasureExecutor's store over a Postgres database's repositories. */
export class PostgresErasureStore implements DeletionStore {
  private readonly orm: ErasureOrm;
  private readonly requests: string;
  private readonly manifests: string;
  private readonly servingLeases: string;
  private readonly now: () => Date;

  constructor(orm: object, tables: ErasureTables, options: { readonly now?: () => Date } = {}) {
    if (ormDialect(orm) !== 'postgres') {
      throw new Error('an erasure (#926) runs on Postgres: the store has no statements for SQLite');
    }
    this.orm = orm as ErasureOrm;
    this.requests = ident(tables.requests);
    this.manifests = ident(tables.manifests);
    this.servingLeases = ident(tables.servingLeases);
    this.now = options.now ?? (() => new Date());
  }

  /** Runs fn in a transaction of the system's, which row-level security holds to no tenant. */
  private run<T>(fn: (tx: ErasureTransaction) => Promise<T>): Promise<T> {
    return this.orm.asSystem().transaction(async tx => {
      await tx.query(TENANT_BYPASS_LOCAL, []);
      return fn(tx);
    });
  }

  private rows(sql: string, values: readonly unknown[]): Promise<Row[]> {
    return this.run(async tx => (await tx.query(sql, values)).rows);
  }

  private async fenced(tx: ErasureTransaction, root: ErasureRootRef): Promise<boolean> {
    const { rows } = await tx.query(
      `SELECT 1 AS fenced FROM ${this.requests} WHERE root_type = $1 AND root_id = $2::uuid AND stage IN ('fenced', 'drained', 'purging', 'verifying') LIMIT 1`,
      [root.rootType, root.rootId]
    );
    return rows.length > 0;
  }

  isRootFenced(root: ErasureRootRef): Promise<boolean> {
    return this.run(tx => this.fenced(tx, root));
  }

  async acquireServingLease(root: ErasureRootRef, operation: string, holder: string, ttlMs: number): Promise<ServingWriteLease> {
    const createdAt = this.now();
    const expiresAt = new Date(createdAt.getTime() + ttlMs);
    const id = crypto.randomUUID();
    try {
      await this.run(async tx => {
        if (await this.fenced(tx, root)) throw rootFencedError();
        await tx.query(
          `INSERT INTO ${this.servingLeases} (id, root_type, root_id, operation, holder, expires_at, created_at) VALUES ($1::uuid, $2, $3::uuid, $4, $5, $6::timestamptz, $7::timestamptz)`,
          [id, root.rootType, root.rootId, operation, holder, expiresAt.toISOString(), createdAt.toISOString()]
        );
      });
    } catch (error) {
      if (!(error instanceof ErasureError) && isRootFencedError(error)) throw rootFencedError(undefined, error);
      throw error;
    }
    return { id, rootType: root.rootType, rootId: root.rootId, operation, holder, expiresAt, createdAt };
  }

  async renewServingLease(leaseId: string, root: ErasureRootRef, ttlMs: number): Promise<Date> {
    const now = this.now();
    const expiresAt = new Date(now.getTime() + ttlMs);
    const renewed = await this.run(async tx => {
      if (await this.fenced(tx, root)) throw rootFencedError();
      const { rows } = await tx.query(
        `UPDATE ${this.servingLeases} SET expires_at = $1::timestamptz WHERE id = $2::uuid AND released_at IS NULL AND expires_at > $3::timestamptz RETURNING id`,
        [expiresAt.toISOString(), leaseId, now.toISOString()]
      );
      return rows.length > 0;
    });
    if (!renewed) throw servingLeaseLostError();
    return expiresAt;
  }

  async releaseServingLease(leaseId: string): Promise<void> {
    await this.rows(`UPDATE ${this.servingLeases} SET released_at = $1::timestamptz WHERE id = $2::uuid AND released_at IS NULL`, [this.now().toISOString(), leaseId]);
  }

  isServingLeaseAlive(leaseId: string, root: ErasureRootRef): Promise<boolean> {
    return this.run(async tx => {
      if (await this.fenced(tx, root)) return false;
      const { rows } = await tx.query(
        `SELECT 1 AS alive FROM ${this.servingLeases} WHERE id = $1::uuid AND released_at IS NULL AND expires_at > $2::timestamptz`,
        [leaseId, this.now().toISOString()]
      );
      return rows.length > 0;
    });
  }

  reapExpiredServingLeases(root: ErasureRootRef): Promise<number> {
    const now = this.now().toISOString();
    return this.run(async tx => {
      await tx.query(
        `UPDATE ${this.servingLeases} SET released_at = $1::timestamptz WHERE root_type = $2 AND root_id = $3::uuid AND released_at IS NULL AND expires_at <= $1::timestamptz`,
        [now, root.rootType, root.rootId]
      );
      const { rows } = await tx.query(
        `SELECT count(*) AS active FROM ${this.servingLeases} WHERE root_type = $1 AND root_id = $2::uuid AND released_at IS NULL AND expires_at > $3::timestamptz`,
        [root.rootType, root.rootId, now]
      );
      return Number(rows[0]?.active ?? 0);
    });
  }

  async submitRequest(requestId: string, root: ErasureRootRef, requestedBy?: string, mediatingActor?: string): Promise<{ request: ErasureRequest; created: boolean }> {
    const submitted = async (): Promise<{ request: ErasureRequest; created: boolean } | undefined> => {
      const request = await this.getRequest(requestId);
      if (request === undefined) return undefined;
      if (request.rootType !== root.rootType || request.rootId !== root.rootId) throw erasureConflictError();
      return { request, created: false };
    };
    const existing = await submitted();
    if (existing) return existing;
    try {
      const [row] = await this.rows(
        `INSERT INTO ${this.requests} (id, root_type, root_id, stage, requested_by, mediating_actor, lease_generation, created_at, updated_at) VALUES ($1::uuid, $2, $3::uuid, 'submitted', $4::uuid, $5::uuid, 0, $6::timestamptz, $6::timestamptz) RETURNING ${REQUEST_COLUMNS}`,
        [requestId, root.rootType, root.rootId, requestedBy ?? null, mediatingActor ?? null, this.now().toISOString()]
      );
      return { request: requestOf(row!), created: true };
    } catch (error) {
      if (!isUniqueViolation(error)) throw error;
      // The same submission may have come first; any other holds the root.
      const first = await submitted();
      if (first) return first;
      throw erasureConflictError();
    }
  }

  async getRequest(requestId: string): Promise<ErasureRequest | undefined> {
    const [row] = await this.rows(`SELECT ${REQUEST_COLUMNS} FROM ${this.requests} WHERE id = $1::uuid`, [requestId]);
    return row === undefined ? undefined : requestOf(row);
  }

  async claimWorkLease(requestId: string, holder: string, ttlMs: number): Promise<WorkLease> {
    const now = this.now();
    const expiresAt = new Date(now.getTime() + ttlMs);
    const [row] = await this.rows(
      `UPDATE ${this.requests} SET lease_holder = $1, lease_generation = lease_generation + 1, lease_expires_at = $2::timestamptz WHERE id = $4::uuid AND (lease_expires_at IS NULL OR lease_expires_at <= $3::timestamptz OR lease_holder = $1) RETURNING lease_generation`,
      [holder, expiresAt.toISOString(), now.toISOString(), requestId]
    );
    if (row === undefined) throw workLeaseLost();
    return { requestId, holder, generation: Number(row.lease_generation), expiresAt };
  }

  async transitionStage(
    lease: WorkLease,
    fromStage: ErasureStage,
    toStage: ErasureStage,
    opts: { inventoryDigest?: string; diagnostic?: string } = {}
  ): Promise<ErasureRequest> {
    const now = this.now().toISOString();
    const [row] = await this.rows(
      `UPDATE ${this.requests} SET stage = $1, inventory_digest = COALESCE($2, inventory_digest), diagnostic = COALESCE($3, diagnostic), completed_at = COALESCE($4::timestamptz, completed_at), updated_at = $5::timestamptz WHERE id = $6::uuid AND stage = $7 AND lease_generation = $8 RETURNING ${REQUEST_COLUMNS}`,
      [toStage, opts.inventoryDigest ?? null, opts.diagnostic ?? null, toStage === 'deleted' ? now : null, now, lease.requestId, fromStage, lease.generation]
    );
    if (row === undefined) throw workLeaseLost();
    return requestOf(row);
  }

  async writeManifestChunks(lease: WorkLease, chunks: readonly ErasureManifestChunk[]): Promise<void> {
    if (chunks.length === 0) return;
    await this.run(async tx => {
      const { rows } = await tx.query(`SELECT lease_generation FROM ${this.requests} WHERE id = $1::uuid`, [lease.requestId]);
      if (Number(rows[0]?.lease_generation) !== lease.generation) throw workLeaseLost();
      await this.insertChunks(tx, lease, chunks, ' ON CONFLICT (request_id, store_kind, chunk_seq) DO NOTHING');
    });
  }

  private async insertChunks(tx: ErasureTransaction, lease: WorkLease, chunks: readonly ErasureManifestChunk[], onConflict = ''): Promise<void> {
    for (const chunk of chunks) {
      await tx.query(
        `INSERT INTO ${this.manifests} (id, request_id, store_kind, chunk_seq, payload, chunk_digest, created_at) VALUES ($1::uuid, $2::uuid, $3, $4, $5::text::jsonb, $6, $7::timestamptz)${onConflict}`,
        [chunk.id, lease.requestId, chunk.storeKind, chunk.chunkSeq, JSON.stringify(chunk.payload), chunk.chunkDigest, chunk.createdAt.toISOString()]
      );
    }
  }

  amendManifest(
    lease: WorkLease,
    stage: ErasureStage,
    chunks: readonly ErasureManifestChunk[],
    amended: { readonly inventoryDigest: string; readonly diagnostic: string }
  ): Promise<ErasureRequest> {
    return this.run(async tx => {
      // The update comes first: it holds the request's row, so no executor
      // purges under the approval this takes back.
      const { rows } = await tx.query(
        `UPDATE ${this.requests} SET inventory_digest = $1, approved_by = NULL, approved_at = NULL, diagnostic = $2, updated_at = $3::timestamptz WHERE id = $4::uuid AND stage = $5 AND lease_generation = $6 RETURNING ${REQUEST_COLUMNS}`,
        [amended.inventoryDigest, amended.diagnostic, this.now().toISOString(), lease.requestId, stage, lease.generation]
      );
      const [row] = rows;
      if (row === undefined) throw workLeaseLost();
      await this.insertChunks(tx, lease, chunks);
      return requestOf(row);
    });
  }

  awaitFenceWriters(lease: WorkLease, tables: readonly string[]): Promise<number> {
    return this.run(async tx => {
      const { rows: requests } = await tx.query(`SELECT fence_writers FROM ${this.requests} WHERE id = $1::uuid AND lease_generation = $2`, [lease.requestId, lease.generation]);
      if (requests[0] === undefined) throw workLeaseLost();
      const recorded = text(requests[0].fence_writers)?.split(' ').filter(writer => writer !== '');
      if (recorded?.length === 0) return 0;
      // A transaction holds the lock its first write of a table takes until
      // it ends, and takes it before the snapshot its fence check reads:
      // every write that passed the fence and has not committed is among
      // these.
      const { rows } = await tx.query(
        `SELECT DISTINCT virtualtransaction AS writer FROM pg_locks WHERE locktype = 'relation' AND granted AND mode IN ('RowExclusiveLock', 'ShareRowExclusiveLock', 'ExclusiveLock', 'AccessExclusiveLock') AND database = (SELECT oid FROM pg_database WHERE datname = current_database()) AND relation IN (SELECT to_regclass(name) FROM unnest($1::text[]) AS name)`,
        [tables.map(ident)]
      );
      const writers = rows.map(row => String(row.writer)).filter(writer => recorded === undefined || recorded.includes(writer));
      await tx.query(`UPDATE ${this.requests} SET fence_writers = $1 WHERE id = $2::uuid AND lease_generation = $3`, [writers.join(' '), lease.requestId, lease.generation]);
      return writers.length;
    });
  }

  async listManifestChunks(requestId: string): Promise<ErasureManifestChunk[]> {
    const rows = await this.rows(
      `SELECT id::text AS id, request_id::text AS request_id, store_kind, chunk_seq, payload, chunk_digest, purged_at, created_at FROM ${this.manifests} WHERE request_id = $1::uuid ORDER BY CASE store_kind WHEN 'bucket' THEN 0 WHEN 'search' THEN 1 WHEN 'memoryStore' THEN 2 WHEN 'db' THEN 3 ELSE 99 END, chunk_seq`,
      [requestId]
    );
    return rows.map(row => ({
      id: String(row.id),
      requestId: String(row.request_id),
      storeKind: String(row.store_kind) as ErasureStoreKind,
      chunkSeq: Number(row.chunk_seq),
      payload: typeof row.payload === 'string' ? JSON.parse(row.payload) : row.payload,
      chunkDigest: String(row.chunk_digest),
      purgedAt: optionalDate(row.purged_at),
      createdAt: date(row.created_at),
    }));
  }

  async markChunkPurged(lease: WorkLease, chunkId: string): Promise<void> {
    const rows = await this.rows(
      `UPDATE ${this.manifests} m SET purged_at = $1::timestamptz FROM ${this.requests} r WHERE m.id = $2::uuid AND m.request_id = r.id AND r.id = $3::uuid AND r.lease_generation = $4 RETURNING m.id`,
      [this.now().toISOString(), chunkId, lease.requestId, lease.generation]
    );
    if (rows.length === 0) throw workLeaseLost();
  }

  async recordDiagnostic(lease: WorkLease, diagnostic: string): Promise<void> {
    await this.rows(`UPDATE ${this.requests} SET diagnostic = $1, updated_at = $2::timestamptz WHERE id = $3::uuid AND lease_generation = $4`, [
      diagnostic,
      this.now().toISOString(),
      lease.requestId,
      lease.generation,
    ]);
  }

  async approveRequest(requestId: string, inventoryDigest: string, approvedBy?: string): Promise<ErasureRequest> {
    const request = await this.known(requestId);
    if (!request.inventoryDigest) throw erasureConflictError('the request has no inventory to approve');
    if (request.inventoryDigest !== inventoryDigest) throw erasureDigestMismatchError();
    if (request.stage === 'approved') return request;
    // A request that stopped after the fence, over an amended manifest, goes
    // on in the stage it stopped in.
    const [row] = await this.rows(
      `UPDATE ${this.requests} SET stage = CASE stage WHEN 'inventoried' THEN 'approved' ELSE stage END, diagnostic = CASE stage WHEN 'inventoried' THEN diagnostic END, approved_by = $1::uuid, approved_at = $2::timestamptz, updated_at = $2::timestamptz WHERE id = $3::uuid AND stage IN ('inventoried', 'fenced', 'purging', 'verifying') AND approved_at IS NULL AND inventory_digest = $4 RETURNING ${REQUEST_COLUMNS}`,
      [approvedBy ?? null, this.now().toISOString(), requestId, inventoryDigest]
    );
    if (row === undefined) throw erasureConflictError(`a request in the stage ${request.stage} is not approved`);
    return requestOf(row);
  }

  async abortRequest(requestId: string): Promise<ErasureRequest> {
    const request = await this.known(requestId);
    if (request.stage === 'aborted') return request;
    const [row] = await this.rows(
      `UPDATE ${this.requests} SET stage = 'aborted', aborted_at = $1::timestamptz, updated_at = $1::timestamptz WHERE id = $2::uuid AND stage IN ('submitted', 'inventoried', 'approved', 'fenced') RETURNING ${REQUEST_COLUMNS}`,
      [this.now().toISOString(), requestId]
    );
    if (row === undefined) throw erasureIrreversibleError();
    return requestOf(row);
  }

  private async known(requestId: string): Promise<ErasureRequest> {
    const request = await this.getRequest(requestId);
    if (request === undefined) throw new ErasureError('not_found', 404, `erasure request ${requestId} not found`);
    return request;
  }

  async snapshotTableKeys(table: ErasureTablePlan, rootId: string): Promise<string[]> {
    const rows = await this.rows(rowsOfRoot(table, `t0.${ident(table.pkColumn ?? 'id')}::text AS key`), [rootId]);
    return rows.map(row => String(row.key));
  }

  async purgeDBChunk(requestId: string, payload: DBChunkPayload, referenceTables: readonly string[], children: readonly ErasureTablePlan[]): Promise<readonly ErasureLateRows[]> {
    if (payload.keys.length === 0) return [];
    const table = ident(payload.tableName);
    const key = `${ident(payload.pkColumn)}::text`;
    const keys = [...payload.keys];
    return this.run(async tx => {
      // The fence the root is under stops every write but the executor's.
      await tx.query("SELECT set_config('app.erasure_bypass', 'on', true)", []);
      if (!payload.retain) {
        // A row written since the listing still names one of these: found
        // under their locks, which a new child's foreign key waits for.
        const late = await this.lateChildren(tx, requestId, payload, children);
        if (late.length > 0) return late;
      }
      const cleared = payload.retain ? [...(payload.clearColumn ? [payload.clearColumn] : []), ...(payload.anonymizeCols ?? [])] : (payload.detachCols ?? []);
      if (cleared.length > 0) {
        await tx.query(`UPDATE ${table} SET ${cleared.map(column => `${ident(column)} = NULL`).join(', ')} WHERE ${key} = ANY($1::text[])`, [keys]);
      }
      if (payload.retain) return [];
      for (const reference of referenceTables) {
        await tx.query(`DELETE FROM ${ident(reference)} WHERE target_table = $1 AND target_key = ANY($2::text[])`, [payload.typeName, keys]);
      }
      await tx.query(`DELETE FROM ${table} WHERE ${key} = ANY($1::text[])`, [keys]);
      // The history goes last: deleting a row writes its delete to it.
      if (payload.versioned) {
        await tx.query(`DELETE FROM ${ident(payload.historyTable || `${payload.tableName}_history`)} WHERE ${key} = ANY($1::text[])`, [keys]);
      }
      return [];
    });
  }

  /**
   * Locks payload's rows and answers the rows of children that name one of
   * them and that the request's manifest does not list. What it lists is gone
   * by now, or the purge detaches it.
   */
  private async lateChildren(tx: ErasureTransaction, requestId: string, payload: DBChunkPayload, children: readonly ErasureTablePlan[]): Promise<ErasureLateRows[]> {
    const late: ErasureLateRows[] = [];
    const parent = ident(payload.tableName);
    const parentKey = ident(payload.pkColumn);
    if (children.length > 0) await tx.query(`SELECT 1 FROM ${parent} WHERE ${parentKey}::text = ANY($1::text[]) FOR UPDATE`, [[...payload.keys]]);
    for (const table of children) {
      const hop = table.path?.[0];
      if (hop === undefined) continue;
      const key = `c.${ident(table.pkColumn ?? 'id')}::text`;
      const { rows } = await tx.query(
        `SELECT ${key} AS key FROM ${ident(table.tableName)} c JOIN ${parent} p ON c.${ident(hop.column)} = p.${ident(hop.parentPkColumn ?? 'id')} WHERE p.${parentKey}::text = ANY($1::text[]) AND NOT EXISTS (SELECT 1 FROM ${this.manifests} m WHERE m.request_id = $2::uuid AND m.store_kind = 'db' AND m.payload->>'tableName' = $3 AND m.payload->'keys' @> to_jsonb(${key})) ORDER BY 1`,
        [[...payload.keys], requestId, table.tableName]
      );
      if (rows.length > 0) late.push({ table, keys: rows.map(row => String(row.key)) });
    }
    return late;
  }
}
