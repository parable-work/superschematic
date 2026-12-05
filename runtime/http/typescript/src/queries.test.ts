import { describe, expect, test } from 'bun:test';
import { NotFoundError, PageKeyError, TooManyRowsError } from './orm';
import { queriesOf, type QueryDefinition } from './queries';

// A declared query's runtime (D86) over a runner that records what it is
// sent and answers rows as pg would, with no database: each parameter
// through encodeParam, each row through decodeRow, an order's fragment
// from its options alone, and a page's key after the query's parameters;
// a query that returns one row, or one or none, answers it (D95).

const hyphenated = '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc';
const base62 = 'TKbHsHDO6x9RCjbs5c2u4';

const definitions: Record<string, QueryDefinition> = {
  lines: {
    text: "SELECT id, amount, rate, embedding, meta, at FROM line WHERE id = ANY($1) AND name LIKE '%%' || $2 ORDER BY %s",
    params: [
      { name: 'ids', column: 'ids', list: true, uuid: true, required: true },
      { name: 'prefix', column: 'prefix' },
    ],
    row: [
      { name: 'id', column: 'id', uuid: true, required: true },
      { name: 'amount', column: 'amount', int64: true, required: true },
      { name: 'rate', column: 'rate', numeric: true },
      { name: 'embedding', column: 'embedding', vector: true },
      { name: 'meta', column: 'meta', json: true },
      { name: 'at', column: '"at"', timestamp: true, required: true },
    ],
    orderBy: { param: 'order', options: { amount: 'amount DESC', id: 'id' }, default: 'id' },
  },
  near: {
    text: 'SELECT id FROM line ORDER BY embedding <=> $1 LIMIT 1',
    params: [{ name: 'vector', column: 'vector', vector: true, required: true }],
    row: [{ name: 'id', column: 'id', uuid: true, required: true }],
  },
  totals: {
    text: 'SELECT SUM(amount)::bigint AS total FROM line',
    params: [],
    row: [{ name: 'total', column: 'total', int64: true, required: true }],
    returns: 'one',
  },
  named: {
    text: 'SELECT id FROM line WHERE name = $1 ORDER BY %s',
    params: [{ name: 'name', column: 'name', required: true }],
    row: [{ name: 'id', column: 'id', uuid: true, required: true }],
    orderBy: { param: 'order', options: { id: 'id' }, default: 'id' },
    returns: 'optional',
  },
  page: {
    text: 'SELECT id, amount FROM line',
    params: [],
    row: [
      { name: 'id', column: 'id', uuid: true, required: true },
      { name: 'amount', column: 'amount', int64: true, required: true },
    ],
    page: {
      first: 'SELECT * FROM (SELECT id, amount FROM line\n) AS q ORDER BY q.amount ASC, q.id ASC LIMIT %d',
      after: 'SELECT * FROM (SELECT id, amount FROM line\n) AS q WHERE (q.amount, q.id) > ($1, $2) ORDER BY q.amount ASC, q.id ASC LIMIT %d',
      key: ['amount', 'id'],
    },
  },
};

/** A runner that records each statement and answers rows from answer. */
function recorder(answer: (text: string) => Record<string, unknown>[]) {
  const sent: { text: string; values: unknown[] }[] = [];
  const run = async (text: string, values: unknown[]) => {
    sent.push({ text, values });
    return { rows: answer(text) };
  };
  return { sent, queries: queriesOf(definitions, run, 2) };
}

describe('declared queries', () => {
  test('each parameter binds through the codec, the order fills its fragment, and each row decodes', async () => {
    const { sent, queries } = recorder(() => [
      { id: hyphenated, amount: '12', rate: '1.50', embedding: '[0.5,-1]', meta: { a: 1 }, at: '2026-01-02T03:04:05Z' },
    ]);
    const rows = await queries.lines!({ ids: [base62], prefix: null, order: 'amount' });
    expect(sent).toEqual([
      { text: "SELECT id, amount, rate, embedding, meta, at FROM line WHERE id = ANY($1) AND name LIKE '%' || $2 ORDER BY amount DESC", values: [[hyphenated], null] },
    ]);
    expect(rows).toEqual([{ id: base62, amount: 12, rate: '1.5', embedding: [0.5, -1], meta: { a: 1 }, at: new Date('2026-01-02T03:04:05Z') }]);
    await queries.lines!({ ids: [], prefix: 'a', order: null });
    expect(sent[1]!.text.endsWith('ORDER BY id')).toBe(true);
  });

  test('an order no option names is refused before a statement is sent', async () => {
    const { sent, queries } = recorder(() => []);
    await expect(queries.lines!({ ids: [], prefix: null, order: 'amount; DROP TABLE line' })).rejects.toThrow(
      'orm: query lines orders by amount, id, not "amount; DROP TABLE line"'
    );
    expect(sent).toEqual([]);
  });

  test('a vector binds as its text and a bad value names the parameter', async () => {
    const { sent, queries } = recorder(() => [{ id: hyphenated }]);
    await queries.near!({ vector: [1, 0.5] });
    expect(sent[0]!.values).toEqual(['[1,0.5]']);
    await expect(queries.near!({ vector: 'x' })).rejects.toThrow('orm: query near: parameter vector:');
  });

  test('a page reads a row more than it holds, and the key of its last row binds after the parameters', async () => {
    const all = [
      { id: hyphenated, amount: '1' },
      { id: '00000000-0000-0000-0000-000000000002', amount: '2' },
      { id: '00000000-0000-0000-0000-000000000003', amount: '3' },
    ];
    const { sent, queries } = recorder(text => (text.includes('WHERE') ? all.slice(2) : all));
    const first = (await queries.page!({}, {})) as { rows: { id: string; amount: number }[]; next: Record<string, unknown> | null };
    expect(sent[0]!.text.endsWith('LIMIT 3')).toBe(true);
    expect(first.rows.map(r => r.amount)).toEqual([1, 2]);
    expect(first.next).toEqual({ amount: 2, id: first.rows[1]!.id });
    const last = (await queries.page!({}, { after: first.next, limit: 2 })) as { rows: unknown[]; next: unknown };
    expect(sent[1]!.values).toEqual([2, '00000000-0000-0000-0000-000000000002']);
    expect(last.next).toBeNull();
    await expect(queries.page!({}, { after: { amount: 2 } })).rejects.toBeInstanceOf(PageKeyError);
    await expect(queries.page!({}, { limit: -1 })).rejects.toThrow('orm: a page of query page holds 1 or more rows, not -1');
  });

  test('a query that returns one row answers it, and fails on none, as getOne does, and on more than one', async () => {
    let rows: Record<string, unknown>[] = [{ total: '12' }];
    const { queries } = recorder(() => rows);
    expect(await queries.totals!({})).toEqual({ total: 12 });
    rows = [];
    await expect(queries.totals!({})).rejects.toBeInstanceOf(NotFoundError);
    await expect(queries.totals!({})).rejects.toThrow('orm: query totals returns one row, and its statement read none');
    rows = [{ total: '1' }, { total: '2' }];
    await expect(queries.totals!({})).rejects.toBeInstanceOf(TooManyRowsError);
    await expect(queries.totals!({})).rejects.toThrow('orm: query totals returns one row, and its statement read 2');
  });

  test('a query that returns one row or none answers it or null, in an order too, and fails on more than one', async () => {
    let rows: Record<string, unknown>[] = [{ id: hyphenated }];
    const { sent, queries } = recorder(() => rows);
    expect(await queries.named!({ name: 'a', order: null })).toEqual({ id: base62 });
    expect(sent[0]!.text).toBe('SELECT id FROM line WHERE name = $1 ORDER BY id');
    rows = [];
    expect(await queries.named!({ name: 'a', order: 'id' })).toBeNull();
    rows = [{ id: hyphenated }, { id: hyphenated }];
    await expect(queries.named!({ name: 'a', order: 'id' })).rejects.toThrow('orm: query named returns one row or none, and its statement read 2');
  });

  test('paged queries with an orderBy dispatch per option and reject mismatched cursors', async () => {
    const pagedDefs: Record<string, QueryDefinition> = {
      items: {
        text: 'SELECT id, amount, name FROM item WHERE active = $1',
        params: [{ name: 'active', column: 'active', required: true }],
        row: [
          { name: 'id', column: 'id', int64: true, required: true },
          { name: 'amount', column: 'amount', int64: true, required: true },
          { name: 'name', column: 'name', required: true },
        ],
        orderBy: { param: 'order', options: {}, default: 'amount' },
        page: {
          first: '',
          after: '',
          key: ['id'],
          options: {
            amount: {
              first: 'SELECT * FROM (SELECT id, amount, name FROM item WHERE active = $1\n) AS q ORDER BY q.amount DESC, q.id DESC LIMIT %d',
              after: 'SELECT * FROM (SELECT id, amount, name FROM item WHERE active = $1\n) AS q WHERE (q.amount, q.id) < ($2, $3) ORDER BY q.amount DESC, q.id DESC LIMIT %d',
              key: ['amount', 'id'],
            },
            name: {
              first: 'SELECT * FROM (SELECT id, amount, name FROM item WHERE active = $1\n) AS q ORDER BY q.name ASC, q.id ASC LIMIT %d',
              after: 'SELECT * FROM (SELECT id, amount, name FROM item WHERE active = $1\n) AS q WHERE (q.name, q.id) > ($2, $3) ORDER BY q.name ASC, q.id ASC LIMIT %d',
              key: ['name', 'id'],
            },
          },
        },
      },
    };
    const sent: { text: string; values: unknown[] }[] = [];
    const queries = queriesOf(
      pagedDefs,
      async (text, values) => {
        sent.push({ text, values });
        if (text.includes('q.name ASC')) {
          return {
            rows: [
              { id: '1', amount: '10', name: 'Alpha' },
              { id: '2', amount: '20', name: 'Bravo' },
              { id: '3', amount: '30', name: 'Charlie' },
            ],
          };
        }
        return {
          rows: [
            { id: '3', amount: '30', name: 'Charlie' },
            { id: '2', amount: '20', name: 'Bravo' },
            { id: '1', amount: '10', name: 'Alpha' },
          ],
        };
      },
      2
    );

    const p1 = (await queries.items!({ active: true }, {})) as { rows: { id: number }[]; next: Record<string, unknown> | null };
    expect(sent[0]!.text).toContain('ORDER BY q.amount DESC, q.id DESC LIMIT 3');
    expect(p1.next).toEqual({ amount: 20, id: 2 });

    await queries.items!({ active: true, order: 'amount' }, { after: p1.next });
    expect(sent[1]!.text).toContain('(q.amount, q.id) < ($2, $3)');
    expect(sent[1]!.values).toEqual([true, 20, 2]);

    await expect(queries.items!({ active: true, order: 'name' }, { after: p1.next })).rejects.toBeInstanceOf(PageKeyError);

    const n1 = (await queries.items!({ active: true, order: 'name' }, {})) as { rows: { name: string }[]; next: Record<string, unknown> | null };
    expect(n1.next).toEqual({ name: 'Bravo', id: 2 });
  });

  test('sqlite dialect encodes and decodes json, list, point, interval, bool and audience marks', async () => {
    const sqDefs: Record<string, QueryDefinition> = {
      report: {
        dialect: 'sqlite',
        text: 'SELECT id, ok, tags, meta, grid, spot, span FROM item WHERE ok = ?1 AND spot = ?2 AND span = ?3 AND %A{0}',
        params: [
          { name: 'ok', column: 'ok', boolean: true, required: true },
          { name: 'spot', column: 'spot', point: true, required: true },
          { name: 'span', column: 'span', interval: true, required: true },
        ],
        row: [
          { name: 'id', column: 'id', int64: true, required: true },
          { name: 'ok', column: 'ok', boolean: true, required: true },
          { name: 'tags', column: 'tags', list: true, required: true },
          { name: 'meta', column: 'meta', json: true, required: true },
          { name: 'grid', column: 'grid', json: true, required: true },
          { name: 'spot', column: 'spot', point: true, required: true },
          { name: 'span', column: 'span', interval: true, required: true },
        ],
        audience: [{ effective: 'effective_audience', agents: 'effective_agents', contains: 'EXISTS (SELECT 1 FROM json_each(%s) WHERE json_each.value IN (%s))', placeholder: '?%d' }],
      },
    };
    const sent: { text: string; values: unknown[] }[] = [];
    const queries = queriesOf(
      sqDefs,
      async (text, values) => {
        sent.push({ text, values });
        return {
          rows: [
            {
              id: 7,
              ok: 1,
              tags: '["a","b"]',
              meta: '{"k":"v"}',
              grid: '[[1,2],[3]]',
              spot: '{"lat":37.7,"lon":-122.4}',
              span: '30m',
            },
          ],
        };
      },
      20,
      () => ({ subject: hyphenated, kind: 'user' })
    );

    const rows = (await queries.report!({ ok: true, spot: { lat: 37.7, lon: -122.4 }, span: '30m' })) as Record<string, unknown>[];
    expect(sent[0]!.text).toContain('json_each(effective_audience) WHERE json_each.value IN (?4)');
    expect(sent[0]!.values).toEqual([1, '{"lat":37.7,"lon":-122.4}', '30m0s', hyphenated]);
    expect(rows).toEqual([
      {
        id: 7,
        ok: true,
        tags: ['a', 'b'],
        meta: { k: 'v' },
        grid: [[1, 2], [3]],
        spot: { lat: 37.7, lon: -122.4 },
        span: '30m0s',
      },
    ]);
  });

  test('paged queries allow nullable leading key fields (binding null) while rejecting missing required tiebreakers', async () => {
    const nullPageDefs: Record<string, QueryDefinition> = {
      byDue: {
        text: 'SELECT id, due FROM task',
        params: [],
        row: [
          { name: 'id', column: 'id', int64: true, required: true },
          { name: 'due', column: 'due' },
        ],
        page: {
          first: 'SELECT * FROM (SELECT id, due FROM task\n) AS q ORDER BY q.due ASC NULLS LAST, q.id ASC LIMIT %d',
          after:
            'SELECT * FROM (SELECT id, due FROM task\n) AS q WHERE (((q.due > $1) OR (q.due IS NULL AND $1 IS NOT NULL)) OR (((q.due = $1) OR (q.due IS NULL AND $1 IS NULL)) AND q.id > $2)) ORDER BY q.due ASC NULLS LAST, q.id ASC LIMIT %d',
          key: ['due', 'id'],
        },
      },
    };
    const sent: { text: string; values: unknown[] }[] = [];
    let call = 0;
    const queries = queriesOf(
      nullPageDefs,
      async (text, values) => {
        sent.push({ text, values });
        call++;
        if (call === 1) {
          return {
            rows: [
              { id: '1', due: '2026-05-01' },
              { id: '2', due: null },
              { id: '3', due: null },
            ],
          };
        }
        return { rows: [{ id: '3', due: null }] };
      },
      2
    );

    const first = (await queries.byDue!({}, { limit: 2 })) as {
      rows: { id: number; due: string | null }[];
      next: { due: string | null; id: number } | null;
    };
    expect(first.next).toEqual({ due: null, id: 2 });

    const second = (await queries.byDue!({}, { after: first.next, limit: 2 })) as {
      rows: { id: number; due: string | null }[];
      next: { due: string | null; id: number } | null;
    };
    expect(sent[1]!.values).toEqual([null, 2]);
    expect(second.rows).toEqual([{ id: 3, due: null }]);
    expect(second.next).toBeNull();

    // Missing required tiebreaker is still refused with PageKeyError.
    await expect(queries.byDue!({}, { after: { due: null } })).rejects.toBeInstanceOf(PageKeyError);
  });
});
