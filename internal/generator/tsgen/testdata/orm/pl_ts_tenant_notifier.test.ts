// The notifier's routes, notices and deliveries in a database with tenants
// (D153, #923). TestPlTsNotifierInTenants runs it on Postgres over
// fixture-notifications-db, as a role the row policies hold, with a dispatch
// queue of each tenant and with one they share.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { createTestTenantContext, restoreWorkerTenantContext, withTenant, type TenantContext } from '@superschematic/http-runtime';
import { createNotifier, postgresQueue, uuidToDb } from '@superschematic/http-runtime/postgres';
import { createOrm } from './orm';
import { noticeWorkQueue } from './queues';
import { alice, bob, database, dsn, heldBy, type HeldDatabase, type TestDatabase } from './harness';

const alpha = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
const beta = createTestTenantContext('00000000-0000-4000-8000-0000000000b2');

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let held: HeldDatabase;
  let orm: any;
  /** The agents a route asked for: each a run of the tenant whose route names it. */
  const asked: string[] = [];
  let notifier: ReturnType<typeof createNotifier>;

  beforeAll(async () => {
    db = await database('ts_orm_pl_ts_tenant_notifier');
    held = await heldBy(db);
    await db.pool.query(`INSERT INTO workspace (id, name) VALUES ($1, 'Alpha'), ($2, 'Beta')`, [alpha.tenantId, beta.tenantId]);
    orm = createOrm(held.pool);
    notifier = createNotifier({ orm, dispatch: noticeWorkQueue, agents: { request: async (_tx: unknown, run: any) => void asked.push(run.agent) } as any });
    // Alpha's route tells alice, and beta's bob and an agent of beta's.
    for (const [tenant, recipients] of [[alpha, [{ principal: alice }]], [beta, [{ principal: bob }, { agent: 'betas' }]]] as [TenantContext, object[]][]) {
      await orm.asSystem().inTenant(tenant).noticeRoute.createOne({ name: 'Assigned', eventKind: 'ticket.assigned', recipients });
    }
    const ticket = await (createOrm(held.pool, alice) as any).inTenant(alpha).ticket.createOne({ title: 'Alpha', status: 'open', owner: alice, audience: 'everyone' });
    await withTenant(alpha, () => orm.transaction((tx: any) => notifier.raise(tx, { table: 'Ticket', key: ticket.id, kind: 'ticket.assigned' })));
  });

  afterAll(async () => {
    await held?.drop();
    await db?.drop();
  });

  /** Claims each message and handles it as a generated worker's entrypoint does (worker.ts.tmpl). */
  const drain = async (): Promise<number> => {
    const claims = postgresQueue(held.pool, noticeWorkQueue);
    let handled = 0;
    for (let batch = await claims.claim(10, 30); batch.length > 0; batch = await claims.claim(10, 30)) {
      for (const claim of batch) {
        const run = () => notifier.handle(claim.message as any);
        await (noticeWorkQueue.tenantScoped ? withTenant(restoreWorkerTenantContext(claim.tenantId ?? ''), run) : run());
        await claims.complete(claim.id, claim.token);
        handled++;
      }
    }
    return handled;
  };
  const notices = async () => (await db.pool.query('SELECT tenant_id, recipient FROM notice')).rows;

  if (noticeWorkQueue.tenantScoped) test('an event is told by the routes of its tenant, on Postgres', async () => {
    expect(await drain()).toBeGreaterThan(0);
    expect(await notices()).toEqual([{ tenant_id: alpha.tenantId, recipient: uuidToDb(alice) }]);
    expect(asked).toEqual([]);
  });

  else test('a message that names no tenant is refused, on Postgres', async () => {
    const refused = await drain().then(() => 'handled', (error: Error) => error.message);
    expect({ asked, notices: await notices() }).toEqual({ asked: [], notices: [] });
    expect(refused).toMatch(/are a tenant's, and the route step names none/u);
  });
});
