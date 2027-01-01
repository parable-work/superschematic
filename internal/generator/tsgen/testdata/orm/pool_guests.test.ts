// Pool's pick in fixture-pool-guests-db, a database that marks which of its
// users are guests (#1260, #1360), on bun:sqlite and on Postgres
// (TestPoolInADatabaseWithGuestsEndToEnd). A runner is never public and no
// link opens it, so its everyone is every caller but a guest: a behavior
// caller with no principal, a behavior worker's among them, picks one, and
// one that says it is a guest, or acts for one, does not. A desk may be
// public, so its everyone is the members, whom nothing says a behavior
// caller is one of: it picks the public desk. The Go and Rust repositories'
// tests run the same cases.
import { Database } from 'bun:sqlite';
import { describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { openSqlite } from '@superschematic/http-runtime/sqlite';
import { createOrm, type FixturePoolGuestsDbOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { alice, bob, database, dsn } from './harness';

const run = '3cKSm7Pv2EM8Wl4z4XvMh1';

/** The rank of the member by picks of each pool, null for none. */
async function picks(by: Pick<FixturePoolGuestsDbOrm, 'runner' | 'desk'>): Promise<(number | null)[]> {
  const order = (picked: unknown) => (picked as { member: { order: number } | null }).member?.order ?? null;
  return [order(await by.runner.pool.pick({} as never)), order(await by.desk.pool.pick({} as never))];
}

async function pickedAmongGuests(orm: FixturePoolGuestsDbOrm): Promise<void> {
  // Each pool has its owner's own member, then one for everyone that no
  // agent run sees and one for everyone; a desk of rank 4 is public.
  const rows = [
    { owner: alice, rank: 1, audience: 'private' },
    { owner: alice, rank: 2, audience: 'everyone', agentAccess: 'none' },
    { owner: alice, rank: 3, audience: 'everyone' },
    { owner: alice, rank: 4, audience: 'public' },
  ];
  const system = orm.asSystem();
  for (const row of rows) {
    if (row.audience !== 'public') await system.runner.createOne(row as never);
    await system.desk.createOne(row as never);
  }
  const caller = { subject: bob, permissions: [] };
  const agent = { subject: run, permissions: [], kind: 'agent', actingFor: bob };
  const worker = { subject: 'desk-api/RunnerPool', permissions: [] };
  const member = system.as({ subject: bob, kind: 'user' } as never);
  const guest = system.as({ subject: bob, kind: 'user', guest: true } as never);
  const callers: [string, FixturePoolGuestsDbOrm, (number | null)[]][] = [
    ['no caller', orm, [1, 1]],
    ['the system actor', system, [1, 1]],
    ['a member', member, [2, 2]],
    ['a guest', guest, [null, 4]],
    // An id alone may be a guest's, and its reads keep to what one sees.
    ['the user', system.withUser(bob), [null, 4]],
    ['a behavior caller', orm.withBehaviorCaller(caller), [2, 4]],
    ["a behavior caller on the system actor's repositories", system.withBehaviorCaller(caller), [2, 4]],
    ['the owner as the behavior caller', system.withBehaviorCaller({ subject: alice, permissions: [] }), [1, 1]],
    ['a behavior worker', orm.withBehaviorCaller(worker), [2, 4]],
    ['a behavior worker that names no caller', orm.withBehaviorCaller(worker).withBehaviorCaller(null), [1, 1]],
    ['an agent run that acts for a user', system.withBehaviorCaller({ ...agent, actingForKind: 'user' }), [3, 4]],
    ['an agent run that acts for a guest', system.withBehaviorCaller({ ...agent, actingForKind: 'guest' }), [null, 4]],
    ['a guest as the behavior caller', system.withBehaviorCaller({ ...caller, kind: 'guest' }), [null, 4]],
    ['a guest and the owner as the behavior caller', guest.withBehaviorCaller({ subject: alice, permissions: [] }), [null, 4]],
  ];
  const answers: Record<string, unknown> = {};
  for (const [who, by] of callers) answers[who] = await picks(by);
  expect(answers).toEqual(Object.fromEntries(callers.map(([who, , want]) => [who, want])));

  // A behavior worker's event handler picks as the worker, so among the
  // runners open to everyone, and under no caller among them all.
  const handled: unknown[] = [];
  await orm.withBehaviorCaller(worker).transaction(tx =>
    tx.runner.runEvent({} as never, {}, async () => {
      handled.push(await picks(tx), await picks(tx.withBehaviorCaller(null)));
    })
  );
  expect(handled).toEqual([
    [2, 4],
    [1, 1],
  ]);
}

test("a pick by a behavior caller keeps the runners open to everyone, and no guest's does, on bun:sqlite", async () => {
  const dir = mkdtempSync(join(tmpdir(), 'pool-guests-db-'));
  const file = join(dir, 'pools.db');
  const ddl = new Database(file, { create: true });
  ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
  ddl.close();
  const db = openSqlite(file);
  try {
    await pickedAmongGuests(createSqliteOrm(db));
  } finally {
    db.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

describe.skipIf(dsn === '')('Postgres', () => {
  test("a pick by a behavior caller keeps the runners open to everyone, and no guest's does, on Postgres", async () => {
    const db = await database('ts_orm_pool_guests');
    try {
      await pickedAmongGuests(createOrm(db.pool));
    } finally {
      await db.drop();
    }
  });
});
