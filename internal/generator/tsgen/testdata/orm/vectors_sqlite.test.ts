// fixture-vectors-db's vectors end to end on SQLite (#662):
// TestVectorsEndToEndOnSQLite generates the package with ./orm/sqlite,
// applies sqlite/create.sql to a file opened with openSqlite, and runs these
// cases without a database server. A vector is TEXT that holds its JSON
// array, held to its dimensions by a CHECK, and a list of vectors a JSON
// array of them; nearest scans the rows the filter keeps and orders them by
// the distance it computes of each, pgvector's, by each metric.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { createOrm } from './orm-sqlite';
import type { FixtureVectorsDbOrm, PassageRow } from './orm';
import { alice } from './harness';

/** The passages nearest finds, by title, nearest first. */
const titles = (neighbours: readonly { row: PassageRow }[]): string[] => neighbours.map(n => n.row.title);

describe('vectors on SQLite (openSqlite)', () => {
  let dir: string;
  let db: SqliteDatabase;
  let orm: FixtureVectorsDbOrm;

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'ts-orm-vectors-sqlite-'));
    const file = join(dir, 'vectors.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
    orm = createOrm(db, alice);
  });

  afterAll(() => {
    db?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  const text = async (sql: string): Promise<string> => {
    const row = await db.prepare(sql).first<{ text: string }>();
    return String(row?.text);
  };

  test('a vector reads and writes as its numbers, held as its JSON text, and nearest finds the neighbours by each metric', async () => {
    const ids: Record<string, string> = {};
    for (const [title, topic, embedding] of [
      ['east', 'maps', [1, 0, 0]],
      ['north-east', 'maps', [0.7, 0.7, 0]],
      ['north', 'maps', [0, 1, 0]],
      ['up', 'sky', [0, 0, 1]],
      ['far east', 'maps', [10, 0.5, 0]],
    ] as const) {
      const created = await orm.passage.createOne({ title, topic, embedding: [...embedding] });
      expect([created.embedding, created.titleEmbedding]).toEqual([[...embedding], null]);
      ids[title] = created.id;
    }
    expect(await text(`SELECT embedding AS text FROM passage WHERE title = 'north-east'`)).toBe('[0.7,0.7,0]');
    // The CHECK holds a vector to its dimensions.
    await expect(orm.passage.createOne({ title: 'flat', embedding: [1, 2] })).rejects.toThrow();
    const updated = await orm.passage.updateOne(ids.up!, { titleEmbedding: [0.25, -0.5, 1e-7] });
    expect(updated.titleEmbedding).toEqual([0.25, -0.5, 1e-7]);
    expect((await orm.passage.getOne(ids.up!)).titleEmbedding).toEqual([0.25, -0.5, 1e-7]);

    const query = [1, 0.1, 0];
    // By cosine, far east points nearer the query's way than east does,
    // however far it is.
    const cosine = await orm.passage.nearest('embedding', query, { k: 3 });
    expect(titles(cosine)).toEqual(['far east', 'east', 'north-east']);
    expect(cosine[1]!.distance).toBeCloseTo(1 - 1 / Math.sqrt(1.01), 12);
    expect(cosine.map(n => n.distance)).toEqual([...cosine.map(n => n.distance)].sort((a, b) => a - b));
    const l2 = await orm.passage.nearest('embedding', query, { k: 2, metric: 'l2' });
    expect(titles(l2)).toEqual(['east', 'north-east']);
    expect(l2[0]!.distance).toBeCloseTo(0.1, 12);
    const ip = await orm.passage.nearest('embedding', query, { k: 2, metric: 'ip' });
    expect(titles(ip)).toEqual(['far east', 'east']);
    expect(ip[0]!.distance).toBeCloseTo(-10.05, 12);
    // k unset reads every row there is, up to the default.
    expect(await orm.passage.nearest('embedding', query)).toHaveLength(5);
    expect(titles(await orm.passage.nearest('embedding', query, { filter: { topic: { eq: 'sky' } } }))).toEqual(['up']);
    expect(titles(await orm.passage.nearest('embedding', query, { k: 1, metric: 'l2', excludeIds: [ids.east!] }))).toEqual(['north-east']);
    // A selection keeps the read to the fields it names.
    const slim = await orm.passage.nearest('embedding', query, { k: 1, select: ['title'] });
    expect(slim.map(n => Object.keys(n.row).sort())).toEqual([['title']]);
    await orm.passage.deleteOne(ids.east!);
    expect(titles(await orm.passage.nearest('embedding', query, { k: 1, metric: 'l2' }))).toEqual(['north-east']);
    expect(titles(await orm.passage.nearest('embedding', query, { k: 1, metric: 'l2', includeDeleted: true }))).toEqual(['east']);
    // A row whose vector is null has no distance and is left out.
    expect(titles(await orm.passage.nearest('titleEmbedding', [0.25, -0.5, 0]))).toEqual(['up']);
    await expect(orm.passage.nearest('embedding', [1, 2])).rejects.toThrow('3 dimensions, not 2');
    await expect(orm.passage.nearest('embedding', query, { metric: 'manhattan' as never })).rejects.toThrow();

    const wide = Array.from({ length: 1024 }, (_, i) => (i === 7 ? 1 : 0));
    const seven = await orm.textEmbedding.createOne({ text: 'seven', embedding: wide });
    expect((await orm.textEmbedding.getOne(seven.id)).embedding).toEqual(wide);
    expect((await orm.textEmbedding.nearest('embedding', wide, { k: 1 })).map(n => n.row.text)).toEqual(['seven']);
  });

  test('the cosine distance from a vector of zeros is NaN, which orders last', async () => {
    const zeros = await orm.summary.createOne({ text: 'zeros', embedding: [0, 0, 0] });
    await orm.summary.createOne({ text: 'up', embedding: [0, 0, 1] });
    const near = await orm.summary.nearest('embedding', [0, 0.1, 1]);
    expect(near.map(n => n.row.text)).toEqual(['up', 'zeros']);
    expect(Number.isNaN(near[1]!.distance)).toBe(true);
    await orm.summary.deleteOne(zeros.id);
  });

  test('a @halfvec vector and list of vectors are JSON text at full precision, and nearest orders by them', async () => {
    const east = await orm.summary.createOne({ text: 'east', embedding: [1, 0, 0], chunks: [[0.5, -1, 2], [0.25, 0, -0.125]] });
    expect([east.embedding, east.chunks]).toEqual([[1, 0, 0], [[0.5, -1, 2], [0.25, 0, -0.125]]]);
    expect(await text(`SELECT chunks AS text FROM summary WHERE text = 'east'`)).toBe('[[0.5,-1,2],[0.25,0,-0.125]]');
    const north = await orm.summary.createOne({ text: 'north', embedding: [0.1, 1, 0] });
    const read = await orm.summary.getOne(north.id);
    expect([read.embedding, read.chunks]).toEqual([[0.1, 1, 0], null]);
    expect((await orm.summary.nearest('embedding', [0, 1, 0], { k: 2 })).map(n => n.row.text)).toEqual(['north', 'up']);
    const l2 = await orm.summary.nearest('embedding', [1, 0, 0], { k: 1, metric: 'l2' });
    expect([l2[0]!.row.text, l2[0]!.distance]).toEqual(['east', 0]);
    expect((await orm.summary.updateOne(north.id, { chunks: [[1, 2, 3]] })).chunks).toEqual([[1, 2, 3]]);
  });

  test('a table @table and @column name, with a sealed note beside its vector: nearest orders by the renamed column and opens each note', async () => {
    const sealed = createOrm(db, { user: alice, fieldKeys: 'AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=' });
    await sealed.chunk.createOne({ text: 'north', embedding: [0, 1, 0], note: 'private' });
    const east = await sealed.chunk.createOne({ text: 'east', embedding: [1, 0, 0] });
    expect(await text(`SELECT "chunkVector" AS text FROM "NoteChunk" WHERE "chunkText" = 'north'`)).toBe('[0,1,0]');
    expect(await text(`SELECT note AS text FROM "NoteChunk" WHERE "chunkText" = 'north'`)).not.toContain('private');
    const query = [1, 0.1, 0];
    const near = await sealed.chunk.nearest('embedding', query, { k: 2, metric: 'l2' });
    expect(near.map(n => n.row.text)).toEqual(['east', 'north']);
    expect([near[0]!.row.note, near[1]!.row.note?.reveal(), near[1]!.row.embedding]).toEqual([null, 'private', [0, 1, 0]]);
    expect((await sealed.chunk.nearest('embedding', query, { filter: { text: { in: ['north'] } } })).map(n => n.row.text)).toEqual(['north']);
    await sealed.chunk.deleteOne(east.id);
    expect((await sealed.chunk.nearest('embedding', query, { k: 1, metric: 'l2' })).map(n => n.row.text)).toEqual(['north']);
    expect((await sealed.chunk.nearest('embedding', query, { k: 1, metric: 'l2', includeDeleted: true })).map(n => n.row.text)).toEqual(['east']);
    // Without the keys, a row whose note is sealed does not open.
    await expect(createOrm(db, alice).chunk.nearest('embedding', query, { k: 1, metric: 'l2' })).rejects.toThrow();
  });
});
