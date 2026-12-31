// fixture-json-kinds-db end to end: the repositories over columns that hold
// one kind of JSON, as their types say. TestJSONKindsEndToEnd generates the
// package, type-checks it, applies the generated create.sql in a schema of
// its own on Postgres and runs these cases; TestJSONKindsEndToEndOnSQLite
// runs the same on a file the package's sqlite/create.sql made.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import type { FixtureJsonKindsDbOrm } from './orm';
import { alice } from './harness';
import { available, featureDatabase, onSQLite, ormEntry, type FeatureDatabase } from './dialect';

let db: FeatureDatabase;
let orm: FixtureJsonKindsDbOrm;

beforeAll(async () => {
  if (!available) return;
  db = await featureDatabase('ts_json_kinds');
  orm = (await ormEntry<FixtureJsonKindsDbOrm>()).createOrm(db.source, alice);
});

afterAll(async () => {
  await db?.drop();
});

const parcel = {
  tags: ['a'],
  stops: [{ street: '1 Main St', city: 'Oslo' }],
  grid: [[1], []],
  steps: ['pack'],
  labels: { size: 'S' },
  address: { street: '2 Main St', city: 'Oslo' },
  payload: 1,
};

/** The message a statement failed with, or undefined. */
async function failure(call: Promise<unknown>): Promise<string | undefined> {
  try {
    await call;
  } catch (error) {
    return (error as Error).message.toLowerCase();
  }
  return undefined;
}

describe.skipIf(!available)('columns that hold one kind of JSON', () => {
  test('a create refuses null for a list, a map and an object, as it refuses a missing one', async () => {
    for (const member of ['tags', 'stops', 'grid', 'steps', 'labels', 'address'] as const) {
      const { [member]: _, ...rest } = parcel;
      await expect(orm.parcel.createOne({ ...parcel, [member]: null } as never)).rejects.toThrow(`${member} is required`);
      await expect(orm.parcel.createOne(rest as never)).rejects.toThrow(`${member} is required`);
    }
  });

  test('an update refuses null for a required one, and sets an optional one to SQL NULL', async () => {
    const row = await orm.parcel.createOne({ ...parcel, marks: ['m'], former: parcel.address, notes: { a: 1 } });
    for (const member of ['tags', 'labels', 'address'] as const) {
      await expect(orm.parcel.updateOne(row.id, { [member]: null } as never)).rejects.toThrow(`${member} cannot be null`);
    }
    const cleared = await orm.parcel.updateOne(row.id, { marks: null, former: null, notes: null, tags: [], labels: {} });
    expect([cleared.marks, cleared.former, cleared.notes, cleared.tags, cleared.labels]).toEqual([null, null, null, [], {}]);
  });

  test('a value of any kind keeps the JSON null', async () => {
    const row = await orm.parcel.createOne({ ...parcel, payload: null } as never);
    expect(row.payload).toBeNull();
    const { rows } = await db.raw(onSQLite ? "SELECT payload AS held FROM parcel WHERE payload = 'null'" : "SELECT payload::text AS held FROM parcel WHERE payload = 'null'");
    expect(rows.map(held => held.held)).toEqual(['null']);
    expect((await orm.parcel.updateOne(row.id, { payload: [null] })).payload).toEqual([null]);
  });

  test('a scalar that is a map is stored and read as one, and null is no value of it', async () => {
    // SQL writes the row: on Postgres the ORM does not write changes, a native
    // array of JSON values, as an array yet.
    const id = '00000000-0000-4000-8000-000000000001';
    await db.raw('INSERT INTO depot (id, signs) VALUES ($1, $2)', [id, '{"door": "left"}']);
    expect((await orm.depot.getOne(id))?.signs).toEqual({ door: 'left' });
    expect((await orm.depot.updateOne(id, { signs: { gate: 'right' } } as never)).signs).toEqual({ gate: 'right' });
    await expect(orm.depot.updateOne(id, { signs: null } as never)).rejects.toThrow('signs cannot be null');
    await expect(orm.depot.createOne({ signs: null, changes: [] } as never)).rejects.toThrow('signs is required');
  });

  test('a create that leaves out a list or a map with a default takes it', async () => {
    const row = await orm.parcel.createOne(parcel);
    expect([row.rules, row.limits, row.seen]).toEqual([['weigh', 'seal'], { height: 3, weight: 20 }, []]);
    const given = await orm.parcel.createOne({ ...parcel, rules: [], limits: {}, seen: ['x'] });
    expect([given.rules, given.limits, given.seen]).toEqual([[], {}, ['x']]);
  });

  test('the database refuses every other kind of JSON, and a list of another length', async () => {
    const set = (column: string, value: string) => failure(db.raw(`UPDATE parcel SET ${column} = $1`, [value]));
    const kinds = { list: '[]', object: '{}', null: 'null', text: '"a"', number: '1', boolean: 'true' };
    const columns = { tags: 'list', stops: 'list', grid: 'list', marks: 'list', rules: 'list', labels: 'object', address: 'object', former: 'object', notes: 'object', limits: 'object' };
    for (const [column, kind] of Object.entries(columns)) {
      for (const [other, value] of Object.entries(kinds)) {
        const message = await set(column, value);
        expect([column, other, message?.includes('check constraint') ?? true]).toEqual([column, other, true]);
        expect([column, other, message === undefined]).toEqual([column, other, other === kind]);
      }
    }
    const taken = await Promise.all(['["a"]', '["a","b","c"]', '[]', '["a","b","c","d"]', '{}'].map(async value => (await set('steps', value)) === undefined));
    expect(taken).toEqual([true, true, false, false, false]);
  });
});
