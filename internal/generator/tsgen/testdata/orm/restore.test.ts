// A restore of a deleted row, with and without a patch of its own fields,
// and the list of deleted rows (#1360), end to end over the generated
// repositories. TestPtRoutesRestoreEndToEnd loads fixture-pt-routes-db,
// makes each of its tables a Workspace's, generates the package, applies the
// generated DDL and runs these cases on bun:sqlite and, as a role row-level
// security holds, on Postgres.
import { Database } from 'bun:sqlite';
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createTestTenantContext } from '@superschematic/http-runtime';
import { openSqlite, type SqliteDatabase } from '@superschematic/http-runtime/sqlite';
import { AccessRefusedError, NoUserError, NotFoundError, PageKeyError, VersionConflictError } from '@superschematic/http-runtime/postgres';
import { NoTenantError, createOrm, type FixturePtRoutesDbOrm } from './orm';
import { createOrm as createSqliteOrm } from './orm-sqlite';
import { alice, bob, database, dsn, heldBy, type HeldDatabase, type TestDatabase } from './harness';

const ALPHA = '00000000-0000-4000-8000-0000000000a1';
const BETA = '00000000-0000-4000-8000-0000000000b2';
const alpha = createTestTenantContext(ALPHA, 'alpha.example.test');
const beta = createTestTenantContext(BETA, 'beta.example.test');

type Row = Record<string, any>;
type As = (user?: string) => FixturePtRoutesDbOrm;

/** Sets when each named folder was deleted, which a test cannot leave to the clock. */
type StampDeleted = (name: string, at: string) => Promise<void>;

/** A tenant restores its deleted rows and lists them, and reads and restores no other's. */
async function restores(as: As, stamp: StampDeleted): Promise<void> {
  const mine = as(alice).inTenant(alpha);
  const create = async (name: string, more: Row = {}): Promise<Row> => (await mine.folder.createOne({ name, ...more } as never)) as Row;
  const row = await create('Plans', { position: 1 });
  const key = row.id as never;

  // A live row, and a key no row holds, are not found.
  await expect(mine.folder.restore(key)).rejects.toBeInstanceOf(NotFoundError);
  await mine.folder.deleteOne(key);
  // Another tenant finds no deleted row of this one, and with no tenant a restore is refused.
  await expect(as(alice).inTenant(beta).folder.restore(key)).rejects.toBeInstanceOf(NotFoundError);
  await expect(as(alice).folder.restore(key)).rejects.toBeInstanceOf(NoTenantError);
  expect((await as(alice).inTenant(beta).folder.findMany(null, { deletedOnly: true })).rows).toEqual([]);
  // A restore records nobody, and still asks who makes it, as a delete does.
  await expect(as().inTenant(alpha).memo.restore(key)).rejects.toBeInstanceOf(NoUserError);

  const deleted = (await mine.folder.findOne({ id: { eq: key } } as never, { deletedOnly: true })) as Row;
  expect(deleted.deletedBy).toBe(alice);
  // A version it is not at is a conflict, and the row stays deleted.
  await expect(mine.folder.restore(key, {}, { expectedVersion: 1 } as never)).rejects.toBeInstanceOf(VersionConflictError);
  const back = (await mine.folder.restore(key, {}, { expectedVersion: deleted._version } as never)) as Row;
  expect([back.name, back.deletedAt ?? null, back.deletedBy ?? null, back.updatedAt]).toEqual(['Plans', null, null, deleted.updatedAt]);
  expect(back._version).toBe(deleted._version + 1);
  expect(((await mine.folder.getOne(key)) as Row).name).toBe('Plans');

  // Its name was taken while it was deleted: a restore fails as any write
  // does and leaves the row deleted, unless its patch gives another name.
  await mine.folder.deleteOne(key);
  await create('Plans');
  await expect(mine.folder.restore(key)).rejects.toThrow();
  await expect(mine.folder.restore(key, { name: 'x'.repeat(41) } as never)).rejects.toThrow();
  await expect(mine.folder.restore(key, { deletedAt: null } as never)).rejects.toThrow();
  await expect(mine.folder.restore(key, { tags: { add: ['a'] } } as never)).rejects.toThrow();
  await expect(mine.folder.getOne(key)).rejects.toBeInstanceOf(NotFoundError);
  const renamed = (await mine.folder.restore(key, { name: 'Plans, 2', tags: ['a', 'b'] } as never)) as Row;
  expect([renamed.name, renamed.position, renamed.tags, renamed.deletedAt ?? null, renamed.updatedBy]).toEqual(['Plans, 2', 1, ['a', 'b'], null, alice]);

  // The deleted rows alone, the last deleted first unless a sort is given.
  for (const [i, name] of ['a', 'b', 'c'].entries()) {
    await mine.folder.deleteOne((await create(name, { position: i })).id as never);
    await stamp(name, `2026-01-0${i + 1}T00:00:00.000Z`);
  }
  const names = (rows: readonly unknown[]) => rows.map(row => (row as Row).name);
  const all = await mine.folder.findMany(null, { deletedOnly: true });
  expect([names(all.rows), all.total]).toEqual([['c', 'b', 'a'], 3]);
  expect(names((await mine.folder.findMany({ position: { gte: 1 } } as never, { deletedOnly: true, orderBy: [{ field: 'position' }] } as never)).rows)).toEqual(['b', 'c']);
  const first = await mine.folder.findPage(null, { deletedOnly: true, limit: 2 });
  expect(names(first.rows)).toEqual(['c', 'b']);
  const second = await mine.folder.findPage(null, { deletedOnly: true, limit: 2, after: first.next! });
  expect([names(second.rows), second.next]).toEqual([['a'], null]);
  await mine.folder.restore((first.next as Row).id);
  await expect(mine.folder.findPage(null, { deletedOnly: true, limit: 2, after: first.next! })).rejects.toBeInstanceOf(PageKeyError);

  // A table that keeps no deleted rows lists none, and one that composes
  // behaviors restores its row through the core.
  await expect(mine.label.findMany(null, { deletedOnly: true } as never)).rejects.toThrow('orm: Label keeps no deleted rows of its own');
  const slip = (await mine.slip.createOne({ title: 'One' } as never)) as Row;
  const other = (await mine.slip.createOne({ title: 'Two' } as never)) as Row;
  await expect(mine.slip.restore(slip.id as never)).rejects.toBeInstanceOf(NotFoundError);
  for (const { id } of [slip, other]) await mine.slip.deleteOne(id as never);
  await expect(as(alice).inTenant(beta).slip.restore(slip.id as never)).rejects.toBeInstanceOf(NotFoundError);
  await expect(as().inTenant(alpha).slip.restore(slip.id as never)).rejects.toBeInstanceOf(NoUserError);
  const filed = (await mine.slip.restore(slip.id as never, { title: 'First' } as never)) as Row;
  expect([filed.title, filed.number, filed.deletedAt ?? null, filed.deletedBy ?? null]).toEqual(['First', slip.number, null, null]);
  expect(names((await mine.slip.findMany(null, { deletedOnly: true })).rows.map(row => ({ name: (row as Row).title })))).toEqual(['Two']);
  expect(((await mine.slip.restore(other.id as never)) as Row).title).toBe('Two');
}

/** Who reads a deleted row and may not write it is refused the level, and who does not see it finds none. */
async function levels(as: As): Promise<void> {
  const mine = as(alice).inTenant(alpha);
  const his = as(bob).inTenant(alpha);
  const create = async (name: string, more: Row = {}): Promise<any> => ((await mine.folder.createOne({ name, ...more } as never)) as Row).id;
  const read = await create('Read', { audience: 'named', audienceNamed: [bob] });
  const kept = await create('Kept', { audience: 'private' });
  const shared = await create('Shared', { audience: 'named', audienceNamed: [bob], audienceEdit: [bob] });
  for (const key of [read, kept, shared]) await mine.folder.deleteOne(key);

  await expect(his.folder.restore(read)).rejects.toBeInstanceOf(AccessRefusedError);
  await expect(his.folder.restore(kept)).rejects.toBeInstanceOf(NotFoundError);
  const seen = await his.folder.findMany(null, { deletedOnly: true });
  expect([seen.rows.map(row => (row as Row).name).sort(), seen.total]).toEqual([['Read', 'Shared'], 2]);
  expect((await his.folder.findPage(null, { deletedOnly: true })).rows).toHaveLength(2);

  // A patch that moves the row is held to the parent it names, and one that
  // shares it to its owner, as an update's are.
  const readable = await create('Readable parent', { audience: 'named', audienceNamed: [bob] });
  const hidden = await create('Hidden parent', { audience: 'private' });
  const open = await create('Open parent', { audience: 'named', audienceNamed: [bob], audienceEdit: [bob] });
  const gone = await create('Deleted parent', { audience: 'named', audienceNamed: [bob], audienceEdit: [bob] });
  await mine.folder.deleteOne(gone);
  await expect(his.folder.restore(shared, { parentId: readable } as never)).rejects.toBeInstanceOf(AccessRefusedError);
  await expect(his.folder.restore(shared, { parentId: hidden } as never)).rejects.toMatchObject({ member: 'parentId', type: 'Folder' });
  await expect(his.folder.restore(shared, { parentId: gone } as never)).rejects.toMatchObject({ member: 'parentId', type: 'Folder' });
  await expect(his.folder.restore(shared, { audience: 'everyone' } as never)).rejects.toBeInstanceOf(AccessRefusedError);
  await expect(mine.folder.getOne(shared)).rejects.toBeInstanceOf(NotFoundError);
  const moved = (await his.folder.restore(shared, { parentId: open } as never)) as Row;
  expect([moved.parentId, moved.deletedAt ?? null]).toEqual([open, null]);
}

describe('bun:sqlite', () => {
  let dir: string;
  let db: SqliteDatabase;
  const as: As = user => createSqliteOrm(db, user) as unknown as FixturePtRoutesDbOrm;

  beforeAll(async () => {
    dir = mkdtempSync(join(tmpdir(), 'pt-routes-db-'));
    const file = join(dir, 'folders.db');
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

  test("a tenant's deleted rows are restored and listed, on bun:sqlite", async () => {
    await restores(as, async (name, at) => {
      await db.prepare('UPDATE folder SET deleted_at = ?1 WHERE name = ?2').bind(at, name).run();
    });
  });

  test("the caller's level holds a restore and a list of deleted rows, on bun:sqlite", async () => {
    await db.exec('DELETE FROM folder');
    await levels(as);
  });
});

describe.skipIf(dsn === '')('Postgres', () => {
  let db: TestDatabase;
  let held: HeldDatabase;
  const as: As = user => createOrm(held.pool, user);

  beforeAll(async () => {
    db = await database('ts_orm_restore');
    held = await heldBy(db);
    await db.pool.query(`INSERT INTO workspace (id, name) VALUES ($1, 'Alpha'), ($2, 'Beta')`, [ALPHA, BETA]);
  });

  afterAll(async () => {
    await held?.drop();
    await db?.drop();
  });

  test("a tenant's deleted rows are restored and listed, on Postgres", async () => {
    await restores(as, async (name, at) => {
      await db.pool.query('UPDATE folder SET deleted_at = $1 WHERE name = $2', [at, name]);
    });
  });

  test("the caller's level holds a restore and a list of deleted rows, on Postgres", async () => {
    await db.pool.query('DELETE FROM folder');
    await levels(as);
  });
});
