import { describe, expect, test } from 'bun:test';
import pg from 'pg';
import { connectPostgres } from './postgres';
import { parseGenericDecimalStrict } from 'superscalar/scalars';
import { PG_TYPES, canonicalDecimal, decodeRow, decodeVector, encodeParam, parseInt8, postgresTypeParsers, vectorDistance, vectorText, withTypeParsers, type RowField } from './pgcodec';
import { uuidFromDb, uuidToDb } from './uuid';
import { jsonMemberValue } from './queue-core';
import { localDateTimeOfDate, wallDateTimeText } from './pgtext';

/** The variable that names a Postgres the pool tests run against; they are skipped without it. */
const dsn = process.env.SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL ?? '';

const hyphenated = '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc';
const base62 = 'TKbHsHDO6x9RCjbs5c2u4';

describe('a UUID in its two forms', () => {
  test('uuidToDb writes either form hyphenated, uuidFromDb reads either as base62', () => {
    expect(uuidToDb(base62)).toBe(hyphenated);
    expect(uuidToDb(hyphenated.toUpperCase())).toBe(hyphenated);
    expect(uuidFromDb(hyphenated)).toBe(base62);
    expect(uuidFromDb(base62)).toBe(base62);
    expect(uuidToDb('0')).toBe('00000000-0000-0000-0000-000000000000');
    expect(uuidFromDb('00000000-0000-0000-0000-000000000000')).toBe('0');
  });

  test('text that is no UUID is refused', () => {
    expect(() => uuidToDb('not a uuid')).toThrow('is no UUID');
    expect(() => uuidFromDb(42)).toThrow('is no UUID');
    expect(() => uuidToDb('zzzzzzzzzzzzzzzzzzzzzz')).toThrow('is no UUID');
  });
});

describe('the type parsers', () => {
  test('a BIGINT is a number, refused past 2^53 - 1 either way', () => {
    expect(parseInt8('9007199254740991')).toBe(Number.MAX_SAFE_INTEGER);
    expect(parseInt8('-9007199254740991')).toBe(Number.MIN_SAFE_INTEGER);
    expect(() => parseInt8('9007199254740992')).toThrow('past 2^53 - 1');
    expect(() => parseInt8('-9007199254740993')).toThrow(RangeError);
    expect((postgresTypeParsers[PG_TYPES.int8Array] as (text: string) => unknown)('{1,NULL,3}')).toEqual([1, null, 3]);
  });

  test('a NUMERIC is its canonical text, a DATE its text', () => {
    const numeric = postgresTypeParsers[PG_TYPES.numeric] as (text: string) => unknown;
    expect(numeric('12.50')).toBe('12.5');
    expect(numeric('-0.000')).toBe('0');
    expect(numeric('00120.0450')).toBe('120.045');
    expect(numeric('NaN')).toBe('NaN');
    expect(numeric('-Infinity')).toBe('-Infinity');
    expect((postgresTypeParsers[PG_TYPES.numericArray] as (text: string) => unknown)('{1.50,NULL,2}')).toEqual(['1.5', null, '2']);
    expect((postgresTypeParsers[PG_TYPES.date] as (text: string) => unknown)('2026-10-25')).toBe('2026-10-25');
  });

  test("a wall date-time's canonical text has its seconds always and a fraction only when not zero, and no zone", () => {
    for (const [text, want] of [
      ['2026-10-31T09:00', '2026-10-31T09:00:00'],
      ['2026-10-31T09:00:00', '2026-10-31T09:00:00'],
      ['2026-10-31 09:00:30.250000', '2026-10-31T09:00:30.25'],
      ['2026-10-31t09:00:05.000', '2026-10-31T09:00:05'],
      ['12026-01-01T00:00', '12026-01-01T00:00:00'],
      ['2026-10-31T09:00:00Z', undefined],
      ['2026-10-31T09:00:00+01:00', undefined],
      ['2026-10-31T09:00:00.', undefined],
      ['2026-10-31T9:00', undefined],
      ['2026-10-31', undefined],
      ['soon', undefined],
      ['', undefined],
    ] as const) {
      expect(wallDateTimeText(text)).toBe(want as string | undefined);
    }
    expect(localDateTimeOfDate(new Date(2026, 9, 31, 9, 0, 30, 250))).toBe('2026-10-31T09:00:30.25');
    expect(localDateTimeOfDate(new Date(2026, 9, 31, 9, 0, 0, 0))).toBe('2026-10-31T09:00:00');
  });

  test("a TIMESTAMP, which has no zone, is its wall reading's text and never a Date", () => {
    const timestamp = postgresTypeParsers[PG_TYPES.timestamp] as (text: string) => unknown;
    expect(timestamp('2026-10-31 09:00:00')).toBe('2026-10-31T09:00:00');
    expect(timestamp('2026-10-31 09:00:00.25')).toBe('2026-10-31T09:00:00.25');
    expect(timestamp('2026-10-31 09:00:00.500000')).toBe('2026-10-31T09:00:00.5');
    expect(timestamp('2026-10-31 09:00:00.000')).toBe('2026-10-31T09:00:00');
    // What is no reading is as Postgres wrote it.
    expect(timestamp('infinity')).toBe('infinity');
    expect((postgresTypeParsers[PG_TYPES.timestampArray] as (text: string) => unknown)('{"2026-10-31 09:00:00",NULL}')).toEqual(['2026-10-31T09:00:00', null]);
  });

  test('withTypeParsers falls back to the parsers it wraps, for the binary format too, and changes nothing global', () => {
    const types = withTypeParsers(pg.types);
    expect(types.getTypeParser(PG_TYPES.int8)).toBe(postgresTypeParsers[PG_TYPES.int8]);
    expect(types.getTypeParser(16)).toBe(pg.types.getTypeParser(16));
    expect(types.getTypeParser(PG_TYPES.int8, 'binary')).toBe(pg.types.getTypeParser(PG_TYPES.int8, 'binary'));
    expect(pg.types.getTypeParser(PG_TYPES.int8)).not.toBe(postgresTypeParsers[PG_TYPES.int8]);
  });
});

/** A line item's columns as a types package's ./orm entry describes them. */
const lineItem: readonly RowField[] = [
  { name: 'id', column: 'id', uuid: true },
  { name: 'amountCents', column: 'amount_cents', int64: true },
  { name: 'rate', column: 'rate', numeric: true },
  { name: 'bookedOn', column: 'booked_on', date: true },
  { name: 'postedAt', column: 'posted_at', timestamp: true },
  { name: 'categoryId', column: 'category_id', uuid: true },
  { name: 'tags', column: 'tags', list: true },
  { name: 'ownerIds', column: 'owner_ids', list: true, uuid: true },
  { name: 'metadata', column: 'metadata', json: true },
  { name: 'at', column: 'at', point: true },
  { name: 'took', column: 'took', interval: true },
  { name: 'order', column: '"order"', int64: true },
  { name: 'embedding', column: 'embedding', vector: true },
  { name: 'rates', column: 'rates', list: true, numeric: true },
];

describe('decodeRow', () => {
  test('reads each column as the types hold it, a NULL as null, and leaves out a column the row does not hold', () => {
    const row = decodeRow(
      {
        id: hyphenated,
        amount_cents: '-1250',
        rate: 1.5,
        booked_on: '2026-10-25',
        posted_at: '2026-10-25 09:30:00.123+00',
        category_id: null,
        tags: '{groceries,"weekly shop"}',
        owner_ids: [hyphenated],
        metadata: { plaid: { pending: false } },
        at: { x: -0.1276, y: 51.5072 },
        took: '01:30:00',
        order: 3,
        embedding: '[0.5,-1,1e-07]',
        rates: ['1.50', '-0.0'],
      },
      lineItem
    );
    expect(row).toEqual({
      id: base62,
      amountCents: -1250,
      rate: '1.5',
      bookedOn: '2026-10-25',
      postedAt: new Date('2026-10-25T09:30:00.123Z'),
      categoryId: null,
      tags: ['groceries', 'weekly shop'],
      ownerIds: [base62],
      metadata: { plaid: { pending: false } },
      at: { lat: 51.5072, lon: -0.1276 },
      took: '1h30m0s',
      order: 3,
      embedding: [0.5, -1, 1e-7],
      rates: ['1.5', '0'],
    });
    expect(decodeRow({ id: hyphenated }, lineItem)).toEqual({ id: base62 });
  });

  test("a wall date-time column reads as its text: Postgres's, SQLite's and the Date pg makes of one", () => {
    const columns: readonly RowField[] = [{ name: 'startsAt', column: 'starts_at', localDateTime: true }];
    expect(decodeRow({ starts_at: '2026-10-31 09:00:00' }, columns)).toEqual({ startsAt: '2026-10-31T09:00:00' });
    expect(decodeRow({ starts_at: '2026-10-31T09:00:00.25' }, columns)).toEqual({ startsAt: '2026-10-31T09:00:00.25' });
    // pg's own parser reads the wall reading in the process's zone; its
    // local parts are the reading again, whatever that zone is.
    expect(decodeRow({ starts_at: new Date(2026, 9, 31, 9, 0, 0, 250) }, columns)).toEqual({ startsAt: '2026-10-31T09:00:00.25' });
    expect(decodeRow({ starts_at: new Date(2026, 9, 31, 9, 0, 0) }, columns)).toEqual({ startsAt: '2026-10-31T09:00:00' });
    expect(decodeRow({ starts_at: null }, columns)).toEqual({ startsAt: null });
  });

  test("reads pg's own forms: a DATE at local midnight, a parsed INTERVAL, a POINT's text", () => {
    const row = decodeRow(
      { booked_on: new Date(2026, 9, 25), took: { hours: 1, minutes: 30, milliseconds: 1.5 }, at: '(-0.1276,51.5072)' },
      lineItem
    );
    expect(row).toEqual({ bookedOn: '2026-10-25', took: '1h30m0.0015s', at: { lat: 51.5072, lon: -0.1276 } });
  });

  test('names the field of a value it cannot read', () => {
    expect(() => decodeRow({ amount_cents: '9007199254740993' }, lineItem)).toThrow('column amount_cents, field amountCents');
    expect(() => decodeRow({ id: 'not-a-uuid' }, lineItem)).toThrow('column id, field id');
    // A NUMERIC without a precision can hold NaN, which no Generic.Decimal is.
    expect(() => decodeRow({ rate: 'NaN' }, lineItem)).toThrow('column rate, field rate: the NUMERIC NaN is no Generic.Decimal');
    expect(() => decodeRow({ embedding: '0.5,1' }, lineItem)).toThrow('column embedding, field embedding');
  });

  test('a decimal reads back as superscalar canonicalizes it, and a vector as its numbers (D84)', () => {
    for (const [text, canonical] of [['1.50', '1.5'], ['-0.00', '0'], ['007.5', '7.5'], ['12345678901234567890.0012300', '12345678901234567890.00123'], ['-3', '-3']] as const) {
      expect(canonicalDecimal(text)).toBe(canonical);
      expect(canonicalDecimal(text)).toBe(parseGenericDecimalStrict(text));
    }
    expect(decodeRow({ embedding: '[]' }, lineItem)).toEqual({ embedding: [] });
    expect(decodeRow({ embedding: [1, 2] }, lineItem)).toEqual({ embedding: [1, 2] });
    expect(encodeParam([0.5, -1, 1e-7], { vector: true })).toBe('[0.5,-1,1e-7]');
    expect(encodeParam(null, { vector: true })).toBeNull();
    expect(() => encodeParam([1, Number.NaN], { vector: true })).toThrow('finite numbers');
    expect(() => encodeParam('[1,2]', { vector: true })).toThrow('no vector');
    // vector(n)[] column array encode and decode (#662).
    const vectorArray: RowField[] = [{ name: 'chunks', column: 'chunks', vector: true, list: true }];
    expect(decodeRow({ chunks: '{"[0.5,-1]","[1,2]"}' }, vectorArray)).toEqual({ chunks: [[0.5, -1], [1, 2]] });
    expect(decodeRow({ chunks: '{[1],[2]}' }, vectorArray)).toEqual({ chunks: [[1], [2]] });
    expect(decodeRow({ chunks: '{}' }, vectorArray)).toEqual({ chunks: [] });
    expect(decodeRow({ chunks: null }, vectorArray)).toEqual({ chunks: null });
    expect(encodeParam([[0.5, -1], [1, 2]], { vector: true, list: true })).toEqual(['[0.5,-1]', '[1,2]']);
    expect(encodeParam([], { vector: true, list: true })).toEqual([]);
    expect(encodeParam(null, { vector: true, list: true })).toBeNull();
    expect(() => encodeParam('[1,2]', { vector: true, list: true })).toThrow('no list');
  });
});

/** The JSON values a column may hold, each as pg reads it from JSONB and the jsonb_typeof Postgres gives it. */
const jsonValues: readonly [unknown, string][] = [
  ['x', 'string'],
  ['1', 'string'],
  [1, 'number'],
  [true, 'boolean'],
  [[1, 'a', null], 'array'],
  [{ a: 1, b: ['c'] }, 'object'],
];

describe('a JSON column', () => {
  test('reads JSON or JSONB as the value pg parsed, a string among them, and TEXT that holds JSON as its parsed text', () => {
    for (const [value] of jsonValues) {
      expect(decodeRow({ doc: value }, [{ name: 'doc', column: 'doc', json: true }])).toEqual({ doc: value });
      expect(decodeRow({ doc: JSON.stringify(value) }, [{ name: 'doc', column: 'doc', jsonText: true }])).toEqual({ doc: value });
    }
    // The JSON string "1" stays a string, and "x" is no JSON text to parse again.
    expect(decodeRow({ doc: '1' }, [{ name: 'doc', column: 'doc', json: true }])).toEqual({ doc: '1' });
    expect(decodeRow({ doc: null }, [{ name: 'doc', column: 'doc', json: true }])).toEqual({ doc: null });
  });

  test("reads each JSON value as a queue's claim reads it from the column's text, a JSON string staying a string", () => {
    for (const [value] of [...jsonValues, [null, 'null'] as const]) {
      const text = JSON.stringify(value);
      const claimed = jsonMemberValue(text, { name: 'doc', column: 'doc', json: true });
      expect(claimed).toEqual(value);
      expect(decodeRow({ doc: value }, [{ name: 'doc', column: 'doc', json: true }])).toEqual({ doc: claimed });
      expect(decodeRow({ doc: text }, [{ name: 'doc', column: 'doc', jsonText: true }])).toEqual({ doc: claimed });
    }
  });

  test('binds every JSON value as its JSON text, and null as the JSON null only in a required column', () => {
    expect(encodeParam('x', { json: true })).toBe('"x"');
    expect(encodeParam('1', { json: true })).toBe('"1"');
    expect(encodeParam(1, { json: true })).toBe('1');
    expect(encodeParam([1, 'a'], { json: true })).toBe('[1,"a"]');
    expect(encodeParam({ a: 1 }, { json: true })).toBe('{"a":1}');
    expect(encodeParam(null, { json: true })).toBeNull();
    expect(encodeParam(null, { json: true, required: true })).toBe('null');
    expect(encodeParam(undefined, { json: true, required: true })).toBeNull();
    expect(encodeParam('x', { jsonText: true })).toBe('"x"');
  });

  test.skipIf(dsn === '')('holds a string, a number, a list, an object, the JSON null and SQL NULL, read alike with the parsers on and off', async () => {
    for (const typeParsers of [true, false]) {
      const pool = await connectPostgres({ url: dsn }, { typeParsers });
      const client = await pool.connect();
      try {
        await client.query('CREATE TEMPORARY TABLE codec_json (n int PRIMARY KEY, doc jsonb NOT NULL, maybe jsonb, text_doc text)');
        const doc: RowField = { name: 'doc', column: 'doc', json: true, required: true };
        const maybe: RowField = { name: 'maybe', column: 'maybe', json: true };
        const textDoc: RowField = { name: 'textDoc', column: 'text_doc', jsonText: true };
        const values: readonly [unknown, string][] = [...jsonValues, [null, 'null']];
        for (const [i, [value]] of values.entries()) {
          await client.query('INSERT INTO codec_json (n, doc, maybe, text_doc) VALUES ($1, $2, $3, $4)', [
            i,
            encodeParam(value, doc),
            encodeParam(value, maybe),
            encodeParam(value, textDoc),
          ]);
        }
        const { rows } = await client.query(
          'SELECT n, doc, jsonb_typeof(doc) AS doc_type, maybe, maybe IS NULL AS maybe_sql_null, text_doc FROM codec_json ORDER BY n'
        );
        for (const [i, [value, type]] of values.entries()) {
          const row = rows[i];
          expect([typeParsers, row.doc_type]).toEqual([typeParsers, type]);
          expect(decodeRow(row, [doc, maybe, textDoc])).toEqual({ doc: value, maybe: value, textDoc: value });
          // null in the required column is the JSON null; in the nullable one, SQL NULL.
          expect(row.maybe_sql_null).toBe(value === null);
        }
      } finally {
        client.release();
        await pool.end();
      }
    }
  });
});

describe('encodeParam', () => {
  test('binds each value as its column takes it', () => {
    expect(encodeParam(base62, { uuid: true })).toBe(hyphenated);
    expect(encodeParam([base62, hyphenated], { uuid: true, list: true })).toEqual([hyphenated, hyphenated]);
    expect(encodeParam({ plaid: true }, { json: true })).toBe('{"plaid":true}');
    expect(encodeParam({ lat: 51.5, lon: -0.12 }, { point: true })).toBe('(-0.12,51.5)');
    expect(encodeParam('1h30m0s', { interval: true })).toBe('1:30:00');
    expect(encodeParam(42n, { int64: true })).toBe(42);
    expect(encodeParam(null, { uuid: true })).toBeNull();
    expect(encodeParam(undefined, {})).toBeNull();
    const at = new Date('2026-10-25T09:30:00Z');
    expect(encodeParam(at, { timestamp: true })).toBe(at);
  });
});

describe('a pool connectPostgres opens', () => {
  test('carries the type parsers, unless typeParsers is false', async () => {
    const pool = await connectPostgres({ url: 'postgres://127.0.0.1:9/none' });
    const plain = await connectPostgres({ url: 'postgres://127.0.0.1:9/none' }, { typeParsers: false });
    try {
      const types = (pool as unknown as { options: { types?: pg.CustomTypesConfig } }).options.types;
      expect(types?.getTypeParser(PG_TYPES.int8, 'text')).toBe(postgresTypeParsers[PG_TYPES.int8] as never);
      expect((plain as unknown as { options: { types?: unknown } }).options.types).toBeUndefined();
    } finally {
      await pool.end();
      await plain.end();
    }
  });

  test.skipIf(dsn === '')('reads a BIGINT as a number, a NUMERIC as its canonical text and a DATE as its text, and refuses a BIGINT past 2^53 - 1', async () => {
    const pool = await connectPostgres({ url: dsn });
    const plain = await connectPostgres({ url: dsn }, { typeParsers: false });
    try {
      const { rows } = await pool.query(`SELECT 42::bigint AS n, ARRAY[1, 2]::bigint[] AS ns, 12.50::numeric AS rate, DATE '2026-10-25' AS d`);
      expect(rows).toEqual([{ n: 42, ns: [1, 2], rate: '12.5', d: '2026-10-25' }]);
      await expect(pool.query('SELECT 9007199254740993::bigint AS n')).rejects.toThrow('past 2^53 - 1');
      // The pool still answers after a refused row.
      expect((await pool.query('SELECT 1::bigint AS n')).rows).toEqual([{ n: 1 }]);
      expect((await plain.query('SELECT 42::bigint AS n')).rows).toEqual([{ n: '42' }]);
    } finally {
      await pool.end();
      await plain.end();
    }
  });
});

describe('vectorDistance', () => {
  // pgvector's distances, which nearest orders a SQLite table's rows by
  // (#662), as sqlutil.VectorDistance and the Go ORM compute them.
  test('computes each metric as pgvector does', () => {
    const a = [1, 0.1, 0];
    expect(vectorDistance('cosine', a, [10, 0.5, 0])).toBeCloseTo(1 - 10.05 / (Math.sqrt(1.01) * Math.sqrt(100.25)), 12);
    expect(vectorDistance('l2', a, [1, 0, 0])).toBeCloseTo(0.1, 12);
    expect(vectorDistance('ip', a, [10, 0.5, 0])).toBeCloseTo(-10.05, 12);
    // Opposite vectors are 2 apart by cosine; the similarity is held to [-1, 1].
    expect(vectorDistance('cosine', [1, 0], [-1, 0])).toBe(2);
    expect(vectorDistance('cosine', [3, 4], [3, 4])).toBe(0);
  });

  test('is NaN by cosine from a vector of zeros', () => {
    expect(Number.isNaN(vectorDistance('cosine', [0, 0, 0], [1, 0, 0]))).toBe(true);
    expect(vectorDistance('l2', [0, 0, 0], [3, 4, 0])).toBe(5);
  });

  test('refuses vectors of other dimensions and unknown metrics', () => {
    expect(() => vectorDistance('l2', [1, 2], [1, 2, 3])).toThrow('2 dimensions');
    expect(() => vectorDistance('manhattan' as 'l2', [1], [1])).toThrow('cosine, l2 or ip');
  });

  test('reads back the JSON text SQLite holds a vector as', () => {
    const text = vectorText([0.5, -1, 1e-7]);
    expect(JSON.parse(text)).toEqual([0.5, -1, 1e-7]);
    expect(decodeVector(text)).toEqual([0.5, -1, 1e-7]);
  });
});
