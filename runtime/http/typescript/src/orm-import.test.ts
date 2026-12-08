import { describe, expect, test } from 'bun:test';
import { ImportForbiddenError, type Clauses, type CreateOptions, type OrmDefinition, type OrmMembers, type TableStatements } from './orm.js';
import { sqliteOrm } from './orm-sqlite.js';
import { openSqlite } from './sqlite.js';

/*
A create that gives a row its times (#1044): createOne's options.import
writes createdAt and updatedAt as given, only for a caller holding the
definition's importPermission. The repositories run on a SQLite file in
memory over a definition written here; the generated packages' tests run
the same on Postgres and through the behaviors' core
(internal/generator/tsgen, TestImportTimesEndToEnd).
*/

const clauses = new Proxy({}, { get: (_, name) => (name === 'placeholder' ? '?%d' : '%s') }) as Clauses;

/** A table's statements, as a generated definition writes the ones a create and a read by key run. */
function statements(table: string, columns: string): TableStatements {
  return {
    columns,
    qualifiedColumns: columns,
    getOne: `SELECT ${columns} FROM ${table} WHERE id = ?1`,
    live: '',
    liveWhere: '',
    insert: `INSERT INTO ${table} (%s) VALUES (%s) RETURNING %s`,
  } as unknown as TableStatements;
}

const definition: OrmDefinition = {
  dialect: 'sqlite',
  clauses,
  defaultLimit: 100,
  historyActorCTE: '',
  clearHistoryActor: '',
  importPermission: 'data.import',
  tables: {
    entry: {
      name: 'Entry',
      table: 'entry',
      key: 'id',
      columns: [
        { name: 'id', column: 'id', field: 'id', qualified: 'entry.id', key: true, required: true },
        { name: 'title', column: 'title', field: 'title', qualified: 'entry.title', required: true },
        { name: 'createdAt', column: 'created_at', field: 'createdAt', qualified: 'entry.created_at', timestamp: true, required: true, auto: true, audit: 'createdAt' },
        { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: 'entry.updated_at', timestamp: true, audit: 'updatedAt' },
      ],
      statements: statements('entry', '"id", "title", "created_at", "updated_at"'),
    },
    bare: {
      name: 'Bare',
      table: 'bare',
      key: 'id',
      columns: [
        { name: 'id', column: 'id', field: 'id', qualified: 'bare.id', key: true, required: true },
        { name: 'title', column: 'title', field: 'title', qualified: 'bare.title', required: true },
      ],
      statements: statements('bare', '"id", "title"'),
    },
  },
};

interface EntryRow {
  id: string;
  title: string;
  createdAt: Date;
  updatedAt: Date | null;
}

interface Repositories {
  entry: { createOne(input: Record<string, unknown>, options?: CreateOptions): Promise<EntryRow> };
  bare: { createOne(input: Record<string, unknown>, options?: CreateOptions): Promise<{ id: string; title: string }> };
}

type Orm = Repositories & OrmMembers<Repositories>;

const made = new Date('2019-03-04T05:06:07.123Z');
const edited = new Date('2021-11-12T13:14:15.678Z');

async function open(orm: OrmDefinition = definition) {
  const db = openSqlite(':memory:');
  await db.exec(
    "CREATE TABLE entry (id TEXT PRIMARY KEY, title TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')), updated_at TEXT); CREATE TABLE bare (id TEXT PRIMARY KEY, title TEXT NOT NULL)"
  );
  const rows = async (table: string) => (await db.prepare(`SELECT * FROM ${table} ORDER BY id`).all<Record<string, unknown>>()).results;
  return { rows, orm: sqliteOrm<Repositories>(db, orm) as unknown as Orm };
}

const importer = (orm: Orm, permissions: readonly string[] = ['data.import']) => orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions });

describe("a create that gives a row its times (createOne's options.import, #1044)", () => {
  test('writes createdAt and updatedAt as given, updatedAt the createdAt when it gives none, for a caller holding the import permission', async () => {
    const { orm, rows } = await open();
    const both = await importer(orm).entry.createOne({ id: 'a', title: 'both' }, { import: { createdAt: made, updatedAt: edited } });
    expect([both.createdAt, both.updatedAt]).toEqual([made, edited]);
    const alone = await importer(orm).entry.createOne({ id: 'b', title: 'alone' }, { import: { createdAt: made } });
    expect([alone.createdAt, alone.updatedAt]).toEqual([made, made]);
    // A permission that covers it grants, in a transaction too.
    const parent = await importer(orm, ['data']).transaction(tx => tx.entry.createOne({ id: 'c', title: 'parent' }, { import: { createdAt: made } }));
    expect(parent.createdAt).toEqual(made);
    const exact = orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['data.import'], exactPermissions: true });
    expect((await exact.entry.createOne({ id: 'd', title: 'exact' }, { import: { createdAt: made } })).createdAt).toEqual(made);
    expect((await rows('entry')).map(row => [row.id, row.created_at, row.updated_at])).toEqual([
      ['a', '2019-03-04T05:06:07.123Z', '2021-11-12T13:14:15.678Z'],
      ['b', '2019-03-04T05:06:07.123Z', '2019-03-04T05:06:07.123Z'],
      ['c', '2019-03-04T05:06:07.123Z', '2019-03-04T05:06:07.123Z'],
      ['d', '2019-03-04T05:06:07.123Z', '2019-03-04T05:06:07.123Z'],
    ]);
  });

  test('is refused, and writes nothing, for a caller who does not hold the permission and under a definition that names none', async () => {
    const { orm, rows } = await open();
    const { importPermission: _, ...unnamed } = definition;
    const none = (await open(unnamed)).orm;
    const empty = (await open({ ...unnamed, importPermission: '' })).orm;
    const refused: [string, Orm][] = [
      ['no caller', orm],
      ['the acting user', orm.withUser('00000000-0000-4000-8000-000000000001')],
      ['the system actor', orm.asSystem()],
      ['no permissions', orm.asSystem().withBehaviorCaller({ subject: 'importer' })],
      ['other permissions', importer(orm, ['data.export', 'entries', 'import'])],
      ['a longer name', importer(orm, ['data.importx'])],
      ['a longer parent', importer(orm, ['datax'])],
      ['a shorter name', importer(orm, ['data.imp', 'dat'])],
      ['a permission nested under it', importer(orm, ['data.import.entries'])],
      ['the empty name', importer(orm, [''])],
      ['exact permissions with the parent alone', orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['data'], exactPermissions: true })],
      ['a service standing in', orm.asSystem().withBehaviorCaller({ subject: 'billing', permissions: ['data.import'], standsIn: true })],
      ['a caller unset again', importer(orm).withBehaviorCaller(null)],
      ['a definition that names none', importer(none)],
      ['a definition that names none, its parent held', importer(none, ['data'])],
      ['a definition whose name is empty', importer(empty, [''])],
    ];
    for (const [who, caller] of refused) {
      for (const create of [
        () => caller.entry.createOne({ id: 'x', title: 'refused' }, { import: { createdAt: made } }),
        () => caller.transaction(tx => tx.entry.createOne({ id: 'x', title: 'refused' }, { import: { createdAt: made } })),
        // The rule comes before the input, the times and the table are read.
        () => caller.entry.createOne({}, { import: { createdAt: new Date(Date.now() + 3_600_000) } }),
        () => caller.bare.createOne({ id: 'x', title: 'refused' }, { import: {} as never }),
      ]) {
        const error = await create().catch(thrown => thrown);
        expect({ who, forbidden: error instanceof ImportForbiddenError, code: error?.code, name: error?.name }).toEqual({
          who,
          forbidden: true,
          code: 'import_forbidden',
          name: 'ImportForbiddenError',
        });
      }
    }
    expect(await rows('entry')).toEqual([]);
    expect(await rows('bare')).toEqual([]);
  });

  test('refuses a time that is no Date, is after now or an updatedAt before createdAt, and a table without the column', async () => {
    const { orm, rows } = await open();
    const soon = new Date(Date.now() + 3_600_000);
    const cases: [unknown, string][] = [
      [{ createdAt: soon }, 'import.createdAt is after now'],
      [{ createdAt: made, updatedAt: soon }, 'import.updatedAt is after now'],
      [{ createdAt: edited, updatedAt: made }, 'import.updatedAt is before import.createdAt'],
      [{ createdAt: new Date('no time') }, 'import.createdAt is not a valid Date'],
      [{ createdAt: '2019-03-04T05:06:07Z' }, 'import.createdAt is not a valid Date'],
      [{ createdAt: made.getTime() }, 'import.createdAt is not a valid Date'],
      [{}, 'import.createdAt is not a valid Date'],
      [{ createdAt: made, updatedAt: '2021-11-12' }, 'import.updatedAt is not a valid Date'],
    ];
    for (const [times, message] of cases) {
      const error = await importer(orm)
        .entry.createOne({ id: 'x', title: 'refused' }, { import: times as never })
        .catch(thrown => thrown);
      expect({ message, forbidden: error instanceof ImportForbiddenError, said: String(error?.message) }).toEqual({ message, forbidden: false, said: `orm: create Entry: ${message}` });
    }
    await expect(importer(orm).bare.createOne({ id: 'x', title: 'refused' }, { import: { createdAt: made } })).rejects.toThrow('orm: create Bare: import gives createdAt, and Bare has no createdAt');
    expect(await rows('entry')).toEqual([]);
    expect(await rows('bare')).toEqual([]);
  });

  test('a create that gives no times is written at the database\'s clock, whoever calls and whatever its input holds', async () => {
    const { orm, rows } = await open();
    const before = Date.now();
    await orm.entry.createOne({ id: 'a', title: 'plain' });
    await orm.entry.createOne({ id: 'b', title: 'empty options' }, {});
    await orm.entry.createOne({ id: 'c', title: 'no import' }, { import: undefined });
    await importer(orm).entry.createOne({ id: 'd', title: 'smuggled', createdAt: made, updatedAt: made });
    for (const row of await rows('entry')) {
      expect(new Date(String(row.created_at)).getTime()).toBeGreaterThanOrEqual(before - 1000);
      expect(row.updated_at).toBeNull();
    }
  });
});
