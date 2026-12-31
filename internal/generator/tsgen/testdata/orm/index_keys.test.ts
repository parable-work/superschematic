// fixture-index-keys-db end to end: the repositories over indexes whose keys
// say more than a field's name. TestIndexKeysEndToEnd generates the package,
// type-checks it, applies the generated create.sql in a schema of its own on
// Postgres and runs these cases; TestIndexKeysEndToEndOnSQLite runs the same
// on a file the package's sqlite/create.sql made.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { NotFoundError } from '@superschematic/http-runtime/postgres';
import type { FixtureIndexKeysDbOrm } from './orm';
import { alice } from './harness';
import { available, featureDatabase, ormEntry, type FeatureDatabase } from './dialect';

let db: FeatureDatabase;
let orm: FixtureIndexKeysDbOrm;

beforeAll(async () => {
  if (!available) return;
  db = await featureDatabase('ts_index_keys');
  orm = (await ormEntry<FixtureIndexKeysDbOrm>()).createOrm(db.source, alice);
});

afterAll(async () => {
  await db?.drop();
});

const space = async (name: string): Promise<string> => (await orm.space.createOne({ name })).id;

/** Whether a write failed on a unique index. */
async function refusedAsTaken(write: Promise<unknown>): Promise<boolean> {
  try {
    await write;
  } catch (error) {
    return /23505|unique/iu.test(`${(error as { code?: string }).code} ${(error as Error).message}`);
  }
  throw new Error('the write was not refused');
}

describe.skipIf(!available)('indexes whose keys say more than a field', () => {
  test('an upsert by a field and an expression finds the row of its space, whatever the case', async () => {
    const [here, there] = [await space('here'), await space('there')];
    const first = await orm.article.upsertOneResult({ spaceId: here, title: 'Start', views: 1 }, ['space', 'title'], { views: 1 });
    const other = await orm.article.upsertOneResult({ spaceId: there, title: 'START', views: 5 }, ['space', 'title'], { views: 5 });
    expect([first.status, other.status, other.row.id === first.row.id]).toEqual(['inserted', 'inserted', false]);
    const again = await orm.article.upsertOneResult({ spaceId: here, title: 'sTART', views: 2 }, ['space', 'title'], { views: 2 });
    expect([again.status, again.row.id, again.row.title, again.row.views]).toEqual(['updated', first.row.id, 'Start', 2]);
    const kept = await orm.article.upsertOneResult({ spaceId: here, title: 'START', views: 9 }, ['space', 'title'], {});
    expect([kept.status, kept.row.id, kept.row.title, kept.row.views]).toEqual(['unchanged', first.row.id, 'Start', 2]);
    const same = await orm.article.upsertOneResult({ spaceId: here, title: 'start', views: 2 }, ['space', 'title'], { views: 2 }, { onlyIfChanged: true });
    expect([same.status, same.row.id]).toEqual(['unchanged', first.row.id]);
    // A deleted row is out of this index, so its title is free.
    await orm.article.deleteOne(first.row.id);
    const fresh = await orm.article.upsertOneResult({ spaceId: here, title: 'START', views: 3 }, ['space', 'title'], { views: 3 });
    expect([fresh.status, fresh.row.id === first.row.id]).toEqual(['inserted', false]);
  });

  test('upsertMany matches each row to its input by every part of the key, and refuses two inputs of one', async () => {
    const [here, there] = [await space('many here'), await space('many there')];
    const inputs = [
      { spaceId: here, title: 'a, "b"', views: 1 },
      { spaceId: there, title: 'a, "b"', views: 2 },
      { spaceId: here, title: "it's", views: 3 },
    ];
    const made = await orm.article.upsertMany(inputs, ['space', 'title'], ['views']);
    expect(made.map(r => [r.status, r.row.spaceId, r.row.title, r.row.views])).toEqual(inputs.map(i => ['inserted', i.spaceId, i.title, i.views]));
    const again = await orm.article.upsertMany(
      [
        { spaceId: here, title: "IT'S", views: 3 },
        { spaceId: there, title: 'A, "B"', views: 20 },
        { spaceId: there, title: "It's", views: 4 },
      ],
      ['space', 'title'],
      ['views'],
      { onlyIfChanged: true }
    );
    expect(again.map(r => [r.status, r.row.title, r.row.views])).toEqual([
      ['unchanged', "it's", 3],
      ['updated', 'a, "b"', 20],
      ['inserted', "It's", 4],
    ]);
    expect([again[0]!.row.id, again[1]!.row.id]).toEqual([made[2]!.row.id, made[1]!.row.id]);
    await expect(
      orm.article.upsertMany(
        [
          { spaceId: here, title: 'Twice' },
          { spaceId: here, title: 'TWICE' },
        ],
        ['space', 'title'],
        ['views']
      )
    ).rejects.toThrow();
    expect((await db.raw(`SELECT 1 AS one FROM article WHERE lower(title) = 'twice'`)).rows).toHaveLength(0);
  });

  test('an upsert by two expressions over one field, and by one that reads no field', async () => {
    const word = await orm.keyword.upsertOne({ word: 'Graph', kind: 'topic', weight: 1 }, ['word', 'kind'], { weight: 1 });
    const again = await orm.keyword.upsertMany(
      [
        { word: 'GRAPH', kind: 'topic', weight: 7 },
        { word: 'graph', kind: 'person', weight: 8 },
      ],
      ['word', 'kind'],
      ['weight']
    );
    expect(again.map(r => [r.status, r.row.word, r.row.weight])).toEqual([
      ['updated', 'Graph', 7],
      ['inserted', 'graph', 8],
    ]);
    expect(again[0]!.row.id).toBe(word.id);

    const here = await space('runs');
    const run = await orm.importRun.upsertOneResult({ spaceId: here, open: true, step: 'read' }, ['space'], { step: 'read' });
    const next = await orm.importRun.upsertOneResult({ spaceId: here, open: true, step: 'write' }, ['space'], { step: 'write' });
    expect([run.status, next.status, next.row.id === run.row.id, next.row.step]).toEqual(['inserted', 'updated', true, 'write']);
    expect(await refusedAsTaken(orm.importRun.createOne({ spaceId: here, open: true }))).toBe(true);
    await orm.importRun.updateOne(run.row.id, { open: false });
    const later = await orm.importRun.upsertMany([{ spaceId: here, open: true }], ['space'], ['step']);
    expect([later[0]!.status, later[0]!.row.id === run.row.id]).toEqual(['inserted', false]);
  });

  test('a unique index that holds deleted rows keeps the value of one: no create takes it, and its restore meets no other', async () => {
    const here = await space('requests');
    const request = await orm.importRequest.createOne({ spaceId: here, token: 't1', note: 'first' });
    await orm.importRequest.deleteOne(request.id);
    expect(await refusedAsTaken(orm.importRequest.createOne({ spaceId: here, token: 't1' }))).toBe(true);
    await expect(orm.importRequest.upsertOne({ spaceId: here, token: 't1', note: 'second' }, ['space', 'token'], { note: 'second' })).rejects.toBeInstanceOf(NotFoundError);
    await expect(orm.importRequest.upsertMany([{ spaceId: here, token: 't1', note: 'third' }], ['space', 'token'], ['note'])).rejects.toBeInstanceOf(NotFoundError);
    const back = await orm.importRequest.restore(request.id);
    expect([back.id, back.token, back.note, back.deletedAt]).toEqual([request.id, 't1', 'first', null]);
    // Only a restore that takes another value can meet a row that holds it.
    const other = await orm.importRequest.createOne({ spaceId: here, token: 't2' });
    await orm.importRequest.deleteOne(other.id);
    expect(await refusedAsTaken(orm.importRequest.restore(other.id, { token: 't1' }))).toBe(true);
    expect((await orm.importRequest.restore(other.id)).token).toBe('t2');
  });

  test('a merge of two spaces removes no live row for a deleted one', async () => {
    const [from, into] = [await space('from'), await space('into')];
    const request = async (spaceId: string, token: string, deleted: boolean): Promise<string> => {
      const { id } = await orm.importRequest.createOne({ spaceId, token, note: spaceId === from ? 'from' : 'into' });
      if (deleted) await orm.importRequest.deleteOne(id);
      return id;
    };
    // token: the row of from, then the row of into, and whether each is deleted.
    for (const [token, gone, stays] of [
      ['both live', false, false],
      ['into deleted', false, true],
      ['from deleted', true, false],
      ['both deleted', true, true],
    ] as const) {
      await request(from, token, gone);
      await request(into, token, stays);
    }
    await request(from, 'from alone', false);
    await request(into, 'into alone', true);
    const result = await orm.space.mergeInto({ from, into });
    expect(result.deleted['ImportRequest']).toBe(4);
    expect(result.repointed['ImportRequest']).toBe(2);
    const { rows } = await db.raw(`SELECT token, note, deleted_at IS NOT NULL AS gone FROM import_request WHERE token IN ('both live', 'into deleted', 'from deleted', 'both deleted', 'from alone', 'into alone') ORDER BY token`);
    expect(rows.map(r => [r.token, r.note, Boolean(r.gone)])).toEqual([
      ['both deleted', 'into', true],
      ['both live', 'into', false],
      ['from alone', 'from', false],
      ['from deleted', 'into', false],
      ['into alone', 'into', true],
      ['into deleted', 'from', false],
    ]);
  });

  test('a merge finds the rows that an expression beside the relation, or over no field, would refuse', async () => {
    const [from, into] = [await space('merge from'), await space('merge into')];
    const taken = await orm.article.createOne({ spaceId: from, title: 'Welcome' });
    const free = await orm.article.createOne({ spaceId: from, title: 'Only here' });
    await orm.article.createOne({ spaceId: into, title: 'WELCOME' });
    const open = await orm.importRun.createOne({ spaceId: from, open: true });
    const closed = await orm.importRun.createOne({ spaceId: from, open: false });
    const stays = await orm.importRun.createOne({ spaceId: into, open: true });
    const result = await orm.space.mergeInto({ from, into });
    expect(result.deleted).toEqual({ Article: 1, ImportRun: 1 });
    expect(result.repointed).toEqual({ Article: 1, ImportRun: 1 });
    // The index over live articles alone lets the other keep its row, deleted.
    const deleted = async (id: string): Promise<boolean> => (await orm.article.getOne(id, { includeDeleted: true })).deletedAt !== null;
    expect([await deleted(taken.id), await deleted(free.id)]).toEqual([true, false]);
    const { rows } = await orm.importRun.findMany({ spaceId: { eq: into } });
    expect(rows.map(r => r.id).sort()).toEqual([closed.id, stays.id].sort());
    expect(rows.some(r => r.id === open.id)).toBe(false);
  });
});
