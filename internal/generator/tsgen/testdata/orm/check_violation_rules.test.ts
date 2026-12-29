// A row that breaks a @check when the rules' core writes it: checktest's
// tables, a plain one and one that composes Ordered. The error names the
// check on either way. TestCheckViolationThroughTheCore runs the cases on
// Postgres, and TestCheckViolationThroughTheCoreOnSQLite on a file.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import type { FixtureOrderedDbOrm } from './orm';
import { available, featureDatabase, ormEntry, type FeatureDatabase } from './dialect';

describe.skipIf(!available)('a row that breaks a @check', () => {
  let db: FeatureDatabase;
  let orm: FixtureOrderedDbOrm;

  beforeAll(async () => {
    db = await featureDatabase('ts_orm_checks_rules');
    orm = (await ormEntry<FixtureOrderedDbOrm>()).createOrm(db.source);
  });

  afterAll(async () => {
    await db?.drop();
  });

  const titled = { name: 'CheckViolationError', table: 'Row', check: 'allowed_title', fields: ['title'], message: 'Choose another title.' };

  test("a plain table's create names the check", async () => {
    const named = { name: 'CheckViolationError', table: 'Sheet', check: 'allowed_name', fields: ['name'], message: 'Choose another name.' };
    await expect(orm.sheet.createOne({ name: 'forbidden' } as never)).rejects.toMatchObject(named);
  });

  test('a create and an update through the core name it', async () => {
    const sheet = await orm.sheet.createOne({ name: 'One' } as never);
    await expect(orm.row.createOne({ sheetId: sheet.id, title: 'forbidden' } as never)).rejects.toMatchObject(titled);
    const row = await orm.row.createOne({ sheetId: sheet.id, title: 'a1' } as never);
    await expect(orm.row.updateOne(row.id, { title: 'forbidden' } as never)).rejects.toMatchObject(titled);
    expect((await orm.row.getOne(row.id))?.title).toBe('a1');
  });
});
