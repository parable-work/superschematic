import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { execute, readNeighbor, type CoreAnswers, type CoreCaller, type CoreCommand, type CoreStep, type CoreTypeSpec, type RulesCore, type RulesHost, type RulesLayout } from './rules';
import { columnTypes, postgresDatabase, rulesDsn, sqliteDatabase, type TestDatabase } from './rules.testing';

// A neighbor read (#1316), as Ordered's moveBefore and moveAfter ask it,
// over a real database of each dialect, bun:sqlite and Postgres, with a
// core this test writes: the one live row whose use's field holds the
// nearest value below or above a value, by its bytes (an upper-case letter
// before every lower-case one, whatever the database's collation), never a
// row that holds the value; of rows that hold one value the first by key; a
// key in except aside; among the rows equal keeps. The Postgres cases are
// skipped without SUPERSCHEMATIC_RULES_TEST_DATABASE_URL.

const layout: RulesLayout = {
  types: {
    Card: {
      type: 'Card',
      table: 'card',
      key: { field: 'id', column: 'id', type: 'string' },
      version: '_version',
      live: { column: 'deleted_at' },
      own: [
        { field: 'listId', column: 'list_id', type: 'string' },
        { field: 'title', column: 'title', type: 'string' },
      ],
      uses: [
        {
          id: 'rank',
          behavior: 'Ordered',
          anchor: 'rank',
          fields: [
            { name: 'position', field: 'rank', column: 'rank', type: 'string', value: true },
            { name: 'weight', field: 'rankWeight', column: 'rank_weight', type: 'number' },
          ],
          operations: [{ name: 'ask', writes: false }],
        },
      ],
      spec: { name: 'Card', uses: [{ behavior: 'Ordered', anchor: 'rank' }] },
    },
  },
};

/** The members of a neighbor read a case sets; the rest are Card's rank's position. */
interface Asked {
  readonly type?: string;
  readonly field?: string;
  readonly equal?: Readonly<Record<string, unknown>>;
  readonly value: unknown;
  readonly side: 'before' | 'after';
  readonly except?: readonly string[];
}

/** A core that asks the neighbor reads its operation's params name, under a lock when they say so, and answers each read's keys. */
const asking: RulesCore = {
  run(_spec: CoreTypeSpec, command: CoreCommand, answers: CoreAnswers = {}): CoreStep {
    const action = command.action;
    if (action.kind !== 'operation') throw new Error(`asking runs no ${action.kind}`);
    const { asked, lock } = action.params as { asked: readonly Asked[]; lock?: boolean };
    if (lock === true && (answers.locks ?? []).length === 0) return { lock: ['Card/all'] };
    const reads = answers.reads ?? [];
    if (reads.length === 0) return { read: asked.map(one => ({ kind: 'neighbor', type: 'Card', useId: 'rank', field: 'position', ...one })) };
    return { done: { changed: { rows: [], subRows: [], events: [], deadlines: [], result: reads.map(read => ('linked' in read.answer ? read.answer.linked.rows.map(row => row.key) : null)) } } };
  },
};

const wren: CoreCaller = { subject: 'wren', permissions: [] };

const dialects: { name: string; skip: boolean; open: () => Promise<TestDatabase> }[] = [
  { name: 'bun:sqlite', skip: false, open: async () => sqliteDatabase() },
  { name: 'Postgres', skip: rulesDsn === '', open: postgresDatabase },
];

for (const dialect of dialects) {
  describe.skipIf(dialect.skip)(`neighbor reads on ${dialect.name}`, () => {
    let db: TestDatabase;
    const p = (n: number) => (db.dialect === 'postgres' ? `$${n}` : `?${n}`);

    beforeAll(async () => {
      db = await dialect.open();
      const t = columnTypes(db.dialect);
      // The position's column as sqlgen writes it: bytes order on Postgres
      // by the column's collation.
      await db.exec(`CREATE TABLE card (
  id ${t.key},
  list_id ${t.text},
  title ${t.text},
  rank ${t.text}${db.dialect === 'postgres' ? ' COLLATE "C"' : ''},
  rank_weight ${t.number},
  deleted_at ${t.timestamp},
  _version ${t.version}
)`);
      await db.exec('CREATE INDEX idx_card_rank ON card (rank)');
      const cards: [string, string, string | null, boolean][] = [
        ['c1', 'l1', 'abe', false],
        ['c2', 'l1', 'abe', false],
        ['c3', 'l1', 'Zed', false],
        ['c4', 'l1', 'bob', false],
        ['c5', 'l1', null, false],
        ['c6', 'l1', 'abc', true],
        ['c7', 'l2', 'abd', false],
      ];
      for (const [id, list, rank, deleted] of cards) {
        await db.exec(`INSERT INTO card (id, list_id, title, rank, deleted_at) VALUES (${p(1)}, ${p(2)}, ${p(3)}, ${p(4)}, ${p(5)})`, [id, list, id, rank, deleted ? '2026-01-01T00:00:00.000Z' : null]);
      }
    });
    afterAll(async () => db?.close());

    const inTransaction = <T>(fn: (host: RulesHost) => Promise<T>): Promise<T> => db.transaction(store => fn({ core: asking, layout, store, now: () => 1_000_000 }));
    const ask = async (asked: readonly Asked[], lock = false) =>
      (await inTransaction(host => execute(host, 'Card', { caller: wren, now: 1_000_000, action: { kind: 'operation', key: 'c1', useId: 'rank', operation: 'ask', params: { asked, lock } } }))).result as (string[] | null)[];

    test('the core is answered the one live row next before or after a value in the bytes order of the field, among the rows equal keeps, a key in except aside', async () => {
      const l1 = { listId: 'l1' };
      const cases: [Asked, string[]][] = [
        [{ equal: l1, value: 'abe', side: 'before' }, ['c3']],
        [{ equal: l1, value: 'abe', side: 'after' }, ['c4']],
        [{ equal: l1, value: 'Zed', side: 'after' }, ['c1']],
        [{ equal: l1, value: 'Zed', side: 'after', except: ['c1'] }, ['c2']],
        [{ equal: l1, value: 'Zed', side: 'after', except: ['c1', 'c2'] }, ['c4']],
        [{ equal: l1, value: 'bob', side: 'before' }, ['c1']],
        [{ value: 'abe', side: 'before' }, ['c7']],
        [{ equal: { listId: 'l2' }, value: 'bob', side: 'before' }, ['c7']],
        [{ equal: { listId: 'l2', title: 'c1' }, value: 'bob', side: 'before' }, []],
        [{ equal: l1, value: 'a', side: 'before' }, ['c3']],
        [{ equal: l1, value: 'zz', side: 'before' }, ['c4']],
        [{ equal: l1, value: 'Zed', side: 'before' }, []],
        [{ equal: l1, value: 'bob', side: 'after' }, []],
        [{ equal: l1, value: 7, side: 'after' }, []],
        [{ type: 'Gone', value: 'abe', side: 'after' }, []],
      ];
      expect(await ask(cases.map(([asked]) => asked))).toEqual(cases.map(([, keys]) => keys));
      const found = await inTransaction(host => readNeighbor(host, 'Card', 'rank', 'position', l1, 'abe', 'after'));
      expect(found).toEqual({ rows: [{ key: 'c4', row: { own: { listId: 'l1', title: 'c4' }, owned: { rank: { position: 'bob' } }, version: 1 } }], more: false });
    });

    test('a field that is no string column, a field or a use the layout lacks and a side that is neither are refused as internal', async () => {
      await expect(ask([{ field: 'weight', value: '1', side: 'after' }])).rejects.toMatchObject({ code: 'internal', message: 'rules: the adapter reads a neighbor in the order of a string field alone, and Card.rankWeight is number' });
      await expect(ask([{ field: 'height', value: 'a', side: 'after' }])).rejects.toMatchObject({ code: 'internal', message: "rules: Card's use rank (Ordered) has no field height in the behaviors' layout" });
      await expect(inTransaction(host => readNeighbor(host, 'Card', 'order', 'position', undefined, 'a', 'after'))).rejects.toMatchObject({ code: 'internal', message: "rules: Card has no use order in the behaviors' layout" });
      await expect(ask([{ value: 'a', side: 'beside' as 'after' }])).rejects.toMatchObject({ code: 'internal', message: 'rules: a neighbor read of Card names the side "beside", which is neither before nor after' });
    });

    test('under a lock, a store that fences its reads checks that the same row is still next, and runs the command again when it is not (#1360)', async () => {
      // moves runs once the neighbor is read, as another command's commit.
      const run = async (asked: Asked, moves: readonly string[] = []) => {
        const waiting = [...moves];
        const { result, attempts } = await db.transaction(async held => {
          const store: RulesHost['store'] = {
            dialect: held.dialect,
            ...(held.locks === undefined ? {} : { locks: held.locks }),
            async query(text, values) {
              const rows = await held.query(text, values);
              if (text.includes('LIMIT 1')) for (const move of waiting.splice(0)) await db.concurrently(move);
              return rows;
            },
            apply: statements => held.apply(statements),
            lock: key => held.lock(key),
          };
          return execute({ core: asking, layout, store, now: () => 1_000_000 }, 'Card', {
            caller: wren,
            now: 1_000_000,
            action: { kind: 'operation', key: 'c1', useId: 'rank', operation: 'ask', params: { asked: [asked], lock: true } },
          });
        });
        return { found: (result as (string[] | null)[])[0], attempts };
      };
      const after: Asked = { equal: { listId: 'l1' }, value: 'abe', side: 'after' };
      const last: Asked = { equal: { listId: 'l1' }, value: 'bob', side: 'after' };
      expect(await run(after)).toEqual({ found: ['c4'], attempts: 1 });
      expect(await run(last)).toEqual({ found: [], attempts: 1 });
      expect(await run({ ...after, value: 7 })).toEqual({ found: [], attempts: 1 });
      // On Postgres the lock itself keeps such a write out, so nothing is checked.
      if (db.dialect === 'postgres') return;

      const insert = (id: string, rank: string) => `INSERT INTO card (id, list_id, title, rank) VALUES ('${id}', 'l1', '${id}', '${rank}')`;
      expect(await run(after, [insert('c8', 'azz')])).toEqual({ found: ['c8'], attempts: 2 });
      expect(await run(last, [insert('c9', 'cat')])).toEqual({ found: ['c9'], attempts: 2 });
      // The same row at another version is read again too.
      expect(await run(last, ["UPDATE card SET title = 'moved', _version = _version + 1 WHERE id = 'c9'"])).toEqual({ found: ['c9'], attempts: 2 });
      expect(await run(last, ["DELETE FROM card WHERE id IN ('c8', 'c9')"])).toEqual({ found: [], attempts: 2 });
      // A row beside another value moves nothing.
      expect(await run(after, [insert('c8', 'zoo'), "DELETE FROM card WHERE id = 'c8'"])).toEqual({ found: ['c4'], attempts: 1 });
    });
  });
}
