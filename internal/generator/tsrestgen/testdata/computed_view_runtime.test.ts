/*
fixture-steps-view-api's computed members end to end (#812), run by
TestGeneratedComputedViewEndToEnd with API_DIR set to the materialized
package, CREATE_SQL to fixture-steps-db's Postgres create.sql and
SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to the database. The generated
router serves the API over the generated repositories of fixture-steps-db
(createOrm) and the behaviors' core, in a schema of the test's own, with an
authenticator that reads `Authorization: Bearer <subject>` and establishes
that subject. Each call is a request to the app.

BatchView's progress is @computed("rollups.values"): the values of the
Rollups Batch implements, which the core counts at each read from the
steps that point at the batch. StepView's blocked is
@computed("dependencies.blocked"). No column holds either: a read and a
list fill each from its use's view, read through the core as the caller.
BatchActions' route of the rollups' view answers the same values (#1008).
*/
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono } from 'hono';
import type { Principal, RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { createOrm } from '@schemas/fixture-steps-db-types/orm';

const apiDir = process.env.API_DIR;
const createSQL = process.env.CREATE_SQL;
const dsn = process.env.SUPERSCHEMATIC_RULES_TEST_DATABASE_URL;
if (!apiDir || !createSQL || !dsn) throw new Error('API_DIR, CREATE_SQL and SUPERSCHEMATIC_RULES_TEST_DATABASE_URL are required');
const { buildRouter, tableOperations } = await import(`${apiDir}/router.ts`);

/** Establishes the subject the bearer credential names; no credential, no caller. */
const authenticate = Object.assign(
  async (ctx: RequestContext): Promise<Principal | null> => {
    const header = ctx.headers.get('authorization');
    if (!header?.startsWith('Bearer ')) return null;
    return { subject: header.slice('Bearer '.length), permissions: [] };
  },
  { readsAuthorization: true }
);

const schema = `computed_view_ts_${process.hrtime.bigint()}`;
let admin: pg.Client;
let pool: pg.Pool;
let orm: ReturnType<typeof createOrm>;
let app: Hono;

beforeAll(async () => {
  admin = new pg.Client({ connectionString: dsn });
  await admin.connect();
  await admin.query(`CREATE SCHEMA ${schema}`);
  pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 4 });
  await pool.query(readFileSync(createSQL, 'utf8'));
  orm = createOrm(pool);
  app = new Hono();
  app.route('/', buildRouter({}, { authenticate, orm }));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());
});

afterAll(async () => {
  await pool?.end();
  await admin?.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
  await admin?.end();
});

/** Calls the app as sam. */
async function call(method: string, path: string, body?: unknown): Promise<{ status: number; body: any }> {
  const response = await app.request(`/api${path}`, {
    method,
    headers: { authorization: 'Bearer sam', ...(body === undefined ? {} : { 'content-type': 'application/json' }) },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  });
  return { status: response.status, body: await response.json() };
}

/** A new batch of a title, as the API answers it. */
async function batch(title: string): Promise<any> {
  const created = await call('POST', '/batches', { title });
  expect(created.status).toBe(200);
  return created.body.data;
}

/** A new step of the batch, as the API answers it. */
async function step(batchId: string, title: string, estimate: number | null = null): Promise<any> {
  const created = await call('POST', `/batches/${batchId}/steps`, { title, estimate });
  expect(created.status).toBe(200);
  return created.body.data;
}

/** Moves a step to a state as sam, through its Workflow. */
const move = (id: string, to: string) => orm.step.status.transition(id as never, { to: to as never }, { caller: { subject: 'sam', permissions: [] } });

describe('a view member a behavior computes at a read', () => {
  test("a read fills a batch's progress from its rollups, counted at the read", async () => {
    expect(tableOperations.getBatch).toEqual({ kind: 'read', type: 'Batch', repository: 'batch', key: 'id', view: ['id', 'title', 'status', 'progress'], computed: { progress: 'rollups.values' } });
    const made = await batch('Read');
    const a = await step(made.id, 'a', 3);
    await step(made.id, 'b', 5);
    await move(a.id, 'doing');
    await move(a.id, 'done');

    const read = await call('GET', `/batches/${made.id}`);
    expect(read.status).toBe(200);
    expect(Object.keys(read.body.data)).toEqual(['id', 'title', 'status', 'progress']);
    expect(read.body.data).toMatchObject({ id: made.id, title: 'Read', status: 'running' });
    expect(read.body.data.progress).toEqual({ steps: 2, byStatus: { done: 1, todo: 1 }, estimate: 8, done: false, anyFailed: false });
    // The repository's view answers the same values, as a read's caller.
    expect((await orm.batch.rollups.view(made.id as never)).values).toEqual(read.body.data.progress);
    // A key that holds no batch is the read's 404, as any read's.
    expect((await call('GET', '/batches/00000000-0000-4000-8000-000000000000')).status).toBe(404);
  });

  test('a list reads each row\'s progress', async () => {
    const first = await batch('Listed one');
    const second = await batch('Listed two');
    await step(second.id, 'only');
    const listed = await call('GET', '/batches?limit=100');
    expect(listed.status).toBe(200);
    const byId = new Map<string, any>(listed.body.data.items.map((item: any) => [item.id, item]));
    expect(byId.get(first.id)?.progress).toMatchObject({ steps: 0, byStatus: {}, estimate: 0 });
    expect(byId.get(second.id)?.progress).toMatchObject({ steps: 1, byStatus: { todo: 1 } });
  });

  test('a create and a delete answer the progress of the row as it is and as it was', async () => {
    const made = await batch('Short-lived');
    expect(made.progress).toMatchObject({ steps: 0, byStatus: {}, estimate: 0, done: true, anyFailed: false });
    const deleted = await call('DELETE', `/batches/${made.id}`);
    expect(deleted.status).toBe(200);
    expect(deleted.body.data).toMatchObject({ id: made.id, progress: { steps: 0 } });
    expect((await call('GET', `/batches/${made.id}`)).status).toBe(404);
  });

  test("a step's blocked is its Dependencies' view", async () => {
    expect(tableOperations.getStep).toMatchObject({ computed: { blocked: 'dependencies.blocked' } });
    const made = await batch('Blocked');
    const first = await step(made.id, 'first');
    const second = await step(made.id, 'second');
    expect(second.blocked).toBe(false);
    await orm.step.dependencies.addBlocker(second.id as never, { id: first.id }, { caller: { subject: 'sam', permissions: [] } });
    expect((await call('GET', `/steps/${second.id}`)).body.data).toMatchObject({ id: second.id, batchId: made.id, blocked: true });
    await move(first.id, 'doing');
    await move(first.id, 'done');
    expect((await call('GET', `/steps/${second.id}`)).body.data.blocked).toBe(false);
  });

  test("a batch's rollups view answers the values its progress holds", async () => {
    // The view a @behaviorOperations set serves for a use that computes a
    // value at a read (#1008).
    const made = await batch('Viewed');
    const a = await step(made.id, 'a', 2);
    await step(made.id, 'b');
    await move(a.id, 'doing');
    await move(a.id, 'failed');
    const view = await call('GET', `/batch/${made.id}/rollups/view`);
    expect(view.status).toBe(200);
    expect(view.body.data).toEqual({ values: { steps: 2, byStatus: { failed: 1, todo: 1 }, estimate: 2, done: false, anyFailed: true } });
    expect((await call('GET', `/batches/${made.id}`)).body.data.progress).toEqual(view.body.data.values);
    expect((await call('GET', '/batch/00000000-0000-4000-8000-000000000000/rollups/view')).status).toBe(404);
  });

  test('a step deleted leaves the count', async () => {
    // The core counts the steps the host reads at the read, so a step
    // deleted since the last read is gone from the next.
    const made = await batch('Fewer');
    await step(made.id, 'kept');
    const gone = await step(made.id, 'gone');
    await orm.step.deleteOne(gone.id as never);
    expect((await call('GET', `/batches/${made.id}`)).body.data.progress).toMatchObject({ steps: 1, byStatus: { todo: 1 } });
  });
});
