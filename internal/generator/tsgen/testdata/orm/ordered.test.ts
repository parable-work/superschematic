// fixture-ordered-db's tables end to end (#1316): a sheet's rows, a
// lane's tasks and the views, each in the order a person sets.
// TestOrderedTablesEndToEnd generates the package, type-checks it, applies
// the generated create.sql in a schema of its own on Postgres and runs
// these cases through the generated repositories;
// TestOrderedTablesEndToEndOnSQLite runs the same cases with ORM_DIALECT
// sqlite over ./orm-sqlite on a file the package's sqlite/create.sql
// made. A create lands at the end of its sheet; moveBefore, moveAfter,
// moveToStart, moveToEnd and arrange place a row through the repository;
// and a findPage that names no sort reads the rows, a page at a time, in
// the order set, as a list with no sort reads in development and runtime
// mode: by what within holds, then by position, then by key, a row with
// no value of a term after those that hold one. A findPage that names a
// sort reads as it did. The Go ORM's TestOrderedTablesOnPostgres and
// TestOrderedTablesOnSQLite run the same cases.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { PageKeyError } from '@superschematic/http-runtime/postgres';
import type { FixtureOrderedDbOrm } from './orm';
import { available, featureDatabase, onSQLite, ormEntry, type FeatureDatabase } from './dialect';

const BASE62 = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz';

/** A UUID's hyphenated text from its base62 wire form, as its column holds it and as its bytes order it. */
function uuidText(key: string): string {
  let n = 0n;
  for (const c of key) n = n * 62n + BigInt(BASE62.indexOf(c));
  const hex = n.toString(16).padStart(32, '0');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

/** A row as a case reads one. */
interface Read {
  readonly id: string;
  readonly rank: string | null;
  readonly [member: string]: unknown;
}

/** Every row filter finds through a repository, limit a page, no sort named. */
async function paged(repository: any, filter: unknown, limit: number): Promise<Read[]> {
  const out: Read[] = [];
  let after: unknown = null;
  for (let pages = 0; pages < 50; pages++) {
    const page = await repository.findPage(filter, { after, limit });
    expect(page.rows.length).toBeLessThanOrEqual(limit);
    out.push(...page.rows);
    if (!page.next) return out;
    after = page.next;
  }
  throw new Error(`findPage read more than 50 pages of ${limit}`);
}

const titles = (rows: readonly Read[]) => rows.map(row => row.title);

/** One term of the handler's order: a row with no value after those that hold one, then by code point. */
function term(x: string | null | undefined, y: string | null | undefined): number {
  if ((x == null) !== (y == null)) return x == null ? 1 : -1;
  return x == null || x === y ? 0 : x < y! ? -1 : 1;
}

describe.skipIf(!available)('a table that composes Ordered', () => {
  let db: FeatureDatabase;
  let orm: FixtureOrderedDbOrm;
  let one: string;
  let two: string;
  const rows: Record<string, string> = {};

  beforeAll(async () => {
    db = await featureDatabase('ts_orm_ordered');
    if (!onSQLite) {
      // A lane compares as a language does where the database can: a
      // before B, which the table's order must not follow. The column's
      // own collation is then not the bytewise one the page compares it
      // under.
      const icu = await db.raw("SELECT 1 FROM pg_collation WHERE collname = 'en-US-x-icu'");
      if (icu.rows.length > 0) await db.raw('ALTER TABLE task ALTER COLUMN lane TYPE TEXT COLLATE "en-US-x-icu"');
    }
    orm = (await ormEntry<FixtureOrderedDbOrm>()).createOrm(db.source);
    one = String((await orm.sheet.createOne({ name: 'One' })).id);
    two = String((await orm.sheet.createOne({ name: 'Two' })).id);
  });

  afterAll(async () => {
    await db?.drop();
  });

  const of = (sheet: string) => ({ sheetId: { eq: sheet } });

  test('a create lands at the end of its sheet', async () => {
    const ranks: Record<string, string> = {};
    for (const [sheet, title] of [[one, 'a1'], [two, 'b1'], [one, 'a2'], [two, 'b2'], [one, 'a3']] as const) {
      const row = await orm.row.createOne({ sheetId: sheet, title } as never);
      expect(typeof row.rank).toBe('string');
      rows[title] = String(row.id);
      ranks[title] = row.rank!;
    }
    expect(ranks.a1! < ranks.a2! && ranks.a2! < ranks.a3! && ranks.b1! < ranks.b2!).toBe(true);
    expect(titles(await paged(orm.row, of(one), 2))).toEqual(['a1', 'a2', 'a3']);
    expect(titles(await paged(orm.row, of(two), 2))).toEqual(['b1', 'b2']);
  });

  test('a move and an arrange place a row through the repository', async () => {
    const rank = orm.row.rank;
    await rank.moveBefore(rows.a3!, { id: rows.a1! });
    expect(titles(await paged(orm.row, of(one), 2))).toEqual(['a3', 'a1', 'a2']);
    await rank.moveAfter(rows.a3!, { id: rows.a2! });
    expect(titles(await paged(orm.row, of(one), 2))).toEqual(['a1', 'a2', 'a3']);
    await rank.moveToStart(rows.a2!, {});
    expect(titles(await paged(orm.row, of(one), 2))).toEqual(['a2', 'a1', 'a3']);
    await rank.moveToEnd(rows.a2!, {});
    expect(titles(await paged(orm.row, of(one), 2))).toEqual(['a1', 'a3', 'a2']);
    const arranged = await rank.arrange({ ids: [rows.a2!, rows.a1!, rows.a3!], within: one });
    expect(arranged.moved.map(moved => moved.id)).toEqual([rows.a2!]);
    expect(titles(await paged(orm.row, of(one), 2))).toEqual(['a2', 'a1', 'a3']);
    expect(titles(await paged(orm.row, of(two), 2))).toEqual(['b1', 'b2']);
  });

  test('a list with no sort pages through both sheets in the order set', async () => {
    // Two rows of a sheet with no position, made before the table composed
    // Ordered: they read after the sheet's placed rows, by key among
    // themselves.
    for (const [id, sheet, title] of [
      ['00000000-0000-4000-8000-000000000002', one, 'a-old'],
      ['00000000-0000-4000-8000-000000000001', one, 'a-older'],
      ['00000000-0000-4000-8000-000000000003', two, 'b-old'],
    ] as const) {
      await db.raw('INSERT INTO "row" (id, sheet_id, title) VALUES ($1, $2, $3)', [id, uuidText(sheet), title]);
    }
    const all = (await orm.row.findMany(null, { limit: 100 })).rows as unknown as Read[];
    expect(all).toHaveLength(8);
    // The handler's order (ordered_sort and Order::compare): the sheet's
    // key, then the position, a row with none last, then the row's key.
    all.sort(
      (x, y) => term(uuidText(String(x.sheetId)), uuidText(String(y.sheetId))) || term(x.rank, y.rank) || term(uuidText(String(x.id)), uuidText(String(y.id)))
    );
    const first = ['a2', 'a1', 'a3', 'a-older', 'a-old'];
    const second = ['b1', 'b2', 'b-old'];
    expect(titles(all)).toEqual(uuidText(one) < uuidText(two) ? [...first, ...second] : [...second, ...first]);
    for (const limit of [1, 2, 3, 100]) {
      expect((await paged(orm.row, null, limit)).map(row => row.id)).toEqual(all.map(row => row.id));
    }
    // A read of the sheets that includes two rows of each, and names no
    // order for them, takes each sheet's first two of the order set.
    const sheets = await orm.sheet.findMany(null, { orderBy: [{ field: 'name' }], include: { rows: { limit: 2 } } } as never);
    expect((sheets.rows as any[]).map(sheet => `${sheet.name}:${sheet.rows.map((row: Read) => row.title).join(',')}`)).toEqual(['One:a2,a1', 'Two:b1,b2']);
    // An empty list of sorts names none.
    const none = await orm.row.findPage(null, { sort: [], limit: 100 });
    expect(none.rows.map(row => row.id)).toEqual(all.map(row => row.id));
  });

  test('a list with a sort reads as it did', async () => {
    const byTitle = await orm.row.findPage(null, { sort: { field: 'title' }, limit: 100 });
    expect(byTitle.rows).toHaveLength(8);
    expect(byTitle.rows.map(row => row.title)).toEqual(byTitle.rows.map(row => row.title).sort());
    const byKey = await orm.row.findPage(null, { sort: { field: 'id' }, limit: 3 });
    const next = await orm.row.findPage(null, { sort: { field: 'id' }, limit: 100, after: byKey.next });
    const keys = [...byKey.rows, ...next.rows].map(row => uuidText(String(row.id)));
    expect(keys).toHaveLength(8);
    expect(keys).toEqual([...keys].sort());
  });

  test("a page key whose row is gone names no place in the table's order", async () => {
    const three = String((await orm.sheet.createOne({ name: 'Three' })).id);
    const gone = await orm.row.createOne({ sheetId: three, title: 'c1' } as never);
    await orm.row.createOne({ sheetId: three, title: 'c2' } as never);
    await orm.row.deleteOne(gone.id);
    await expect(orm.row.findPage(of(three) as never, { after: { id: gone.id } })).rejects.toBeInstanceOf(PageKeyError);
  });

  test('tasks page by their lane, bytewise, those of no lane last', async () => {
    for (const [title, lane] of [['t1', 'b'], ['t2', ''], ['t3', 'B'], ['t4', 'b'], ['t5', 'a'], ['t6', ''], ['t7', 'B']] as const) {
      const task = await orm.task.createOne((lane === '' ? { title } : { title, lane }) as never);
      expect(typeof task.rank).toBe('string');
    }
    // Code points order B before a and b, where a language's collation
    // orders a first; the tasks of no lane are a group, read last.
    for (const limit of [2, 3, 100]) {
      expect(titles(await paged(orm.task, null, limit))).toEqual(['t3', 't7', 't5', 't1', 't4', 't2', 't6']);
    }
  });

  test('views page in the one order of the table, those with no position last', async () => {
    const made: string[] = [];
    for (const name of ['v1', 'v2', 'v3']) made.push(String((await orm.view.createOne({ name } as never)).id));
    // The behaviors' code makes a view's key, of the version the schema names.
    expect(made.map(id => uuidText(id)[14])).toEqual(['7', '7', '7']);
    await db.raw('INSERT INTO "view" (id, "name") VALUES ($1, $2)', ['00000000-0000-4000-8000-000000000004', 'v-old']);
    await orm.view.rank.moveToStart(made[2]!, {});
    for (const limit of [1, 2, 100]) {
      expect((await paged(orm.view, null, limit)).map(view => view.name)).toEqual(['v3', 'v1', 'v2', 'v-old']);
    }
  });
});
