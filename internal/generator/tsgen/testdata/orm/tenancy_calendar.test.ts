// The occurrences the calendar reads (D152) of a tenant's rows, under
// row-level security. TestTenantScopedCalendarEndToEnd makes each table of
// fixture-recurrence-db a Workspace's, applies the generated DDL and runs
// this case on Postgres as a role the policies hold: readCalendar, outside a
// transaction, answers the occurrences of the tenant's filings alone.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { createTestTenantContext, withTenant, type Principal } from '@superschematic/http-runtime';
import { readCalendar } from '@superschematic/http-runtime/postgres';
import { createOrm } from './orm';
import { alice, database, dsn, heldBy, type HeldDatabase, type TestDatabase } from './harness';

const alpha = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
const beta = createTestTenantContext('00000000-0000-4000-8000-0000000000b2');
const DAY = 86_400_000;

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let held: HeldDatabase;

  beforeAll(async () => {
    db = await database('ts_orm_tenancy_calendar');
    held = await heldBy(db);
    await db.pool.query(`INSERT INTO workspace (id, name) VALUES ($1, 'Alpha'), ($2, 'Beta')`, [alpha.tenantId, beta.tenantId]);
  });

  afterAll(async () => {
    await held?.drop();
    await db?.drop();
  });

  test("the calendar holds the occurrences of the tenant's rows alone, on Postgres", async () => {
    const worker: Principal = { subject: alice, permissions: ['filings.work', 'filings.manage'] };
    const orm = createOrm(held.pool, alice);
    const start = new Date(Date.now() + 10 * DAY).toISOString().slice(0, 10) + 'T09:00:00';
    const filings = new Map<string, string>();
    for (const tenant of [alpha, beta]) {
      const as = orm.inTenant(tenant).withBehaviorCaller({ subject: alice, permissions: [...worker.permissions] });
      const id = ((await as.filing.createOne({ title: 'Return' } as never)) as any).id as string;
      await as.filing.recurrence.setRecurrence(id as never, { anchor: 'calendar', rule: 'FREQ=MONTHLY', start } as never);
      filings.set(tenant.tenantId, id);
    }
    const window = { from: new Date(), to: new Date(Date.now() + 45 * DAY), sources: ['filing'] };
    const keys = (entries: readonly { key: string }[]) => [...new Set(entries.map(entry => entry.key))];
    for (const tenant of [alpha, beta]) {
      const own = [filings.get(tenant.tenantId)!];
      expect(keys((await withTenant(tenant, () => readCalendar(orm, worker, window))).entries)).toEqual(own);
      expect(keys((await readCalendar(orm.inTenant(tenant), worker, window)).entries)).toEqual(own);
      expect(keys((await orm.inTenant(tenant).transaction(tx => readCalendar(tx, worker, window))).entries)).toEqual(own);
    }
  });
});
