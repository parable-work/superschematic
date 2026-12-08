/*
fixture-graph-tables-api end to end (#1031), run by
TestGeneratedGraphTablesEndToEnd with API_DIR set to the materialized
package, CREATE_SQL to fixture-version-graph-db's Postgres create.sql and
SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to the database. The API's
views are @source of tables the Recipe version graph generates,
PartReleased and RecipeRef, which the database's package declares so a
schema can name them. The generated router reads them through the
generated repositories of fixture-version-graph-db; the rows are the ones
the Recipe graph's facade wrote: a change set's parts, merged with a tag
and released.
*/
import { afterAll, beforeAll, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { Hono } from 'hono';
import type { Principal, RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { pgPool } from '@superschematic/versiongraph/postgres';
import { createOrm } from '@schemas/fixture-version-graph-db-types/orm';
import { RecipeGraph } from '@schemas/fixture-version-graph-db-types/versiongraph';
import type { Part } from '@schemas/fixture-version-graph-db-types';

const apiDir = process.env.API_DIR;
const createSQL = process.env.CREATE_SQL;
const dsn = process.env.SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL;
if (!apiDir || !createSQL || !dsn) throw new Error('API_DIR, CREATE_SQL and SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL are required');
const { buildRouter } = await import(`${apiDir}/router.ts`);

const ann = crypto.randomUUID();

/** Establishes the subject the bearer credential names; no credential, no caller. */
const authenticate = Object.assign(
  async (ctx: RequestContext): Promise<Principal | null> => {
    const header = ctx.headers.get('authorization');
    if (!header?.startsWith('Bearer ')) return null;
    return { subject: header.slice('Bearer '.length), permissions: [] };
  },
  { readsAuthorization: true }
);

const schema = `graph_tables_ts_${process.hrtime.bigint()}`;
let admin: pg.Client;
let pool: pg.Pool;
let graph: RecipeGraph;
let app: Hono;
let recipe: string;
let main: { id: string; version: number };
let sequence: number;

beforeAll(async () => {
  admin = new pg.Client({ connectionString: dsn });
  await admin.connect();
  await admin.query(`CREATE SCHEMA ${schema}`);
  pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 4 });
  await pool.query(readFileSync(createSQL, 'utf8'));
  const orm = createOrm(pool);
  graph = new RecipeGraph(pgPool(pool), { actor: ann });
  app = new Hono();
  app.route('/', buildRouter({}, { authenticate, orm }));
  app.notFound(notFoundHandler());
  app.onError(errorHandler());

  // A recipe with two parts, released.
  recipe = (await createOrm(pool, ann).recipe.createOne({ title: 'Soup' })).id;
  main = await graph.createPrimary(recipe, 'main');
  const draft = await graph.branch(main.id, 'parts');
  const [first, second] = await graph.orderKeys(null, null, 2);
  const part = (heading: string, rank: string) => ({ heading, rank }) as unknown as Part;
  const saved = await graph.save(draft.id, draft.version, { part: { upsert: [part('Chop', first!), part('Simmer', second!)] } });
  await graph.commit(draft.id, saved.ref.version, { message: 'parts' });
  const merged = await graph.merge(draft.id, main.id, main.version, [], { message: 'parts', tag: true });
  sequence = merged.commit!.sequence!;
  await graph.release(recipe, merged.commit!.id, 0);
});

afterAll(async () => {
  await pool?.end();
  await admin?.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
  await admin?.end();
});

/** A GET as ann, or as no one: its status and its JSON. */
async function get(path: string, as: string | null = ann): Promise<{ status: number; body: any }> {
  const response = await app.request(`http://api.example.com/api/${path}`, { headers: as === null ? {} : { authorization: `Bearer ${as}` } });
  return { status: response.status, body: await response.json() };
}

test("a view of a member's released table lists and reads the rows a release wrote", async () => {
  const listed = await get('released-parts');
  expect(listed.status).toBe(200);
  const rows = (listed.body.data.items as { id: string; recipeId: string; entityKey: string; heading: string; rank: string; sequence: number }[])
    .slice()
    .sort((a, b) => (a.rank < b.rank ? -1 : 1));
  expect(rows.map(row => row.heading)).toEqual(['Chop', 'Simmer']);
  // Each row names its root and the sequence of the release that wrote
  // it, and holds no member the view does not list.
  expect(new Set(rows.map(row => row.recipeId)).size).toBe(1);
  expect(rows.map(row => row.sequence)).toEqual([sequence, sequence]);
  expect(Object.keys(rows[0]!).sort()).toEqual(['entityKey', 'heading', 'id', 'rank', 'recipeId', 'sequence']);

  const one = await get(`released-parts/${rows[1]!.id}`);
  expect(one.status).toBe(200);
  expect(one.body.data).toEqual(rows[1]);

  // The routes take the caller their clause names.
  expect((await get('released-parts', null)).status).toBe(401);
  expect((await get(`released-parts/${crypto.randomUUID()}`)).status).toBe(404);
});

test('a view of the ref table reads a ref', async () => {
  const read = await get(`recipe-refs/${main.id}`);
  expect(read.status).toBe(200);
  expect(read.body.data.name).toBe('main');
  expect(read.body.data.parentRefId ?? null).toBeNull();
  // The merge moved the primary line's head to its tagged commit.
  expect(typeof read.body.data.headCommitId).toBe('string');
  expect(Object.keys(read.body.data).sort()).toEqual(expect.arrayContaining(['headCommitId', 'id', 'name', 'rootId']));
});
