// import-times-db end to end (#1044): tables whose rows an import creates
// with the times they were made and last written at in another system.
// TestImportTimesEndToEnd generates the package from the schema it
// declares, with outputs.sql.importPermission "data.import", type-checks
// it, applies the generated create.sql in a schema of its own on Postgres
// and runs these cases through the generated repositories.
// TestImportTimesEndToEndOnSQLite runs the same cases with ORM_DIALECT
// sqlite, over the ./orm/sqlite entry's repositories on a file the
// package's sqlite/create.sql made.
//
// Entry has createdAt and a nullable updatedAt, and createdBy; Stamp has
// createdAt alone; Bare has neither; Sheet is @versioned, its updatedAt
// required; Policy composes a behavior (Constants), so its create runs
// through the behaviors' core.
import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { ImportForbiddenError, systemActorOf } from '@superschematic/http-runtime/postgres';
import type { ImportTimesDbOrm } from './orm';
import { available, featureDatabase, onSQLite, ormEntry, type FeatureDatabase } from './dialect';
import { alice } from './harness';

/** The time a row was made at in the system it comes from, and the time it was last written there. */
const made = new Date('2019-03-04T05:06:07.123Z');
const edited = new Date('2021-11-12T13:14:15.678Z');

let db: FeatureDatabase;
let orm: ImportTimesDbOrm;
/** The ORM as an import script opens it: the system actor stamps the rows, and the caller holds the import permission. */
let importer: ImportTimesDbOrm;
let definition: Record<string, unknown>;
const started = Date.now();

beforeAll(async () => {
  if (!available) return;
  db = await featureDatabase('ts_orm_import');
  const entry = await ormEntry<ImportTimesDbOrm>();
  orm = entry.createOrm(db.source);
  importer = orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['data.import'] });
  definition = ((await import(onSQLite ? './orm-sqlite' : './orm')) as { importTimesDbOrm: Record<string, unknown> }).importTimesDbOrm;
});

afterAll(async () => {
  await db?.drop();
});

/** How many rows a table holds, read past the repository. */
async function count(table: string): Promise<number> {
  return Number((await db.raw(`SELECT count(*) AS n FROM ${table}`)).rows[0]!.n);
}

/** The times a row holds in its columns, read past the repository. */
async function stored(table: string, title: string): Promise<{ createdAt: number; updatedAt: number | null }> {
  const row = (await db.raw(`SELECT created_at, updated_at FROM ${table} WHERE title = $1`, [title])).rows[0]!;
  return { createdAt: new Date(row.created_at).getTime(), updatedAt: row.updated_at === null ? null : new Date(row.updated_at).getTime() };
}

/** Whether a time the database's clock stamped is the test's own: at or after its start, give or take a clock's drift. */
function stampedNow(time: Date | null | undefined): boolean {
  return time instanceof Date && time.getTime() >= started - 60_000 && time.getTime() <= Date.now() + 60_000;
}

describe.skipIf(!available)('rows imported with their times', () => {
  test('the definition carries the DB service\'s import permission', () => {
    expect(definition.importPermission).toBe('data.import');
  });

  test('an import writes the times it gives, and updatedAt is createdAt when it gives none', async () => {
    const both = await importer.entry.createOne({ title: 'both' }, { import: { createdAt: made, updatedAt: edited } });
    expect([both.createdAt, both.updatedAt]).toEqual([made, edited]);
    expect(await importer.entry.getOne(both.id)).toMatchObject({ createdAt: made, updatedAt: edited });
    expect(await stored('entry', 'both')).toEqual({ createdAt: made.getTime(), updatedAt: edited.getTime() });
    // The acting user still stamps the row: the system actor, which holds
    // no permission by being it.
    expect(both.createdBy).toBe(systemActorOf(definition as never).id);

    const alone = await importer.entry.createOne({ title: 'alone' }, { import: { createdAt: made } });
    expect([alone.createdAt, alone.updatedAt]).toEqual([made, made]);
    expect(await stored('entry', 'alone')).toEqual({ createdAt: made.getTime(), updatedAt: made.getTime() });
    // A time equal to createdAt is not before it.
    const equal = await importer.entry.createOne({ title: 'equal' }, { import: { createdAt: made, updatedAt: made } });
    expect([equal.createdAt, equal.updatedAt]).toEqual([made, made]);

    // A table with createdAt alone takes it; one whose updatedAt is
    // required takes createdAt for it, not its default's clock.
    const stamp = await importer.stamp.createOne({ title: 'stamp' }, { import: { createdAt: made } });
    expect(stamp.createdAt).toEqual(made);
    const sheet = await importer.sheet.createOne({ title: 'sheet' }, { import: { createdAt: made } });
    expect([sheet.createdAt, sheet.updatedAt]).toEqual([made, made]);

    // In a transaction the caller is the ORM's, and a later update stamps
    // updatedAt from the database's clock, leaving createdAt.
    const inTx = await importer.transaction(tx => tx.entry.createOne({ title: 'in a transaction' }, { import: { createdAt: made, updatedAt: edited } }));
    expect([inTx.createdAt, inTx.updatedAt]).toEqual([made, edited]);
    const updated = await importer.entry.updateOne(inTx.id, { title: 'in a transaction, edited' });
    expect(updated.createdAt).toEqual(made);
    expect(stampedNow(updated.updatedAt)).toBe(true);
  });

  test('a definition that names no import permission lets nobody', async () => {
    const { importPermission: _, ...none } = definition;
    const open = onSQLite ? (await import('@superschematic/http-runtime/d1')).sqliteOrm : (await import('@superschematic/http-runtime/postgres')).ormOf;
    const unnamed = (open as (source: unknown, definition: unknown) => ImportTimesDbOrm)(db.source, none);
    const before = await count('entry');
    for (const permissions of [['data.import'], ['data'], []]) {
      const caller = unnamed.asSystem().withBehaviorCaller({ subject: 'importer', permissions });
      const refused = await caller.entry.createOne({ title: 'unnamed' }, { import: { createdAt: made } }).catch(error => error);
      expect(refused).toBeInstanceOf(ImportForbiddenError);
      expect(refused.code).toBe('import_forbidden');
    }
    // An empty name is none too.
    const empty = (open as (source: unknown, definition: unknown) => ImportTimesDbOrm)(db.source, { ...none, importPermission: '' });
    await expect(
      empty.asSystem().withBehaviorCaller({ subject: 'importer', permissions: [''] }).entry.createOne({ title: 'unnamed' }, { import: { createdAt: made } })
    ).rejects.toBeInstanceOf(ImportForbiddenError);
    expect(await count('entry')).toBe(before);
    // A create that gives no times is the definition's as before.
    expect(stampedNow((await unnamed.asSystem().entry.createOne({ title: 'unnamed, at the clock' })).createdAt)).toBe(true);
  });

  test('a caller who does not hold the permission is refused, and nothing is written', async () => {
    const before = [await count('entry'), await count('policy')];
    const callers: [string, ImportTimesDbOrm][] = [
      ['an ORM with no user', orm],
      ['the acting user', orm.withUser(alice)],
      ['the system actor', orm.asSystem()],
      ['a caller with no permissions', orm.asSystem().withBehaviorCaller({ subject: 'importer' })],
      ['other permissions', orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['data.export', 'entries', 'import'] })],
      ['a longer name', orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['data.importx'] })],
      ['a longer parent', orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['datax'] })],
      ['a shorter name', orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['data.imp', 'dat'] })],
      ['a permission nested under it', orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['data.import.entries'] })],
      ['the empty name', orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: [''] })],
      ['exact permissions with the parent alone', orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['data'], exactPermissions: true })],
      ['a service standing in', orm.asSystem().withBehaviorCaller({ subject: 'billing', permissions: ['data.import'], standsIn: true })],
      ['a caller unset again', importer.withBehaviorCaller(null)],
    ];
    for (const [who, caller] of callers) {
      for (const create of [
        () => caller.entry.createOne({ title: 'refused' }, { import: { createdAt: made } }),
        () => caller.policy.createOne({ code: 'R-0', title: 'refused' }, { import: { createdAt: made } }),
        () => caller.transaction(tx => tx.entry.createOne({ title: 'refused' }, { import: { createdAt: made } })),
      ]) {
        const refused = await create().catch(error => error);
        expect({ who, refused: refused instanceof ImportForbiddenError, code: refused?.code, name: refused?.name }).toEqual({
          who,
          refused: true,
          code: 'import_forbidden',
          name: 'ImportForbiddenError',
        });
      }
    }
    // The rule comes first: a caller who may not import learns nothing
    // else of the create, a missing field, a time the repository would
    // refuse and a table that has no createdAt among it.
    const outsider = orm.asSystem().withBehaviorCaller({ subject: 'outsider', permissions: ['data.export'] });
    await expect(outsider.entry.createOne({} as never, { import: { createdAt: made } })).rejects.toBeInstanceOf(ImportForbiddenError);
    await expect(outsider.entry.createOne({ title: 'refused' }, { import: { createdAt: new Date(Date.now() + 3_600_000) } })).rejects.toBeInstanceOf(ImportForbiddenError);
    await expect(outsider.entry.createOne({ title: 'refused' }, { import: {} as never })).rejects.toBeInstanceOf(ImportForbiddenError);
    await expect(outsider.bare.createOne({ title: 'refused' }, { import: { createdAt: made } })).rejects.toBeInstanceOf(ImportForbiddenError);
    expect([await count('entry'), await count('policy')]).toEqual(before);
    expect(await count('bare')).toBe(0);
  });

  test('a permission that covers the import permission grants, and exact permissions hold by name alone', async () => {
    const parent = orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['reports', 'data'] });
    expect((await parent.entry.createOne({ title: 'by the parent' }, { import: { createdAt: made } })).createdAt).toEqual(made);
    const exact = orm.asSystem().withBehaviorCaller({ subject: 'importer', permissions: ['data.import'], exactPermissions: true });
    expect((await exact.entry.createOne({ title: 'by its exact name' }, { import: { createdAt: made } })).createdAt).toEqual(made);
    // The acting user may be anyone: the caller holds the permission.
    const asAlice = orm.withUser(alice).withBehaviorCaller({ subject: alice, permissions: ['data.import'] });
    expect(await asAlice.entry.createOne({ title: "alice's import" }, { import: { createdAt: made } })).toMatchObject({ createdAt: made, createdBy: alice });
  });

  test('a time that is no Date, is in the future, or an updatedAt before createdAt is refused, and so is a table without the column', async () => {
    const before = [await count('entry'), await count('stamp'), await count('bare'), await count('policy')];
    const soon = new Date(Date.now() + 3_600_000);
    const refusals: [string, () => Promise<unknown>, string][] = [
      ['a createdAt in the future', () => importer.entry.createOne({ title: 'x' }, { import: { createdAt: soon } }), 'import.createdAt is after now'],
      ['an updatedAt in the future', () => importer.entry.createOne({ title: 'x' }, { import: { createdAt: made, updatedAt: soon } }), 'import.updatedAt is after now'],
      ['an updatedAt before createdAt', () => importer.entry.createOne({ title: 'x' }, { import: { createdAt: edited, updatedAt: made } }), 'import.updatedAt is before import.createdAt'],
      ['no Date', () => importer.entry.createOne({ title: 'x' }, { import: { createdAt: new Date('no time') } }), 'import.createdAt is not a valid Date'],
      ['a text', () => importer.entry.createOne({ title: 'x' }, { import: { createdAt: '2019-03-04T05:06:07Z' as never } }), 'import.createdAt is not a valid Date'],
      ['no createdAt', () => importer.entry.createOne({ title: 'x' }, { import: {} as never }), 'import.createdAt is not a valid Date'],
      ['an updatedAt that is no Date', () => importer.entry.createOne({ title: 'x' }, { import: { createdAt: made, updatedAt: 1 as never } }), 'import.updatedAt is not a valid Date'],
      ['a table with no createdAt', () => importer.bare.createOne({ title: 'x' }, { import: { createdAt: made } }), 'Bare has no createdAt'],
      ['a table with no updatedAt', () => importer.stamp.createOne({ title: 'x' }, { import: { createdAt: made, updatedAt: edited } }), 'Stamp has no updatedAt'],
      ['a behavior table, in the future', () => importer.policy.createOne({ code: 'R-1', title: 'x' }, { import: { createdAt: soon } }), 'import.createdAt is after now'],
      ['in a transaction', () => importer.transaction(tx => tx.entry.createOne({ title: 'x' }, { import: { createdAt: soon } })), 'import.createdAt is after now'],
    ];
    for (const [what, create, message] of refusals) {
      const refused = await create().catch(error => error);
      expect({ what, error: refused instanceof Error, forbidden: refused instanceof ImportForbiddenError, message: String(refused?.message).includes(message) }).toEqual({
        what,
        error: true,
        forbidden: false,
        message: true,
      });
    }
    expect([await count('entry'), await count('stamp'), await count('bare'), await count('policy')]).toEqual(before);
  });

  test('a table that composes behaviors takes the times through the core, and its behaviors hold', async () => {
    const both = await importer.policy.createOne({ code: 'R-2', title: 'both' }, { import: { createdAt: made, updatedAt: edited } });
    expect([both.createdAt, both.updatedAt]).toEqual([made, edited]);
    expect(await stored('policy', 'both')).toEqual({ createdAt: made.getTime(), updatedAt: edited.getTime() });
    const alone = await importer.policy.createOne({ code: 'R-3', title: 'alone' }, { import: { createdAt: made } });
    expect([alone.createdAt, alone.updatedAt]).toEqual([made, made]);
    expect(await stored('policy', 'alone')).toEqual({ createdAt: made.getTime(), updatedAt: made.getTime() });
    // The row is the core's as any: Constants refuses a change of its
    // code, and an update stamps updatedAt from the database's clock.
    await expect(importer.policy.updateOne(both.id, { code: 'R-9' })).rejects.toMatchObject({ name: 'RulesRefusal' });
    const updated = await importer.policy.updateOne(both.id, { title: 'both, edited' });
    expect(updated.createdAt).toEqual(made);
    expect(stampedNow(updated.updatedAt)).toBe(true);
  });

  test('a versioned table\'s history holds the imported row with its times, recorded when the import ran', async () => {
    const sheet = await importer.sheet.createOne({ title: 'kept' }, { import: { createdAt: made, updatedAt: edited } });
    const versions = await importer.sheet.listVersions(sheet.id);
    expect(versions.map(version => [version.version, version.operation, version.value.createdAt, version.value.updatedAt])).toEqual([[1, 'INSERT', made, edited]]);
    expect(await importer.sheet.getVersion(sheet.id, 1)).toMatchObject({ createdAt: made, updatedAt: edited });
    // The image is recorded at the database's clock, so the history's own
    // time is the import's: as of a time before it, the row is not there.
    expect(stampedNow(versions[0]!.recordedAt)).toBe(true);
    await expect(importer.sheet.getAsOf(sheet.id, edited)).rejects.toMatchObject({ name: 'NotFoundError' });
    expect(await importer.sheet.getAsOf(sheet.id, new Date(Date.now() + 60_000))).toMatchObject({ createdAt: made });
  });

  test('a create that gives no times is written at the database\'s clock, as before', async () => {
    for (const [what, create] of [
      ['no options', () => orm.asSystem().entry.createOne({ title: 'plain' })],
      ['empty options', () => orm.asSystem().entry.createOne({ title: 'plain, empty options' }, {})],
      ['no import', () => orm.asSystem().entry.createOne({ title: 'plain, no import' }, { import: undefined })],
      ['a caller who imports', () => importer.entry.createOne({ title: 'plain, by the importer' })],
    ] as const) {
      const row = await create();
      expect({ what, createdAt: stampedNow(row.createdAt), updatedAt: row.updatedAt ?? null }).toEqual({ what, createdAt: true, updatedAt: null });
    }
    const record = await orm.asSystem().policy.createOne({ code: 'R-4', title: 'plain' });
    expect([stampedNow(record.createdAt), stampedNow(record.updatedAt)]).toEqual([true, true]);
    // createMany gives no times: its rows are the clock's.
    const many = await orm.asSystem().entry.createMany([{ title: 'many 1' }, { title: 'many 2' }]);
    expect(many.map(row => stampedNow(row.createdAt))).toEqual([true, true]);
    // A time among a create's fields is no member of the input: it is not
    // written, whoever calls.
    const smuggled = await importer.entry.createOne({ title: 'smuggled', createdAt: made, updatedAt: made } as never);
    expect(stampedNow(smuggled.createdAt)).toBe(true);
    expect(smuggled.updatedAt ?? null).toBeNull();
  });
});
