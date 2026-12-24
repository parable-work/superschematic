import { afterAll, beforeAll, beforeEach, describe, expect, test } from 'bun:test';
import { execute, type CoreAnswer, type CoreCaller, type CoreReadRequest, type RulesCore, type RulesHost, type RulesLayout, type RulesStore } from './rules';
import { columnTypes, postgresDatabase, rulesDsn, sqliteDatabase, type TestDatabase } from './rules.testing';

// A page of a sub-table (#1360), over a real database of each dialect,
// bun:sqlite, whose unit is the batch D1 runs, and Postgres, with a core
// this test writes that asks for the reads it is given. The keys are chosen
// so that a collation's order, UTF-16's and the code points' all differ.
// The Postgres cases are skipped without
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL.

const KEYS = ['B', 'a', 'c', 'é', '～', '😀'];
const DONE = ['a', 'c', '～'];

type Page = Omit<Extract<CoreReadRequest, { kind: 'subRows' }>, 'kind' | 'type' | 'key' | 'useId' | 'table'>;
const page = (members: Page): CoreReadRequest => ({ kind: 'subRows', type: 'Memo', key: 'm1', useId: 'Log', table: 'entries', ...members });

const layout: RulesLayout = {
  types: {
    Memo: {
      type: 'Memo',
      table: 'memo',
      key: { field: 'id', column: 'id', type: 'string' },
      version: '_version',
      own: [],
      uses: [
        {
          id: 'Log',
          behavior: 'Log',
          fields: [],
          operations: [{ name: 'look', writes: true }],
          tables: [
            {
              name: 'entries',
              table: 'memo_log_entries',
              row: 'memo_id',
              key: { name: 'name', field: 'name', column: 'name', type: 'string' },
              fields: [
                { name: 'text', field: 'text', column: 'text', type: 'string' },
                { name: 'done', field: 'done', column: 'done', type: 'boolean' },
              ],
            },
          ],
        },
      ],
      spec: { name: 'Memo', uses: [] },
    },
  },
};

const alice: CoreCaller = { subject: 'alice', permissions: [] };

/** A core that asks for reads, under a lock when it is told to, and answers what each was answered. */
const asking = (reads: readonly CoreReadRequest[], { lock = false, beside = true } = {}): RulesCore => ({
  declarations: () => [{ name: 'Log', operations: [{ beside }] }],
  run(_spec, _command, answers = {}) {
    if (lock && (answers.locks ?? []).length === 0) return { lock: ['Memo/m1'] };
    const found = reads.map(request => answers.reads?.find(read => JSON.stringify(read.request) === JSON.stringify(request))?.answer);
    if (found.some(answer => answer === undefined)) return { read: reads };
    return { done: { changed: { rows: [], subRows: [], events: [], deadlines: [], result: found } } };
  },
});

const dialects: { name: string; skip: boolean; open: () => Promise<TestDatabase> }[] = [
  { name: 'bun:sqlite', skip: false, open: async () => sqliteDatabase() },
  { name: 'Postgres', skip: rulesDsn === '', open: postgresDatabase },
];

for (const dialect of dialects) {
  describe.skipIf(dialect.skip)(`a page of a sub-table on ${dialect.name} (#1360)`, () => {
    let db: TestDatabase;
    let statements: string[] = [];
    const p = (n: number) => (db.dialect === 'postgres' ? `$${n}` : `?${n}`);
    const insert = (key: string, done: boolean) =>
      [`INSERT INTO memo_log_entries (memo_id, name, text, done) VALUES ('m1', ${p(1)}, ${p(2)}, ${p(3)})`, [key, `of ${key}`, db.dialect === 'postgres' ? done : Number(done)]] as const;

    beforeAll(async () => {
      db = await dialect.open();
      const t = columnTypes(db.dialect);
      await db.exec(`CREATE TABLE memo (id ${t.key}, _version ${t.version})`);
      await db.exec(`CREATE TABLE memo_log_entries (memo_id TEXT NOT NULL REFERENCES memo (id) ON DELETE CASCADE, name TEXT NOT NULL, text ${t.text}, done ${t.boolean}, UNIQUE (memo_id, name))`);
      await db.exec(`INSERT INTO memo (id) VALUES ('m1')`);
    });
    beforeEach(async () => {
      await db.exec('DELETE FROM memo_log_entries');
      // Inserted out of order, so no answer is in order by accident.
      for (const key of ['😀', 'c', 'B', '～', 'a', 'é']) await db.exec(...insert(key, DONE.includes(key)));
      statements = [];
    });
    afterAll(async () => db?.close());

    /** Runs a core on the memo, over a store that keeps each query's text and, before its first unit, makes another connection's write. */
    const run = (core: RulesCore, between?: () => Promise<void>) => {
      let applies = 0;
      const wrap = (store: RulesStore): RulesStore => ({
        ...store,
        query(text, values) {
          statements.push(text);
          return store.query(text, values);
        },
        async apply(unit) {
          if (applies++ === 0) await between?.();
          return store.apply(unit);
        },
      });
      return db.transaction(store => {
        const host: RulesHost = { core, layout, store: wrap(store) };
        return execute(host, 'Memo', { caller: alice, now: 1000, action: { kind: 'operation', key: 'm1', useId: 'Log', operation: 'look', params: {} } });
      });
    };
    const answersOf = async (...reads: CoreReadRequest[]) => (await run(asking(reads))).result as CoreAnswer[];
    const rowsOf = async (members: Page) => {
      const [answer] = await answersOf(page(members));
      if (answer === undefined || !('subRows' in answer)) throw new Error('a sub-table read was answered with no rows');
      return answer.subRows;
    };

    const backward = [...KEYS].reverse();
    // The last member says whether the statement carries the page's limit.
    test.each<[Page, string[], boolean]>([
      [{}, KEYS, false],
      [{ descending: true }, backward, false],
      [{ limit: 2 }, ['B', 'a'], true],
      [{ limit: 0 }, [], true],
      [{ limit: 6 }, KEYS, true],
      [{ limit: 9 }, KEYS, true],
      [{ descending: true, limit: 1 }, ['😀'], true],
      [{ after: 'c' }, ['é', '～', '😀'], false],
      [{ after: 'c', descending: true }, ['a', 'B'], false],
      [{ after: 'a', limit: 2 }, ['c', 'é'], true],
      [{ after: '～', descending: true, limit: 2 }, ['é', 'c'], true],
      // A key no row holds is a place in the order all the same.
      [{ after: 'b' }, ['c', 'é', '～', '😀'], false],
      [{ after: 'b', descending: true }, ['a', 'B'], false],
      [{ after: '😀' }, [], false],
      [{ where: { done: { eq: true } } }, DONE, false],
      [{ where: { done: { eq: true } }, descending: true }, ['～', 'c', 'a'], false],
      [{ where: { done: { eq: true } }, limit: 2 }, ['a', 'c'], true],
      [{ where: { done: { eq: true } }, after: 'a' }, ['c', '～'], false],
      [{ where: { done: { eq: true } }, after: '～', descending: true, limit: 1 }, ['c'], true],
      [{ where: { text: { in: ['of B', 'of é', 'of 😀'] }, name: { gt: 'B' } }, after: 'é', limit: 5 }, ['😀'], true],
      // A test the adapter cannot map leaves rows for the core to take out,
      // so a limit over them could drop one that meets it.
      [{ where: { done: { gt: true } }, limit: 1 }, KEYS, false],
      [{ where: { done: { gt: true } }, after: 'c', descending: true, limit: 1 }, ['a', 'B'], false],
    ])('%j', async (members, keys, limited) => {
      const rows = await rowsOf(members);
      expect(rows).toEqual(keys.map(key => ({ key, values: { text: `of ${key}`, done: DONE.includes(key) } })));
      expect(statements).toHaveLength(1);
      expect(statements[0]!.includes(' LIMIT ')).toBe(limited);
    });

    test('a field the page is without is neither selected nor answered, the key always is, and one the sub-table lacks is internal', async () => {
      expect(await rowsOf({ after: '～', without: ['text'] })).toEqual([{ key: '😀', values: { done: false } }]);
      expect(await rowsOf({ limit: 1, without: ['name', 'text', 'done'] })).toEqual([{ key: 'B', values: {} }]);
      expect(await rowsOf({ where: { text: { eq: 'of c' } }, descending: true, limit: 4, without: ['text'] })).toEqual([{ key: 'c', values: { done: true } }]);
      for (const text of statements) expect(text.split(' FROM ')[0]).not.toContain('"text"');
      await expect(rowsOf({ without: ['size'] })).rejects.toMatchObject({ code: 'internal', message: "rules: Memo's sub-table entries has no field size in the behaviors' layout" });
    });

    test('a limit that is no whole number is internal', async () => {
      for (const limit of [-1, 1.5]) await expect(rowsOf({ limit })).rejects.toMatchObject({ code: 'internal', message: `rules: a read of Memo's sub-table entries asks for ${limit} rows` });
    });

    test('pages that differ in one member are each answered in one run', async () => {
      const answers = await answersOf(page({ after: 'c' }), page({ after: 'c', descending: true }), page({ after: 'c', limit: 1 }), page({ after: 'c', limit: 1, without: ['text'] }));
      expect(answers).toEqual([
        { subRows: ['é', '～', '😀'].map(key => ({ key, values: { text: `of ${key}`, done: DONE.includes(key) } })) },
        { subRows: ['a', 'B'].map(key => ({ key, values: { text: `of ${key}`, done: DONE.includes(key) } })) },
        { subRows: [{ key: 'é', values: { text: 'of é', done: false } }] },
        { subRows: [{ key: 'é', values: { done: false } }] },
      ]);
      expect(statements).toHaveLength(4);
    });

    if (dialect.name === 'bun:sqlite') {
      // Under a lock the batch checks again the rows the page covers alone:
      // one of them written, or one put into the page or taken out, runs the
      // command again.
      const update = (key: string) => () => db.concurrently(`UPDATE memo_log_entries SET text = 'moved' WHERE name = ?1`, [key]);
      const add = (key: string) => () => db.concurrently(...insert(key, true));
      const remove = (key: string) => () => db.concurrently('DELETE FROM memo_log_entries WHERE name = ?1', [key]);
      test.each<[string, Page, () => Promise<void>, number]>([
        ['a row of the page changed', { limit: 2 }, update('a'), 2],
        ['the row past the page changed', { limit: 2 }, update('c'), 1],
        ['a row past the page inserted', { limit: 2 }, add('b'), 1],
        ['a row inserted into the page', { limit: 2 }, add('C'), 2],
        ['a row of the page deleted', { limit: 2 }, remove('B'), 2],
        ['a row past the page deleted', { limit: 2 }, remove('😀'), 1],
        ['a page of no rows', { limit: 0 }, update('B'), 1],
        ['a row inserted at the end of a page that is not full', { after: '～', limit: 2 }, add('😁'), 2],
        ['a row inserted into an empty page', { after: '😀', limit: 2 }, add('😁'), 2],
        ['a row before an empty page changed', { after: '😀', limit: 2 }, update('😀'), 1],
        ['the row at after changed', { after: 'a', limit: 2 }, update('a'), 1],
        ['a row before after inserted', { after: 'a', limit: 2 }, add('C'), 1],
        ['a row of a page after a key changed', { after: 'a', limit: 2 }, update('é'), 2],
        ['a row inserted at the end of a page with no limit', { after: 'é' }, add('😁'), 2],
        ['a row of a descending page changed', { descending: true, limit: 2 }, update('～'), 2],
        ['the row past a descending page changed', { descending: true, limit: 2 }, update('é'), 1],
        ['a row inserted at the front of a descending page', { descending: true, limit: 2 }, add('😁'), 2],
        ['a row past a descending page inserted', { descending: true, limit: 2 }, add('d'), 1],
        ['a row of a descending page after a key changed', { after: 'é', descending: true, limit: 2 }, update('a'), 2],
        ['a row the condition leaves out changed', { where: { done: { eq: true } }, limit: 2 }, update('B'), 1],
        ['a row that meets the condition changed', { where: { done: { eq: true } }, limit: 2 }, update('c'), 2],
        ['a row that meets the condition, past the page, changed', { where: { done: { eq: true } }, limit: 2 }, update('～'), 1],
        ['a row that meets the condition inserted into the page', { where: { done: { eq: true } }, limit: 2 }, add('b'), 2],
        ['a field the page is without changed', { limit: 2, without: ['text'] }, update('a'), 1],
        ['a row of a page without a field deleted', { limit: 2, without: ['text'] }, remove('a'), 2],
        ['a row of a page whose limit the core applies changed', { where: { done: { gt: true } }, limit: 1 }, update('😀'), 2],
      ])('read under a lock, %s', async (_what, members, between, attempts) => {
        const applied = await run(asking([page(members)], { lock: true }), between);
        expect(applied.attempts).toBe(attempts);
        // A command that ran again answered the page as it was when it wrote.
        if (attempts === 2) expect(applied.result).toEqual(await answersOf(page(members)));
      });

      test("read under a lock by a use that writes nothing beside its row, a page is held to its row's version", async () => {
        const latest = page({ descending: true, limit: 1 });
        const moved = await run(asking([{ kind: 'row', type: 'Memo', key: 'm1' }, latest], { lock: true, beside: false }), () => db.concurrently(`UPDATE memo SET _version = _version + 1 WHERE id = 'm1'`));
        expect(moved.attempts).toBe(2);
        await expect(run(asking([latest], { lock: true, beside: false }))).rejects.toMatchObject({ code: 'internal', message: expect.stringContaining('the run read no row of it under the lock') });
      });
    }
  });
}
