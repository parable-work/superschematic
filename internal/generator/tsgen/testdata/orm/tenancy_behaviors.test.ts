// A @tenantScoped table that composes behaviors (#923, D103), end to end.
// TestTenantScopedBehaviorsEndToEnd loads fixture-workflow-db, makes its
// Order a tenant's (a Workspace's), generates the package, applies the
// generated DDL and runs these cases: on bun:sqlite, the generated
// repositories on SQLite (orm-sqlite.ts), where the statements alone keep a
// row to its tenant; on Postgres, the generated repositories as a role that
// is no superuser, which row-level security holds too, and as the test
// database's own, a superuser no policy holds.
//
// A row is its tenant's: a behavior's operation, an update and a delete of
// it through the behaviors' core answer the tenant it is in, and for any
// other tenant it is not found, in the words of a key no row holds, and
// nothing is written. With no tenant, each is NoTenantError, as a read is.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import pg from 'pg';
import { behaviorOperation, createTestTenantContext, HttpProblem, type TenantContext } from '@superschematic/http-runtime';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { NotFoundError } from '@superschematic/http-runtime/postgres';
import { NoTenantError, createOrm, type FixtureWorkflowDbOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { alice, database, dsn, type TestDatabase } from './harness';

const ALPHA = '00000000-0000-4000-8000-0000000000a1';
const BETA = '00000000-0000-4000-8000-0000000000b2';

/** A key no Order holds. */
const nowhere = '2aZ9QxW4rT6yU8iO0pL1kJ';

/** What a behavior route answers for run's rejection, with key written as <key>. */
async function answered(run: () => Promise<unknown>, key: string): Promise<unknown> {
  const problem = await behaviorOperation(run).then(
    () => undefined,
    (error: unknown) => error
  );
  expect(problem).toBeInstanceOf(HttpProblem);
  const { status, code, message, details } = problem as HttpProblem;
  return { status, code, message: message.replaceAll(key, '<key>'), details };
}

/**
 * An order of alpha's answers alpha, and is not there for beta: its
 * transition, its update and its delete are not found, as those of a key
 * no row holds are, and leave the row as it was.
 */
async function keptToItsTenant(orm: FixtureWorkflowDbOrm, alpha: TenantContext, beta: TenantContext): Promise<void> {
  const inAlpha = orm.inTenant(alpha);
  const inBeta = orm.inTenant(beta);
  const key = ((await inAlpha.order.createOne({ title: 'Desk' } as never)) as any).id as string;
  const theirs = ((await inBeta.order.createOne({ title: 'Chair' } as never)) as any).id as string;
  expect(((await inAlpha.order.getOne(key as never)) as any).status).toBe('draft');
  await expect(inBeta.order.getOne(key as never)).rejects.toBeInstanceOf(NotFoundError);

  // Beta's transition of alpha's order is not found, as a route answers a
  // key no row holds, and the order stays a draft.
  const transition = (as: FixtureWorkflowDbOrm, id: string) => () => as.order.status.transition(id as never, { to: 'paid' } as never);
  await expect(transition(inBeta, key)()).rejects.toBeInstanceOf(NotFoundError);
  const kept = await answered(transition(inBeta, key), key);
  expect(kept).toMatchObject({ status: 404, code: 'not_found' });
  expect(kept).toEqual(await answered(transition(inBeta, nowhere), nowhere));
  // Its update and its delete are not found either.
  await expect(inBeta.order.updateOne(key as never, { title: 'Ours now' } as never)).rejects.toBeInstanceOf(NotFoundError);
  await expect(inBeta.order.deleteOne(key as never)).rejects.toBeInstanceOf(NotFoundError);
  const row = (await inAlpha.order.getOne(key as never)) as any;
  expect([row.title, row.status]).toEqual(['Desk', 'draft']);

  // With no tenant each is refused before it reads, as a read is.
  await expect(orm.order.getOne(key as never)).rejects.toBeInstanceOf(NoTenantError);
  await expect(transition(orm, key)()).rejects.toBeInstanceOf(NoTenantError);
  await expect(orm.order.updateOne(key as never, { title: 'No one\'s' } as never)).rejects.toBeInstanceOf(NoTenantError);
  await expect(orm.order.deleteOne(key as never)).rejects.toBeInstanceOf(NoTenantError);
  expect(((await inAlpha.order.getOne(key as never)) as any).status).toBe('draft');

  // Each tenant moves, updates and deletes its own.
  expect(await transition(inAlpha, key)()).toEqual({ from: 'draft', to: 'paid' });
  expect(((await inAlpha.order.updateOne(key as never, { title: 'Standing desk' } as never)) as any).title).toBe('Standing desk');
  await inAlpha.order.deleteOne(key as never);
  await expect(inAlpha.order.getOne(key as never)).rejects.toBeInstanceOf(NotFoundError);
  expect(await transition(inBeta, theirs)()).toEqual({ from: 'draft', to: 'paid' });

  // The system actor, which reads every tenant's rows, moves a row of any.
  const other = ((await inAlpha.order.createOne({ title: 'Lamp' } as never)) as any).id as string;
  expect(await transition(orm.asSystem(), other)()).toEqual({ from: 'draft', to: 'paid' });
}

describe('bun:sqlite', () => {
  let dir: string;
  let db: SqliteDatabase;

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'tenancy-behaviors-db-'));
    const file = join(dir, 'orders.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
  });

  afterAll(() => {
    db?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  test("a tenant's row answers its tenant's behaviors, updates and deletes, and is not found for another's, on bun:sqlite", async () => {
    const orm = createSqliteOrm(db, alice) as unknown as FixtureWorkflowDbOrm;
    await orm.workspace.createOne({ id: ALPHA, name: 'Alpha' } as never);
    await orm.workspace.createOne({ id: BETA, name: 'Beta' } as never);
    await keptToItsTenant(orm, createTestTenantContext(ALPHA, 'alpha.example.test'), createTestTenantContext(BETA, 'beta.example.test'));
  });
});

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let app: pg.Pool;
  const role = `ts_orm_tenancy_behaviors_${process.pid}`;
  const alpha = createTestTenantContext(ALPHA, 'alpha.example.test');
  const beta = createTestTenantContext(BETA, 'beta.example.test');

  beforeAll(async () => {
    db = await database('ts_orm_tenancy_behaviors');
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

  test("a tenant's row answers its tenant's behaviors, updates and deletes, and is not found for another's, on Postgres", async () => {
    await keptToItsTenant(createOrm(app, alice), alpha, beta);
  });

  // The test database's own role is a superuser, which no policy holds:
  // the repository's statements keep the row to its tenant by themselves.
  test("a tenant's row answers its tenant's behaviors, updates and deletes, and is not found for another's, on Postgres as a role no policy holds", async () => {
    await keptToItsTenant(createOrm(db.pool, alice), alpha, beta);
  });
});
