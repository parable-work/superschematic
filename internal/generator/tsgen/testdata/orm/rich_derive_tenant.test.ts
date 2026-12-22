// A @tenantScoped page's links and words are its tenant's (#1348).
// TestRichDeriveKeepsToATenantEndToEnd makes fixture-rich-derive-db's Page
// a Workspace's and runs these cases on bun:sqlite, on Postgres as a role
// row-level security holds, and on Postgres as the database's own role,
// which no policy holds.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import pg from 'pg';
import { createTestTenantContext } from '@superschematic/http-runtime';
import { DOCUMENT_ROLE, NotFoundError, indexSearch, searchTables, uuidToDb } from '@superschematic/http-runtime/d1';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { createOrm, type FixtureRichDeriveDbOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { alice, database, dsn, type TestDatabase } from './harness';

const ALPHA = '00000000-0000-4000-8000-0000000000a1';
const BETA = '00000000-0000-4000-8000-0000000000b2';
const alpha = createTestTenantContext(ALPHA, 'alpha.example.test');
const beta = createTestTenantContext(BETA, 'beta.example.test');

const linksTo = (...keys: string[]) => ({
  type: 'doc',
  content: [{ type: 'paragraph', content: keys.map(key => ({ type: 'text', text: 'walnut ', marks: [{ type: 'rowLink', attrs: { table: 'Page', key } }] })) }],
});

/**
 * A page of alpha's that names a page of each tenant is a backlink of
 * alpha's alone, and alpha alone finds its words. Each read of references
 * and of the index runs in a transaction, which is where the ORM names its
 * tenant to row-level security.
 */
async function keptToItsTenant(orm: FixtureRichDeriveDbOrm): Promise<void> {
  const within = <T>(tenant: typeof alpha, run: (tx: any) => Promise<T>): Promise<T> => orm.inTenant(tenant).transaction(run as never) as Promise<T>;
  const page = (tenant: typeof alpha, title: string, body: unknown = null) =>
    within(tenant, async tx => (await tx.page.createOne({ title, owner: alice, body })).id as string);
  const ours = await page(alpha, 'Ours');
  const theirs = await page(beta, 'Theirs');
  const from = await page(alpha, 'From', linksTo(ours, theirs));
  const held = () => within(alpha, async tx => (await tx.references.of({ table: 'Page', key: from })).map((reference: any) => reference.to.key));
  const backlinks = (tenant: typeof alpha, key: string) => within(tenant, async tx => (await tx.references.referencedBy({ table: 'Page', key })).items);
  expect(await held()).toEqual([ours]);
  expect(await backlinks(alpha, ours)).toEqual([{ table: 'Page', key: from, via: 'reference', role: DOCUMENT_ROLE }]);
  expect(await backlinks(beta, theirs)).toEqual([]);
  await expect(backlinks(beta, ours)).rejects.toBeInstanceOf(NotFoundError);
  await within(alpha, tx => tx.page.updateOne(from, { body: linksTo(theirs) }));
  expect(await held()).toEqual([]);

  await indexSearch(orm.inTenant(alpha) as never, { sourceTable: 'Page', sourceKey: uuidToDb(from) as string });
  const found = (tenant: typeof alpha) =>
    within(tenant, async tx => (await searchTables(tx, { subject: alice, permissions: [] }, { q: 'walnut' })).items.map(hit => hit.key));
  expect(await found(alpha)).toEqual([from]);
  expect(await found(beta)).toEqual([]);
}

async function workspaces(orm: FixtureRichDeriveDbOrm): Promise<void> {
  const workspace = (orm as unknown as { workspace: { createOne(row: object): Promise<unknown> } }).workspace;
  await workspace.createOne({ id: ALPHA, name: 'Alpha' });
  await workspace.createOne({ id: BETA, name: 'Beta' });
}

describe('bun:sqlite', () => {
  let dir: string;
  let db: SqliteDatabase;

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'rich-derive-tenant-'));
    const file = join(dir, 'pages.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
  });

  afterAll(() => {
    db?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  test("a page's links and words are its tenant's, on bun:sqlite", async () => {
    const orm = createSqliteOrm(db, alice) as unknown as FixtureRichDeriveDbOrm;
    await workspaces(orm);
    await keptToItsTenant(orm);
  });
});

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let app: pg.Pool;
  const role = `ts_rich_derive_tenant_${process.pid}`;

  beforeAll(async () => {
    db = await database('ts_rich_derive_tenant');
    // A role that is no superuser and does not bypass row-level security,
    // as an application's is: the tables' policies hold it.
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

  test("a page's links and words are its tenant's, on Postgres", async () => {
    await keptToItsTenant(createOrm(app, alice));
  });

  test("a page's links and words are its tenant's, on Postgres as a role no policy holds", async () => {
    await db.pool.query('DELETE FROM search_index');
    await keptToItsTenant(createOrm(db.pool, alice));
  });
});
