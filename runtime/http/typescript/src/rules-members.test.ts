import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { execute, readMember, type CoreAnswer, type CoreAnswers, type CoreCommand, type CoreReadRequest, type CoreStep, type RulesCore, type RulesHost, type RulesLayout, type RulesMember } from './rules';
import { bumpVersion, columnTypes, postgresDatabase, rulesDsn, sqliteDatabase, type TestDatabase } from './rules.testing';
import { uuidFromDb } from './uuid';

// A row read of a version graph's member (#1037) through the adapter over a
// real database of each dialect: a plan, the graph's root, its refs, and
// two member tables written by hand as sqlgen writes them, an item and a
// stage, which the layout holds as a table too. A core a test writes asks
// the reads Comments' check of a ref block asks, a spec and a row, so the
// cases need no behavior's tables: the adapter answers a member's spec with
// no use, and its row by entity key, a row with no fields when a ref that
// is not discarded holds a row of the entity that is no tombstone under a
// live root the host's caller reads, and none otherwise. The Postgres cases
// are skipped without SUPERSCHEMATIC_RULES_TEST_DATABASE_URL.

const uuidColumn = (field: string, column: string) => ({ field, column, type: 'Identity.UUID' });

const member = (type: string, table: string): RulesMember => ({
  type,
  table,
  key: uuidColumn('entityKey', 'entity_key'),
  ref: 'ref_id',
  tombstone: 'deleted_on_ref',
  root: 'plan_id',
  rootType: 'Plan',
  rootTable: 'plan',
  rootKey: uuidColumn('id', 'id'),
  rootLive: { column: 'deleted_at' },
  refTable: 'plan_ref',
  refKey: 'id',
  refDiscarded: 'deleted_at',
});

const stageSpec = { name: 'Stage', uses: [] };

/** Doc, a table a command runs on; Stage, a member the layout holds as a table too; and the graph's members. */
const layout: RulesLayout = {
  types: {
    Doc: { type: 'Doc', table: 'doc', key: uuidColumn('id', 'id'), version: '_version', own: [{ field: 'title', column: 'title', type: 'string' }], uses: [], spec: { name: 'Doc', uses: [] } },
    Stage: { type: 'Stage', table: 'stage', key: uuidColumn('id', 'id'), version: '_version', own: [{ field: 'name', column: 'name', type: 'string' }], uses: [], spec: stageSpec },
  },
  members: { Item: member('Item', 'item'), Stage: member('Stage', 'stage') },
};

/** A UUID of the test's own, by a number: hyphenated as a column holds it, and base62 as the core names it. */
const id = (n: number): string => `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
const wire = (n: number): string => uuidFromDb(id(n));

const doc = 1;
const [plan, shelved, elsewhere] = [10, 11, 12];
const [main, draft, discarded, shelvedMain, elsewhereMain] = [20, 21, 22, 23, 24];
// Entity keys.
const [tent, stove, lamp, axe, map, shared, compass, pack] = [100, 101, 102, 103, 104, 105, 106, 107];
// A row's id, which is no entity key.
const tentRow = 200;
const packRow = 207;

/** A core that answers each run with the next step of steps, recording the answers it was given. */
function scripted(steps: CoreStep[]): { core: RulesCore; answers: CoreAnswers[] } {
  const answers: CoreAnswers[] = [];
  let at = 0;
  return {
    answers,
    core: {
      run(_spec, _command, given) {
        answers.push(JSON.parse(JSON.stringify(given ?? {})));
        return steps[Math.min(at++, steps.length - 1)]!;
      },
    },
  };
}

const unchanged = { done: { changed: { rows: [], subRows: [], events: [], deadlines: [], result: 'ok' } } } as unknown as CoreStep;

const command = (key: string): CoreCommand => ({ caller: { subject: 'alice', permissions: [] }, now: 1, request: 'r1', action: { kind: 'operation', key, useId: 'Comments', operation: 'post', params: {} } });

const row = (type: string, n: number): CoreReadRequest => ({ kind: 'row', type, key: wire(n) });

const live = { row: { own: {}, owned: {}, version: 0 } };
const none = { row: null };

const dialects: { name: string; skip: boolean; open: () => Promise<TestDatabase> }[] = [
  { name: 'bun:sqlite', skip: false, open: async () => sqliteDatabase() },
  { name: 'Postgres', skip: rulesDsn === '', open: postgresDatabase },
];

for (const dialect of dialects) {
  describe.skipIf(dialect.skip)(`a version graph's member on ${dialect.name}`, () => {
    let db: TestDatabase;
    const p = (n: number) => (db.dialect === 'postgres' ? `$${n}` : `?${n}`);

    /** The answers a command of type on the row of key gets to requests, over host's members. */
    const asks = async (requests: CoreReadRequest[], host: Partial<RulesHost> = {}, type = 'Doc', key = wire(doc)): Promise<CoreAnswer[]> => {
      const { core, answers } = scripted([{ read: requests }, unchanged]);
      await db.transaction(store => execute({ core, layout, store, ...host }, type, command(key)));
      return answers[1]!.reads!.map(read => read.answer);
    };

    beforeAll(async () => {
      db = await dialect.open();
      const t = columnTypes(db.dialect);
      const uuid = db.dialect === 'postgres' ? 'UUID' : 'TEXT';
      const yes = db.dialect === 'postgres' ? 'TRUE' : '1';
      const no = db.dialect === 'postgres' ? 'FALSE' : '0';
      const now = db.dialect === 'postgres' ? 'now()' : "'2026-03-01T00:00:00.000Z'";
      await db.exec(`CREATE TABLE doc (id ${uuid} PRIMARY KEY, title ${t.text}, _version ${t.version})`);
      await db.exec(`CREATE TABLE plan (id ${uuid} PRIMARY KEY, title ${t.text}, deleted_at ${t.timestamp})`);
      await db.exec(`CREATE TABLE plan_ref (id ${uuid} PRIMARY KEY, root_id ${uuid} NOT NULL, deleted_at ${t.timestamp})`);
      for (const table of ['item', 'stage']) {
        await db.exec(`CREATE TABLE ${table} (id ${uuid} PRIMARY KEY, plan_id ${uuid} NOT NULL, name ${t.text}, entity_key ${uuid} NOT NULL, ref_id ${uuid} NOT NULL, deleted_on_ref ${t.boolean} NOT NULL DEFAULT ${no}, _version ${t.version})`);
      }
      for (const ddl of bumpVersion('stage', db.dialect)) await db.exec(ddl);
      await db.exec(`INSERT INTO doc (id, title) VALUES (${p(1)}, 'Notes')`, [id(doc)]);
      await db.exec(`INSERT INTO plan (id, title, deleted_at) VALUES (${p(1)}, 'Launch', NULL), (${p(2)}, 'Shelved', ${now}), (${p(3)}, 'Elsewhere', NULL)`, [id(plan), id(shelved), id(elsewhere)]);
      await db.exec(
        `INSERT INTO plan_ref (id, root_id, deleted_at) VALUES (${p(1)}, ${p(6)}, NULL), (${p(2)}, ${p(6)}, NULL), (${p(3)}, ${p(6)}, ${now}), (${p(4)}, ${p(7)}, NULL), (${p(5)}, ${p(8)}, NULL)`,
        [id(main), id(draft), id(discarded), id(shelvedMain), id(elsewhereMain), id(plan), id(shelved), id(elsewhere)]
      );
      let rows = 300;
      const insert = (table: string, rowId: number, root: number, name: string, entity: number, ref: number, tombstone: boolean) =>
        db.exec(`INSERT INTO ${table} (id, plan_id, name, entity_key, ref_id, deleted_on_ref) VALUES (${p(1)}, ${p(2)}, ${p(3)}, ${p(4)}, ${p(5)}, ${tombstone ? yes : no})`, [id(rowId), id(root), name, id(entity), id(ref)]);
      // A tent, live on the change set.
      await insert('item', tentRow, plan, 'Tent', tent, draft, false);
      // A stove, deleted on the change set, its only row.
      await insert('item', rows++, plan, 'Stove', stove, draft, true);
      // A lamp, standing on the line and deleted on the change set.
      await insert('item', rows++, plan, 'Lamp', lamp, main, false);
      await insert('item', rows++, plan, 'Lamp', lamp, draft, true);
      // An axe, on a discarded change set alone.
      await insert('item', rows++, plan, 'Axe', axe, discarded, false);
      // A map, of a plan that is soft-deleted.
      await insert('item', rows++, shelved, 'Map', map, shelvedMain, false);
      // An entity key two plans hold a member by.
      await insert('item', rows++, plan, 'Rope', shared, main, false);
      await insert('item', rows++, elsewhere, 'Rope', shared, elsewhereMain, false);
      // A compass, whose plan no row holds.
      await insert('item', rows++, 13, 'Compass', compass, main, false);
      // A stage, which the layout holds as a table too.
      await insert('stage', packRow, plan, 'Pack', pack, draft, false);
    });
    afterAll(async () => db?.close());

    test("a member's spec is a type with no use, a table's is its own, and a type the layout lacks has none", async () => {
      expect(await asks([{ kind: 'spec', type: 'Item' }, { kind: 'spec', type: 'Stage' }, { kind: 'spec', type: 'Ghost' }])).toEqual([{ spec: { name: 'Item', uses: [] } }, { spec: stageSpec }, { spec: null }]);
    });

    test('a row read by the entity key of a live member answers a row with no fields, and a key that names no live member none', async () => {
      expect(
        await asks([
          row('Item', tent),
          // No member has the key.
          row('Item', 999),
          // A member's row id is no entity key.
          row('Item', tentRow),
          // Its only row is a tombstone.
          row('Item', stove),
          // It stands on one ref and is deleted on another.
          row('Item', lamp),
          // Its only row is on a discarded ref.
          row('Item', axe),
          // Its root is soft-deleted.
          row('Item', map),
          // Its root is gone.
          row('Item', compass),
          // A key of another shape names nothing, and binds nothing.
          { kind: 'row', type: 'Item', key: 'not a uuid!' },
          // A type the layout lacks, as before.
          row('Ghost', tent),
        ])
      ).toEqual([live, none, none, none, live, none, none, none, none, none]);
    });

    test("with reaches, the member is its root's to read: the host is asked of each live root by its type and key, and the member is there when one answers yes", async () => {
      const asked: [string, string][] = [];
      const reaching = (roots: number[]): Partial<RulesHost> => ({
        reaches: async (type, key) => {
          asked.push([type, key]);
          return roots.some(root => wire(root) === key);
        },
      });
      expect(await asks([row('Item', tent)], reaching([]))).toEqual([none]);
      expect(await asks([row('Item', tent)], reaching([plan]))).toEqual([live]);
      expect(asked).toEqual([
        ['Plan', wire(plan)],
        ['Plan', wire(plan)],
      ]);
      // A key that names no live member asks nothing.
      asked.length = 0;
      expect(await asks([row('Item', stove), row('Item', axe), row('Item', map), row('Item', 999)], reaching([plan, shelved]))).toEqual([none, none, none, none]);
      expect(asked).toEqual([]);
      // An entity two roots hold: each is asked, in key order, until one is read.
      expect(await asks([row('Item', shared)], reaching([elsewhere]))).toEqual([live]);
      expect(asked).toEqual([
        ['Plan', wire(plan)],
        ['Plan', wire(elsewhere)],
      ]);
      expect(await asks([row('Item', shared)], reaching([]))).toEqual([none]);
    });

    test("a member the layout holds as a table too is read by its row's key, and by its entity key when no row has the key", async () => {
      const refusing: Partial<RulesHost> = { reaches: async () => false };
      const [byRow, byEntity, missing] = await asks([row('Stage', packRow), row('Stage', pack), row('Stage', 999)]);
      // Its row, as before: its own fields at its version, whoever reads.
      expect(byRow).toEqual({ row: { own: { name: 'Pack' }, owned: {}, version: 1 } });
      expect((await asks([row('Stage', packRow)], refusing))[0]).toEqual(byRow);
      expect([byEntity, missing]).toEqual([live, none]);
      // By its entity key it is its root's to read.
      expect(await asks([row('Stage', pack)], refusing)).toEqual([none]);
    });

    test("a command's own row is read by its key alone, so none runs on an entity key", async () => {
      expect(await asks([row('Stage', pack)], {}, 'Stage', wire(pack))).toEqual([none]);
      // Another row of the command's type is a member all the same.
      expect(await asks([row('Stage', pack)], {}, 'Stage', wire(packRow))).toEqual([live]);
    });

    test('a member read under a lock is held by no check, and one that names nothing by the check of a row that is not there', async () => {
      const steps: CoreStep[] = [{ lock: ['Doc/conversation'] }, { read: [row('Stage', pack), row('Item', tent), row('Stage', 999)] }, unchanged];
      const { core } = scripted(steps);
      const result = await db.transaction(store => execute({ core, layout, store }, 'Doc', command(wire(doc))));
      expect([result.result, result.attempts]).toEqual(['ok', 1]);
    });

    test('readMember answers a type that is no member none', async () => {
      await db.transaction(async store => {
        const host: RulesHost = { core: scripted([unchanged]).core, layout, store };
        expect(await readMember(host, 'Item', wire(tent))).toEqual(live.row);
        expect(await readMember(host, 'Doc', wire(doc))).toBeNull();
        expect(await readMember({ ...host, layout: { types: layout.types } }, 'Item', wire(tent))).toBeNull();
      });
    });
  });
}
