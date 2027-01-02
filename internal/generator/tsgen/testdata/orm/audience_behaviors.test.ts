// fixture-audience-behaviors-db's Task end to end (D156, D103): a task its
// owner keeps private or shows to the principals it names, whose status is
// a Workflow and which holds a conversation. TestAudienceBehaviorsEndToEnd
// generates the package, type-checks it, applies the generated DDL and
// runs these cases: on bun:sqlite, the HTTP runtime's adapter over the
// layout orm.ts embeds reads a private row, whose audience ids SQLite
// holds as JSON text, as a list of UUIDs; on bun:sqlite and on Postgres,
// the generated repositories (orm-sqlite.ts's on SQLite, whose behaviors
// run through the core over sqliteRulesStore, D182) run a Workflow
// transition, a Comments post and list, an update and a delete of a
// private row and of a named one, whose audience ids are JSON text on
// SQLite and a uuid[] on Postgres. Each answers the principals the row is
// visible to, and is not found (NotFoundError, a 404 at a route) for
// anyone else, never an internal error and never a success. A behavior
// route (behaviorOperation) answers a row kept from its caller word for
// word as it answers a key no row holds, so the answer never says which.
// On each, a create that names neither audience nor agentAccess takes its
// table's defaults: a task is everyone's, and a note its author's alone.
// And Pool's pick chooses among the runners its caller sees, by audience,
// team and grant, the caller being the principal the repositories read as,
// or with none whom the behaviors run as (#1260).
// A Comments ref block names a row its caller reads: one that names a row
// kept from its caller is vetoed ref_not_found word for word as one that
// names a key no row holds, so the answer never says which.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { initSync } from '@superschematic/rules';
import { execute, readRow, runCreate, sqliteRulesStore, type RulesHost } from '@superschematic/http-runtime/d1';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { NotFoundError } from '@superschematic/http-runtime/postgres';
import { behaviorOperation, HttpProblem } from '@superschematic/http-runtime';
import { createOrm, fixtureAudienceBehaviorsDbRules as layout, type FixtureAudienceBehaviorsDbOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { alice, bob, database, dsn, type TestDatabase } from './harness';

const carol = '3cKSm7Pv2EM8Wl4z4XvMh1';

/** A team, which an audience names by its id. */
const team = '2bJRl6Ou1DL7Vk3y3WuLg0';

/** A key no Task holds. */
const nowhere = '2aZ9QxW4rT6yU8iO0pL1kJ';

/** What a behavior route answers for run's rejection: the problem's status, code, message and details, with key written as <key>. */
async function answered(run: () => Promise<unknown>, key: string): Promise<unknown> {
  const problem = await behaviorOperation(run).then(
    () => undefined,
    (error: unknown) => error
  );
  expect(problem).toBeInstanceOf(HttpProblem);
  const { status, code, message, details } = problem as HttpProblem;
  return { status, code, message: message.replaceAll(key, '<key>'), details };
}

/** The behavior calls of key as orm's user. */
function behaviorCalls(as: FixtureAudienceBehaviorsDbOrm, key: string): (() => Promise<unknown>)[] {
  return [
    () => as.task.status.transition(key as never, { to: 'done' } as never),
    () => as.task.comments.post(key as never, { body: 'Can I see this?' } as never),
    () => as.task.comments.listMessages(key as never, {} as never),
  ];
}

/**
 * Every behavior call, and an update and a delete, of key as orm's user is
 * not found, and a route answers each behavior call as it answers the call
 * of a key no row holds: 404 not_found, in the same words.
 */
async function notFound(as: FixtureAudienceBehaviorsDbOrm, key: string): Promise<void> {
  const kept = behaviorCalls(as, key);
  const missing = behaviorCalls(as, nowhere);
  for (const [at, call] of kept.entries()) {
    const answer = await answered(call, key);
    expect(answer).toMatchObject({ status: 404, code: 'not_found' });
    expect(answer).toEqual(await answered(missing[at]!, nowhere));
  }
  await expect(as.task.status.transition(key as never, { to: 'done' } as never)).rejects.toBeInstanceOf(NotFoundError);
  await expect(as.task.comments.post(key as never, { body: 'Can I see this?' } as never)).rejects.toBeInstanceOf(NotFoundError);
  await expect(as.task.comments.listMessages(key as never, {} as never)).rejects.toBeInstanceOf(NotFoundError);
  await expect(as.task.updateOne(key as never, { title: 'Mine now' } as never)).rejects.toBeInstanceOf(NotFoundError);
  await expect(as.task.deleteOne(key as never)).rejects.toBeInstanceOf(NotFoundError);
}

/** A transition, a post and a list of key as orm's user, which the row answers. */
async function answers(as: FixtureAudienceBehaviorsDbOrm, key: string, author: string): Promise<void> {
  expect(await as.task.status.transition(key as never, { to: 'done' } as never)).toEqual({ from: 'open', to: 'done' });
  const posted = (await as.task.comments.post(key as never, { body: 'Done on Tuesday.' } as never)) as any;
  expect([posted.id, posted.author]).toEqual([1, author]);
  const page = (await as.task.comments.listMessages(key as never, {} as never)) as any;
  expect(page.items.map((item: any) => [item.id, item.body])).toEqual([[1, 'Done on Tuesday.']]);
}

/** A private row: its owner's behaviors, update and delete answer, and no one else's do. */
async function privateRow(orm: FixtureAudienceBehaviorsDbOrm, as: (user: string) => FixtureAudienceBehaviorsDbOrm): Promise<void> {
  const key = (await orm.task.createOne({ title: 'Renew passport', owner: alice, audience: 'private' } as never)).id as string;
  expect((await orm.task.getOne(key as never)).effectiveAudience).toEqual([alice]);
  await notFound(as(carol), key);
  await answers(orm, key, alice);
  // Its owner updates it, the audience among what it sets, and the row
  // is everyone's; private again, it is hers alone.
  expect((await orm.task.updateOne(key as never, { audience: 'everyone' } as never)).effectiveAudience ?? null).toBeNull();
  expect((await as(carol).task.getOne(key as never)).title).toBe('Renew passport');
  expect((await orm.task.updateOne(key as never, { audience: 'private' } as never)).effectiveAudience).toEqual([alice]);
  await notFound(as(carol), key);
  await orm.task.deleteOne(key as never);
  expect(await orm.task.findOne({ id: { eq: key } } as never)).toBeNull();
}

/** A named row: the behaviors of a principal it names answer, and no one else's do. */
async function namedRow(orm: FixtureAudienceBehaviorsDbOrm, as: (user: string) => FixtureAudienceBehaviorsDbOrm): Promise<void> {
  const key = (await orm.task.createOne({ title: 'Book flights', owner: alice, audience: 'named', audienceNamed: [bob] } as never)).id as string;
  const asBob = as(bob);
  expect((await asBob.task.getOne(key as never)).audienceNamed).toEqual([bob]);
  await notFound(as(carol), key);
  await answers(asBob, key, bob);
  expect(((await orm.task.comments.listMessages(key as never, {} as never)) as any).items).toHaveLength(1);
  await asBob.task.deleteOne(key as never);
  expect(await orm.task.findOne({ id: { eq: key } } as never)).toBeNull();
}

/**
 * A create through the core that names neither audience nor agentAccess
 * takes the table's defaults: a task is everyone's, and a note its
 * author's alone, which agent runs only read.
 */
async function defaultAudience(orm: FixtureAudienceBehaviorsDbOrm, as: (user: string) => FixtureAudienceBehaviorsDbOrm): Promise<void> {
  const task = (await orm.task.createOne({ title: 'Water the plants', owner: alice } as never)) as any;
  expect([task.audience, task.agentAccess, task.effectiveAudience ?? null]).toEqual(['everyone', 'followRole', null]);
  const note = (await orm.note.createOne({ author: alice, body: 'Buy more soil.' } as never)) as any;
  expect([note.audience, note.agentAccess, note.effectiveAgents, note.effectiveAudience]).toEqual(['private', 'readOnly', 'readOnly', [alice]]);
  await expect(as(carol).note.getOne(note.id as never)).rejects.toBeInstanceOf(NotFoundError);
}

/** Pool's pick, an operation of the table as a whole, answers no member for a caller who sees no runner. */
async function pickedRunner(orm: FixtureAudienceBehaviorsDbOrm, as: (user: string) => FixtureAudienceBehaviorsDbOrm): Promise<void> {
  const runner = (await orm.runner.createOne({ owner: alice, rank: 1 } as never)) as any;
  const pick = async (by: FixtureAudienceBehaviorsDbOrm) => ((await by.runner.pool.pick({} as never)) as { member: { key: string } | null }).member;
  expect(await pick(as(carol))).toBeNull();
  expect((await pick(orm))?.key).toBe(runner.id);
  await orm.runner.deleteOne(runner.id as never);
}

/**
 * A pick answers the best of the runners its caller sees (#1260): the
 * principal the repositories read as, or with none whom the behaviors run
 * as, withBehaviorCaller's or the call's own caller, whose reads still list
 * every runner. The private runner ranks first, then one a team is named
 * on, one everyone but an agent run sees and one everyone sees.
 */
async function pickedAsCaller(orm: FixtureAudienceBehaviorsDbOrm): Promise<void> {
  const runners: string[] = [];
  for (const row of [
    { rank: 1, audience: 'private' },
    { rank: 2, audience: 'named', audienceNamed: [team] },
    { rank: 3, audience: 'everyone', agentAccess: 'none' },
    { rank: 4, audience: 'everyone' },
  ])
    runners.push(((await orm.runner.createOne({ owner: alice, ...row } as never)) as { id: string }).id);
  const system = orm.asSystem();
  const user = { subject: bob, permissions: [] };
  const member = { ...user, teams: [team] };
  const agent = { subject: carol, permissions: [], kind: 'agent' };
  const principal = system.as({ subject: bob, kind: 'user' } as never);
  const callers: [string, FixtureAudienceBehaviorsDbOrm, number[], number, object?][] = [
    ['the system actor', system, [1, 2, 3, 4], 1],
    ['a behavior caller that names no one', system.withBehaviorCaller({ subject: '', permissions: ['runners'] }), [1, 2, 3, 4], 1],
    ['a behavior caller alone', system.withBehaviorCaller(user), [1, 2, 3, 4], 3],
    ['a behavior caller named as the system actor', system.withBehaviorCaller({ subject: system.actingUser!, permissions: [] }), [1, 2, 3, 4], 3],
    ['a behavior caller in the team', system.withBehaviorCaller(member), [1, 2, 3, 4], 2],
    ['an agent run that acts for the owner', system.withBehaviorCaller({ ...agent, actingFor: alice, actingForKind: 'user' }), [1, 2, 3, 4], 1],
    ['an agent run that acts for a user', system.withBehaviorCaller({ ...agent, actingFor: bob }), [1, 2, 3, 4], 4],
    ["the call's own caller", system, [1, 2, 3, 4], 3, { caller: user }],
    ["the call's own caller before the behavior caller", system.withBehaviorCaller({ subject: alice, permissions: [] }), [1, 2, 3, 4], 2, { caller: member }],
    ['the principal', principal, [3, 4], 3],
    ['the user', system.withUser(bob), [3, 4], 3],
    ['the principal and the owner as the behavior caller', principal.withBehaviorCaller({ subject: alice, permissions: [] }), [3, 4], 3],
    ["the principal and a call's own caller in the team", principal, [3, 4], 3, { caller: member }],
  ];
  const answers: Record<string, unknown> = {};
  for (const [who, by, , , options] of callers) {
    const { rows } = await by.runner.findMany(undefined, { orderBy: [{ field: 'rank' }] } as never);
    const { member } = (await by.runner.pool.pick({} as never, options as never)) as { member: { order: number } | null };
    answers[who] = [rows.map((row: any) => row.rank), member?.order];
  }
  expect(answers).toEqual(Object.fromEntries(callers.map(([who, , sees, picks]) => [who, [sees, picks]])));
  for (const id of runners) await orm.runner.deleteOne(id as never);
}

/**
 * A pick chooses among the runners its caller sees (#1260): a private one
 * ranks first, then one a team is named on, then two everyone sees, the
 * last of which a party's grant reaches. Each caller picks the best of its
 * own, the system actor of every one; with every one out, each is told the
 * soonest time of its own.
 */
async function pickedAmongSeen(orm: FixtureAudienceBehaviorsDbOrm, as: (user: string) => FixtureAudienceBehaviorsDbOrm): Promise<void> {
  const runners: string[] = [];
  for (const row of [
    { rank: 1, audience: 'private' },
    { rank: 2, audience: 'named', audienceNamed: [team] },
    { rank: 3, audience: 'everyone' },
    { rank: 4, audience: 'everyone' },
  ])
    runners.push(((await orm.runner.createOne({ owner: alice, ...row } as never)) as { id: string }).id);
  const system = orm.asSystem();
  const callers: [string, FixtureAudienceBehaviorsDbOrm, number][] = [
    ['the system actor', system, 0],
    ['the owner', orm, 0],
    ['a member of the team', system.as({ subject: carol, kind: 'user', teams: [team] } as never), 1],
    ['a user', as(bob), 2],
    ['a party', system.as({ subject: carol, kind: 'party', grants: [{ id: 'g1', targetType: 'Runner', targetId: runners[3]!, reaches: {} }] } as never), 3],
  ];
  const picks = async () => {
    const out: Record<string, unknown> = {};
    for (const [who, by] of callers) {
      const { member, until } = (await by.runner.pool.pick({} as never)) as { member: { key: string } | null; until?: number };
      out[who] = member?.key ?? until;
    }
    return out;
  };
  const want = (of: (at: number) => unknown) => Object.fromEntries(callers.map(([who, , at]) => [who, of(at)]));
  expect(await picks()).toEqual(want(at => runners[at]));
  const now = Date.now();
  const back = (at: number) => now + 60_000 * (at + 10);
  for (const [at, key] of runners.entries()) await orm.runner.pool.markOut(key as never, { reason: 'quota', until: back(at) } as never);
  expect(await picks()).toEqual(want(back));
}

/** A ref block of a type's row. */
const ref = (schema: string, id: string) => ({ kind: 'ref', schema, id });

/** What run's rejection answers: the problem's status, code, message and details. */
async function refused(run: () => Promise<unknown>): Promise<{ status: number; code: string | undefined; message: string; details: unknown }> {
  const problem = await run().then(
    () => undefined,
    (error: unknown) => error
  );
  expect(problem).toBeInstanceOf(HttpProblem);
  const { status, code, message, details } = problem as HttpProblem;
  return { status, code, message, details };
}

/**
 * A ref block names a row its caller reads. One that names a row kept from
 * its caller is vetoed ref_not_found, in the words of one that names a key
 * no row holds, on a post and on an edit; the row's owner, a principal it
 * names and the system actor name it.
 */
async function refBlocks(orm: FixtureAudienceBehaviorsDbOrm, as: (user: string) => FixtureAudienceBehaviorsDbOrm): Promise<void> {
  const open = (await orm.task.createOne({ title: 'Plan the trip', owner: alice } as never)).id as string;
  const kept = (await orm.task.createOne({ title: 'Renew passport', owner: alice, audience: 'private' } as never)).id as string;
  const asCarol = as(carol);
  const post = (by: FixtureAudienceBehaviorsDbOrm, blocks: unknown[]): Promise<any> => by.task.comments.post(open as never, { body: 'See this.', blocks } as never) as Promise<any>;
  // Carol reads the open task and posts in it, and does not read the kept one.
  await expect(asCarol.task.getOne(kept as never)).rejects.toBeInstanceOf(NotFoundError);
  const hers = await post(asCarol, [ref('Task', open)]);
  expect([hers.author, hers.blocks]).toEqual([carol, [ref('Task', open)]]);
  const missing = await refused(() => post(asCarol, [ref('Task', nowhere)]));
  const reason = `block 0 refers to Task ${nowhere}, which is not an instance ${carol} may read`;
  expect(missing).toEqual({
    status: 409,
    code: 'vetoed',
    message: `behavior Comments vetoes post of Task ${open}: ${reason}`,
    details: { behavior: 'Comments', action: 'post', reason, vetoCode: 'ref_not_found', vetoDetails: { block: 0, schema: 'Task', id: nowhere } },
  });
  const held = await refused(() => post(asCarol, [ref('Task', kept)]));
  expect(JSON.parse(JSON.stringify(held).replaceAll(kept, nowhere))).toEqual(missing);
  // An edit adds none either, in the same words.
  const edit = (id: string) => asCarol.task.comments.edit(open as never, { message: hers.id, body: 'And this.', blocks: [ref('Task', open), ref('Task', id)] } as never);
  const heldEdit = await refused(() => edit(kept));
  expect(heldEdit).toMatchObject({ status: 409, code: 'vetoed', details: { vetoCode: 'ref_not_found', vetoDetails: { block: 1, schema: 'Task', id: kept } } });
  expect(JSON.parse(JSON.stringify(heldEdit).replaceAll(kept, nowhere))).toEqual(await refused(() => edit(nowhere)));
  // Its owner names it, and so does the system actor.
  expect((await post(orm, [ref('Task', kept)])).blocks).toEqual([ref('Task', kept)]);
  expect((await post(orm.asSystem(), [ref('Task', kept)])).blocks).toEqual([ref('Task', kept)]);
  // Once the row names carol, she does too.
  await orm.task.updateOne(kept as never, { audience: 'named', audienceNamed: [carol] } as never);
  expect((await post(asCarol, [ref('Task', kept)])).blocks).toEqual([ref('Task', kept)]);
}

describe('bun:sqlite', () => {
  let dir: string;
  let db: SqliteDatabase;
  let host: RulesHost;

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'audience-behaviors-db-'));
    const file = join(dir, 'tasks.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
    host = { core: initSync(), layout, store: sqliteRulesStore(db) };
  });

  afterAll(() => {
    db?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  test("the core reads a private row's audience ids as a list of UUIDs, on bun:sqlite", async () => {
    expect(layout.types.Task.own.filter(column => column.list).map(column => column.field)).toEqual(['audienceNamed', 'effectiveAudience']);
    const caller = { subject: alice, permissions: [] };
    const key = await runCreate(host, 'Task', { title: 'Renew passport', owner: alice, audience: 'private' }, caller);
    const row = await readRow(host, 'Task', key);
    expect(row!.own.effectiveAudience).toEqual([alice]);
    const action = { kind: 'operation' as const, key, useId: 'status', operation: 'transition', params: { to: 'done' } };
    expect((await execute(host, 'Task', { caller, now: Date.now(), action })).result).toEqual({ from: 'open', to: 'done' });
    // A named row's ids, its own and those it names, read alike.
    const named = await runCreate(host, 'Task', { title: 'Book flights', owner: alice, audience: 'named', audienceNamed: [bob] }, caller);
    const read = await readRow(host, 'Task', named);
    expect(read!.own.audienceNamed).toEqual([bob]);
    expect([...(read!.own.effectiveAudience as string[])].sort()).toEqual([alice, bob].sort());
  });

  test("a private row's behaviors answer its owner, and are not found for anyone else, on bun:sqlite", async () => {
    await privateRow(createSqliteOrm(db, alice), user => createSqliteOrm(db, user));
  });

  test("a named row's behaviors answer the principals it names, and are not found for anyone else, on bun:sqlite", async () => {
    await namedRow(createSqliteOrm(db, alice), user => createSqliteOrm(db, user));
  });

  test("a create that names no audience takes the table's defaults, on bun:sqlite", async () => {
    await defaultAudience(createSqliteOrm(db, alice), user => createSqliteOrm(db, user));
  });

  test("pick answers no runner its caller does not see, on bun:sqlite", async () => {
    await pickedRunner(createSqliteOrm(db, alice), user => createSqliteOrm(db, user));
  });

  test('a pick keeps to whom its reads keep to, and a behavior caller alone keeps the pick to the runners it sees, on bun:sqlite', async () => {
    await pickedAsCaller(createSqliteOrm(db, alice));
  });

  test('pick chooses among the runners its caller sees, on bun:sqlite', async () => {
    await pickedAmongSeen(createSqliteOrm(db, alice), user => createSqliteOrm(db, user));
  });

  test('a ref block names a row its caller reads, and none it is kept from, on bun:sqlite', async () => {
    await refBlocks(createSqliteOrm(db, alice), user => createSqliteOrm(db, user));
  });
});

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let orm: FixtureAudienceBehaviorsDbOrm;

  beforeAll(async () => {
    db = await database('ts_orm_audience_behaviors');
    orm = createOrm(db.pool, alice);
  });

  afterAll(async () => {
    await db?.drop();
  });

  test("a private row's behaviors answer its owner, and are not found for anyone else, on Postgres", async () => {
    await privateRow(orm, user => createOrm(db.pool, user));
  });

  test("a named row's behaviors answer the principals it names, and are not found for anyone else, on Postgres", async () => {
    await namedRow(orm, user => createOrm(db.pool, user));
  });

  test("a create that names no audience takes the table's defaults, on Postgres", async () => {
    await defaultAudience(orm, user => createOrm(db.pool, user));
  });

  test("pick answers no runner its caller does not see, on Postgres", async () => {
    await pickedRunner(orm, user => createOrm(db.pool, user));
  });

  test('a pick keeps to whom its reads keep to, and a behavior caller alone keeps the pick to the runners it sees, on Postgres', async () => {
    await pickedAsCaller(orm);
  });

  test('pick chooses among the runners its caller sees, on Postgres', async () => {
    await pickedAmongSeen(orm, user => createOrm(db.pool, user));
  });

  test('a ref block names a row its caller reads, and none it is kept from, on Postgres', async () => {
    await refBlocks(orm, user => createOrm(db.pool, user));
  });
});
