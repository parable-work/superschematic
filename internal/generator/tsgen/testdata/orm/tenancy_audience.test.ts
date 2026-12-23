// An audience a queue's worker resolves (#734) for a tenant's rows, under
// row-level security. TestTenantScopedAudienceQueueEndToEnd makes each table
// of fixture-audience-queue-db a Workspace's, applies the generated DDL and
// runs this case on Postgres as a role the policies hold: resolveAudience,
// outside a transaction, resolves the pages of the message's folder, in its
// tenant and as the system.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { createTestTenantContext, withTenant } from '@superschematic/http-runtime';
import { resolveAudience } from '@superschematic/http-runtime/postgres';
import { createOrm } from './orm';
import { alice, database, dsn, heldBy, type HeldDatabase, type TestDatabase } from './harness';

const alpha = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
const beta = createTestTenantContext('00000000-0000-4000-8000-0000000000b2');

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let held: HeldDatabase;

  beforeAll(async () => {
    db = await database('ts_orm_tenancy_audience');
    held = await heldBy(db);
    await db.pool.query(`INSERT INTO workspace (id, name) VALUES ($1, 'Alpha'), ($2, 'Beta')`, [alpha.tenantId, beta.tenantId]);
  });

  afterAll(async () => {
    await held?.drop();
    await db?.drop();
  });

  test("a queue's worker resolves the pages row-level security holds, on Postgres", async () => {
    const orm = createOrm(held.pool, alice);
    const as = orm.inTenant(alpha);
    const folder = ((await as.folder.createOne({ name: 'Plans', owner: alice, audience: 'everyone' } as never)) as any).id as string;
    for (const title of ['One', 'Two', 'Three']) await as.page.createOne({ folderId: folder, title, audience: 'inherit' } as never);
    const parentKey = String((await db.pool.query('SELECT id::text AS id FROM folder')).rows[0].id);
    const message = { childTable: 'Page', parentKey };
    // By the worker of a tenant's message, in batches, and by one that holds every tenant's.
    expect(await withTenant(alpha, () => resolveAudience(orm, message, { batch: 2 }))).toBe(3);
    expect(await resolveAudience(as, message)).toBe(3);
    expect(await resolveAudience(orm, message)).toBe(3);
    expect(await withTenant(beta, () => resolveAudience(orm, message))).toBe(0);
  });
});
