// fixture-list-defaults-db's Generic.JSON columns declared Default<T, V> on
// Postgres (#1055): the default is the value V's text parses to, a JSON
// list and a JSON object, not the text. A create that leaves the field
// unset writes what the column's DEFAULT gives a raw insert, and a create
// that sets it writes its value.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { createOrm, tastingTable, type FixtureListDefaultsDbOrm } from './orm';
import { database, dsn, type TestDatabase } from './harness';

let db: TestDatabase;
let orm: FixtureListDefaultsDbOrm;

beforeAll(async () => {
  db = await database('ts_orm_json_defaults');
  orm = createOrm(db.pool);
});

afterAll(async () => {
  await db?.drop();
});

const scoring = { scale: [1, 2.5], blind: true, by: null, rule: 'one as two' };
const tasting = {
  retastedAt: [],
  retastedOn: [],
  repouredAt: [],
  flights: [],
  openedAt: {},
  bottledAt: new Date('2026-01-02T03:04:05Z'),
};

describe.skipIf(dsn === '')('a JSON default under the repositories', () => {
  test("a create that leaves a Generic.JSON field with a default unset writes the value the default's text parses to", async () => {
    const column = (name: string) => tastingTable.columns.find(c => c.name === name)?.default;
    expect([column('notes'), column('scoring')]).toEqual([[], scoring]);

    const made = await orm.tasting.createOne(tasting);
    expect([made.notes, made.scoring]).toEqual([[], scoring]);
    // The one row so far.
    const stored = await db.pool.query(`SELECT jsonb_typeof(notes) AS notes, jsonb_typeof(scoring) AS scoring FROM tasting`);
    expect(stored.rows).toEqual([{ notes: 'array', scoring: 'object' }]);

    const raw = await db.pool.query(
      `INSERT INTO tasting (flights, opened_at, bottled_at) VALUES ('[]', '{}', '"2026-01-02T03:04:05Z"') RETURNING notes, scoring`,
    );
    expect(raw.rows[0]).toEqual({ notes: made.notes, scoring: made.scoring });
  });

  test('a create that sets a Generic.JSON field with a default writes its value', async () => {
    const made = await orm.tasting.createOne({ ...tasting, notes: ['oaky'], scoring: 'by ear' });
    expect([made.notes, made.scoring]).toEqual([['oaky'], 'by ear']);
  });
});
