// What the runtime reads and writes of a tenant's teams (#735) and
// moderation (#931) by statements of its own, end to end.
// TestTenantScopedStatementsEndToEnd generates tenant-statements-db, each
// of whose tables is a Workspace's, applies the generated DDL and runs
// these cases on Postgres as a role row-level security holds.
//
// teamAuthenticator and moderationAuthenticator run while a request is
// authenticated, which a server does in the tenant the request resolved
// (tenantMiddleware runs first). So each statement names that tenant. With
// none resolved a statement names none, and row-level security shows it no
// row: it never bypasses the policies, which would answer one tenant's
// restrictions and teams to another.
import { afterAll, beforeAll, beforeEach, describe, expect, test } from 'bun:test';
import { createModeration, createTestTenantContext, moderationAuthenticator, ormRestrictionReader, withTenant, type Principal } from '@superschematic/http-runtime';
import { teamAuthenticator, teamsOf, uuidToDb } from '@superschematic/http-runtime/postgres';
import { createOrm, type TenantStatementsDbOrm } from './orm';
import { alice, bob, database, dsn, heldBy, type HeldDatabase, type TestDatabase } from './harness';

const alpha = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
const beta = createTestTenantContext('00000000-0000-4000-8000-0000000000b2');
const now = new Date('2026-06-01T12:00:00.000Z');

const targets = {
  Post: { table: 'Post', sqlTable: 'post', reasons: ['spam'], moderatorPermission: 'moderation.act', tombstoneField: 'body', authorField: 'author' },
};
const reporter: Principal = { subject: alice, permissions: [] };
const moderator: Principal = { subject: 'moderator', permissions: ['moderation.act'] };

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let held: HeldDatabase;
  let owner: TenantStatementsDbOrm;
  let orm: TenantStatementsDbOrm;

  beforeAll(async () => {
    db = await database('ts_orm_tenancy_statements');
    held = await heldBy(db);
    owner = createOrm(db.pool, alice);
    orm = createOrm(held.pool, alice);
    await owner.workspace.createOne({ id: alpha.tenantId, name: 'Alpha' } as never);
    await owner.workspace.createOne({ id: beta.tenantId, name: 'Beta' } as never);
    await owner.user.createOne({ id: alice, email: 'alice@example.test' } as never);
  });

  afterAll(async () => {
    await held?.drop();
    await db?.drop();
  });

  beforeEach(async () => {
    await db.pool.query('DELETE FROM moderation_report; DELETE FROM moderation_restriction; DELETE FROM moderation_decision; DELETE FROM post; DELETE FROM team_member; DELETE FROM team');
  });

  const restrict = (tenant: { tenantId: string }, principal: string, reason: string) =>
    db.pool.query(
      `INSERT INTO moderation_restriction (tenant_id, principal_id, kind, sanitized_reason, issued_by, starts_at) VALUES ($1, $2, 'ban', $3, 'moderator', '2026-05-01T00:00:00Z')`,
      [tenant.tenantId, principal, reason]
    );
  const postOf = async (tenant: typeof alpha, body: string): Promise<string> =>
    uuidToDb(((await owner.inTenant(tenant).post.createOne({ body, author: bob } as never)) as any).id);

  test("a caller's teams are those of the tenant alone, on Postgres", async () => {
    const teams = new Map<string, string>();
    for (const tenant of [alpha, beta]) {
      const as = owner.inTenant(tenant);
      const inner = ((await as.team.createOne({ name: 'Inner' } as never)) as any).id as string;
      const outer = ((await as.team.createOne({ name: 'Outer' } as never)) as any).id as string;
      await as.teamMember.createOne({ teamId: inner, member: alice } as never);
      await as.teamMember.createOne({ teamId: outer, member: inner } as never);
      teams.set(tenant.tenantId, [inner, outer].map(id => uuidToDb(id)).sort().join());
    }
    for (const tenant of [alpha, beta]) {
      const own = teams.get(tenant.tenantId)!;
      expect((await withTenant(tenant, () => teamsOf(orm, [alice]))).sort().join()).toBe(own);
      expect((await teamsOf(orm.inTenant(tenant), [alice])).sort().join()).toBe(own);
      expect((await orm.inTenant(tenant).transaction(tx => teamsOf(tx, [alice]))).sort().join()).toBe(own);
    }
    expect(await teamsOf(orm, [alice])).toEqual([]);
    // An authenticator that keeps a caller's teams a while keeps each tenant's apart.
    const authenticate = teamAuthenticator({ orm, inner: async () => ({ subject: alice, permissions: [] }), singleflightCacheMs: 60_000 });
    for (const tenant of [alpha, beta, alpha]) {
      const principal = await withTenant(tenant, () => authenticate({} as never));
      expect([...(principal?.teams ?? [])].sort().join()).toBe(teams.get(tenant.tenantId)!);
    }
  });

  test("a caller's restriction is the tenant's alone, on Postgres", async () => {
    await restrict(alpha, alice, 'Spam in alpha');
    await restrict(beta, bob, 'Spam in beta');
    const read = ormRestrictionReader(orm);
    expect((await withTenant(alpha, () => read([alice], '', now)))?.sanitizedReason).toBe('Spam in alpha');
    expect(await withTenant(alpha, () => read([bob], '', now))).toBeNull();
    expect((await withTenant(beta, () => read([bob], '', now)))?.sanitizedReason).toBe('Spam in beta');
    expect(await withTenant(beta, () => read([alice], '', now))).toBeNull();
    // With no tenant, no tenant's.
    expect(await read([alice, bob], '', now)).toBeNull();
  });

  test('a report is written to the tenant, and its queue shows the tenant alone, on Postgres', async () => {
    const moderation = createModeration({ orm, targets, now: () => now });
    const ours = await postOf(alpha, 'Ours');
    const theirs = await postOf(beta, 'Theirs');
    await withTenant(alpha, () => moderation.report(reporter, { targetType: 'Post', targetId: ours, reason: 'spam' }));
    await withTenant(beta, () => moderation.report(reporter, { targetType: 'Post', targetId: theirs, reason: 'spam' }));
    // The report holds the author as the raw row does.
    await restrict(alpha, uuidToDb(bob), 'Before');
    const queue = (tenant: typeof alpha) => withTenant(tenant, () => moderation.queue(moderator));
    expect((await queue(alpha)).map(item => [item.targetId, item.authorHistory.priorRestrictionsCount])).toEqual([[ours, 1]]);
    expect((await queue(beta)).map(item => [item.targetId, item.authorHistory.priorRestrictionsCount])).toEqual([[theirs, 0]]);
    expect(await moderation.queue(moderator)).toEqual([]);
  });

  test("a decision reads the tenant's row and reports, and is written to the tenant, on Postgres", async () => {
    const moderation = createModeration({ orm, targets, now: () => now });
    const ours = await postOf(alpha, 'Ours');
    await db.pool.query(
      `INSERT INTO moderation_report (tenant_id, target_type, target_id, reporter_id, reason) VALUES ($1, 'Post', $2, $3, 'spam')`,
      [alpha.tenantId, ours, alice]
    );
    // The author is read from the post: the report names none.
    const done = await withTenant(alpha, () => moderation.act(moderator, { targetType: 'Post', targetId: ours, action: 'ban', sanitizedReason: 'Spam' }));
    expect(done.resolvedReportIds).toHaveLength(1);
    const rows = async (sql: string) => (await db.pool.query(sql)).rows;
    expect(await rows('SELECT tenant_id::text AS tenant, status FROM moderation_report')).toEqual([{ tenant: alpha.tenantId, status: 'resolved' }]);
    expect(await rows('SELECT tenant_id::text AS tenant, principal_id AS principal FROM moderation_restriction')).toEqual([{ tenant: alpha.tenantId, principal: uuidToDb(bob) }]);
    expect(await rows('SELECT tenant_id::text AS tenant, decision_kind AS kind FROM moderation_decision')).toEqual([{ tenant: alpha.tenantId, kind: 'ban' }]);
    // Another tenant's moderator finds neither the post nor its author.
    await expect(withTenant(beta, () => moderation.act(moderator, { targetType: 'Post', targetId: ours, action: 'ban', sanitizedReason: 'Spam' }))).rejects.toThrow('no resolvable author');
  });

  test("a ban and a timeout hold the author of a post, whose field is a UUID, on Postgres", async () => {
    const moderation = createModeration({ orm, targets, now: () => now });
    const call = (subject: string, method: string) =>
      withTenant(alpha, () =>
        moderationAuthenticator({ orm, inner: async () => ({ subject, permissions: [] }), now: () => now })({ method, path: '/api/post' } as never)
      );
    for (const [action, code] of [['ban', 'account_banned'], ['timeout', 'account_timed_out']] as const) {
      await db.pool.query('DELETE FROM moderation_restriction');
      const ours = await postOf(alpha, 'Ours');
      await withTenant(alpha, () => moderation.act(moderator, { targetType: 'Post', targetId: ours, action, durationSeconds: 60, sanitizedReason: 'Spam' }));
      // A caller's subject is base62, as Identity.UUID is on the wire; one an app hands hyphenated is the same user.
      for (const subject of [bob, uuidToDb(bob)]) await expect(call(subject, 'POST')).rejects.toMatchObject({ code });
      expect((await call(alice, 'POST'))?.subject).toBe(alice);
    }
    // A restriction written by the subject's own form holds too.
    await db.pool.query('DELETE FROM moderation_restriction');
    await restrict(alpha, bob, 'Before');
    for (const subject of [bob, uuidToDb(bob)]) await expect(call(subject, 'POST')).rejects.toMatchObject({ code: 'account_banned' });
  });
});
