// Exercise the SQL adapters where their drivers behave differently.
import { expect, test } from 'bun:test';
import { RefusalError, SqliteStore, type Unit } from '../dist/index.js';
import { PostgresStore, postgresStore } from '../dist/postgres.js';
import { handler, postgresUrl, schemaName, sqlite } from './support.ts';

const update: Unit = { writes: [{ write: 'update', type: 'Note', id: 'n', data: {}, owned: {}, expected: 1 }] };

test('SQLite undoes a failed unit synchronously and reuses the prepared statement for the retry', () => {
  const commands: string[] = [];
  let prepared = 0;
  let busy = true;
  const store = new SqliteStore({
    exec(sql) { commands.push(sql); },
    prepare(sql) {
      const updating = sql.startsWith('UPDATE');
      if (updating) prepared++;
      return {
        all: () => [],
        get: () => null,
        run() {
          if (updating && busy) throw Object.assign(new Error('locked'), { errcode: 5 });
          return { changes: 1n };
        },
      };
    },
  }, handler.layout());

  store.begin();
  let failure: unknown;
  try {
    store.apply(update);
  } catch (error) {
    failure = error;
  }
  expect(failure).toBeInstanceOf(RefusalError);
  expect((failure as RefusalError).refusal.code).toBe('busy');
  expect(commands.slice(-2)).toEqual(['SAVEPOINT dev_unit', 'ROLLBACK TO dev_unit; RELEASE dev_unit']);
  busy = false;
  expect(store.apply(update)).toBe(true);
  expect(prepared).toBe(1);
  expect(commands.at(-1)).toBe('RELEASE dev_unit');
  store.commit();
  store.close();
});

test('Postgres rewinds refusals and moved writes, leaving SQL failures to the outer rollback', async () => {
  const commands: string[] = [];
  let fail = false;
  const store = await PostgresStore.open({
    async query(sql, values) {
      commands.push(sql);
      if (sql.startsWith('ROLLBACK TO')) expect(values).toBeUndefined();
      if (fail && sql.startsWith('UPDATE')) throw new Error('failed statement');
      return { rows: sql.startsWith('SELECT 1 AS held') ? [{ held: 1 }] : [], rowCount: 0 };
    },
  }, 'unit_test', handler.layout());

  const rewind = 'ROLLBACK TO SAVEPOINT dev_unit; RELEASE SAVEPOINT dev_unit';
  await store.begin();
  expect(await store.apply(update)).toBe(false);
  expect(commands.at(-1)).toBe(rewind);
  await expect(store.apply({ writes: [{ write: 'insert', type: 'Note', id: 'n', data: {}, owned: {} }] }))
    .rejects.toMatchObject({ refusal: { code: 'conflict' } });
  expect(commands.at(-1)).toBe(rewind);
  fail = true;
  await expect(store.apply(update)).rejects.toMatchObject({ refusal: { code: 'internal' } });
  await store.rollback();
  expect(commands.slice(-3)).toEqual(['SAVEPOINT dev_unit', expect.stringContaining('UPDATE'), 'ROLLBACK']);
  await store.close();
});

test.skipIf(postgresUrl === undefined)('SQLite and Postgres agree on bound values, code point order and large deadlines', async () => {
  const pg = await postgresStore(postgresUrl!, handler, schemaName('parity'));
  const local = sqlite();
  const ids = ['A', 'a', 'a\ue000', 'a\u{10000}', 'z?$1"\''];
  const at = 4_900_000_000;
  const type = 'Note';
  const namespace = "test '?$1";
  const behavior = handler.layout().behaviors.find(b => b.rowTables)!.name;
  const sub = { type, behavior, useId: 'Use', table: 'items' };
  try {
    for (const store of [local, pg]) {
      store.setNamespace(namespace);
      await store.begin();
      for (const id of [...ids].reverse()) {
        expect(await store.apply({ writes: [
          { write: 'insert', type, id, data: { id }, owned: {} },
          { write: 'arm', type, id, useId: 'Timers', name: id, at, payload: { id } },
          { write: 'subRow', ...sub, id, key: id, change: { kind: 'insert', values: { a: id, b: 1 } } },
          { write: 'subRow', ...sub, id, key: id, change: { kind: 'update', values: { b: null } } },
        ] })).toBe(true);
      }
      await store.commit();
      expect((await store.due(at - 1))).toEqual([]);
      expect((await store.due(at)).map(d => [d.id, d.at])).toEqual(ids.map(id => [id, at]));
      const rows = await store.read({ kind: 'rows', type });
      expect(JSON.parse(rows.text).rows.map((row: { id: string }) => row.id)).toEqual(ids);
      for (const id of ids) {
        expect(await store.subRows(type, id, 'Use', 'items')).toEqual([{ key: id, values: { a: id } }]);
      }
      store.setNamespace('');
      expect(await store.namespaces()).toEqual(['default', namespace]);
      expect((await store.read({ kind: 'rows', type })).text).toBe('{"rows":[]}');
    }
  } finally {
    local.close();
    await pg.dropSchema();
    await pg.close();
  }
});
