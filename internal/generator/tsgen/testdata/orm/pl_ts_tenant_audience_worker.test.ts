// A parent's change of audience that a queue's worker passes to the rows that
// inherit it, in a database with tenants (#734, #923).
// TestPlTsAudienceWorkerInTenants runs it on Postgres over
// fixture-audience-queue-db, with a queue of each tenant and with one they
// share. Everything runs as a role the row policies hold; a superuser passes
// them, and would show nothing.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { createTestTenantContext, restoreWorkerTenantContext, withTenant, type TenantContext } from '@superschematic/http-runtime';
import { postgresQueue, resolveAudience } from '@superschematic/http-runtime/postgres';
import { createOrm } from './orm';
import { audienceResolvingQueue } from './queues';
import { alice, bob, database, dsn, heldBy, type HeldDatabase, type TestDatabase } from './harness';

const alpha = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
const beta = createTestTenantContext('00000000-0000-4000-8000-0000000000b2');

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let held: HeldDatabase;

  beforeAll(async () => {
    db = await database('ts_orm_pl_ts_audience_worker');
    held = await heldBy(db);
    await db.pool.query(`INSERT INTO workspace (id, name) VALUES ($1, 'Alpha'), ($2, 'Beta')`, [alpha.tenantId, beta.tenantId]);
  });

  afterAll(async () => {
    await held?.drop();
    await db?.drop();
  });

  /** Claims each message and handles it as a generated worker's entrypoint does (worker.ts.tmpl), outside any request. */
  const work = async (): Promise<number> => {
    const orm = createOrm(held.pool);
    const queue = postgresQueue(held.pool, audienceResolvingQueue);
    let resolved = 0;
    for (const claim of await queue.claim(10, 30)) {
      const handle = () => resolveAudience(orm, claim.message);
      resolved += audienceResolvingQueue.tenantScoped ? await withTenant(restoreWorkerTenantContext(claim.tenantId ?? ''), handle) : await handle();
      await queue.complete(claim.id, claim.token);
    }
    return resolved;
  };

  test('a folder made private closes its pages once the worker ran, in its tenant alone, on Postgres', async () => {
    const bound = (await held.pool.query('SELECT rolsuper OR rolbypassrls AS passes FROM pg_roles WHERE rolname = current_user')).rows[0];
    expect(bound.passes).toBe(false);
    const folders: Record<string, any> = {};
    for (const [name, tenant] of [['alpha', alpha], ['beta', beta]] as [string, TenantContext][]) {
      const as = createOrm(held.pool, alice).inTenant(tenant);
      folders[name] = await as.folder.createOne({ name, owner: alice, audience: 'everyone' } as never);
      for (const title of ['One', 'Two', 'Three']) await as.page.createOne({ folderId: folders[name].id, title, audience: 'inherit' } as never);
    }
    const seen = async (tenant: TenantContext) => (await createOrm(held.pool, bob).inTenant(tenant).page.findMany({}, { limit: 10 })).rows.length;
    expect([await seen(alpha), await seen(beta)]).toEqual([3, 3]);
    await createOrm(held.pool, alice).inTenant(alpha).folder.updateOne(folders.alpha.id, { audience: 'private' } as never);
    expect(await work()).toBe(3);
    expect([await seen(alpha), await seen(beta)]).toEqual([0, 3]);
    expect(await work()).toBe(0);
  });
});
