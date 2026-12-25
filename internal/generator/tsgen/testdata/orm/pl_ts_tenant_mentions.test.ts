// Whom a page mentions, told in the page's tenant (#1348, #923).
// TestPlTsMentionsWorkerInTenants runs it on Postgres over
// fixture-pl-ts-written-db with tenants, as a role the row policies hold: a
// page's write enqueues its message, and the workers of the two queues claim
// and handle each as a generated entrypoint does, outside any request.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { createTestTenantContext, restoreWorkerTenantContext, withTenant, type TenantContext } from '@superschematic/http-runtime';
import { createNotifier, postgresQueue, uuidFromDb, uuidToDb } from '@superschematic/http-runtime/postgres';
import { createOrm } from './orm';
import { noticeWorkQueue, pageMentionsQueue } from './queues';
import { alice, bob, database, dsn, heldBy, type HeldDatabase, type TestDatabase } from './harness';

const alpha = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
const carol = uuidFromDb('0f8b6c4e-1b2a-4c3d-9e8f-0000000000c3');
const beta = createTestTenantContext('00000000-0000-4000-8000-0000000000b2');

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let held: HeldDatabase;

  beforeAll(async () => {
    db = await database('ts_orm_pl_ts_tenant_mentions');
    held = await heldBy(db);
    await db.pool.query(`INSERT INTO workspace (id, name) VALUES ($1, 'Alpha'), ($2, 'Beta')`, [alpha.tenantId, beta.tenantId]);
    for (const [id, name] of [[alice, 'a'], [bob, 'b'], [carol, 'c']]) await db.pool.query(`INSERT INTO person (id, email, name) VALUES ($1, $2, $3)`, [uuidToDb(id), `${name}@example.test`, name]);
  });

  afterAll(async () => {
    await held?.drop();
    await db?.drop();
  });

  test("a page's mention is told in its tenant, by workers that serve them all, on Postgres", async () => {
    const orm: any = createOrm(held.pool);
    const notifier = createNotifier({ orm, dispatch: noticeWorkQueue });
    /** Drains queue with handle, in the tenant each message names (worker.ts.tmpl). */
    const drain = async (queue: any, handle: (message: any, id: string) => Promise<void>): Promise<number> => {
      const claims = postgresQueue(held.pool, queue);
      let handled = 0;
      // A claim takes the messages of one tenant.
      for (let batch = await claims.claim(10, 30); batch.length > 0; batch = await claims.claim(10, 30)) {
        for (const claim of batch) {
          const run = () => handle(claim.message, claim.id);
          await (queue.tenantScoped ? withTenant(restoreWorkerTenantContext(claim.tenantId ?? ''), run) : run());
          await claims.complete(claim.id, claim.token);
          handled++;
        }
      }
      return handled;
    };
    const mention = (key: string) => ({ type: 'mention', attrs: { table: 'Person', key } });
    const pages: Record<string, any> = {};
    for (const [name, tenant, reader] of [['alpha', alpha, bob], ['beta', beta, carol]] as [string, TenantContext, string][]) {
      await orm.asSystem().inTenant(tenant).noticeRoute.createOne({ name: 'Mentions', eventKind: 'page.mentioned', recipients: [{ payload: 'subjects' }] });
      pages[name] = await (createOrm(held.pool, alice) as any).inTenant(tenant).page.createOne({
        title: name, audience: 'named', audienceNamed: [reader], body: { type: 'doc', content: [{ type: 'paragraph', content: [mention(bob), mention(carol)] }] },
      });
    }
    expect(await drain(pageMentionsQueue, (message, id) => notifier.mentioned(message, id))).toBe(2);
    await drain(noticeWorkQueue, message => notifier.handle(message));
    // Read past the policies: each tenant holds the notice of its own page's reader, and no other.
    const { rows } = await db.pool.query('SELECT tenant_id, recipient, subject_key FROM notice ORDER BY tenant_id');
    expect(rows).toEqual([
      { tenant_id: alpha.tenantId, recipient: uuidToDb(bob), subject_key: pages.alpha.id },
      { tenant_id: beta.tenantId, recipient: uuidToDb(carol), subject_key: pages.beta.id },
    ]);
    for (const tenant of [alpha, beta]) expect((await orm.asSystem().inTenant(tenant).notice.findMany({}, { limit: 10 })).rows).toHaveLength(1);
  });
});
