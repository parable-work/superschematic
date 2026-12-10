// The repositories of fixture-ddl-db on Postgres, over DDL that says what
// its schema says (D83, D79): a create that leaves a defaulted field unset
// writes the value the column's DEFAULT gives a raw insert, one that leaves
// a Default<T, "now"> field unset leaves it to the database and one that
// leaves out a required timestamp is refused (D88), a value a
// column's CHECK refuses fails the write, deleting a category clears the
// references SET NULL names, a @jsonField value is a JSON object in its
// JSONB column, and an upsert by a unique @index over an expression, or
// with a where, infers that index.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { uuidToDb } from '@superschematic/http-runtime/postgres';
import { createOrm, type FixtureDdlDbOrm } from './orm';
import type { CategoryKind, GenericInt64 } from './types';
import { database, dsn, type TestDatabase } from './harness';

const personal = 'personal' as CategoryKind;
const business = 'business' as CategoryKind;
const cents = (n: number) => n as GenericInt64;

let db: TestDatabase;
let orm: FixtureDdlDbOrm;

beforeAll(async () => {
  db = await database('ts_orm_ddl');
  orm = createOrm(db.pool);
});

afterAll(async () => {
  await db?.drop();
});

/** The Postgres error a write failed with: its SQLSTATE and the constraint it names. */
async function refusal(write: Promise<unknown>): Promise<{ code?: string; constraint?: string }> {
  try {
    await write;
  } catch (error) {
    const { code, constraint } = error as { code?: string; constraint?: string };
    return { code, constraint };
  }
  throw new Error('the write was not refused');
}

describe.skipIf(dsn === '')('the DDL under the repositories', () => {
  test("a create that leaves a defaulted field unset writes what the column's DEFAULT gives a raw insert", async () => {
    const food = await orm.category.createOne({ label: 'Food', kind: personal });
    expect([food.active, food.sortOrder]).toEqual([false, 0]);
    const { rows } = await db.pool.query(`INSERT INTO category (label, kind) VALUES ('Rent', 'business') RETURNING active, sort_order`);
    expect(rows[0]).toEqual({ active: food.active, sort_order: food.sortOrder });
    const lines = await orm.lineItem.createMany([
      { amountCents: cents(100), postedAt: new Date() },
      { amountCents: cents(200), postedAt: new Date(), memo: 'rent' },
    ]);
    const raw = await db.pool.query(`INSERT INTO line_item (amount_cents, posted_at) VALUES (300, now()) RETURNING memo`);
    expect(lines.map(l => l.memo)).toEqual([raw.rows[0].memo, 'rent']);
  });

  test('a create leaves a Default<T, "now"> field and createdAt to the database, and no line is posted without postedAt', async () => {
    const line = await orm.lineItem.createOne({ amountCents: cents(600), postedAt: new Date('2026-01-02T03:04:05Z') });
    const { rows } = await db.pool.query(
      `SELECT entered_on = CURRENT_DATE AND created_at IS NOT NULL AS stamped FROM line_item WHERE id = $1`,
      [uuidToDb(line.id)],
    );
    expect(rows[0].stamped).toBe(true);
    expect(line.enteredOn).toBeTruthy();
    await expect(orm.lineItem.createOne({ amountCents: cents(601) } as never)).rejects.toThrow(/postedAt is required/);
    expect(await refusal(db.pool.query(`INSERT INTO line_item (amount_cents) VALUES (602)`))).toEqual({ code: '23502', constraint: undefined });
  });

  test("a value a column's CHECK refuses fails the write, naming the constraint", async () => {
    expect(await refusal(orm.category.createOne({ label: 'Bogus', kind: 'bogus' as CategoryKind }))).toEqual({ code: '23514', constraint: 'ck_category_kind' });
    expect(await refusal(orm.category.createOne({ label: 'Many', kind: business, sortOrder: 1001 }))).toEqual({ code: '23514', constraint: 'ck_category_sort_order' });
    const travel = await orm.category.createOne({ label: 'Travel', kind: business });
    expect(await refusal(orm.category.updateOne(travel.id, { label: '' }))).toEqual({ code: '23514', constraint: 'ck_category_label' });
  });

  test('deleting a category clears the references SET NULL names, and keeps their rows', async () => {
    const parent = await orm.category.createOne({ label: 'Household', kind: personal });
    const child = await orm.category.createOne({ label: 'Cleaning', kind: personal, parentId: parent.id });
    const line = await orm.lineItem.createOne({ categoryId: parent.id, amountCents: cents(450), postedAt: new Date() });
    await orm.category.deleteOne(parent.id);
    expect((await orm.category.getOne(child.id)).parentId).toBeNull();
    expect((await orm.lineItem.getOne(line.id)).categoryId).toBeNull();
  });

  test('a @jsonField value is a JSON object in its JSONB column, read back as the object', async () => {
    const merchant = { name: 'Corner Shop', city: 'Leeds' };
    const line = await orm.lineItem.createOne({ amountCents: cents(-350), postedAt: new Date(), merchant });
    expect(line.merchant).toEqual(merchant);
    expect((await orm.lineItem.getOne(line.id)).merchant).toEqual(merchant);
    const typed = async () =>
      (await db.pool.query(`SELECT jsonb_typeof(merchant) AS kind, merchant->>'name' AS name FROM line_item WHERE id = $1`, [uuidToDb(line.id)])).rows[0];
    expect(await typed()).toEqual({ kind: 'object', name: 'Corner Shop' });
    const moved = await orm.lineItem.updateOne(line.id, { merchant: { name: 'Corner Shop', city: null } });
    expect(moved.merchant).toEqual({ name: 'Corner Shop', city: null });
    const [unknown, known] = await orm.lineItem.createMany([
      { amountCents: cents(1), postedAt: new Date() },
      { amountCents: cents(2), postedAt: new Date(), merchant: { name: 'Market', city: null } },
    ]);
    expect([unknown!.merchant, known!.merchant]).toEqual([null, { name: 'Market', city: null }]);
  });

  test('an upsert by a unique @index over an expression, or with a where, infers the index', async () => {
    // label_lower is unique over lower(label): another case of a label is the same key.
    const groceries = await orm.category.upsertOne({ label: 'Groceries', kind: personal }, ['label'], { sortOrder: 5 });
    const again = await orm.category.upsertOne({ label: 'GROCERIES', kind: business }, ['label'], { sortOrder: 7 });
    expect([again.id, again.label, again.kind, again.sortOrder]).toEqual([groceries.id, 'Groceries', personal, 7]);
    // An upsert that sets no field updates nothing, so the held row keeps
    // its label, not the input's case of it, and its row version, xmin; it
    // reads the row back by the expression's value of the input.
    const xmin = async () => (await db.pool.query('SELECT xmin::text AS xmin FROM category WHERE id = $1', [uuidToDb(groceries.id)])).rows[0].xmin;
    const written = await xmin();
    const kept = await orm.category.upsertOneResult({ label: 'groceries', kind: business }, ['label'], {});
    expect([kept.status, kept.row.id, kept.row.label, kept.row.sortOrder]).toEqual(['unchanged', groceries.id, 'Groceries', 7]);
    expect((await orm.category.getOne(groceries.id)).label).toBe('Groceries');
    expect(await xmin()).toBe(written);
    // upsertMany and an upsert only if changed match their rows to the
    // inputs by the expression's value of each (D105): the held row
    // updates, then is left as it is.
    const many = await orm.category.upsertMany([{ label: 'groceries', kind: personal, sortOrder: 9 }], ['label'], ['sortOrder']);
    expect(many.map(r => [r.status, r.row.id, r.row.label, r.row.sortOrder])).toEqual([['updated', groceries.id, 'Groceries', 9]]);
    const same = await orm.category.upsertOneResult({ label: 'GROCERIES', kind: personal }, ['label'], { sortOrder: 9 }, { onlyIfChanged: true });
    expect([same.status, same.row.id, same.row.sortOrder]).toEqual(['unchanged', groceries.id, 9]);
    // The where's key reads back a line it left, only if changed.
    const unchanged = await orm.lineItem.upsertOneResult({ externalId: 'bank-0', amountCents: cents(1), postedAt: new Date() }, ['externalId'], { amountCents: cents(1) }, { onlyIfChanged: true });
    expect(unchanged.status).toBe('inserted');
    expect((await orm.lineItem.upsertOneResult({ externalId: 'bank-0', amountCents: cents(1), postedAt: new Date() }, ['externalId'], { amountCents: cents(1) }, { onlyIfChanged: true })).status).toBe('unchanged');
    // external is unique among the lines that hold an external id.
    const input = { externalId: 'bank-1', amountCents: cents(100), postedAt: new Date() };
    const posted = await orm.lineItem.upsertOne(input, ['externalId'], { amountCents: cents(100) });
    const cleared = await orm.lineItem.upsertOne({ ...input, amountCents: cents(150) }, ['externalId'], { amountCents: cents(150) });
    expect([cleared.id, cleared.amountCents]).toEqual([posted.id, 150]);
    const { rows } = await db.pool.query(`SELECT count(*)::int AS n FROM line_item WHERE external_id = 'bank-1'`);
    expect(rows[0].n).toBe(1);
  });
});
