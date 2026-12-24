// Tree's copy end to end over the generated repositories (#1360): who may
// make one, what it leaves of the row it copies, and whose the new rows are.
// TestPtTreeCopyEndToEnd loads fixture-pt-copy-db, makes each of its tables a
// Workspace's, generates the package, applies the generated DDL and runs
// these cases on bun:sqlite and, as a role row-level security holds, on
// Postgres.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createTestTenantContext } from '@superschematic/http-runtime';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { AccessRefusedError, NotFoundError } from '@superschematic/http-runtime/postgres';
import { createOrm, type FixturePtCopyDbOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { alice, bob, database, dsn, heldBy, type HeldDatabase, type TestDatabase } from './harness';

const ALPHA = '00000000-0000-4000-8000-0000000000a1';
const BETA = '00000000-0000-4000-8000-0000000000b2';
const alpha = createTestTenantContext(ALPHA, 'alpha.example.test');
const beta = createTestTenantContext(BETA, 'beta.example.test');

type Row = Record<string, any>;
type As = (user?: string) => FixturePtCopyDbOrm;

/** Whoever reads a row copies it and the rows below it, and the copies are their own. */
async function copies(as: As): Promise<void> {
  const mine = as(alice).inTenant(alpha);
  const his = as(bob).inTenant(alpha);
  const seen = { audience: 'named', audienceNamed: [bob] };
  const create = async (title: string, more: Row = {}): Promise<Row> => (await mine.sheet.createOne({ title, owner: alice, ...seen, ...more } as never)) as Row;
  const top = await create('Top');
  const one = await create('One', { parentId: top.id });
  const two = await create('Two', { parentId: top.id });
  const kept = await create('Kept', { parentId: top.id, audience: 'private' });
  const before = [];
  for (const { id } of [top, one, two, kept]) before.push(await mine.sheet.getOne(id as never));

  // A row he does not see, or another tenant's, is not there to copy.
  await expect(his.sheet.tree.copy(kept.id as never, { parent: null })).rejects.toBeInstanceOf(NotFoundError);
  await expect(as(bob).inTenant(beta).sheet.tree.copy(top.id as never, {})).rejects.toBeInstanceOf(NotFoundError);

  const { id, copied } = await his.sheet.tree.copy(top.id as never, { deep: true });
  expect(copied).toBe(3);
  const copy = (await his.sheet.getOne(id as never)) as Row;
  const below = (await his.sheet.findMany({ parentId: { eq: id } } as never, { orderBy: [{ field: 'rank' }] } as never)).rows as Row[];
  expect(below.map(row => row.title)).toEqual(['One', 'Two']);
  for (const row of [copy, ...below]) {
    expect([row.owner, row.createdBy, row.updatedBy, row.audience]).toEqual([bob, bob, bob, 'private']);
    expect(row.createdAt).toEqual(row.updatedAt);
  }
  // They are in his tenant and his alone, and he may write them.
  await expect(mine.sheet.getOne(id as never)).rejects.toBeInstanceOf(NotFoundError);
  await expect(as(bob).inTenant(beta).sheet.getOne(id as never)).rejects.toBeInstanceOf(NotFoundError);
  expect(((await his.sheet.updateOne(id as never, { title: 'His' } as never)) as Row).title).toBe('His');

  // What subtree answers puts the rows of a parent in their order.
  const { rows } = await his.sheet.tree.subtree(id as never, { depth: 2 });
  expect(rows.map(row => [row.label, row.position]).sort((a, b) => (a[1]! < b[1]! ? -1 : 1))).toEqual(below.map(row => [row.title, row.rank]));

  // The rows copied are as they were: no version, updatedAt or updatedBy moved.
  const after = [];
  for (const { id } of [top, one, two, kept]) after.push(await mine.sheet.getOne(id as never));
  expect(after).toEqual(before);

  // Who calls through a grant makes no row it does not reach (D156).
  const granted = as(bob).as({ subject: bob, kind: 'party', grants: [{ id: 'g1', targetType: 'Sheet', targetId: top.id, reaches: {} }] } as never).inTenant(alpha);
  expect(((await granted.sheet.getOne(top.id as never)) as Row).title).toBe('Top');
  const { total } = await his.sheet.findMany();
  await expect(granted.sheet.tree.copy(top.id as never, {})).rejects.toBeInstanceOf(AccessRefusedError);
  expect((await his.sheet.findMany()).total).toBe(total);
}

/** On a table with levels a copy needs the level read of the row, and edit of the parent it goes under. */
async function levels(as: As): Promise<void> {
  const mine = as(alice).inTenant(alpha);
  const his = as(bob).inTenant(alpha);
  const create = async (title: string, more: Row = {}): Promise<Row> => (await mine.binder.createOne({ title, ...more } as never)) as Row;
  const read = { audience: 'named', audienceNamed: [bob] };
  const row = await create('Read', read);
  const other = await create('Other', read);
  const open = await create('Open', { ...read, audienceEdit: [bob] });
  const hidden = await create('Hidden');
  await expect(his.binder.updateOne(row.id as never, { title: 'His' } as never)).rejects.toBeInstanceOf(AccessRefusedError);
  await expect(his.binder.tree.copy(hidden.id as never, {})).rejects.toBeInstanceOf(NotFoundError);
  await expect(his.binder.tree.copy(row.id as never, { parent: other.id })).rejects.toMatchObject({ code: 'vetoed' });
  for (const parent of [null, open.id]) {
    const { id } = await his.binder.tree.copy(row.id as never, { parent });
    const copy = (await his.binder.getOne(id as never)) as Row;
    expect([copy.title, copy.parentId ?? null, copy.createdBy, copy.updatedBy, copy.audience]).toEqual(['Read', parent, bob, bob, 'private']);
  }
  expect(await mine.binder.getOne(row.id as never)).toEqual(row as never);
}

describe('bun:sqlite', () => {
  let dir: string;
  let db: SqliteDatabase;
  const as: As = user => createSqliteOrm(db, user) as unknown as FixturePtCopyDbOrm;

  beforeAll(async () => {
    dir = mkdtempSync(join(tmpdir(), 'pt-copy-db-'));
    const file = join(dir, 'sheets.db');
    const ddl = new Database(file, { create: true });
    ddl.exec(readFileSync(new URL('./create.sqlite.sql', import.meta.url), 'utf8'));
    ddl.close();
    db = openSqlite(file);
    for (const [id, name] of [[ALPHA, 'Alpha'], [BETA, 'Beta']]) await as(alice).workspace.createOne({ id, name } as never);
  });

  afterAll(() => {
    db?.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  test('a copy reads its row and belongs to who makes it, on bun:sqlite', () => copies(as));
  test("a copy needs the level read of its row and edit of its parent, on bun:sqlite", () => levels(as));
});

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let held: HeldDatabase;
  const as: As = user => createOrm(held.pool, user);

  beforeAll(async () => {
    db = await database('ts_orm_pt_copy');
    held = await heldBy(db);
    await db.pool.query(`INSERT INTO workspace (id, name) VALUES ($1, 'Alpha'), ($2, 'Beta')`, [ALPHA, BETA]);
  });

  afterAll(async () => {
    await held?.drop();
    await db?.drop();
  });

  test('a copy reads its row and belongs to who makes it, on Postgres', () => copies(as));
  test("a copy needs the level read of its row and edit of its parent, on Postgres", () => levels(as));
});
