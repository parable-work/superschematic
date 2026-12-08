// A merge of two rows of a @tenantScoped table (#923, D147), end to end.
// TestTenantScopedMergeEndToEnd loads fixture-merge-sqlite-db, makes its
// tables a tenant's (a Workspace's), generates the package, applies the
// generated DDL and runs these cases: on bun:sqlite, the generated
// repositories on SQLite (orm-sqlite.ts), where the statements alone keep a
// row to its tenant; on Postgres, the generated repositories as a role
// row-level security holds, and as the test database's own, a superuser no
// policy holds.
//
// A merge folds one row of a tenant into another row of that tenant. A
// merge that names another tenant's row, as the row merged away or as the
// row that stays, is not found, in the words of a key no row holds, and
// writes nothing.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import pg from 'pg';
import { createTestTenantContext, type TenantContext } from '@superschematic/http-runtime';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { NotFoundError } from '@superschematic/http-runtime/postgres';
import { NoTenantError, createOrm, type FixtureMergeSqliteDbOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { alice, database, dsn, type TestDatabase } from './harness';

const ALPHA = '00000000-0000-4000-8000-0000000000a1';
const BETA = '00000000-0000-4000-8000-0000000000b2';

/** A key no Label holds. */
const nowhere = '2aZ9QxW4rT6yU8iO0pL1kJ';

/** What run's rejection says, with key written as <key>. */
async function refusal(run: () => Promise<unknown>, key: string): Promise<string> {
  const error = await run().then(
    () => undefined,
    (thrown: unknown) => thrown
  );
  expect(error).toBeInstanceOf(NotFoundError);
  return (error as Error).message.replaceAll(key, '<key>');
}

/** A tenant merges its own labels, and finds another tenant's not there, as the label merged away or the one that stays. */
async function keptToItsTenant(orm: FixtureMergeSqliteDbOrm, alpha: TenantContext, beta: TenantContext): Promise<void> {
  const inAlpha = orm.inTenant(alpha);
  const inBeta = orm.inTenant(beta);
  const label = async (as: FixtureMergeSqliteDbOrm, name: string): Promise<string> => ((await as.label.createOne({ name } as never)) as any).id;
  const bug = await label(inAlpha, 'bug');
  const defect = await label(inAlpha, 'defect');
  const theirs = await label(inBeta, 'theirs');
  const spare = await label(inBeta, 'spare');

  // Beta folds none of its labels into alpha's, and none of alpha's into
  // its own: each is not found, as a merge that names no row is.
  const merge = (as: FixtureMergeSqliteDbOrm, from: string, into: string) => () => as.label.mergeInto({ from, into } as never);
  expect(await refusal(merge(inBeta, theirs, bug), bug)).toBe(await refusal(merge(inBeta, theirs, nowhere), nowhere));
  expect(await refusal(merge(inBeta, defect, theirs), defect)).toBe(await refusal(merge(inBeta, nowhere, theirs), nowhere));
  // Every label is where it was.
  expect(((await inBeta.label.getOne(theirs as never)) as any).name).toBe('theirs');
  expect(((await inAlpha.label.getOne(bug as never)) as any).name).toBe('bug');
  expect(((await inAlpha.label.getOne(defect as never)) as any).name).toBe('defect');

  // With no tenant a merge is refused before it reads.
  await expect(merge(orm, defect, bug)()).rejects.toBeInstanceOf(NoTenantError);

  // Each tenant folds its own.
  await inAlpha.label.mergeInto({ from: defect, into: bug } as never);
  await expect(inAlpha.label.getOne(defect as never)).rejects.toBeInstanceOf(NotFoundError);
  await inBeta.label.mergeInto({ from: spare, into: theirs } as never);
  await expect(inBeta.label.getOne(spare as never)).rejects.toBeInstanceOf(NotFoundError);
}

describe('bun:sqlite', () => {
  let dir: string;
  let db: SqliteDatabase;

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'tenancy-merge-db-'));
    const file = join(dir, 'labels.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
  });

  afterAll(() => {
    db?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  test("a merge folds a tenant's rows, and finds another tenant's not there, on bun:sqlite", async () => {
    const orm = createSqliteOrm(db, alice) as unknown as FixtureMergeSqliteDbOrm;
    await orm.workspace.createOne({ id: ALPHA, name: 'Alpha' } as never);
    await orm.workspace.createOne({ id: BETA, name: 'Beta' } as never);
    await keptToItsTenant(orm, createTestTenantContext(ALPHA, 'alpha.example.test'), createTestTenantContext(BETA, 'beta.example.test'));
  });
});

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let app: pg.Pool;
  const role = `ts_orm_tenancy_merge_${process.pid}`;
  const alpha = createTestTenantContext(ALPHA, 'alpha.example.test');
  const beta = createTestTenantContext(BETA, 'beta.example.test');

  beforeAll(async () => {
    db = await database('ts_orm_tenancy_merge');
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
    const orm = createOrm(db.pool, alice);
    await orm.workspace.createOne({ id: ALPHA, name: 'Alpha' } as never);
    await orm.workspace.createOne({ id: BETA, name: 'Beta' } as never);
  });

  afterAll(async () => {
    await app?.end();
    if (db) {
      await db.pool.query(`DROP OWNED BY ${role}`);
      await db.pool.query(`DROP ROLE ${role}`);
      await db.drop();
    }
  });

  test("a merge folds a tenant's rows, and finds another tenant's not there, on Postgres", async () => {
    await keptToItsTenant(createOrm(app, alice), alpha, beta);
  });

  // The test database's own role is a superuser, which no policy holds:
  // the repository's statements keep the rows to their tenant by themselves.
  test("a merge folds a tenant's rows, and finds another tenant's not there, on Postgres as a role no policy holds", async () => {
    await keptToItsTenant(createOrm(db.pool, alice), alpha, beta);
  });
});
