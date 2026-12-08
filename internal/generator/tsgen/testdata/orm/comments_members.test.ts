// A Comments ref block that names a version graph's member (#1037), end to
// end. TestCommentsRefsToGraphMembersEndToEnd loads fixture-comment-members-db (a
// Doc that holds a conversation; a Plan, a graph's root, its owner's alone
// unless it says otherwise; its members Item and Stage, whose status is a
// Workflow), generates the package, type-checks it, applies the generated
// DDL and runs these cases: on bun:sqlite, the generated repositories on
// SQLite (orm-sqlite.ts) and the HTTP runtime's adapter run directly; on
// Postgres, the generated repositories and the graph's generated facade.
//
// A ref block names a member by its entity key, which every ref's row of
// it shares. The member is live when a ref that is not discarded holds a
// row of it that is no tombstone, under a root that is live. A key that
// names no live member, and a member whose root the caller may not read,
// are vetoed ref_not_found in the same words, so the answer never says
// which. The system actor reads every root, and the adapter run with no
// caller checks that the member is live alone.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { initSync } from '@superschematic/rules';
import { execute, sqliteRulesStore, type RulesHost } from '@superschematic/http-runtime/d1';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { HttpProblem } from '@superschematic/http-runtime';
import { pgPool } from '@superschematic/versiongraph/postgres';
import { fixtureCommentMembersDbRules as layout, createOrm, type FixtureCommentMembersDbOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { PlanGraph } from './versiongraph';
import { alice, aliceHyphenated, bob, database, dsn, type TestDatabase } from './harness';

/** A key no row and no member holds. */
const nowhere = '2aZ9QxW4rT6yU8iO0pL1kJ';

/** A ref block of a type's row or member. */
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

/** The veto of a ref block that names nothing its caller may read: block index of an operation of doc, as subject. */
function veto(operation: string, doc: string, index: number, schema: string, id: string, subject: string): unknown {
  const reason = `block ${index} refers to ${schema} ${id}, which is not an instance ${subject} may read`;
  return {
    status: 409,
    code: 'vetoed',
    message: `behavior Comments vetoes ${operation} of Doc ${doc}: ${reason}`,
    details: { behavior: 'Comments', action: operation, reason, vetoCode: 'ref_not_found', vetoDetails: { block: index, schema, id } },
  };
}

/** A plan of alice's, private unless audience says otherwise, with a primary line and a change set. */
async function plan(orm: FixtureCommentMembersDbOrm, title: string): Promise<{ id: string; main: string; draft: string }> {
  const root = (await orm.plan.createOne({ title, owner: alice } as never)) as any;
  const main = (await orm.planRef.createOne({ rootId: root.id, name: 'main' } as never)) as any;
  const draft = (await orm.planRef.createOne({ rootId: root.id, name: 'draft', parentRefId: main.id } as never)) as any;
  return { id: root.id, main: main.id, draft: draft.id };
}

/** A ref's row of an item: a new entity's, or with entityKey another ref's row of that entity. */
async function item(orm: FixtureCommentMembersDbOrm, planId: string, refId: string, name: string, more: Record<string, unknown> = {}): Promise<{ id: string; entityKey: string }> {
  const row = (await orm.item.createOne({ planId, refId, name, ...more } as never)) as any;
  return { id: row.id, entityKey: row.entityKey };
}

/** A document of alice's. */
async function doc(orm: FixtureCommentMembersDbOrm, title: string): Promise<string> {
  return ((await orm.doc.createOne({ title } as never)) as any).id;
}

const post = (as: FixtureCommentMembersDbOrm, key: string, blocks: unknown[], body = 'See this.'): Promise<any> => as.doc.comments.post(key as never, { body, blocks } as never) as Promise<any>;

/** The reproduction (#1037): a ref block names a member by its entity key. */
async function namesAMember(orm: FixtureCommentMembersDbOrm): Promise<void> {
  const p = await plan(orm, 'Launch');
  const tent = await item(orm, p.id, p.draft, 'Tent');
  const key = await doc(orm, 'Packing list');
  const posted = await post(orm, key, [ref('Item', tent.entityKey)]);
  expect(posted.blocks).toEqual([ref('Item', tent.entityKey)]);
  const read = (await orm.doc.comments.getMessage(key as never, { message: posted.id } as never)) as any;
  expect(read.blocks).toEqual([ref('Item', tent.entityKey)]);
}

/** Each key that names no live member is vetoed, in the same words. */
async function namesNoLiveMember(orm: FixtureCommentMembersDbOrm): Promise<void> {
  const p = await plan(orm, 'Trek');
  const key = await doc(orm, 'Trek notes');
  const refusedBlock = async (id: string) => expect(await refused(() => post(orm, key, [ref('Item', id)]))).toEqual(veto('post', key, 0, 'Item', id, alice));

  // No member has the key.
  await refusedBlock(nowhere);
  // A member's row id is no entity key.
  const rope = await item(orm, p.id, p.draft, 'Rope');
  expect(rope.id).not.toBe(rope.entityKey);
  await refusedBlock(rope.id);
  // Its only row is a tombstone: the entity is deleted on its ref.
  const stove = await item(orm, p.id, p.draft, 'Stove', { deletedOnRef: true });
  await refusedBlock(stove.entityKey);
  // It is live on one ref and deleted on another: it is live.
  const lamp = await item(orm, p.id, p.main, 'Lamp');
  await item(orm, p.id, p.draft, 'Lamp', { entityKey: lamp.entityKey, deletedOnRef: true });
  expect((await post(orm, key, [ref('Item', lamp.entityKey)])).blocks).toEqual([ref('Item', lamp.entityKey)]);
  // Its only row is on a discarded ref.
  const other = (await orm.planRef.createOne({ rootId: p.id, name: 'other', parentRefId: p.main } as never)) as any;
  const axe = await item(orm, p.id, other.id, 'Axe');
  expect((await post(orm, key, [ref('Item', axe.entityKey)])).blocks).toHaveLength(1);
  await orm.planRef.deleteOne(other.id as never);
  await refusedBlock(axe.entityKey);
  // Its root is deleted.
  const gone = await plan(orm, 'Cancelled');
  const map = await item(orm, gone.id, gone.draft, 'Map');
  expect((await post(orm, key, [ref('Item', map.entityKey)])).blocks).toHaveLength(1);
  await orm.plan.deleteOne(gone.id as never);
  await refusedBlock(map.entityKey);
  // A type the database does not have, as before.
  expect(await refused(() => post(orm, key, [ref('Ghost', rope.entityKey)]))).toEqual(veto('post', key, 0, 'Ghost', rope.entityKey, alice));
}

/** A member whose root its caller may not read is vetoed as a key that names nothing is. */
async function keptFromItsRoot(orm: FixtureCommentMembersDbOrm, as: (user: string) => FixtureCommentMembersDbOrm): Promise<void> {
  const p = await plan(orm, 'Private plan');
  const tent = await item(orm, p.id, p.draft, 'Tent');
  const key = await doc(orm, 'Shared notes');
  const asBob = as(bob);
  await expect(asBob.plan.getOne(p.id as never)).rejects.toThrow();
  // Bob reads the document, and posts in it.
  expect((await post(asBob, key, [], 'Hello.')).author).toBe(bob);
  const kept = await refused(() => post(asBob, key, [ref('Item', tent.entityKey)]));
  expect(kept).toEqual(veto('post', key, 0, 'Item', tent.entityKey, bob));
  const missing = await refused(() => post(asBob, key, [ref('Item', nowhere)]));
  expect(JSON.parse(JSON.stringify(kept).replaceAll(tent.entityKey, nowhere))).toEqual(missing);
  // Its owner names it.
  expect((await post(orm, key, [ref('Item', tent.entityKey)])).blocks).toHaveLength(1);
  // Once the plan names bob, he does too.
  await orm.plan.updateOne(p.id as never, { audience: 'named', audienceNamed: [bob] } as never);
  expect((await post(asBob, key, [ref('Item', tent.entityKey)])).blocks).toEqual([ref('Item', tent.entityKey)]);
}

/** The system actor reads every root, so it names a member of a private plan, and no dead one. */
async function asTheSystem(orm: FixtureCommentMembersDbOrm): Promise<void> {
  const p = await plan(orm, 'Private plan');
  const tent = await item(orm, p.id, p.draft, 'Tent');
  const stove = await item(orm, p.id, p.draft, 'Stove', { deletedOnRef: true });
  const key = await doc(orm, 'Job notes');
  const system = orm.asSystem();
  expect((await post(system, key, [ref('Item', tent.entityKey)])).blocks).toEqual([ref('Item', tent.entityKey)]);
  expect(await refused(() => post(system, key, [ref('Item', stove.entityKey)]))).toMatchObject({ status: 409, code: 'vetoed', details: { vetoCode: 'ref_not_found' } });
}

/** An edit adds a ref block to a live member, keeps a block it held, and adds none to a dead one. */
async function edits(orm: FixtureCommentMembersDbOrm): Promise<void> {
  const p = await plan(orm, 'Launch');
  const tent = await item(orm, p.id, p.draft, 'Tent');
  const stove = await item(orm, p.id, p.draft, 'Stove');
  const key = await doc(orm, 'Packing list');
  const posted = await post(orm, key, [], 'What to bring.');
  const edit = (blocks: unknown[], body: string): Promise<any> => orm.doc.comments.edit(key as never, { message: posted.id, body, blocks } as never) as Promise<any>;
  expect((await edit([ref('Item', tent.entityKey)], 'Bring the tent.')).blocks).toEqual([ref('Item', tent.entityKey)]);
  // The tent is deleted on its ref: the block the message held stays, and
  // an edit adds no other to it.
  await orm.item.updateOne(tent.id as never, { deletedOnRef: true } as never);
  expect((await edit([ref('Item', tent.entityKey), ref('Item', stove.entityKey)], 'Bring both.')).blocks).toEqual([ref('Item', tent.entityKey), ref('Item', stove.entityKey)]);
  const dead = await item(orm, p.id, p.draft, 'Kettle', { deletedOnRef: true });
  expect(await refused(() => edit([ref('Item', tent.entityKey), ref('Item', dead.entityKey)], 'Bring a kettle.'))).toEqual(veto('edit', key, 1, 'Item', dead.entityKey, alice));
}

/** A ref block to a row of a table that composes behaviors is held by the row's key, as before. */
async function namesARow(orm: FixtureCommentMembersDbOrm): Promise<void> {
  const key = await doc(orm, 'Notes');
  const other = await doc(orm, 'Minutes');
  expect((await post(orm, key, [ref('Doc', other)])).blocks).toEqual([ref('Doc', other)]);
  expect(await refused(() => post(orm, key, [ref('Doc', nowhere)]))).toEqual(veto('post', key, 0, 'Doc', nowhere, alice));
}

/**
 * A member the layout holds as a table too: its row's key names it, as
 * before, and so does its entity key. By its entity key it is its root's to
 * read, and by its row's key its own table's, as getOne of it is.
 */
async function namesAMemberTable(orm: FixtureCommentMembersDbOrm, as: (user: string) => FixtureCommentMembersDbOrm): Promise<void> {
  const p = await plan(orm, 'Launch');
  const stage = (await orm.stage.createOne({ planId: p.id, refId: p.draft, name: 'Pack' } as never)) as any;
  expect(stage.id).not.toBe(stage.entityKey);
  const key = await doc(orm, 'Stages');
  expect((await post(orm, key, [ref('Stage', stage.id)])).blocks).toEqual([ref('Stage', stage.id)]);
  expect((await post(orm, key, [ref('Stage', stage.entityKey)])).blocks).toEqual([ref('Stage', stage.entityKey)]);
  expect(await refused(() => post(orm, key, [ref('Stage', nowhere)]))).toEqual(veto('post', key, 0, 'Stage', nowhere, alice));
  // By its entity key it is the root's to read.
  expect(await refused(() => post(as(bob), key, [ref('Stage', stage.entityKey)]))).toEqual(veto('post', key, 0, 'Stage', stage.entityKey, bob));
  // By its row's key it is its own table's to read, as any row of a table
  // the layout holds: a stage has no audience of its own, so bob, who may
  // not read the plan, reads the stage's row, and names it by that key.
  expect(((await as(bob).stage.getOne(stage.id as never)) as any).name).toBe('Pack');
  expect((await post(as(bob), key, [ref('Stage', stage.id)])).blocks).toEqual([ref('Stage', stage.id)]);
}

const shared: { readonly name: string; readonly run: (orm: FixtureCommentMembersDbOrm, as: (user: string) => FixtureCommentMembersDbOrm) => Promise<void> }[] = [
  { name: "a ref block names a graph member by its entity key, and the message's record holds the block", run: namesAMember },
  { name: 'a key that names no live member is vetoed', run: namesNoLiveMember },
  { name: "a caller who may not read the member's root is vetoed, in the words of a key that names nothing", run: keptFromItsRoot },
  { name: 'the system actor names a member of any root', run: asTheSystem },
  { name: 'an edit adds a ref block to a member, and keeps one whose member is gone', run: edits },
  { name: 'a ref block to a row of a table that composes behaviors is held by its key, as before', run: namesARow },
  { name: "a member the layout holds as a table too is named by its row's key or by its entity key", run: namesAMemberTable },
];

describe('bun:sqlite', () => {
  let dir: string;
  let db: SqliteDatabase;

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'comment-members-db-'));
    const file = join(dir, 'plans.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
  });

  afterAll(() => {
    db?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  for (const each of shared) {
    test(`${each.name}, on bun:sqlite`, async () => {
      await each.run(createSqliteOrm(db, alice), user => createSqliteOrm(db, user));
    });
  }

  test('the adapter run with no caller checks that the member is live alone, on bun:sqlite', async () => {
    const orm = createSqliteOrm(db, alice);
    const p = await plan(orm, 'Private plan');
    const tent = await item(orm, p.id, p.draft, 'Tent');
    const stove = await item(orm, p.id, p.draft, 'Stove', { deletedOnRef: true });
    const key = await doc(orm, 'Adapter notes');
    // A host with no reaches: bob, who may not read the plan, names its
    // live member, since nothing says whom the host reads as.
    const host: RulesHost = { core: initSync(), layout, store: sqliteRulesStore(db) };
    const run = (id: string) => execute(host, 'Doc', { caller: { subject: bob, permissions: [] }, now: Date.now(), action: { kind: 'operation', key, useId: 'Comments', operation: 'post', params: { body: 'See this.', blocks: [ref('Item', id)] } } });
    expect(((await run(tent.entityKey)).result as any).blocks).toEqual([ref('Item', tent.entityKey)]);
    expect(await refused(() => run(stove.entityKey))).toEqual(veto('post', key, 0, 'Item', stove.entityKey, bob));
    // With one, the host asks it of the member's root, by its type and key.
    const asked: [string, string][] = [];
    const answering = (answer: boolean): RulesHost => ({
      ...host,
      reaches: async (type, root) => {
        asked.push([type, root]);
        return answer;
      },
    });
    const through = (to: RulesHost, id: string) => execute(to, 'Doc', { caller: { subject: bob, permissions: [] }, now: Date.now(), action: { kind: 'operation', key, useId: 'Comments', operation: 'post', params: { body: 'See this.', blocks: [ref('Item', id)] } } });
    expect(await refused(() => through(answering(false), tent.entityKey))).toEqual(veto('post', key, 0, 'Item', tent.entityKey, bob));
    expect(((await through(answering(true), tent.entityKey)).result as any).blocks).toHaveLength(1);
    expect(asked).toEqual([
      ['Plan', p.id],
      ['Plan', p.id],
    ]);
  });
});

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let orm: FixtureCommentMembersDbOrm;

  beforeAll(async () => {
    db = await database('ts_orm_comment_members');
    orm = createOrm(db.pool, alice);
  });

  afterAll(async () => {
    await db?.drop();
  });

  for (const each of shared) {
    test(`${each.name}, on Postgres`, async () => {
      await each.run(orm, user => createOrm(db.pool, user));
    });
  }

  test("a member the graph's engine saved is named, and not one it deleted or whose change set it discarded, on Postgres", async () => {
    const graph = new PlanGraph(pgPool(db.pool as never), { actor: aliceHyphenated });
    const root = ((await orm.plan.createOne({ title: 'Expedition', owner: alice } as never)) as any).id as string;
    const main = await graph.createPrimary(root, 'main');
    const draft = await graph.branch(main.id, 'gear');
    const saved = await graph.save(draft.id, draft.version, { item: { upsert: [{ name: 'Tent' }, { name: 'Stove' }] as never } });
    const [tent, stove] = saved.saved.item.map(row => (row as any).entityKey as string);
    const key = await doc(orm, 'Expedition notes');
    expect((await post(orm, key, [ref('Item', tent!), ref('Item', stove!)])).blocks).toEqual([ref('Item', tent!), ref('Item', stove!)]);
    // The engine deletes the stove on the change set: its row there is a tombstone.
    const deleted = await graph.save(draft.id, saved.ref.version, { item: { delete: [stove!] } });
    expect(await refused(() => post(orm, key, [ref('Item', stove!)]))).toEqual(veto('post', key, 0, 'Item', stove!, alice));
    // A member saved on a change set the engine then discards.
    const other = await graph.branch(main.id, 'tools');
    const tools = await graph.save(other.id, other.version, { item: { upsert: [{ name: 'Axe' }] as never } });
    const axe = (tools.saved.item[0] as any).entityKey as string;
    expect((await post(orm, key, [ref('Item', axe)])).blocks).toHaveLength(1);
    await graph.discard(other.id, tools.ref.version);
    expect(await refused(() => post(orm, key, [ref('Item', axe)]))).toEqual(veto('post', key, 0, 'Item', axe, alice));
    // The tent, merged into the primary line, outlives its change set.
    const committed = await graph.commit(draft.id, deleted.ref.version);
    await graph.merge(draft.id, main.id, main.version);
    await graph.discard(draft.id, committed.ref.version);
    expect((await post(orm, key, [ref('Item', tent!)])).blocks).toEqual([ref('Item', tent!)]);
    // Bob, who may not read the plan, names none of it.
    expect(await refused(() => post(createOrm(db.pool, bob), key, [ref('Item', tent!)]))).toEqual(veto('post', key, 0, 'Item', tent!, bob));
  });
});
