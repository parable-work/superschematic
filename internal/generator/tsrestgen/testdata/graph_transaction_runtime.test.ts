/*
A hand-written operation's graph write and table write in one transaction
(#1033), run by TestGeneratedGraphTransactionEndToEnd with API_DIR set to
the materialized package of fixture-graph-api, CREATE_SQL to
fixture-version-graph-db's Postgres create.sql and
SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL to the database. Deps is
built as a server's entrypoint builds it: a pool, the repositories over it,
and the Recipe graph's facade over it. publishNote
(graph_transaction_implementation.ts) retitles a recipe and commits a
note to a change set of its graph in one transaction of the repositories,
the graph running in it through the facade's inTransaction. When both
succeed both are kept; when the table write fails after the graph's commit,
the commit is rolled back with it; and when the graph's write fails after
the table write, the table write is rolled back with it.
*/
import { afterAll, beforeAll, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import pg from 'pg';
import { createLogger } from '@superschematic/http-runtime';
import { pgPool } from '@superschematic/versiongraph/postgres';
import { createOrm } from '@schemas/fixture-version-graph-db-types/orm';
import { RecipeGraph } from '@schemas/fixture-version-graph-db-types/versiongraph';

const apiDir = process.env.API_DIR;
const createSQL = process.env.CREATE_SQL;
const dsn = process.env.SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL;
if (!apiDir || !createSQL || !dsn) throw new Error('API_DIR, CREATE_SQL and SUPERSCHEMATIC_VERSIONGRAPH_TEST_DATABASE_URL are required');
const { publishNote } = await import(`${apiDir}/graph_transaction_implementation.ts`);

const ann = crypto.randomUUID();
const schema = `graph_tx_ts_${process.hrtime.bigint()}`;
let admin: pg.Client;
let pool: pg.Pool;
let deps: { db: pg.Pool; orm: ReturnType<typeof createOrm>; graphs: { recipe: RecipeGraph }; logger: ReturnType<typeof createLogger> };

beforeAll(async () => {
  admin = new pg.Client({ connectionString: dsn });
  await admin.connect();
  await admin.query(`CREATE SCHEMA ${schema}`);
  pool = new pg.Pool({ connectionString: dsn, options: `-c search_path=${schema},public`, max: 4 });
  await pool.query(readFileSync(createSQL, 'utf8'));
  // Deps as the generated entrypoint fills it.
  deps = { db: pool, orm: createOrm(pool), graphs: { recipe: new RecipeGraph(pgPool(pool)) }, logger: createLogger({ api: 'fixture-graph-api' }) };
});

afterAll(async () => {
  await pool?.end();
  await admin?.query(`DROP SCHEMA IF EXISTS ${schema} CASCADE`);
  await admin?.end();
});

/** A recipe with a primary line and a change set of it, made as ann outside any transaction of the test's. */
async function recipeWithDraft(title: string): Promise<{ recipe: string; draft: { id: string; version: number } }> {
  const recipe = (await createOrm(pool, ann).recipe.createOne({ title })).id;
  const graph = deps.graphs.recipe.withActor(ann);
  const main = await graph.createPrimary(recipe, 'main');
  const draft = await graph.branch(main.id, 'draft');
  return { recipe, draft: { id: draft.id, version: draft.version } };
}

/** The rows a repository's findMany found. */
async function rowsOf(found: Promise<unknown>): Promise<unknown[]> {
  const result = await found;
  return Array.isArray(result) ? result : (result as { rows: unknown[] }).rows;
}

/** What the database holds of a recipe and its change set, read outside the transaction. */
async function stored(recipe: string, ref: string) {
  const row = await deps.orm.recipe.getOne(recipe as never);
  const refRow = await deps.orm.recipeRef.getOne(ref as never);
  const commits = await rowsOf(deps.orm.recipeCommit.findMany({ rootId: { eq: recipe as never } }));
  const notes = await rowsOf(deps.orm.note.findMany({ recipeId: { eq: recipe as never } }));
  return { title: row.title, version: refRow._version, head: refRow.headCommitId ?? null, commits: commits.length, notes: notes.length };
}

test('a graph commit and a table write in one transaction are both kept', async () => {
  const { recipe, draft } = await recipeWithDraft('Soup');
  const before = await stored(recipe, draft.id);
  expect(before).toEqual({ title: 'Soup', version: draft.version, head: null, commits: 0, notes: 0 });

  for (const first of ['table', 'graph'] as const) {
    const at = await stored(recipe, draft.id);
    const published = await publishNote(deps, { actor: ann, recipe, title: `Soup, ${first} first`, ref: draft.id, version: at.version, body: `a note, ${first} first`, first });
    const after = await stored(recipe, draft.id);
    expect(after.title).toBe(`Soup, ${first} first`);
    expect(after.version).toBe(published.version);
    expect(after.version).toBeGreaterThan(at.version);
    expect(after.commits).toBe(at.commits + 1);
    expect(after.notes).toBe(at.notes + 1);
    expect((await deps.graphs.recipe.history(draft.id))[0]!.id).toBe(published.commit);
  }
});

test('a table write that fails rolls the graph commit back with it', async () => {
  const { recipe, draft } = await recipeWithDraft('Stew');
  const before = await stored(recipe, draft.id);
  // The graph's save and commit run first and succeed; the table write
  // then names a recipe that is not there.
  const missing = crypto.randomUUID();
  await expect(
    publishNote(deps, { actor: ann, recipe: missing, title: 'Lost', ref: draft.id, version: draft.version, body: 'salt it', first: 'graph' })
  ).rejects.toMatchObject({ name: 'NotFoundError' });
  // No commit, no row of the member, and the ref at the version it had:
  // the graph's writes went with the transaction.
  expect(await stored(recipe, draft.id)).toEqual(before);
  expect(await deps.graphs.recipe.history(draft.id)).toEqual([]);
  expect((await deps.graphs.recipe.compose(draft.id)).note).toEqual([]);
  // The ref takes a write at the version the caller read before.
  const again = await publishNote(deps, { actor: ann, recipe, title: 'Stew, again', ref: draft.id, version: draft.version, body: 'salt it', first: 'graph' });
  expect((await stored(recipe, draft.id)).head).not.toBeNull();
  expect(again.version).toBeGreaterThan(draft.version);
});

test('a graph write that fails rolls the table write back with it', async () => {
  const { recipe, draft } = await recipeWithDraft('Broth');
  const before = await stored(recipe, draft.id);
  // The table write runs first and succeeds; the graph's save is then at a
  // version the ref never had.
  await expect(
    publishNote(deps, { actor: ann, recipe, title: 'Broth, retitled', ref: draft.id, version: draft.version + 7, body: 'skim it', first: 'table' })
  ).rejects.toMatchObject({ code: 'version_conflict' });
  // The title is the one it had: the table write went with the transaction.
  expect(await stored(recipe, draft.id)).toEqual(before);
});
