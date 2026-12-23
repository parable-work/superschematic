// What the runtime reads across a tenant's tables by statements of its own,
// orm.references (D154) and searchTables (D155), end to end.
// TestTenantScopedRowFeaturesEndToEnd generates app-db, whose Project is a
// Workspace's, is searched by its title and references Task, applies the
// generated DDL and runs these cases: on bun:sqlite, and on Postgres as a
// role that is no superuser, which row-level security holds, and as the
// test database's own, a superuser no policy holds.
//
// Row-level security shows a statement the rows of the tenant its
// transaction names, and none when it names no tenant. So each of these
// statements, run outside orm.transaction, names it, as a repository's read
// does.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import pg from 'pg';
import { createTestTenantContext, withTenant } from '@superschematic/http-runtime';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { indexSearch, reindexSearch, searchTables, uuidToDb, type SearchEmbeddings } from '@superschematic/http-runtime/postgres';
import { createOrm, type AppDbOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { alice, database, dsn, recording, type TestDatabase } from './harness';

const alpha = createTestTenantContext('00000000-0000-4000-8000-0000000000a1', 'alpha.example.test');
const beta = createTestTenantContext('00000000-0000-4000-8000-0000000000b2', 'beta.example.test');

async function workspaces(orm: AppDbOrm): Promise<void> {
  await orm.workspace.createOne({ id: alpha.tenantId, domain: alpha.host, name: 'Alpha' } as never);
  await orm.workspace.createOne({ id: beta.tenantId, domain: beta.host, name: 'Beta' } as never);
}

/** A project of the tenant titled title, and a task of it the project references. */
async function projectOf(orm: AppDbOrm, slug: string, title: string): Promise<{ project: string; task: string }> {
  const project = ((await orm.project.createOne({ slug, title } as never)) as any).id as string;
  const task = ((await orm.task.createOne({ projectId: project, title: `${title}'s task` } as never)) as any).id as string;
  await orm.references.add({ from: { table: 'Project', key: project }, to: { table: 'Task', key: task }, role: 'tracks' });
  return { project, task };
}

const search = async (orm: AppDbOrm): Promise<string[]> => (await searchTables(orm, { subject: alice, permissions: [] }, { q: 'harbour' })).items.map(hit => hit.key);

/** Each tenant's references and search answer its own rows, bound to the ORM or ambient, in a transaction or out of one. */
async function keptToItsTenant(orm: AppDbOrm): Promise<void> {
  const inAlpha = orm.inTenant(alpha);
  const inBeta = orm.inTenant(beta);
  const ours = await projectOf(inAlpha, 'harbour', 'Harbour lights');
  const theirs = await projectOf(inBeta, 'harbour', 'Harbour bridge');
  for (const [as, { project }] of [[inAlpha, ours], [inBeta, theirs]] as const) await indexSearch(as, { sourceTable: 'Project', sourceKey: uuidToDb(project) });

  for (const [as, tenant, own, other] of [
    [inAlpha, alpha, ours, theirs],
    [inBeta, beta, theirs, ours],
  ] as const) {
    const reads = async (db: AppDbOrm) => ({
      of: (await db.references.of({ table: 'Project', key: own.project })).map(r => [r.to.table, r.to.key, r.role]),
      by: (await db.references.referencedBy({ table: 'Task', key: own.task })).items.map(b => [b.table, b.key]),
      found: await search(db),
    });
    const want = { of: [['Task', own.task, 'tracks']], by: [['Project', own.project]], found: [own.project] };
    expect(await reads(as)).toEqual(want);
    expect(await withTenant(tenant, () => reads(orm))).toEqual(want);
    expect(await as.transaction(tx => reads(tx as unknown as AppDbOrm))).toEqual(want);
    // Another tenant's row is none of its own.
    await expect(as.references.of({ table: 'Project', key: other.project })).rejects.toThrow();
  }
}

describe('bun:sqlite', () => {
  let dir: string;
  let db: SqliteDatabase;

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'tenancy-rowfeatures-db-'));
    const file = join(dir, 'app.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
  });

  afterAll(() => {
    db?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  test('references and search answer the rows of the tenant alone, on bun:sqlite', async () => {
    const orm = createSqliteOrm(db, alice) as unknown as AppDbOrm;
    await workspaces(orm);
    await keptToItsTenant(orm);
  });
});

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let app: pg.Pool;
  const role = `ts_orm_tenancy_rowfeatures_${process.pid}`;

  beforeAll(async () => {
    db = await database('ts_orm_tenancy_rowfeatures');
    await db.pool.query(`CREATE ROLE ${role} LOGIN PASSWORD 'tenancy' NOSUPERUSER NOBYPASSRLS`);
    await db.pool.query(`GRANT USAGE ON SCHEMA ${db.schema} TO ${role}`);
    await db.pool.query(`GRANT ALL ON ALL TABLES IN SCHEMA ${db.schema} TO ${role}`);
    await db.pool.query(`GRANT ALL ON ALL SEQUENCES IN SCHEMA ${db.schema} TO ${role}`);
    const url = new URL(dsn);
    url.username = role;
    url.password = 'tenancy';
    app = new pg.Pool({ connectionString: url.toString(), options: `-c search_path=${db.schema},public`, max: 4 });
    await workspaces(createOrm(db.pool, alice));
  });

  afterAll(async () => {
    await app?.end();
    if (db) {
      await db.pool.query(`DROP OWNED BY ${role}`);
      await db.pool.query(`DROP ROLE ${role}`);
      await db.drop();
    }
  });

  const cleared = async () => {
    await db.pool.query('DELETE FROM project');
    await db.pool.query('DELETE FROM search_index');
  };

  test('references and search outside a transaction answer the rows of the tenant alone, on Postgres', async () => {
    await cleared();
    await keptToItsTenant(createOrm(app, alice));
  });

  test('references and search outside a transaction answer the rows of the tenant alone, on Postgres as a role no policy holds', async () => {
    await cleared();
    await keptToItsTenant(createOrm(db.pool, alice));
  });

  test('a reindex reads the rows row-level security holds, and an embedding is written, on Postgres', async () => {
    await cleared();
    const { pool, statements } = recording(app);
    const orm = createOrm(pool, alice);
    const { project } = await projectOf(orm.inTenant(alpha), 'quay', 'Harbour quay');
    await projectOf(orm.inTenant(beta), 'quay', 'Harbour wall');
    const embeddings: SearchEmbeddings = { model: 'unit', embed: async texts => texts.map(() => [1, 0]) };
    expect(await reindexSearch(orm.inTenant(alpha), { embeddings })).toBe(1);
    const indexed = async () => (await db.pool.query('SELECT count(*)::int AS n, count(embedding)::int AS embedded FROM search_index')).rows[0];
    expect(await indexed()).toEqual({ n: 1, embedded: 1 });
    // By a vector alone, too.
    const near = await searchTables(orm.inTenant(alpha), null, { q: '', vector: [1, 0] }, { embeddings });
    expect(near.items.map(hit => hit.key)).toEqual([project]);
    // As the system, every tenant's rows.
    expect(await reindexSearch(orm, { embeddings })).toBe(2);
    expect(await indexed()).toEqual({ n: 2, embedded: 2 });
    // The setting is the transaction's, so a connection goes back without it.
    expect(statements.filter(text => text.includes('set_config')).every(text => text.endsWith(', true)'))).toBe(true);
    expect((await app.query("SELECT current_setting('app.tenant_id', true) AS t")).rows[0].t || null).toBeNull();
  });
});
