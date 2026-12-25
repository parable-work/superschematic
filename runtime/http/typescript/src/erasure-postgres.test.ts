import { expect, test } from 'bun:test';
import { ErasureExecutor, type ErasureRootConfig, type ErasureRootRef, type ErasureTablePlan } from './erasure';
import { PostgresErasureStore } from './erasure-postgres';
import { connectPostgres } from './postgres';

/** The variable that names a Postgres the store runs against; the test is skipped without it. */
const dsn = process.env.SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL ?? '';

const TABLES = `CREATE TABLE workspace (id UUID PRIMARY KEY, name TEXT NOT NULL, lead_id UUID);
CREATE TABLE task (task_id UUID PRIMARY KEY, workspace_id UUID NOT NULL REFERENCES workspace(id));
ALTER TABLE workspace ADD FOREIGN KEY (lead_id) REFERENCES task(task_id);
CREATE TABLE step (id UUID PRIMARY KEY, task_id UUID NOT NULL REFERENCES task(task_id));
CREATE TABLE step_history (history_id SERIAL PRIMARY KEY, id UUID NOT NULL);
CREATE TABLE receipt (id UUID PRIMARY KEY, workspace_id UUID REFERENCES workspace(id), payer TEXT);
CREATE TABLE link (target_table TEXT NOT NULL, target_key TEXT NOT NULL);
CREATE TYPE erasure_stage AS ENUM ('submitted', 'inventoried', 'approved', 'fenced', 'drained', 'purging', 'verifying', 'deleted', 'aborted');
CREATE TABLE erasure_request (
  id UUID PRIMARY KEY, root_type TEXT NOT NULL, root_id UUID NOT NULL, stage erasure_stage NOT NULL,
  requested_by UUID, mediating_actor UUID, inventory_digest TEXT, approved_by UUID, approved_at TIMESTAMPTZ,
  lease_holder TEXT, lease_generation BIGINT NOT NULL, lease_expires_at TIMESTAMPTZ, diagnostic TEXT, fence_writers TEXT,
  created_at TIMESTAMPTZ NOT NULL, updated_at TIMESTAMPTZ NOT NULL, aborted_at TIMESTAMPTZ, completed_at TIMESTAMPTZ);
CREATE UNIQUE INDEX one_active_erasure ON erasure_request (root_type, root_id) WHERE stage NOT IN ('aborted', 'deleted');
CREATE TABLE erasure_manifest_chunk (
  id UUID PRIMARY KEY, request_id UUID NOT NULL REFERENCES erasure_request(id), store_kind TEXT NOT NULL, chunk_seq BIGINT NOT NULL,
  payload JSONB NOT NULL, chunk_digest TEXT NOT NULL, purged_at TIMESTAMPTZ, created_at TIMESTAMPTZ NOT NULL,
  UNIQUE (request_id, store_kind, chunk_seq));
CREATE TABLE serving_write_lease (
  id UUID PRIMARY KEY, root_type TEXT NOT NULL, root_id UUID NOT NULL, operation TEXT NOT NULL, holder TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL, released_at TIMESTAMPTZ, created_at TIMESTAMPTZ NOT NULL);
CREATE FUNCTION fence() RETURNS trigger AS $fence$ BEGIN
  IF current_setting('app.erasure_bypass', true) IS DISTINCT FROM 'on' AND EXISTS (SELECT 1 FROM erasure_request WHERE stage IN ('fenced', 'drained', 'purging', 'verifying')) THEN
    RAISE EXCEPTION 'root_fenced' USING ERRCODE = 'SSE01';
  END IF;
  IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
  RETURN NEW;
END $fence$ LANGUAGE plpgsql;
CREATE TRIGGER step_fence BEFORE INSERT OR UPDATE OR DELETE ON step FOR EACH ROW EXECUTE FUNCTION fence();`;

const owner = { column: 'workspace_id', parentTable: 'workspace' };

/** A workspace whose lead is a task of its own, so its rows make a cycle, which letting go of the lead breaks. */
const workspace: ErasureRootConfig = {
  rootType: 'Workspace',
  approval: 'required',
  settleDelaySeconds: 0,
  maxChunkSize: 1,
  referenceTables: ['link'],
  tables: [
    { typeName: 'Workspace', tableName: 'workspace', retain: true, clearColumn: 'lead_id' },
    { typeName: 'Receipt', tableName: 'receipt', path: [owner], retain: true, anonymizeCols: ['payer'] },
    { typeName: 'Step', tableName: 'step', path: [{ column: 'task_id', parentTable: 'task', parentPkColumn: 'task_id' }, owner], versioned: true },
    { typeName: 'Task', tableName: 'task', pkColumn: 'task_id', path: [owner] },
    { typeName: 'Workspace', tableName: 'workspace' },
  ] satisfies ErasureTablePlan[],
};

type Pool = Awaited<ReturnType<typeof connectPostgres>>;

interface Fixture {
  readonly pool: Pool;
  readonly count: (from: string) => Promise<number>;
  /** The store over the database, on the clock now. */
  readonly store: (now?: () => Date) => PostgresErasureStore;
  /** Two workspaces, each with a row in every table: the one to erase, and the one to keep. */
  readonly erased: string;
  readonly kept: string;
}

/** Runs fn over a schema of its own, which goes with it. */
async function onPostgres(fn: (fixture: Fixture) => Promise<void>): Promise<void> {
  const schema = `erasure_${crypto.randomUUID().replaceAll('-', '')}`;
  const pool = await connectPostgres({ url: dsn }, { pool: { max: 3, options: `-c search_path=${schema}` } });
  const transaction = async <T>(fn: (tx: { query: typeof pool.query }) => Promise<T>): Promise<T> => {
    const client = await pool.connect();
    try {
      await client.query('BEGIN');
      const value = await fn(client as never);
      await client.query('COMMIT');
      return value;
    } catch (error) {
      await client.query('ROLLBACK');
      throw error;
    } finally {
      client.release();
    }
  };
  const count = async (from: string): Promise<number> => (await pool.query(`SELECT count(*)::int AS n FROM ${from}`)).rows[0].n;
  try {
    await pool.query(`CREATE SCHEMA ${schema}`);
    await pool.query(TABLES);
    const [erased, kept] = [crypto.randomUUID(), crypto.randomUUID()];
    for (const root of [erased, kept]) {
      await pool.query(`INSERT INTO workspace VALUES ('${root}', 'w');
        INSERT INTO task VALUES ('${root}', '${root}');
        UPDATE workspace SET lead_id = '${root}' WHERE id = '${root}';
        INSERT INTO step VALUES ('${root}', '${root}');
        INSERT INTO step_history (id) VALUES ('${root}');
        INSERT INTO receipt VALUES ('${root}', '${root}', 'Ada');
        INSERT INTO link VALUES ('Task', '${root}'), ('Other', '${root}')`);
    }
    const store = (now?: () => Date): PostgresErasureStore =>
      new PostgresErasureStore(
        { asSystem: () => ({ transaction }) },
        { requests: 'erasure_request', manifests: 'erasure_manifest_chunk', servingLeases: 'serving_write_lease' },
        { now }
      );
    await fn({ pool, count, store, erased, kept });
  } finally {
    await pool.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
    await pool.end();
  }
}

test.skipIf(dsn === '')('PostgresErasureStore leases, fences and purges', () =>
  onPostgres(async ({ pool, count, store: open, erased }) => {
    const store = open();
    const executor = new ErasureExecutor(store, [workspace]);
    const root: ErasureRootRef = { rootType: 'Workspace', rootId: erased };

    // One request holds a root; the same one again is the one it made.
    const request = crypto.randomUUID();
    expect((await executor.submit(request, root)).created).toBe(true);
    expect((await executor.submit(request, root)).created).toBe(false);
    await expect(executor.submit(crypto.randomUUID(), root)).rejects.toMatchObject({ status: 409, code: 'conflict' });

    // Another holder's work lease keeps the executor off the request until
    // it runs out, after which its generation is over.
    const stale = await store.claimWorkLease(request, 'other', 300);
    await expect(executor.advanceAll(request)).rejects.toMatchObject({ status: 409, code: 'conflict' });
    await new Promise(resolve => setTimeout(resolve, 320));
    const { request: inventoried } = await executor.advanceAll(request);
    expect(inventoried.stage).toBe('inventoried');
    await expect(store.transitionStage(stale, 'inventoried', 'approved')).rejects.toMatchObject({ code: 'conflict' });
    await executor.approve(request, inventoried.inventoryDigest!);

    // A serving write under way holds the fenced root back, and no other
    // starts.
    const lease = await store.acquireServingLease(root, 'put', 'replica', 30_000);
    expect((await store.renewServingLease(lease.id, root, 60_000)).getTime()).toBeGreaterThan(lease.expiresAt.getTime());
    expect(await store.isServingLeaseAlive(lease.id, root)).toBe(true);
    const waiting = await executor.advanceAll(request);
    expect(waiting).toMatchObject({ waitingDrain: true, activeLeases: 1, request: { stage: 'fenced' } });
    expect(await store.isRootFenced(root)).toBe(true);
    await expect(store.acquireServingLease(root, 'put', 'replica', 30_000)).rejects.toMatchObject({ status: 403, code: 'root_fenced' });
    await expect(pool.query(`UPDATE step SET id = id WHERE id = '${erased}'`)).rejects.toMatchObject({ code: 'SSE01' });
    await store.releaseServingLease(lease.id);

    const { request: deleted } = await executor.advanceAll(request);
    expect(deleted.stage).toBe('deleted');
    expect(deleted.completedAt).toBeInstanceOf(Date);
    await expect(executor.abort(request)).rejects.toMatchObject({ code: 'erasure_irreversible' });
    await expect(store.renewServingLease(lease.id, root, 60_000)).rejects.toMatchObject({ code: 'serving_lease_lost' });

    for (const table of ['workspace', 'task', 'step', 'step_history']) expect([table, await count(table)]).toEqual([table, 1]);
    expect(await count(`link WHERE target_key = '${erased}'`)).toBe(1);
    expect(await count('link')).toBe(3);
    expect(await count('receipt WHERE workspace_id IS NULL AND payer IS NULL')).toBe(1);
    expect(await count('receipt')).toBe(2);
  }));

test.skipIf(dsn === '')('a drain answers while the settle delay runs, and does not start it again', () =>
  onPostgres(async ({ store, erased }) => {
    let time = Date.now();
    const now = () => new Date(time);
    const executor = new ErasureExecutor(store(now), [{ ...workspace, approval: 'owner-automatic', settleDelaySeconds: 30 }], { now });
    const request = crypto.randomUUID();
    await executor.submit(request, { rootType: 'Workspace', rootId: erased });
    for (const [after, stage] of [[0, 'verifying'], [20_000, 'verifying'], [10_000, 'deleted']] as const) {
      time += after;
      const drained = await executor.advanceAll(request);
      expect([after, drained.request.stage, drained.waitingSettle ?? false]).toEqual([after, stage, stage === 'verifying']);
    }
  }));

/** An erasure of the fixture's first workspace, its files in a set, taken to its first approval. */
async function approved({ store, erased }: Fixture, approval: 'required' | 'owner-automatic' = 'required') {
  const objects = new Set([`workspace/${erased}/listed`]);
  const executor = new ErasureExecutor(store(), [{ ...workspace, approval }], {
    objects: {
      listObjects: async (_root, prefix) => [...objects].filter(key => key.startsWith(prefix)),
      deleteObjects: async (_root, keys) => keys.forEach(key => objects.delete(key)),
    },
  });
  const request = crypto.randomUUID();
  await executor.submit(request, { rootType: 'Workspace', rootId: erased });
  const { request: inventoried } = await executor.step(request);
  const first = inventoried.inventoryDigest!;
  /** Drains and expects a stop in stage for the approval of a new inventory, which lists key; approves it. */
  const reapproves = async (stage: string, key: string): Promise<void> => {
    const stopped = await executor.advanceAll(request);
    expect(stopped).toMatchObject({ waitingApproval: true, request: { stage } });
    expect(stopped.request.approvedAt).toBeUndefined();
    await expect(executor.approve(request, first)).rejects.toMatchObject({ code: 'digest_mismatch' });
    const { chunks, inventoryDigest } = await executor.inventory(request);
    expect(JSON.stringify(chunks)).toContain(key);
    expect((await executor.advanceAll(request)).request.inventoryDigest).toBe(inventoryDigest!);
    expect(await executor.approve(request, inventoryDigest!)).toMatchObject({ stage, approvedAt: expect.any(Date) });
  };
  const deletes = async (): Promise<void> => {
    expect((await executor.advanceAll(request)).request.stage).toBe('deleted');
    expect([...objects]).toEqual([]);
  };
  return { executor, request, objects, first, approve: () => executor.approve(request, first), reapproves, deletes };
}

test.skipIf(dsn === '')('rows and objects written after the inventory need an approval of their own', () =>
  onPostgres(async fixture => {
    const { pool, count, erased } = fixture;
    const { objects, approve, reapproves, deletes } = await approved(fixture);
    const [task, receipt] = [crypto.randomUUID(), crypto.randomUUID()];
    await pool.query(`INSERT INTO task VALUES ('${task}', '${erased}'); INSERT INTO receipt VALUES ('${receipt}', '${erased}', 'Late')`);
    objects.add(`workspace/${erased}/late`);
    await approve();
    await reapproves('fenced', task);
    expect([await count(`task WHERE workspace_id = '${erased}'`), objects.size]).toEqual([2, 2]);
    await deletes();
    expect(await count(`receipt WHERE id = '${receipt}' AND workspace_id IS NULL AND payer IS NULL`)).toBe(1);
    expect(await count('task')).toBe(1);
  }));

test.skipIf(dsn === '')('a root its owner approves takes late rows under a new digest', () =>
  onPostgres(async fixture => {
    const { executor, request, first, deletes } = await approved(fixture, 'owner-automatic');
    await fixture.pool.query(`INSERT INTO task VALUES ('${crypto.randomUUID()}', '${fixture.erased}')`);
    await deletes();
    expect((await executor.status(request)).inventoryDigest).not.toBe(first);
  }));

for (const level of ['READ COMMITTED', 'REPEATABLE READ']) {
  test.skipIf(dsn === '')(`a drain waits for a ${level} transaction that wrote before the fence`, () =>
    onPostgres(async fixture => {
      const { pool, erased } = fixture;
      const { executor, request, approve, reapproves, deletes } = await approved(fixture);
      const task = crypto.randomUUID();
      const writer = await pool.connect();
      try {
        await writer.query(`BEGIN ISOLATION LEVEL ${level}`);
        await writer.query(`INSERT INTO task VALUES ('${task}', '${erased}')`);
        await approve();
        for (let i = 0; i < 2; i++) {
          expect(await executor.advanceAll(request)).toMatchObject({ waitingDrain: true, openWriters: 1, request: { stage: 'fenced' } });
        }
        await writer.query('COMMIT');
      } finally {
        writer.release();
      }
      await reapproves('fenced', task);
      await deletes();
    }));
}

test.skipIf(dsn === '')('a purge does not cascade to a row nobody approved', () =>
  onPostgres(async fixture => {
    const { pool, count, erased } = fixture;
    await pool.query('ALTER TABLE task DROP CONSTRAINT task_workspace_id_fkey, ADD FOREIGN KEY (workspace_id) REFERENCES workspace(id) ON DELETE CASCADE');
    const { executor, request, approve, reapproves, deletes } = await approved(fixture);
    await approve();
    for (const stage of ['fenced', 'drained']) expect((await executor.step(request)).request.stage).toBe(stage as never);
    const task = crypto.randomUUID();
    await pool.query(`INSERT INTO task VALUES ('${task}', '${erased}')`);
    await reapproves('purging', task);
    expect(await count(`task WHERE task_id = '${task}'`)).toBe(1);
    await deletes();
    expect(await count('task')).toBe(1);
  }));

test.skipIf(dsn === '')('verifying asks for an approval of an object uploaded late', () =>
  onPostgres(async fixture => {
    const { erased } = fixture;
    const { executor, request, objects, approve, reapproves, deletes } = await approved(fixture);
    await approve();
    for (const stage of ['fenced', 'drained', 'verifying']) expect((await executor.step(request)).request.stage).toBe(stage as never);
    objects.add(`workspace/${erased}/late`).add(`workspace/${erased}/listed`);
    await reapproves('verifying', `workspace/${erased}/late`);
    expect([...objects]).toEqual([`workspace/${erased}/late`]);
    expect((await executor.advanceAll(request)).waitingSettle ?? false).toBe(false);
    await deletes();
  }));
