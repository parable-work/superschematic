import { describe, expect, test } from 'bun:test';
import { ormOf } from './orm-postgres';
import { sqliteOrm } from './orm-sqlite';
import { openSqlite } from './sqlite';
import {
  fenceBumps,
  isIdListUpdate,
  ListLimitError,
  NotFoundError,
  READ_METHODS,
  VersionConflictError,
  type Clauses,
  type FenceDefinition,
  type IdListUpdate,
  type OrmDefinition,
  type OrmPool,
  type OrmQueryable,
  type OrmTx,
  type TableDefinition,
  type TableStatements,
  type WriteOptions,
} from './orm';
import type { RowField } from './pgcodec';
import { RulesRefusal, withRulesCore, type RulesLayout } from './rules';
import { bumpVersion, rulesCore } from './rules.testing';
import { uuidFromDb, uuidToDb } from './uuid';

// The statements an ORM's transaction runs around its function (D89),
// over a pool that records each statement and answers with rows of its
// own, so no database is needed: the Postgres tests of the generated
// packages run the same against one.

/** Every clause, as a format the fill reads; no table uses them here. */
const clauses = new Proxy({}, { get: () => '%s' }) as Clauses;

const definition: OrmDefinition = { clauses, defaultLimit: 100, historyActorCTE: '', clearHistoryActor: '', tables: {} };

/** A pool that records each statement, answering each with rows. */
function recording(rows: Record<string, unknown>[] = []): { pool: OrmPool; statements: string[]; released: (Error | boolean | undefined)[] } {
  const statements: string[] = [];
  const released: (Error | boolean | undefined)[] = [];
  const queryable: OrmQueryable = {
    async query(config) {
      statements.push(config.text);
      return { rows, rowCount: rows.length };
    },
  };
  return {
    statements,
    released,
    pool: {
      ...queryable,
      async connect() {
        return { ...queryable, release: (err?: Error | boolean) => void released.push(err) };
      },
    },
  };
}

describe('an ORM transaction', () => {
  test('begins at its isolation level, read only or not, and commits', async () => {
    const { pool, statements, released } = recording();
    const orm = ormOf<Record<string, never>>(pool, definition);
    await orm.transaction(async () => undefined);
    await orm.transaction(async () => undefined, { isolation: 'repeatable read', readOnly: true });
    await orm.transaction(async () => undefined, { isolation: 'serializable' });
    await orm.transaction(async () => undefined, { readOnly: true });
    expect(statements).toEqual([
      'BEGIN',
      'COMMIT',
      'BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY',
      'COMMIT',
      'BEGIN ISOLATION LEVEL SERIALIZABLE',
      'COMMIT',
      'BEGIN READ ONLY',
      'COMMIT',
    ]);
    expect(released).toEqual([false, false, false, false]);
    await expect(orm.transaction(async () => undefined, { isolation: 'snapshot' as never })).rejects.toThrow(/isolation is read committed, repeatable read, serializable/);
  });

  test('nests a savepoint per depth, released when its function returns and rolled back to when it throws', async () => {
    const { pool, statements } = recording();
    const orm = ormOf<Record<string, never>>(pool, definition);
    const out = await orm.transaction(async tx => {
      await tx.transaction(async inner => {
        await inner.exec('first');
        await inner.transaction(async innermost => innermost.exec('second'));
      });
      await expect(tx.transaction(async () => Promise.reject(new Error('fails')))).rejects.toThrow('fails');
      return tx.exec('after');
    });
    expect(out).toBe(0);
    expect(statements).toEqual([
      'BEGIN',
      'SAVEPOINT sp_1',
      'first',
      'SAVEPOINT sp_2',
      'second',
      'RELEASE SAVEPOINT sp_2',
      'RELEASE SAVEPOINT sp_1',
      'SAVEPOINT sp_1',
      'ROLLBACK TO SAVEPOINT sp_1',
      'RELEASE SAVEPOINT sp_1',
      'after',
      'COMMIT',
    ]);
  });

  test('a throw rolls it back and returns its connection to the pool', async () => {
    const { pool, statements, released } = recording();
    const orm = ormOf<Record<string, never>>(pool, definition);
    await expect(orm.transaction(async () => Promise.reject(new Error('no')))).rejects.toThrow('no');
    expect(statements).toEqual(['BEGIN', 'ROLLBACK']);
    expect(released).toEqual([false]);
  });
});

describe("a read-only table's repository", () => {
  // The released rows of a graph member (D139), as a types package's
  // ./orm entry holds them, beside a table the repositories write; the
  // generated packages' Postgres tests read the rows of each.
  const columns = (table: string) => [
    { name: 'id', column: 'id', field: 'id', qualified: `${table}.id`, key: true, required: true },
    { name: 'heading', column: 'heading', field: 'heading', qualified: `${table}.heading`, required: true },
  ];
  const statements = (table: string) =>
    ({
      columns: 'id, heading',
      qualifiedColumns: 'id, heading',
      getOne: `SELECT id, heading FROM ${table} WHERE id = $1`,
      getMany: `SELECT id, heading FROM ${table} WHERE id IN (%s)`,
      findOne: `SELECT %s FROM ${table}%s%s LIMIT 1`,
      findMany: `SELECT %s FROM ${table}%s%s%s`,
      count: `SELECT COUNT(*) FROM ${table}%s`,
      live: ' AND live',
      liveWhere: ' WHERE live',
      liveCondition: 'live',
    }) as unknown as TableStatements;
  const released: TableDefinition = {
    name: 'PartReleased',
    table: 'part_released',
    key: 'id',
    columns: columns('part_released'),
    statements: statements('part_released'),
    uniqueKeys: {},
    readOnly: true,
    softDelete: true,
  };
  const part: TableDefinition = { name: 'Part', table: 'part', key: 'id', columns: columns('part'), statements: statements('part'), uniqueKeys: {} };
  const tables: OrmDefinition = { ...definition, tables: { partReleased: released, part } };
  const writes = ['createOne', 'createMany', 'updateOne', 'updateMany', 'upsertOne', 'upsertOneResult', 'upsertMany', 'deleteOne', 'deleteMany', 'hardDeleteOne', 'mergeInto', 'reencrypt'];

  test('holds the reads alone, on the ORM and in a transaction, and a table beside it its writes', async () => {
    const { pool } = recording();
    const orm = ormOf<Record<string, Record<string, unknown>>>(pool, tables);
    const inTx = await orm.transaction(async tx => tx);
    for (const repository of [orm.partReleased!, inTx.partReleased!]) {
      expect(Object.keys(repository).sort()).toEqual([...READ_METHODS].sort());
      expect(Object.isFrozen(repository)).toBe(true);
      for (const write of writes) expect(repository[write]).toBeUndefined();
    }
    for (const write of ['createOne', 'updateOne', 'upsertOne', 'deleteOne']) expect(typeof orm.part![write]).toBe('function');
  });

  test('reads through the repository, held to its live condition unless the read includes deleted rows', async () => {
    const id = '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc';
    const { pool, statements: run } = recording([{ id, heading: 'Mix', count: '1' }]);
    const repository = ormOf<Record<string, Record<string, (...args: unknown[]) => Promise<unknown>>>>(pool, tables).partReleased!;
    expect(await repository.getOne!(id)).toEqual({ id, heading: 'Mix' });
    expect((await repository.findMany!(null, { count: false })) as unknown).toEqual({ rows: [{ id, heading: 'Mix' }], total: undefined });
    expect(await repository.findOne!(null, { includeDeleted: true })).toEqual({ id, heading: 'Mix' });
    expect(run).toEqual([
      'SELECT id, heading FROM part_released WHERE id = $1 AND live',
      // The clauses are each %s here, so the limit follows the WHERE.
      'SELECT id, heading FROM part_released WHERE live100',
      'SELECT id, heading FROM part_released LIMIT 1',
    ]);
  });
});

describe("a raw query's rows", () => {
  test('read through fields as decodeRow reads them, on the ORM and in a transaction, and as pg gives them without', async () => {
    const id = '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc';
    const { pool } = recording([{ id, amount: '12', extra: true }]);
    const orm = ormOf<Record<string, never>>(pool, definition);
    const fields: RowField[] = [
      { name: 'id', column: 'id', uuid: true },
      { name: 'amount', column: 'amount', int64: true },
    ];
    const read = await orm.query<{ id: string; amount: number }>('SELECT id, amount, extra FROM t', [], { decode: fields });
    expect(read.rows).toEqual([{ id: 'TKbHsHDO6x9RCjbs5c2u4', amount: 12 }]);
    const raw = await orm.query<{ id: string }>('SELECT id FROM t');
    expect(raw.rows[0]!.id).toBe(id);
    const inTx = await orm.transaction((tx: OrmTx<Record<string, never>>) => tx.query<{ id: string }>({ text: 'SELECT id FROM t', values: [] }, undefined, { decode: fields }));
    expect(inTx.rows[0]!.id).toBe('TKbHsHDO6x9RCjbs5c2u4');
    expect(await orm.exec('UPDATE t SET x = 1')).toBe(1);
  });
});

describe("a table's fences", () => {
  // The fences of fixture-fenced-db's tables, as its ./orm entry holds them
  // (D119); the Postgres test of the generated package runs the
  // repositories over them.
  const plan = 'plan_version = delivery.plan_version + 1';
  const run = 'run_version = delivery.run_version + 1';
  const delivery: FenceDefinition[] = [
    { column: 'plan_version', covers: ['address', 'courier_id'], bump: plan },
    { column: 'run_version', covers: ['attempts', 'proof'], bump: run },
  ];
  const parcel: FenceDefinition[] = [{ column: 'version', bump: 'version = parcel.version + 1' }];
  const depot: FenceDefinition[] = [{ column: 'revision', covers: ['"name"', 'deleted_at'], bump: 'revision = depot.revision + 1' }];

  test('an update advances each fence that covers a column it sets, once, and none it sets itself', () => {
    const cases: [FenceDefinition[], string[], string[]][] = [
      [delivery, ['address = $1', 'updated_at = statement_timestamp()'], [plan]],
      [delivery, ['courier_id = NULL'], [plan]],
      [delivery, ['proof = EXCLUDED.proof', 'address = EXCLUDED.address'], [plan, run]],
      [delivery, ['attempts = $1', 'proof = $2'], [run]],
      [delivery, ['note = $1', 'updated_at = statement_timestamp()'], []],
      [delivery, ['address = $1', 'plan_version = $2', 'attempts = $3'], [run]],
      [delivery, ['plan_version = $1'], []],
      [delivery, [], []],
      [parcel, ['note = NULL'], ['version = parcel.version + 1']],
      [parcel, ['note = $1', 'version = $2'], []],
      [parcel, [], []],
      [depot, ['capacity = $1'], []],
      [depot, ['"name" = $1'], ['revision = depot.revision + 1']],
      // A column is read whole: name_note is no write of name.
      [depot, ['"name_note" = $1', 'name = $2'], []],
    ];
    for (const [fences, sets, want] of cases) expect(fenceBumps(fences, sets)).toEqual(want);
  });
});

describe('list filters on Postgres', () => {
  const pgClauses: Clauses = {
    eq: '%s = $%d',
    ne: '%s IS DISTINCT FROM $%d',
    gt: '%s > $%d',
    gte: '%s >= $%d',
    lt: '%s < $%d',
    lte: '%s <= $%d',
    ilike: '%s ILIKE $%d',
    in: '%s IN (%s)',
    noneOf: '(%s IN (%s)) IS NOT TRUE',
    listContains: '%s @> $%d',
    listOverlaps: '%s && $%d',
    listEq: '%s = $%d',
    isNull: '%s IS NULL',
    isNotNull: '%s IS NOT NULL',
    search: "%s ILIKE $%d ESCAPE '\\'",
    exists: 'EXISTS (%s)',
    notExists: 'NOT EXISTS (%s)',
    set: '%s = $%d',
    setNull: '%s = NULL',
    pageKey: 'page_key.%s',
    placeholder: '$%d',
    default: 'DEFAULT',
    where: ' WHERE ',
    and: ' AND ',
    orderBy: ' ORDER BY ',
    orderTerm: '%s %s',
    limit: ' LIMIT %d',
    offset: ' OFFSET %d',
    setExcluded: '%s = EXCLUDED.%s',
    excluded: 'EXCLUDED.%s',
    changed: '(%s) IS DISTINCT FROM (%s)',
    never: 'FALSE',
    null: 'NULL',
    notIn: '%s NOT IN (%s)',
    or: ' OR ',
    group: '(%s)',
  };

  const listDef: OrmDefinition = {
    clauses: pgClauses,
    defaultLimit: 100,
    historyActorCTE: '',
    clearHistoryActor: '',
    tables: {
      item: {
        name: 'Item',
        table: 'item',
        key: 'id',
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'item.id', key: true, required: true, uuid: true, filter: ['eq'] },
          { name: 'tags', column: 'tags', field: 'tags', qualified: 'item.tags', list: true, filter: ['contains', 'overlaps', 'eq', 'isNull'] },
          { name: 'watchers', column: 'watchers', field: 'watchers', qualified: 'item.watchers', list: true, uuid: true, filter: ['contains', 'overlaps', 'eq', 'isNull'] },
          { name: 'durations', column: 'durations', field: 'durations', qualified: 'item.durations', list: true, interval: true, filter: ['contains', 'overlaps', 'eq', 'isNull'] },
          { name: 'stops', column: 'stops', field: 'stops', qualified: 'item.stops', list: true, point: true, filter: ['isNull'] },
        ],
        statements: {
          columns: 'id, tags, watchers, durations, stops',
          qualifiedColumns: 'item.id, item.tags, item.watchers, item.durations, item.stops',
          findMany: 'SELECT %s FROM item%s%s%s',
          count: 'SELECT COUNT(*) FROM item%s',
        } as unknown as TableStatements,
      },
    },
  };

  test('emits @>, &&, = and IS NULL predicates with encoded list parameters, and IS NULL alone for POINT[]', async () => {
    const queries: { text: string; values: unknown[] }[] = [];
    const queryable: OrmQueryable = {
      async query(config) {
        queries.push({ text: config.text, values: [...(config.values ?? [])] });
        return { rows: [], rowCount: 0 };
      },
    };
    const pool: OrmPool = {
      ...queryable,
      async connect() {
        return { ...queryable, release: () => undefined };
      },
    };
    const orm = ormOf<{ item: { findMany(filter: Record<string, unknown>, opts?: { count?: boolean }): Promise<unknown> } }>(pool, listDef);
    await orm.item.findMany(
      {
        tags: { contains: ['a', 'b'], overlaps: ['c'], eq: [], isNull: false },
        watchers: { contains: ['00000000-0000-4000-8000-000000000001'] },
        durations: { overlaps: ['1h30m'] },
        stops: { isNull: true },
      },
      { count: false }
    );
    expect(queries).toHaveLength(1);
    expect(queries[0]!.text).toBe(
      'SELECT item.id, item.tags, item.watchers, item.durations, item.stops FROM item WHERE item.tags @> $1 AND item.tags && $2 AND item.tags = $3 AND item.tags IS NOT NULL AND item.watchers @> $4 AND item.durations && $5 AND item.stops IS NULL LIMIT 100'
    );
    expect(queries[0]!.values).toEqual([['a', 'b'], ['c'], [], ['00000000-0000-4000-8000-000000000001'], ['1:30:00']]);
  });
});

describe('per-fence compare-and-set (expectedFences, D119)', () => {
  const sqliteClauses: Clauses = {
    eq: '%s = ?%d',
    ne: '%s IS NOT ?%d',
    gt: '%s > ?%d',
    gte: '%s >= ?%d',
    lt: '%s < ?%d',
    lte: '%s <= ?%d',
    ilike: '%s LIKE ?%d',
    in: '%s IN (%s)',
    noneOf: '(%s IN (%s)) IS NOT 1',
    isNull: '%s IS NULL',
    isNotNull: '%s IS NOT NULL',
    search: '%s LIKE ?%d',
    exists: 'EXISTS (%s)',
    notExists: 'NOT EXISTS (%s)',
    set: '%s = ?%d',
    setNull: '%s = NULL',
    pageKey: 'page_key.%s',
    placeholder: '?%d',
    default: '',
    where: ' WHERE ',
    and: ' AND ',
    orderBy: ' ORDER BY ',
    orderTerm: '%s %s',
    limit: ' LIMIT %d',
    offset: ' OFFSET %d',
    setExcluded: '%s = EXCLUDED.%s',
    excluded: 'EXCLUDED.%s',
    changed: '(%s) IS NOT (%s)',
    never: 'FALSE',
    null: 'NULL',
    notIn: '%s NOT IN (%s)',
    or: ' OR ',
    group: '(%s)',
  };

  const fencedSqliteDef: OrmDefinition = {
    dialect: 'sqlite',
    clauses: sqliteClauses,
    defaultLimit: 100,
    historyActorCTE: '',
    clearHistoryActor: '',
    tables: {
      delivery: {
        name: 'Delivery',
        table: 'delivery',
        key: 'id',
        softDelete: true,
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'delivery.id', key: true, required: true, filter: ['eq'] },
          { name: 'address', column: 'address', field: 'address', qualified: 'delivery.address', required: true },
          { name: 'note', column: 'note', field: 'note', qualified: 'delivery.note' },
          { name: 'planVersion', column: 'plan_version', field: 'planVersion', qualified: 'delivery.plan_version', required: true, int64: true, default: 0 },
          { name: 'deletedAt', column: 'deleted_at', field: 'deletedAt', qualified: 'delivery.deleted_at', timestamp: true, audit: 'deletedAt' },
        ],
        statements: {
          columns: '"id", "address", "note", "plan_version", "deleted_at"',
          qualifiedColumns: 'delivery.id, delivery.address, delivery.note, delivery.plan_version, delivery.deleted_at',
          getOne: 'SELECT "id", "address", "note", "plan_version", "deleted_at" FROM delivery WHERE id = ?1',
          live: ' AND deleted_at IS NULL',
          liveWhere: ' WHERE deleted_at IS NULL',
          liveCondition: 'delivery.deleted_at IS NULL',
          insert: 'INSERT INTO delivery (%s) VALUES (%s) RETURNING %s',
          update: 'UPDATE delivery SET %s WHERE id = ?%d',
          returning: ' RETURNING "id", "address", "note", "plan_version", "deleted_at"',
          softDelete: 'UPDATE delivery SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL',
        } as unknown as TableStatements,
        fences: [
          {
            field: 'planVersion',
            column: 'plan_version',
            covers: ['address'],
            bump: 'plan_version = delivery.plan_version + 1',
            constraint: 'delivery_plan_version_fence',
          },
        ],
        uniqueKeys: {},
      },
    },
  };

  test('compares and advances a fence on SQLite with trigger enforcement, telling conflict from not-found and refusing invalid usage', async () => {
    const db = openSqlite(':memory:');
    try {
      await db.exec(
        'CREATE TABLE delivery (id TEXT PRIMARY KEY, address TEXT NOT NULL, note TEXT, plan_version INTEGER NOT NULL DEFAULT 0, deleted_at TEXT)'
      );
      await db.exec(
        "CREATE TRIGGER trg_delivery_plan_version_fence AFTER UPDATE ON delivery WHEN ((NEW.address IS NOT OLD.address) AND (NEW.plan_version IS NULL OR NEW.plan_version != OLD.plan_version + 1)) OR (NEW.plan_version IS NULL OR (NEW.plan_version != OLD.plan_version AND NEW.plan_version != OLD.plan_version + 1)) BEGIN SELECT RAISE(ABORT, 'delivery.plan_version is fenced: expected +1'); END;"
      );
      type DeliveryRepo = {
        createOne(input: Record<string, unknown>): Promise<Record<string, unknown>>;
        getOne(id: string): Promise<Record<string, unknown>>;
        updateOne(id: string, update: Record<string, unknown>, options?: WriteOptions): Promise<Record<string, unknown>>;
        deleteOne(id: string, options?: WriteOptions): Promise<void>;
      };
      const orm = sqliteOrm<{ delivery: DeliveryRepo }>(db, fencedSqliteDef, { user: '00000000-0000-4000-8000-000000000001' });

      const created = await orm.delivery.createOne({ id: 'd1', address: '1 Main St' });
      expect(created.planVersion).toBe(0);

      // Matching expectedFences succeeds and advances planVersion once.
      const updated = await orm.delivery.updateOne('d1', { address: '2 Main St' }, { expectedFences: { planVersion: 0 } });
      expect(updated.address).toBe('2 Main St');
      expect(updated.planVersion).toBe(1);

      // Stale expectedFences throws VersionConflictError without modifying the row.
      await expect(orm.delivery.updateOne('d1', { address: '3 Main St' }, { expectedFences: { planVersion: 0 } })).rejects.toBeInstanceOf(VersionConflictError);
      expect((await orm.delivery.getOne('d1')).address).toBe('2 Main St');

      // Uncovered field with expectedFences still advances the checked fence once.
      const noted = await orm.delivery.updateOne('d1', { note: 'ring bell' }, { expectedFences: { planVersion: 1 } });
      expect(noted.planVersion).toBe(2);

      // Setting the checked fence field in update is refused.
      await expect(orm.delivery.updateOne('d1', { address: '4 Main St', planVersion: 3 }, { expectedFences: { planVersion: 2 } })).rejects.toThrow(
        /leave planVersion unset/
      );

      // Unknown fence field is refused.
      await expect(orm.delivery.updateOne('d1', { address: '4 Main St' }, { expectedFences: { noSuchFence: 0 } })).rejects.toThrow(
        /is not a @fenced field/
      );

      // expectedFences on deleteOne is refused.
      await expect(orm.delivery.deleteOne('d1', { expectedFences: { planVersion: 2 } })).rejects.toThrow(/does not take expectedFences/);

      // Missing key throws NotFoundError (not VersionConflictError).
      await expect(orm.delivery.updateOne('missing', { address: 'x' }, { expectedFences: { planVersion: 0 } })).rejects.toBeInstanceOf(NotFoundError);

      // Soft-deleted row throws NotFoundError (not VersionConflictError).
      await orm.delivery.deleteOne('d1');
      await expect(orm.delivery.updateOne('d1', { address: 'after delete' }, { expectedFences: { planVersion: 2 } })).rejects.toBeInstanceOf(NotFoundError);
    } finally {
      db.close();
    }
  });
});

describe('createMany parameter batching on Postgres (#663)', () => {
  test('chunks createMany past 65535 parameters inside a transaction, and sends one statement without BEGIN when within one chunk', async () => {
    const pgClauses: Clauses = {
      eq: '%s = $%d',
      gt: '%s > $%d',
      gte: '%s >= $%d',
      lt: '%s < $%d',
      lte: '%s <= $%d',
      ilike: '%s ILIKE $%d',
      in: '%s IN (%s)',
      isNull: '%s IS NULL',
      isNotNull: '%s IS NOT NULL',
      search: "%s ILIKE $%d ESCAPE '\\'",
      exists: 'EXISTS (%s)',
      notExists: 'NOT EXISTS (%s)',
      set: '%s = $%d',
      setNull: '%s = NULL',
      pageKey: 'page_key.%s',
      placeholder: '$%d',
      default: 'DEFAULT',
      where: ' WHERE ',
      and: ' AND ',
      orderBy: ' ORDER BY ',
      orderTerm: '%s %s',
      limit: ' LIMIT %d',
      offset: ' OFFSET %d',
      setExcluded: '%s = EXCLUDED.%s',
      excluded: 'EXCLUDED.%s',
      changed: '(%s) IS DISTINCT FROM (%s)',
      never: 'FALSE',
      null: 'NULL',
      notIn: '%s NOT IN (%s)',
      or: ' OR ',
      group: '(%s)',
    };
    const wideCols = Array.from({ length: 10 }, (_, i) => ({
      name: `c${i}`,
      column: `c${i}`,
      field: `c${i}`,
      qualified: `wide.c${i}`,
      required: true,
    }));
    const colList = '"id", ' + wideCols.map(c => `"${c.column}"`).join(', ');
    const def: OrmDefinition = {
      clauses: pgClauses,
      defaultLimit: 100,
      historyActorCTE: '',
      clearHistoryActor: '',
      tables: {
        wide: {
          name: 'Wide',
          table: 'wide',
          key: 'id',
          columns: [
            { name: 'id', column: 'id', field: 'id', qualified: 'wide.id', key: true, required: true },
            ...wideCols,
          ],
          statements: {
            columns: colList,
            qualifiedColumns: 'wide.id, ' + wideCols.map(c => c.qualified).join(', '),
            insertMany: 'INSERT INTO wide (%s) VALUES %s RETURNING %s',
          } as unknown as TableStatements,
          uniqueKeys: {},
        },
      },
    };
    // 11 columns in insertOrder -> batch = floor(65535 / 11) = 5957 rows.
    const sent: { text: string; argCount: number }[] = [];
    const handle = async (config: { text: string; values?: readonly unknown[] }) => {
      const argCount = config.values?.length ?? 0;
      sent.push({ text: config.text, argCount });
      if (config.text.startsWith('INSERT INTO wide')) {
        const count = argCount / 11;
        const rows = Array.from({ length: count }, (_, idx) => {
          const base = idx * 11;
          const row: Record<string, unknown> = { id: config.values![base] };
          for (let j = 0; j < 10; j++) row[`c${j}`] = config.values![base + 1 + j];
          return row;
        });
        return { rows, rowCount: rows.length };
      }
      return { rows: [], rowCount: 0 };
    };
    const pool = {
      query: handle,
      connect: async () => ({ query: handle, release: () => {} }),
    };
    const orm = ormOf<{ wide: { createMany(inputs: readonly Record<string, unknown>[]): Promise<Record<string, unknown>[]> } }>(pool as never, def);
    const makeRow = (n: number) => {
      const row: Record<string, unknown> = { id: `r-${n}` };
      for (let j = 0; j < 10; j++) row[`c${j}`] = `v-${n}-${j}`;
      return row;
    };

    // Single chunk: no BEGIN/COMMIT.
    const small = await orm.wide.createMany([makeRow(0), makeRow(1)]);
    expect(small.length).toBe(2);
    expect(sent.map(s => s.text.split(' ')[0])).toEqual(['INSERT']);
    expect(sent[0]!.argCount).toBe(22);

    // Past 65535 parameters: 6000 rows * 11 params = 66000 > 65535 -> 2 chunks in a transaction!
    sent.length = 0;
    const largeInputs = Array.from({ length: 6000 }, (_, i) => makeRow(i));
    const large = await orm.wide.createMany(largeInputs);
    expect(large.length).toBe(6000);
    expect(large[0]!.id).toBe('r-0');
    expect(large[5999]!.id).toBe('r-5999');
    expect(sent.map(s => s.text.split(' ')[0])).toEqual(['BEGIN', 'INSERT', 'INSERT', 'COMMIT']);
    expect(sent[1]!.argCount).toBe(5957 * 11);
    expect(sent[2]!.argCount).toBe(43 * 11);
  });
});

// Exact Postgres and SQLite clauses emitted by sqlutil (including #814 list delta clauses).
const FULL_PG_CLAUSES: Clauses = {
  eq: '%s = $%d',
  ne: '%s IS DISTINCT FROM $%d',
  gt: '%s > $%d',
  gte: '%s >= $%d',
  lt: '%s < $%d',
  lte: '%s <= $%d',
  ilike: '%s ILIKE $%d',
  in: '%s IN (%s)',
  noneOf: '(%s IN (%s)) IS NOT TRUE',
  listContains: '%s @> $%d',
  listOverlaps: '%s && $%d',
  listEq: '%s = $%d',
  isNull: '%s IS NULL',
  isNotNull: '%s IS NOT NULL',
  search: "%s ILIKE $%d ESCAPE '\\'",
  exists: 'EXISTS (%s)',
  notExists: 'NOT EXISTS (%s)',
  set: '%s = $%d',
  setNull: '%s = NULL',
  pageKey: 'page_key.%s',
  placeholder: '$%d',
  default: 'DEFAULT',
  where: ' WHERE ',
  and: ' AND ',
  orderBy: ' ORDER BY ',
  orderTerm: '%s %s',
  limit: ' LIMIT %d',
  offset: ' OFFSET %d',
  setExcluded: '%s = EXCLUDED.%s',
  excluded: 'EXCLUDED.%s',
  changed: '(%s) IS DISTINCT FROM (%s)',
  never: 'FALSE',
  null: 'NULL',
  notIn: '%s NOT IN (%s)',
  or: ' OR ',
  group: '(%s)',
  listAddSet: `%s = COALESCE(%s, '{}'::uuid[]) || ARRAY(SELECT _e FROM unnest($%d::uuid[]) WITH ORDINALITY AS _u(_e, _o) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))) ORDER BY _o)`,
  listAddChanged: `EXISTS (SELECT 1 FROM unnest($%d::uuid[]) AS _u(_e) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))))`,
  listAddWithinMax: `(cardinality(COALESCE(%s, '{}'::uuid[])) + (SELECT count(*) FROM unnest($%d::uuid[]) AS _u(_e) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))))) <= $%d`,
  listRemoveSet: `%s = COALESCE(ARRAY(SELECT _e FROM unnest(COALESCE(%s, '{}'::uuid[])) WITH ORDINALITY AS _t(_e, _o) WHERE NOT (_e = ANY($%d::uuid[])) ORDER BY _o), '{}'::uuid[])`,
  listRemoveChanged: `COALESCE(%s, '{}'::uuid[]) && $%d::uuid[]`,
  listPatchSet: `%s = COALESCE(ARRAY(SELECT _e FROM unnest(COALESCE(%s, '{}'::uuid[])) WITH ORDINALITY AS _t(_e, _o) WHERE NOT (_e = ANY($%d::uuid[])) ORDER BY _o), '{}'::uuid[]) || ARRAY(SELECT _e FROM unnest($%d::uuid[]) WITH ORDINALITY AS _u(_e, _o) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))) ORDER BY _o)`,
  listPatchWithinMax: `(cardinality(COALESCE(%s, '{}'::uuid[])) - (SELECT count(*) FROM unnest(COALESCE(%s, '{}'::uuid[])) AS _t(_e) WHERE _e = ANY($%d::uuid[])) + (SELECT count(*) FROM unnest($%d::uuid[]) AS _u(_e) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))))) <= $%d`,
};

const FULL_SQLITE_CLAUSES: Clauses = {
  eq: '%s = ?%d',
  ne: '%s IS NOT ?%d',
  gt: '%s > ?%d',
  gte: '%s >= ?%d',
  lt: '%s < ?%d',
  lte: '%s <= ?%d',
  ilike: "%s LIKE ?%d ESCAPE '\\'",
  in: '%s IN (%s)',
  noneOf: '(%s IN (%s)) IS NOT 1',
  listContains: `EXISTS (SELECT 1 FROM json_tree(%s) AS _r WHERE CASE WHEN _r.parent IS NULL THEN NOT EXISTS (SELECT 1 FROM json_each(?%d) AS _w WHERE NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _c WHERE _c.value = _w.value)) ELSE 0 END)`,
  listOverlaps: `EXISTS (SELECT 1 FROM json_each(%s) AS _a JOIN json_each(?%d) AS _b ON _a.value = _b.value)`,
  listEq: `EXISTS (SELECT 1 FROM json_tree(%s) AS _r JOIN json_tree(?%d) AS _w ON _r.parent IS NULL AND _w.parent IS NULL WHERE CASE WHEN _r.parent IS NULL AND _w.parent IS NULL THEN json_array_length(_r.value) = json_array_length(_w.value) AND NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _a JOIN json_each(_w.value) AS _b ON _a.key = _b.key WHERE _a.value IS NOT _b.value) ELSE 0 END)`,
  isNull: '%s IS NULL',
  isNotNull: '%s IS NOT NULL',
  search: "%s LIKE ?%d ESCAPE '\\'",
  exists: 'EXISTS (%s)',
  notExists: 'NOT EXISTS (%s)',
  set: '%s = ?%d',
  setNull: '%s = NULL',
  pageKey: 'page_key.%s',
  placeholder: '?%d',
  default: '',
  where: ' WHERE ',
  and: ' AND ',
  orderBy: ' ORDER BY ',
  orderTerm: '%s %s',
  limit: ' LIMIT %d',
  offset: ' OFFSET %d',
  setExcluded: '%s = EXCLUDED.%s',
  excluded: 'EXCLUDED.%s',
  changed: '(%s) IS NOT (%s)',
  never: 'FALSE',
  null: 'NULL',
  notIn: '%s NOT IN (%s)',
  or: ' OR ',
  group: '(%s)',
  listAddSet: `%s = (SELECT json_group_array(_v) FROM (SELECT value AS _v FROM json_each(COALESCE(%s, '[]')) UNION ALL SELECT value AS _v FROM json_each(?%d) WHERE value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]')))))`,
  listAddChanged: `EXISTS (SELECT 1 FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))`,
  listAddWithinMax: `(json_array_length(COALESCE(%s, '[]')) + (SELECT count(*) FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))) <= ?%d`,
  listRemoveSet: `%s = COALESCE((SELECT json_group_array(_t.value) FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value NOT IN (SELECT value FROM json_each(?%d))), '[]')`,
  listRemoveChanged: `EXISTS (SELECT 1 FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value IN (SELECT value FROM json_each(?%d)))`,
  listPatchSet: `%s = (SELECT json_group_array(_v) FROM (SELECT value AS _v FROM json_each(COALESCE(%s, '[]')) WHERE value NOT IN (SELECT value FROM json_each(?%d)) UNION ALL SELECT value AS _v FROM json_each(?%d) WHERE value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]')))))`,
  listPatchWithinMax: `(json_array_length(COALESCE(%s, '[]')) - (SELECT count(*) FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value IN (SELECT value FROM json_each(?%d))) + (SELECT count(*) FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))) <= ?%d`,
};

describe('ID-list delta updates on SQLite (plain table, #814)', () => {
  const U1 = '00000000-0000-4000-8000-000000000001';
  const U2 = '00000000-0000-4000-8000-000000000002';
  const U3 = '00000000-0000-4000-8000-000000000003';
  const U4 = '00000000-0000-4000-8000-000000000004';
  const U5 = '00000000-0000-4000-8000-000000000005';
  const U6 = '00000000-0000-4000-8000-000000000006';
  const ROW_ID = '00000000-0000-4000-8000-0000000000aa';
  const MISSING_ID = '00000000-0000-4000-8000-0000000000ff';

  const WIRE_1 = uuidFromDb(U1);
  const WIRE_2 = uuidFromDb(U2);
  const WIRE_3 = uuidFromDb(U3);
  const WIRE_4 = uuidFromDb(U4);
  const WIRE_5 = uuidFromDb(U5);
  const WIRE_6 = uuidFromDb(U6);

  const issueCols = '"id", "title", "watchers", "reviewers", "tags", "meta", "plan_version", "updated_at", "deleted_at", "_version"';

  const issueSqliteDef: OrmDefinition = {
    dialect: 'sqlite',
    clauses: FULL_SQLITE_CLAUSES,
    defaultLimit: 100,
    historyActorCTE: '',
    clearHistoryActor: '',
    tables: {
      issue: {
        name: 'Issue',
        table: 'issue',
        key: 'id',
        softDelete: true,
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'issue.id', key: true, required: true, uuid: true, filter: ['eq'] },
          { name: 'title', column: 'title', field: 'title', qualified: 'issue.title', required: true },
          { name: 'watchers', column: 'watchers', field: 'watchers', qualified: 'issue.watchers', list: true, uuid: true },
          { name: 'reviewers', column: 'reviewers', field: 'reviewers', qualified: 'issue.reviewers', list: true, uuid: true },
          { name: 'tags', column: 'tags', field: 'tags', qualified: 'issue.tags', list: true },
          { name: 'meta', column: 'meta', field: 'meta', qualified: 'issue.meta', jsonText: true },
          { name: 'planVersion', column: 'plan_version', field: 'planVersion', qualified: 'issue.plan_version', required: true, int64: true, default: 0 },
          { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: 'issue.updated_at', timestamp: true, audit: 'updatedAt' },
          { name: 'deletedAt', column: 'deleted_at', field: 'deletedAt', qualified: 'issue.deleted_at', timestamp: true, audit: 'deletedAt' },
          { name: '_version', column: '_version', field: '_version', qualified: 'issue._version', int64: true, auto: true, required: true, internal: true },
        ],
        statements: {
          columns: issueCols,
          qualifiedColumns: issueCols,
          getOne: `SELECT ${issueCols} FROM issue WHERE id = ?1`,
          findOne: `SELECT %s FROM issue%s%s LIMIT 1`,
          live: ' AND deleted_at IS NULL',
          liveWhere: ' WHERE deleted_at IS NULL',
          liveCondition: 'issue.deleted_at IS NULL',
          insert: `INSERT INTO issue (%s) VALUES (%s) RETURNING %s`,
          update: `UPDATE issue SET %s WHERE id = ?%d`,
          updateMany: `UPDATE issue SET %s%s`,
          updatedAt: `updated_at = strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now')`,
          returning: ` RETURNING ${issueCols}`,
          upsert: `INSERT INTO issue (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ${issueCols}`,
          softDelete: `UPDATE issue SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL`,
        } as unknown as TableStatements,
        fences: [
          {
            field: 'planVersion',
            column: 'plan_version',
            covers: ['title', 'watchers'],
            bump: 'plan_version = issue.plan_version + 1',
            constraint: 'issue_plan_version_fence',
          },
        ],
        uniqueKeys: {
          id: { conflict: '(id)', keep: 'id = issue.id', rows: `SELECT ${issueCols} FROM issue WHERE (id) IN (%s)` },
        },
      },
    },
  };

  interface IssueRow {
    id: string;
    title: string;
    watchers: string[] | null;
    reviewers: string[] | null;
    tags: string[] | null;
    meta: unknown;
    planVersion: number;
    updatedAt: Date | null;
    deletedAt: Date | null;
    _version: number;
  }

  interface IssueRepo {
    createOne(input: Record<string, unknown>): Promise<IssueRow>;
    getOne(id: string): Promise<IssueRow>;
    updateOne(id: string, update: Record<string, unknown>, options?: WriteOptions): Promise<IssueRow>;
    updateMany(filter: Record<string, unknown> | null, update: Record<string, unknown>): Promise<number>;
    upsertOne(input: Record<string, unknown>, on: readonly ['id'], update: Record<string, unknown>): Promise<IssueRow>;
    deleteOne(id: string): Promise<void>;
  }

  async function openIssueDb() {
    const db = openSqlite(':memory:');
    await db.exec(
      'CREATE TABLE issue (id TEXT PRIMARY KEY, title TEXT NOT NULL, watchers TEXT, reviewers TEXT, tags TEXT, meta TEXT, plan_version INTEGER NOT NULL DEFAULT 0, updated_at TEXT, deleted_at TEXT, _version INTEGER NOT NULL DEFAULT 1)'
    );
    for (const ddl of bumpVersion('issue', 'sqlite')) await db.exec(ddl);
    const orm = sqliteOrm<{ issue: IssueRepo }>(db, issueSqliteDef, { user: U1 });
    return { db, orm };
  }

  test('isIdListUpdate detects only plain objects carrying add/remove/max', () => {
    expect(isIdListUpdate({ add: [U1] })).toBe(true);
    expect(isIdListUpdate({ remove: [U1] })).toBe(true);
    expect(isIdListUpdate({ max: 5 })).toBe(true);
    expect(isIdListUpdate({})).toBe(false);
    expect(isIdListUpdate([U1])).toBe(false);
    expect(isIdListUpdate(null)).toBe(false);
    expect(isIdListUpdate('abc')).toBe(false);
    expect(isIdListUpdate(new Date())).toBe(false);
  });

  test('add, remove, patch (add wins overlap), order preservation, deduplication, and idempotent no-ops preserving _version and updatedAt', async () => {
    const { db, orm } = await openIssueDb();
    try {
      const created = await orm.issue.createOne({ id: ROW_ID, title: 'Fix crash' });
      expect(created.watchers).toBeNull();
      expect(created._version).toBe(1);
      expect(created.updatedAt).toBeNull();

      // Add on NULL list with duplicate (mixed hyphenated & base62) deduplicates preserving order.
      const added1 = await orm.issue.updateOne(ROW_ID, { watchers: { add: [U1, WIRE_1, U2] } satisfies IdListUpdate });
      expect(added1.watchers).toEqual([WIRE_1, WIRE_2]);
      expect(added1.planVersion).toBe(1);
      expect(added1.updatedAt).toBeInstanceOf(Date);
      // SQLite AFTER UPDATE trigger bumps _version after RETURNING; re-read confirms bump to 2.
      expect((await orm.issue.getOne(ROW_ID))._version).toBe(2);

      // Pin updated_at to an earlier timestamp so we can detect any spurious UPDATE.
      await db.exec(`UPDATE issue SET updated_at = '2025-01-01T00:00:00.000Z' WHERE id = '${ROW_ID}'`);
      const beforeNoop = await orm.issue.getOne(ROW_ID);
      const vBefore = beforeNoop._version;
      const tBefore = beforeNoop.updatedAt!.toISOString();

      // Idempotent add (already present, both hyphenated and base62) updates 0 rows: _version, updatedAt, planVersion untouched!
      const noopAdd = await orm.issue.updateOne(ROW_ID, { watchers: { add: [U1, WIRE_2] } });
      expect(noopAdd.watchers).toEqual([WIRE_1, WIRE_2]);
      expect(noopAdd._version).toBe(vBefore);
      expect(noopAdd.planVersion).toBe(beforeNoop.planVersion);
      expect(noopAdd.updatedAt!.toISOString()).toBe(tBefore);

      // Idempotent remove (absent element) updates 0 rows.
      const noopRemove = await orm.issue.updateOne(ROW_ID, { watchers: { remove: [U3] } });
      expect(noopRemove.watchers).toEqual([WIRE_1, WIRE_2]);
      expect(noopRemove._version).toBe(vBefore);
      expect(noopRemove.updatedAt!.toISOString()).toBe(tBefore);

      // Empty add/remove does not execute UPDATE at all.
      const noopEmpty = await orm.issue.updateOne(ROW_ID, { watchers: { add: [], remove: [] } });
      expect(noopEmpty.watchers).toEqual([WIRE_1, WIRE_2]);
      expect(noopEmpty._version).toBe(vBefore);
      expect(noopEmpty.updatedAt!.toISOString()).toBe(tBefore);

      // Combined patch: remove U1 & U2, add U2 & U3 -> add wins overlap (U2 stays in place, U1 removed, U3 appended).
      const patched = await orm.issue.updateOne(ROW_ID, { watchers: { add: [U2, U3], remove: [U1, WIRE_2] } });
      expect(patched.watchers).toEqual([WIRE_2, WIRE_3]);
      expect((await orm.issue.getOne(ROW_ID))._version).toBe(vBefore + 1);

      // Remove remaining elements leaves empty array [].
      const cleared = await orm.issue.updateOne(ROW_ID, { watchers: { remove: [U2, U3] } });
      expect(cleared.watchers).toEqual([]);

      // Remove on NULL list is an idempotent no-op.
      const vCleared = (await orm.issue.getOne(ROW_ID))._version;
      const noopRev = await orm.issue.updateOne(ROW_ID, { reviewers: { remove: [U1] } });
      expect(noopRev.reviewers).toBeNull();
      expect(noopRev._version).toBe(vCleared);
    } finally {
      db.close();
    }
  });

  test('max ceiling throws ListLimitError, allows idempotent add at/over max, allows remove+add staying within max, and handles multiple columns atomically', async () => {
    const { db, orm } = await openIssueDb();
    try {
      await orm.issue.createOne({ id: ROW_ID, title: 'Cap test', watchers: [U1, U2] });

      // Adding a 3rd entry past max=2 throws ListLimitError with exact field, max, message.
      let caught: unknown;
      try {
        await orm.issue.updateOne(ROW_ID, { watchers: { add: [U3], max: 2 } });
      } catch (err) {
        caught = err;
      }
      expect(caught).toBeInstanceOf(ListLimitError);
      expect((caught as ListLimitError).field).toBe('watchers');
      expect((caught as ListLimitError).max).toBe(2);
      expect((caught as ListLimitError).message).toBe('watchers holds at most 2 entries');

      // Row stayed intact.
      const afterFail = await orm.issue.getOne(ROW_ID);
      expect(afterFail.watchers).toEqual([WIRE_1, WIRE_2]);

      // Idempotent add of existing element at max=2 succeeds without bumping _version!
      const vAtCap = afterFail._version;
      const idemAtCap = await orm.issue.updateOne(ROW_ID, { watchers: { add: [U1], max: 2 } });
      expect(idemAtCap.watchers).toEqual([WIRE_1, WIRE_2]);
      expect(idemAtCap._version).toBe(vAtCap);

      // Already oversized list (3 elements vs max=2): idempotent add and remove both succeed; combined ordinary field + idempotent add succeeds!
      await orm.issue.updateOne(ROW_ID, { watchers: [U1, U2, U3] });
      const oversized = await orm.issue.getOne(ROW_ID);
      expect((await orm.issue.updateOne(ROW_ID, { watchers: { add: [U1], max: 2 } }))._version).toBe(oversized._version);
      const renamedWithIdemAdd = await orm.issue.updateOne(ROW_ID, { title: 'Renamed', watchers: { add: [U1], max: 2 } });
      expect(renamedWithIdemAdd.title).toBe('Renamed');
      expect(renamedWithIdemAdd.watchers).toEqual([WIRE_1, WIRE_2, WIRE_3]);

      // Remove 2 + add 1 brings 3 -> 2 <= max(2): succeeds!
      const replaced = await orm.issue.updateOne(ROW_ID, { watchers: { remove: [U1, U2], add: [U4], max: 2 } });
      expect(replaced.watchers).toEqual([WIRE_3, WIRE_4]);

      // Multi-column update: reviewers succeeds only if watchers also passes max.
      await expect(
        orm.issue.updateOne(ROW_ID, {
          reviewers: { add: [U5] },
          watchers: { add: [U6], max: 2 },
        })
      ).rejects.toBeInstanceOf(ListLimitError);
      expect((await orm.issue.getOne(ROW_ID)).reviewers).toBeNull();

      // Multi-column update where one is no-op and one is active succeeds.
      const multiOk = await orm.issue.updateOne(ROW_ID, {
        watchers: { add: [U3], max: 2 },
        reviewers: { add: [U5], max: 2 },
      });
      expect(multiOk.watchers).toEqual([WIRE_3, WIRE_4]);
      expect(multiOk.reviewers).toEqual([WIRE_5]);
    } finally {
      db.close();
    }
  });

  test('enforces NotFoundError on missing/soft-deleted rows and VersionConflictError on stale expectedFences', async () => {
    const { db, orm } = await openIssueDb();
    try {
      // Missing row -> NotFoundError for active and empty list ops.
      await expect(orm.issue.updateOne(MISSING_ID, { watchers: { add: [U1] } })).rejects.toBeInstanceOf(NotFoundError);
      await expect(orm.issue.updateOne(MISSING_ID, { watchers: { add: [], remove: [] } })).rejects.toBeInstanceOf(NotFoundError);

      const created = await orm.issue.createOne({ id: ROW_ID, title: 'Fenced', watchers: [U1] });
      expect(created.planVersion).toBe(0);

      // Matching expectedFences succeeds and advances planVersion.
      const updated = await orm.issue.updateOne(ROW_ID, { watchers: { add: [U2], max: 2 } }, { expectedFences: { planVersion: 0 } });
      expect(updated.planVersion).toBe(1);
      expect(updated.watchers).toEqual([WIRE_1, WIRE_2]);

      // Matching expectedFences on idempotent no-op returns unchanged row without bumping fence.
      const noopFenced = await orm.issue.updateOne(ROW_ID, { watchers: { add: [U1], max: 2 } }, { expectedFences: { planVersion: 1 } });
      expect(noopFenced.planVersion).toBe(1);

      // Stale expectedFences throws VersionConflictError even on no-op, empty, and over-max updates!
      await expect(orm.issue.updateOne(ROW_ID, { watchers: { add: [U1] } }, { expectedFences: { planVersion: 0 } })).rejects.toBeInstanceOf(VersionConflictError);
      await expect(orm.issue.updateOne(ROW_ID, { watchers: { add: [], remove: [] } }, { expectedFences: { planVersion: 0 } })).rejects.toBeInstanceOf(VersionConflictError);
      await expect(orm.issue.updateOne(ROW_ID, { watchers: { add: [U3], max: 2 } }, { expectedFences: { planVersion: 0 } })).rejects.toBeInstanceOf(VersionConflictError);

      // Soft-deleted row -> NotFoundError.
      await orm.issue.deleteOne(ROW_ID);
      await expect(orm.issue.updateOne(ROW_ID, { watchers: { add: [U3] } })).rejects.toBeInstanceOf(NotFoundError);
      await expect(orm.issue.updateOne(ROW_ID, { watchers: { add: [], remove: [] } })).rejects.toBeInstanceOf(NotFoundError);
    } finally {
      db.close();
    }
  });

  test('concurrent add calls lose no updates and strictly enforce max', async () => {
    const { db, orm } = await openIssueDb();
    try {
      await orm.issue.createOne({ id: ROW_ID, title: 'Concurrent' });
      const candidates = [U1, U2, U3, U4, U5, U6];
      const settled = await Promise.allSettled(
        candidates.map(id => orm.issue.updateOne(ROW_ID, { watchers: { add: [id], max: 5 } }))
      );
      const fulfilled = settled.filter(r => r.status === 'fulfilled');
      const rejected = settled.filter((r): r is PromiseRejectedResult => r.status === 'rejected');
      expect(fulfilled).toHaveLength(5);
      expect(rejected).toHaveLength(1);
      expect(rejected[0]!.reason).toBeInstanceOf(ListLimitError);

      const finalRow = await orm.issue.getOne(ROW_ID);
      expect(finalRow.watchers).toHaveLength(5);
      expect(new Set(finalRow.watchers).size).toBe(5);
    } finally {
      db.close();
    }
  });

  test('refuses invalid delta usage on non-ID lists, bad options, and other write methods, while keeping JSON columns accepting { add } objects', async () => {
    const { db, orm } = await openIssueDb();
    try {
      await orm.issue.createOne({ id: ROW_ID, title: 'Refusals' });

      // Non-ID-list columns refuse delta objects.
      await expect(orm.issue.updateOne(ROW_ID, { title: { add: [U1] } })).rejects.toThrow(/UUID\[\] ID-list columns/);
      await expect(orm.issue.updateOne(ROW_ID, { tags: { add: [U1] } })).rejects.toThrow(/UUID\[\] ID-list columns/);

      // Invalid max / unknown keys / invalid UUIDs.
      await expect(orm.issue.updateOne(ROW_ID, { watchers: { add: [U1], max: 0 } })).rejects.toThrow(/positive integer/);
      await expect(orm.issue.updateOne(ROW_ID, { watchers: { add: [U1], max: -3 } })).rejects.toThrow(/positive integer/);
      await expect(orm.issue.updateOne(ROW_ID, { watchers: { add: [U1], max: 1.5 } })).rejects.toThrow(/positive integer/);
      await expect(orm.issue.updateOne(ROW_ID, { watchers: { add: [U1], bogus: true } })).rejects.toThrow(/unknown list update option/);
      await expect(orm.issue.updateOne(ROW_ID, { watchers: { add: ['not-a-uuid'] } })).rejects.toThrow();

      // Other write methods refuse IdListUpdate.
      await expect(orm.issue.createOne({ id: MISSING_ID, title: 'Bad', watchers: { add: [U1] } })).rejects.toThrow(/only supported in updateOne/);
      await expect(orm.issue.updateMany({ id: { eq: ROW_ID } }, { watchers: { add: [U1] } })).rejects.toThrow(/only supported in updateOne/);
      await expect(orm.issue.upsertOne({ id: ROW_ID, title: 'Bad' }, ['id'], { watchers: { add: [U1] } })).rejects.toThrow(/only supported in updateOne/);

      // Generic.JSON / jsonText column still accepts a plain object containing { add: [...] }!
      const jsonOk = await orm.issue.updateOne(ROW_ID, { meta: { add: ['arbitrary'] } });
      expect(jsonOk.meta).toEqual({ add: ['arbitrary'] });
    } finally {
      db.close();
    }
  });

  test('enforces @audience on both active and empty list-op updates', async () => {
    const audienceDef: OrmDefinition = {
      ...issueSqliteDef,
      tables: {
        issue: {
          ...issueSqliteDef.tables.issue!,
          columns: [
            ...issueSqliteDef.tables.issue!.columns,
            { name: 'effectiveAudience', column: 'effective_audience', field: 'effectiveAudience', qualified: 'issue.effective_audience', list: true, uuid: true },
            { name: 'effectiveAgents', column: 'effective_agents', field: 'effectiveAgents', qualified: 'issue.effective_agents', list: true, uuid: true },
          ],
          statements: {
            ...issueSqliteDef.tables.issue!.statements,
            columns: `${issueCols}, "effective_audience", "effective_agents"`,
            qualifiedColumns: `${issueCols}, "effective_audience", "effective_agents"`,
            getOne: `SELECT ${issueCols}, "effective_audience", "effective_agents" FROM issue WHERE id = ?1`,
            returning: ` RETURNING ${issueCols}, "effective_audience", "effective_agents"`,
          } as unknown as TableStatements,
          audience: {
            effective: 'issue.effective_audience',
            agents: 'issue.effective_agents',
            contains: 'EXISTS (SELECT 1 FROM json_each(%s) WHERE json_each.value IN (%s))',
            placeholder: '?%d',
          },
        },
      },
    };
    const db = openSqlite(':memory:');
    try {
      await db.exec(
        'CREATE TABLE issue (id TEXT PRIMARY KEY, title TEXT NOT NULL, watchers TEXT, reviewers TEXT, tags TEXT, meta TEXT, plan_version INTEGER NOT NULL DEFAULT 0, updated_at TEXT, deleted_at TEXT, _version INTEGER NOT NULL DEFAULT 1, effective_audience TEXT, effective_agents TEXT)'
      );
      const asOwner = sqliteOrm<{ issue: IssueRepo }>(db, audienceDef, { user: U1 });
      const asOther = sqliteOrm<{ issue: IssueRepo }>(db, audienceDef, { user: U2 });
      await asOwner.issue.createOne({ id: ROW_ID, title: 'Private', effectiveAudience: [U1], effectiveAgents: [] });

      // Other user cannot reach the row via active or empty list op.
      await expect(asOther.issue.updateOne(ROW_ID, { watchers: { add: [U2] } })).rejects.toBeInstanceOf(NotFoundError);
      await expect(asOther.issue.updateOne(ROW_ID, { watchers: { add: [], remove: [] } })).rejects.toBeInstanceOf(NotFoundError);

      // Owner can reach and update.
      const ok = await asOwner.issue.updateOne(ROW_ID, { watchers: { add: [U2] } });
      expect(ok.watchers).toEqual([WIRE_2]);
    } finally {
      db.close();
    }
  });
});

describe('ID-list delta updates SQL generation on Postgres (#814)', () => {
  const U1 = '00000000-0000-4000-8000-000000000001';
  const U2 = '00000000-0000-4000-8000-000000000002';
  const U3 = '00000000-0000-4000-8000-000000000003';
  const ROW_ID = '00000000-0000-4000-8000-0000000000bb';

  const pgDef: OrmDefinition = {
    clauses: FULL_PG_CLAUSES,
    defaultLimit: 100,
    historyActorCTE: '',
    clearHistoryActor: '',
    tables: {
      issue: {
        name: 'Issue',
        table: 'issue',
        key: 'id',
        softDelete: true,
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'issue.id', key: true, required: true, uuid: true, filter: ['eq'] },
          { name: 'title', column: 'title', field: 'title', qualified: 'issue.title', required: true },
          { name: 'watchers', column: 'watchers', field: 'watchers', qualified: 'issue.watchers', list: true, uuid: true },
          { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: 'issue.updated_at', timestamp: true, audit: 'updatedAt' },
          { name: 'deletedAt', column: 'deleted_at', field: 'deletedAt', qualified: 'issue.deleted_at', timestamp: true, audit: 'deletedAt' },
        ],
        statements: {
          columns: 'id, title, watchers, updated_at, deleted_at',
          qualifiedColumns: 'issue.id, issue.title, issue.watchers, issue.updated_at, issue.deleted_at',
          getOne: 'SELECT id, title, watchers, updated_at, deleted_at FROM issue WHERE id = $1',
          live: ' AND deleted_at IS NULL',
          update: 'UPDATE issue SET %s WHERE id = $%d',
          updatedAt: 'updated_at = statement_timestamp()',
          returning: ' RETURNING id, title, watchers, updated_at, deleted_at',
        } as unknown as TableStatements,
        uniqueKeys: {},
      },
    },
  };

  function makePgPool(handler: (text: string, values: readonly unknown[]) => Record<string, unknown>[]) {
    const queries: { text: string; values: unknown[] }[] = [];
    const queryable: OrmQueryable = {
      async query(config) {
        const values = [...(config.values ?? [])];
        queries.push({ text: config.text, values });
        const rows = handler(config.text, values);
        return { rows, rowCount: rows.length };
      },
    };
    const pool: OrmPool = {
      ...queryable,
      async connect() {
        return { ...queryable, release: () => undefined };
      },
    };
    const orm = ormOf<{ issue: { updateOne(id: string, update: Record<string, unknown>): Promise<Record<string, unknown>> } }>(pool, pgDef);
    return { orm, queries };
  }

  test('emits Postgres listAddSet, listAddWithinMax, listAddChanged, listRemoveSet, listPatchSet and disjoint remove/add params', async () => {
    const { orm, queries } = makePgPool(() => [{ id: ROW_ID, title: 'T', watchers: [U1, U2], updated_at: null, deleted_at: null }]);

    // 1. Add-only with max -> emits listAddSet, withinMax guard, AND changed guard.
    await orm.issue.updateOne(ROW_ID, { watchers: { add: [uuidFromDb(U1), U2, U1], max: 5 } });
    expect(queries[0]!.text).toContain(`watchers = COALESCE(watchers, '{}'::uuid[]) || ARRAY(SELECT _e FROM unnest($1::uuid[])`);
    expect(queries[0]!.text).toContain(`WHERE id = $2 AND deleted_at IS NULL`);
    expect(queries[0]!.text).toContain(`<= $3))`);
    expect(queries[0]!.text).toContain(`AND (EXISTS (SELECT 1 FROM unnest($1::uuid[]) AS _u(_e) WHERE NOT (_e = ANY(COALESCE(watchers, '{}'::uuid[])))))`);
    expect(queries[0]!.values).toEqual([[U1, U2], ROW_ID, 5]);

    // 2. Patch with overlap (U2 in both add and remove -> U2 removed from effectiveRemove).
    queries.length = 0;
    await orm.issue.updateOne(ROW_ID, { watchers: { add: [U2, U3], remove: [U1, U2], max: 4 } });
    expect(queries[0]!.text).toContain(`unnest(COALESCE(watchers, '{}'::uuid[])) WITH ORDINALITY AS _t(_e, _o) WHERE NOT (_e = ANY($1::uuid[]))`);
    expect(queries[0]!.text).toContain(`unnest($2::uuid[]) WITH ORDINALITY AS _u(_e, _o)`);
    expect(queries[0]!.text).toContain(`WHERE id = $3 AND deleted_at IS NULL`);
    expect(queries[0]!.text).toContain(`<= $4))`);
    expect(queries[0]!.text).toContain(`OR COALESCE(watchers, '{}'::uuid[]) && $1::uuid[])`);
    expect(queries[0]!.values).toEqual([[U1], [U2, U3], ROW_ID, 4]);

    // 3. Ordinary column + remove-only -> no changed guard, binds title + remove list + key.
    queries.length = 0;
    await orm.issue.updateOne(ROW_ID, { title: 'New', watchers: { remove: [U1] } });
    expect(queries[0]!.text).toContain(`SET title = $1, watchers = COALESCE(ARRAY(SELECT _e FROM unnest(COALESCE(watchers, '{}'::uuid[]))`);
    expect(queries[0]!.text).not.toContain(`&& $2::uuid[]`);
    expect(queries[0]!.values).toEqual(['New', [U1], ROW_ID]);
  });

  test('0-row Postgres UPDATE runs follow-up SELECT to distinguish ListLimitError, idempotent no-op, and NotFoundError', async () => {
    // At max -> ListLimitError.
    const full = makePgPool(text => (text.startsWith('SELECT') ? [{ id: ROW_ID, title: 'T', watchers: [U1, U2], updated_at: null, deleted_at: null }] : []));
    await expect(full.orm.issue.updateOne(ROW_ID, { watchers: { add: [U3], max: 2 } })).rejects.toBeInstanceOf(ListLimitError);
    expect(full.queries).toHaveLength(2);
    expect(full.queries[1]!.text).toBe('SELECT id, title, watchers, updated_at, deleted_at FROM issue WHERE id = $1 AND deleted_at IS NULL');

    // Already present -> returns decoded row unchanged.
    const idem = makePgPool(text => (text.startsWith('SELECT') ? [{ id: ROW_ID, title: 'T', watchers: [U1, U2], updated_at: null, deleted_at: null }] : []));
    const unchanged = await idem.orm.issue.updateOne(ROW_ID, { watchers: { add: [U1], max: 2 } });
    expect(unchanged.watchers).toEqual([uuidFromDb(U1), uuidFromDb(U2)]);

    // Missing -> NotFoundError.
    const gone = makePgPool(() => []);
    await expect(gone.orm.issue.updateOne(ROW_ID, { watchers: { add: [U1], max: 2 } })).rejects.toBeInstanceOf(NotFoundError);
  });
});

describe.skipIf(rulesCore === undefined)('ID-list delta updates on behavior-composed table on SQLite (#814)', () => {
  const U1 = '00000000-0000-4000-8000-000000000001';
  const U2 = '00000000-0000-4000-8000-000000000002';
  const U3 = '00000000-0000-4000-8000-000000000003';
  const U4 = '00000000-0000-4000-8000-000000000004';
  const U5 = '00000000-0000-4000-8000-000000000005';
  const U6 = '00000000-0000-4000-8000-000000000006';
  const MISSING_ID = '00000000-0000-4000-8000-0000000000ee';

  const WIRE_1 = uuidFromDb(U1);
  const WIRE_2 = uuidFromDb(U2);
  const WIRE_3 = uuidFromDb(U3);
  const WIRE_4 = uuidFromDb(U4);

  const cols = '"id", "title", "watchers", "status", "status_entered_at", "updated_at", "_version"';

  const flow = {
    initial: 'open',
    states: ['open', 'closed'],
    transitions: [{ from: 'open', to: 'closed' }],
  };

  const rules: RulesLayout = {
    types: {
      TrackedIssue: {
        type: 'TrackedIssue',
        table: 'tracked_issue',
        key: { field: 'id', column: 'id', type: 'Identity.UUID' },
        version: '_version',
        own: [
          { field: 'title', column: 'title', type: 'string' },
          { field: 'watchers', column: 'watchers', type: 'Identity.UUID', list: true },
        ],
        uses: [
          {
            id: 'status',
            behavior: 'Workflow',
            anchor: 'status',
            fields: [
              { name: 'status', field: 'status', column: 'status', type: 'string', value: true },
              { name: 'enteredAt', field: 'statusEnteredAt', column: 'status_entered_at', type: 'Temporal.DateTime', convert: 'epochMillis' },
            ],
            operations: [{ name: 'transition', writes: true }],
          },
        ],
        spec: { name: 'TrackedIssue', uses: [{ behavior: 'Workflow', config: flow, anchor: { field: 'status' } }] },
      },
    },
  };

  const def: OrmDefinition = {
    dialect: 'sqlite',
    clauses: FULL_SQLITE_CLAUSES,
    defaultLimit: 100,
    historyActorCTE: '',
    clearHistoryActor: '',
    rules,
    tables: {
      trackedIssue: {
        name: 'TrackedIssue',
        table: 'tracked_issue',
        key: 'id',
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'tracked_issue.id', uuid: true, key: true, auto: true, required: true },
          { name: 'title', column: 'title', field: 'title', qualified: 'tracked_issue.title', required: true },
          { name: 'watchers', column: 'watchers', field: 'watchers', qualified: 'tracked_issue.watchers', list: true, uuid: true },
          { name: 'status', column: 'status', field: 'status', qualified: 'tracked_issue.status', required: true },
          { name: 'statusEnteredAt', column: 'status_entered_at', field: 'statusEnteredAt', qualified: 'tracked_issue.status_entered_at', timestamp: true },
          { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: 'tracked_issue.updated_at', timestamp: true, audit: 'updatedAt' },
          { name: '_version', column: '_version', field: '_version', qualified: 'tracked_issue._version', int64: true, auto: true, required: true, internal: true },
        ],
        statements: {
          columns: cols,
          qualifiedColumns: cols,
          getOne: `SELECT ${cols} FROM tracked_issue WHERE id = ?1`,
          live: '',
          insert: `INSERT INTO tracked_issue (%s) VALUES (%s) RETURNING %s`,
          update: `UPDATE tracked_issue SET %s WHERE id = ?%d`,
          updatedAt: `updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`,
          returning: ` RETURNING ${cols}`,
        } as unknown as TableStatements,
        uniqueKeys: {},
      },
    },
  };

  interface TrackedIssueRow {
    id: string;
    title: string;
    watchers: string[] | null;
    status: string;
    updatedAt: Date | null;
    _version: number;
  }

  interface TrackedIssueRepo {
    createOne(input: { title: string; watchers?: readonly string[] }): Promise<TrackedIssueRow>;
    getOne(id: string): Promise<TrackedIssueRow>;
    updateOne(id: string, update: { title?: string; watchers?: readonly string[] | IdListUpdate }): Promise<TrackedIssueRow>;
  }

  async function openTrackedDb() {
    const db = openSqlite(':memory:');
    await db.exec(
      'CREATE TABLE tracked_issue (id TEXT PRIMARY KEY, title TEXT NOT NULL, watchers TEXT, status TEXT, status_entered_at TEXT, updated_at TEXT, _version INTEGER NOT NULL DEFAULT 1)'
    );
    for (const ddl of bumpVersion('tracked_issue', 'sqlite')) await db.exec(ddl);
    const orm = sqliteOrm<{ trackedIssue: TrackedIssueRepo }>(
      db,
      def,
      withRulesCore({ user: U1 }, () => rulesCore!)
    );
    return { db, orm };
  }

  test('add, remove, patch, mixed ordinary+list, idempotent no-op preserving _version/updatedAt, max 422 RulesRefusal, and concurrent adds', async () => {
    const { db, orm } = await openTrackedDb();
    try {
      const created = await orm.trackedIssue.createOne({ title: 'Behavior list' });
      expect(created.status).toBe('open');
      expect(created.watchers).toBeNull();
      expect(created._version).toBe(1);

      // Add through core (mixed hyphenated & base62).
      const added = await orm.trackedIssue.updateOne(created.id, { watchers: { add: [U1, WIRE_2, WIRE_1], max: 3 } });
      expect(added.watchers).toEqual([WIRE_1, WIRE_2]);
      expect(added._version).toBe(2);

      // Pin updated_at and test idempotent no-op: core emits empty ChangeSet, so _version and updated_at stay untouched!
      await db.exec(`UPDATE tracked_issue SET updated_at = '2025-01-01T00:00:00.000Z' WHERE id = '${uuidToDb(created.id)}'`);
      const beforeNoop = await orm.trackedIssue.getOne(created.id);
      const noopAdd = await orm.trackedIssue.updateOne(created.id, { watchers: { add: [U1], max: 2 } });
      expect(noopAdd.watchers).toEqual([WIRE_1, WIRE_2]);
      expect(noopAdd._version).toBe(beforeNoop._version);
      expect(noopAdd.updatedAt!.toISOString()).toBe('2025-01-01T00:00:00.000Z');

      const noopRemove = await orm.trackedIssue.updateOne(created.id, { watchers: { remove: [U4] } });
      expect(noopRemove._version).toBe(beforeNoop._version);

      const noopEmpty = await orm.trackedIssue.updateOne(created.id, { watchers: { add: [], remove: [] } });
      expect(noopEmpty._version).toBe(beforeNoop._version);

      // Missing row still refuses with NotFoundError (even for empty list op).
      await expect(orm.trackedIssue.updateOne(MISSING_ID, { watchers: { add: [], remove: [] } })).rejects.toBeInstanceOf(NotFoundError);

      // Exceeding max -> core refuses with RulesRefusal (status 422, code invalid_instance).
      let refusal: unknown;
      try {
        await orm.trackedIssue.updateOne(created.id, { watchers: { add: [U3], max: 2 } });
      } catch (err) {
        refusal = err;
      }
      expect(refusal).toBeInstanceOf(RulesRefusal);
      expect((refusal as RulesRefusal).code).toBe('invalid_instance');
      expect((refusal as RulesRefusal).status).toBe(422);
      expect((refusal as RulesRefusal).message).toBe('watchers holds at most 2 entries');

      // Combined ordinary field + remove + add (with overlap: add wins!).
      const mixed = await orm.trackedIssue.updateOne(created.id, {
        title: 'Updated title',
        watchers: { remove: [U1, U2], add: [U2, U3], max: 2 },
      });
      expect(mixed.title).toBe('Updated title');
      expect(mixed.watchers).toEqual([WIRE_2, WIRE_3]);

      // Plain array replacement still works on behavior-composed tables.
      const replaced = await orm.trackedIssue.updateOne(created.id, { watchers: [U4] });
      expect(replaced.watchers).toEqual([WIRE_4]);

      // Concurrent adds through rules core: 6 distinct candidates with max=5 -> 5 succeed, 1 gets 422 RulesRefusal, no lost updates!
      await orm.trackedIssue.updateOne(created.id, { watchers: [] });
      const settled = await Promise.allSettled(
        [U1, U2, U3, U4, U5, U6].map(id => orm.trackedIssue.updateOne(created.id, { watchers: { add: [id], max: 5 } }))
      );
      const ok = settled.filter(r => r.status === 'fulfilled');
      const err = settled.filter((r): r is PromiseRejectedResult => r.status === 'rejected');
      expect(ok).toHaveLength(5);
      expect(err).toHaveLength(1);
      expect(err[0]!.reason).toBeInstanceOf(RulesRefusal);
      expect((err[0]!.reason as RulesRefusal).status).toBe(422);

      const finalRow = await orm.trackedIssue.getOne(created.id);
      expect(finalRow.watchers).toHaveLength(5);
      expect(new Set(finalRow.watchers).size).toBe(5);
    } finally {
      db.close();
    }
  });
});

describe('IfVersion fences (D106) and @versioned history readers (D79)', () => {
  const versionedSqliteClauses = {
    eq: '%s = ?%d',
    ne: '%s IS NOT ?%d',
    gt: '%s > ?%d',
    gte: '%s >= ?%d',
    lt: '%s < ?%d',
    lte: '%s <= ?%d',
    ilike: "%s LIKE ?%d ESCAPE '\\'",
    in: '%s IN (%s)',
    noneOf: '(%s IS NULL OR %s NOT IN (%s))',
    isNull: '%s IS NULL',
    isNotNull: '%s IS NOT NULL',
    search: "%s LIKE ?%d ESCAPE '\\'",
    exists: 'EXISTS (%s)',
    notExists: 'NOT EXISTS (%s)',
    set: '%s = ?%d',
    setNull: '%s = NULL',
    pageKey: '%s = ?%d',
    placeholder: '?%d',
    default: 'DEFAULT',
    where: ' WHERE ',
    and: ' AND ',
    or: ' OR ',
    group: '(%s)',
    orderBy: ' ORDER BY ',
    orderTerm: '%s %s',
    limit: ' LIMIT %d',
    offset: ' OFFSET %d',
    setExcluded: '%s = excluded.%s',
    excluded: 'excluded.%s',
    changed: '(%s) IS NOT (%s)',
    never: '0',
    null: 'NULL',
    notIn: '%s NOT IN (%s)',
  };

  interface DocRow {
    id: string;
    title: string;
    folderId: string | null;
    meta: unknown;
    deletedAt: Date | null;
    _version: number;
    effectiveAudience?: string[] | null;
    effectiveAgents?: string[] | null;
  }

  interface DocRepo {
    createOne(input: { id: string; title: string; folderId?: string | null; meta?: unknown; effectiveAudience?: string[] | null; effectiveAgents?: string[] | null }): Promise<DocRow>;
    getOne(id: string): Promise<DocRow>;
    updateOne(id: string, update: { title?: string; meta?: unknown }, options?: { expectedVersion?: number }): Promise<DocRow>;
    updateOneIfVersion(id: string, expectedVersion: number, update: { title?: string; meta?: unknown }): Promise<DocRow>;
    deleteOne(id: string, options?: { expectedVersion?: number }): Promise<void>;
    deleteOneIfVersion(id: string, expectedVersion: number): Promise<void>;
    getVersion(id: string, version: number): Promise<DocRow>;
    getVersions<const S extends readonly (keyof DocRow & string)[] | undefined = undefined>(
      keys: readonly { id: string; version: number }[],
      options?: { readonly select?: S }
    ): Promise<((S extends readonly (keyof DocRow & string)[] ? Pick<DocRow, S[number]> : DocRow) | null)[]>;
    listVersions(id: string, options?: { limit?: number; offset?: number }): Promise<{ version: number; operation: string; recordedAt: Date; value: DocRow }[]>;
    getAsOf(id: string, ts: Date | string): Promise<DocRow>;
    listAsOfBy(field: string, relId: unknown, ts: Date | string, options?: { limit?: number; offset?: number }): Promise<{ version: number; operation: string; recordedAt: Date; value: DocRow }[]>;
    pruneHistory(retentionDays: number, chunkRows?: number): Promise<number>;
  }

  const docCols = '"id", "title", "folder_id", "meta", "deleted_at", "_version"';
  const makeDocDef = (opts: { softDelete?: boolean; audience?: boolean; hasVersion?: boolean } = {}): OrmDefinition => {
    const soft = opts.softDelete ?? false;
    const aud = opts.audience ?? false;
    const cols = aud ? `${docCols}, "effective_audience", "effective_agents"` : docCols;
    const tableColumns: TableDefinition['columns'] = [
      { name: 'id', column: 'id', field: 'id', qualified: 'doc.id', key: true, required: true },
      { name: 'title', column: 'title', field: 'title', qualified: 'doc.title', required: true },
      { name: 'folderId', column: 'folder_id', field: 'folder', qualified: 'doc.folder_id' },
      { name: 'meta', column: 'meta', field: 'meta', qualified: 'doc.meta', jsonText: true },
      { name: 'deletedAt', column: 'deleted_at', field: 'deletedAt', qualified: 'doc.deleted_at', timestamp: true, audit: 'deletedAt' },
      { name: '_version', column: '_version', field: '_version', qualified: 'doc._version', int64: true, auto: true, required: true, internal: true },
      ...(aud
        ? [
            { name: 'effectiveAudience', column: 'effective_audience', field: 'effectiveAudience', qualified: 'doc.effective_audience', list: true, uuid: true },
            { name: 'effectiveAgents', column: 'effective_agents', field: 'effectiveAgents', qualified: 'doc.effective_agents', list: true, uuid: true },
          ]
        : []),
    ];
    return {
      dialect: 'sqlite',
      clauses: versionedSqliteClauses,
      defaultLimit: 100,
      manyLimit: 100,
      historyActorCTE: '',
      clearHistoryActor: '',
      tables: {
        doc: {
          name: 'Doc',
          table: 'doc',
          key: 'id',
          columns: tableColumns,
          statements: {
            columns: cols,
            qualifiedColumns: cols,
            selectColumn: '%s',
            getOne: `SELECT ${cols} FROM doc WHERE id = ?1`,
            getOneFields: 'SELECT %s FROM doc WHERE id = ?1',
            getMany: `SELECT ${cols} FROM doc WHERE id IN (%s)`,
            live: soft ? ' AND deleted_at IS NULL' : '',
            liveWhere: soft ? ' WHERE deleted_at IS NULL' : '',
            liveCondition: soft ? 'deleted_at IS NULL' : '',
            findOne: 'SELECT %s FROM doc%s%s LIMIT 1',
            findMany: 'SELECT %s FROM doc%s%s%s',
            count: 'SELECT COUNT(*) FROM doc%s',
            page: 'SELECT %s FROM doc%s ORDER BY %s LIMIT %d',
            pageAfterKey: 'id > ?%d',
            pageAfter: 'id > ?%d',
            pageAfterNulls: 'id > ?%d',
            pageOrder: 'id ASC',
            pageOrderNulls: 'id ASC',
            pageTiebreak: 'id ASC',
            pageKeyExists: 'SELECT 1 FROM doc WHERE id = ?1',
            insert: 'INSERT INTO doc (%s) VALUES (%s) RETURNING %s',
            insertMany: 'INSERT INTO doc (%s) VALUES %s RETURNING %s',
            update: 'UPDATE doc SET %s, _version = _version + 1 WHERE id = ?%d',
            versionFence: ' AND _version = ?%d',
            returning: ` RETURNING ${cols}`,
            updateMany: 'UPDATE doc SET %s%s',
            updatedAt: '',
            updatedBy: '',
            upsert: `INSERT INTO doc (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ${cols}`,
            softDelete: 'UPDATE doc SET deleted_at = ?1, _version = _version + 1 WHERE id = ?2 AND deleted_at IS NULL',
            softDeleteIfVersion: 'UPDATE doc SET deleted_at = ?1, _version = _version + 1 WHERE id = ?2 AND _version = ?3 AND deleted_at IS NULL',
            softDeleteMany: 'UPDATE doc SET deleted_at = ?1, _version = _version + 1%s',
            delete: 'DELETE FROM doc WHERE id = ?1',
            deleteIfVersion: 'DELETE FROM doc WHERE id = ?1 AND _version = ?2',
            deleteMany: 'DELETE FROM doc%s',
            version: `SELECT _version FROM doc WHERE id = ?1${soft ? ' AND deleted_at IS NULL' : ''}`,
          },
          softDelete: soft,
          hasVersion: opts.hasVersion ?? true,
          history: {
            table: 'doc_history',
            operation: 'operation',
            data: 'data',
            recordedAt: 'recorded_at',
            ...(soft ? { deletedAt: 'deleted_at' } : {}),
          },
          ...(aud
            ? {
                audience: {
                  effective: 'doc.effective_audience',
                  agents: 'doc.effective_agents',
                  contains: 'EXISTS (SELECT 1 FROM json_each(%s) WHERE json_each.value IN (%s))',
                  placeholder: '?%d',
                },
              }
            : {}),
          uniqueKeys: { id: { conflict: '(id)', keep: 'id = doc.id' } },
        },
      },
    };
  };

  async function createDocTables(db: ReturnType<typeof openSqlite>, audience = false): Promise<void> {
    const audCols = audience ? ', effective_audience TEXT, effective_agents TEXT' : '';
    const audJson = audience ? ", 'effective_audience', json(effective_audience), 'effective_agents', json(effective_agents)" : '';
    const audJsonOld = audience ? ", 'effective_audience', json(OLD.effective_audience), 'effective_agents', json(OLD.effective_agents)" : '';
    const stmts = [
      `CREATE TABLE doc (id TEXT PRIMARY KEY, title TEXT NOT NULL, folder_id TEXT, meta TEXT, deleted_at TEXT, _version INTEGER NOT NULL DEFAULT 1${audCols})`,
      `CREATE TABLE doc_history (id TEXT NOT NULL, _version INTEGER NOT NULL, operation TEXT NOT NULL, recorded_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')), data TEXT NOT NULL, PRIMARY KEY (id, _version))`,
      `CREATE TRIGGER trg_doc_insert AFTER INSERT ON doc FOR EACH ROW BEGIN INSERT INTO doc_history (id, _version, operation, data) SELECT id, _version, 'INSERT', json_object('id', id, 'title', title, 'folder_id', folder_id, 'meta', json(meta), 'deleted_at', deleted_at, '_version', _version${audJson}) FROM doc WHERE rowid = NEW.rowid; END`,
      `CREATE TRIGGER trg_doc_update AFTER UPDATE ON doc FOR EACH ROW WHEN NEW._version IS NOT OLD._version BEGIN INSERT INTO doc_history (id, _version, operation, data) SELECT id, _version, 'UPDATE', json_object('id', id, 'title', title, 'folder_id', folder_id, 'meta', json(meta), 'deleted_at', deleted_at, '_version', _version${audJson}) FROM doc WHERE rowid = NEW.rowid; END`,
      `CREATE TRIGGER trg_doc_delete AFTER DELETE ON doc FOR EACH ROW BEGIN INSERT INTO doc_history (id, _version, operation, data) VALUES (OLD.id, OLD._version + 1, 'DELETE', json_object('id', OLD.id, 'title', OLD.title, 'folder_id', OLD.folder_id, 'meta', json(OLD.meta), 'deleted_at', OLD.deleted_at, '_version', OLD._version + 1${audJsonOld})); END`,
    ];
    await db.exec(stmts.join('\n'));
  }

  test('updateOne/deleteOne expectedVersion and IfVersion helpers distinguish VersionConflictError from NotFoundError', async () => {
    const db = openSqlite(':memory:');
    try {
      await createDocTables(db);
      const orm = sqliteOrm<{ doc: DocRepo }>(db, makeDocDef({ softDelete: false }), { user: 'u1' });
      const created = await orm.doc.createOne({ id: 'd1', title: 'v1', meta: { rev: 1 } });
      expect(created._version).toBe(1);

      // Matching expectedVersion succeeds via WriteOptions and advances _version.
      const v2 = await orm.doc.updateOne('d1', { title: 'v2' }, { expectedVersion: 1 });
      expect(v2._version).toBe(2);
      expect(v2.title).toBe('v2');

      // Matching updateOneIfVersion succeeds and advances _version.
      const v3 = await orm.doc.updateOneIfVersion('d1', 2, { title: 'v3' });
      expect(v3._version).toBe(3);

      // Stale expectedVersion throws VersionConflictError without modifying the row.
      await expect(orm.doc.updateOne('d1', { title: 'stale' }, { expectedVersion: 1 })).rejects.toBeInstanceOf(VersionConflictError);
      await expect(orm.doc.updateOneIfVersion('d1', 2, { title: 'stale' })).rejects.toBeInstanceOf(VersionConflictError);
      expect((await orm.doc.getOne('d1')).title).toBe('v3');

      // Missing key throws NotFoundError (not VersionConflictError).
      await expect(orm.doc.updateOne('missing', { title: 'x' }, { expectedVersion: 1 })).rejects.toBeInstanceOf(NotFoundError);
      await expect(orm.doc.deleteOne('missing', { expectedVersion: 1 })).rejects.toBeInstanceOf(NotFoundError);

      // Stale deleteOneIfVersion throws VersionConflictError; matching version deletes.
      await expect(orm.doc.deleteOneIfVersion('d1', 2)).rejects.toBeInstanceOf(VersionConflictError);
      await orm.doc.deleteOneIfVersion('d1', 3);
      await expect(orm.doc.getOne('d1')).rejects.toBeInstanceOf(NotFoundError);

      // expectedVersion refused on a table without hasVersion.
      const unversionedOrm = sqliteOrm<{ doc: DocRepo }>(db, makeDocDef({ hasVersion: false }), { user: 'u1' });
      await expect(unversionedOrm.doc.updateOne('d1', { title: 'x' }, { expectedVersion: 1 })).rejects.toThrow(/takes expectedVersion only/);
      await expect(unversionedOrm.doc.deleteOne('d1', { expectedVersion: 1 })).rejects.toThrow(/takes expectedVersion only/);
    } finally {
      db.close();
    }
  });

  test('soft-delete deleteOneIfVersion distinguishes VersionConflictError from NotFoundError', async () => {
    const db = openSqlite(':memory:');
    try {
      await createDocTables(db);
      const orm = sqliteOrm<{ doc: DocRepo }>(db, makeDocDef({ softDelete: true }), { user: 'u1' });
      await orm.doc.createOne({ id: 'd1', title: 'v1' });
      await orm.doc.updateOne('d1', { title: 'v2' });

      await expect(orm.doc.deleteOne('d1', { expectedVersion: 1 })).rejects.toBeInstanceOf(VersionConflictError);
      await orm.doc.deleteOneIfVersion('d1', 2);
      // Already soft-deleted -> NotFoundError, not VersionConflictError.
      await expect(orm.doc.deleteOneIfVersion('d1', 3)).rejects.toBeInstanceOf(NotFoundError);
    } finally {
      db.close();
    }
  });

  test('@versioned history readers: getVersion, getVersions (select/duplicates/tombstones), listVersions, getAsOf, listAsOfBy, @audience, and pruneHistory', async () => {
    const db = openSqlite(':memory:');
    try {
      await createDocTables(db, true);
      const U1 = '00000000-0000-4000-8000-000000000001';
      const U2 = '00000000-0000-4000-8000-000000000002';
      const def = makeDocDef({ softDelete: true, audience: true });
      const asOwner = sqliteOrm<{ doc: DocRepo }>(db, def, { user: U1 });
      const asOther = sqliteOrm<{ doc: DocRepo }>(db, def, { user: U2 });

      await asOwner.doc.createOne({ id: 'd1', title: 'First', folderId: 'f1', meta: { step: 1 }, effectiveAudience: [U1], effectiveAgents: [] });
      await asOwner.doc.updateOne('d1', { title: 'Second', meta: { step: 2 } });
      await asOwner.doc.createOne({ id: 'd2', title: 'Other', folderId: 'f1', meta: { step: 1 }, effectiveAudience: [U1], effectiveAgents: [] });

      // Stamp distinct recorded_at timestamps so getAsOf and listAsOfBy have deterministic ordering.
      await db.prepare("UPDATE doc_history SET recorded_at = '2026-01-01T00:00:00.000Z' WHERE id = 'd1' AND _version = 1").run();
      await db.prepare("UPDATE doc_history SET recorded_at = '2026-01-02T00:00:00.000Z' WHERE id = 'd1' AND _version = 2").run();
      await db.prepare("UPDATE doc_history SET recorded_at = '2026-01-02T00:00:00.000Z' WHERE id = 'd2' AND _version = 1").run();

      // getVersion reads JSON image and decodes jsonText fields properly.
      const v1 = await asOwner.doc.getVersion('d1', 1);
      expect(v1.title).toBe('First');
      expect(v1.meta).toEqual({ step: 1 });
      const v2 = await asOwner.doc.getVersion('d1', 2);
      expect(v2.title).toBe('Second');
      expect(v2.meta).toEqual({ step: 2 });
      await expect(asOwner.doc.getVersion('d1', 99)).rejects.toBeInstanceOf(NotFoundError);

      // @audience enforcement: another user cannot read history of a row outside their audience.
      await expect(asOther.doc.getVersion('d1', 1)).rejects.toBeInstanceOf(NotFoundError);
      await expect(asOther.doc.listVersions('d1')).rejects.toBeInstanceOf(NotFoundError);
      await expect(asOther.doc.getAsOf('d1', '2026-01-03T00:00:00.000Z')).rejects.toBeInstanceOf(NotFoundError);
      const otherBatch = await asOther.doc.getVersions([{ id: 'd1', version: 1 }]);
      expect(otherBatch).toEqual([null]);
      await expect(asOther.doc.listAsOfBy('folderId', 'f1', '2026-01-03T00:00:00.000Z')).rejects.toThrow(/system actor alone/);

      // getVersions preserves order, handles duplicates and missing versions, and supports select.
      const batch = await asOwner.doc.getVersions([
        { id: 'd1', version: 2 },
        { id: 'd1', version: 99 },
        { id: 'd1', version: 1 },
        { id: 'd1', version: 2 },
      ]);
      expect(batch.map(r => r?.title ?? null)).toEqual(['Second', null, 'First', 'Second']);

      const selected = await asOwner.doc.getVersions([{ id: 'd1', version: 1 }], { select: ['title'] });
      expect(selected).toEqual([{ title: 'First' }]);
      await expect(asOwner.doc.getVersions([], { select: [] })).rejects.toThrow(/selects no field/);

      // listVersions with pagination.
      const allVersions = await asOwner.doc.listVersions('d1');
      expect(allVersions.map(r => [r.version, r.operation, r.value.title])).toEqual([
        [1, 'INSERT', 'First'],
        [2, 'UPDATE', 'Second'],
      ]);
      const paged = await asOwner.doc.listVersions('d1', { limit: 1, offset: 1 });
      expect(paged).toHaveLength(1);
      expect(paged[0]!.version).toBe(2);

      // getAsOf before creation, at v1, at v2, and after soft-delete.
      await expect(asOwner.doc.getAsOf('d1', '2025-12-31T00:00:00.000Z')).rejects.toBeInstanceOf(NotFoundError);
      expect((await asOwner.doc.getAsOf('d1', '2026-01-01T12:00:00.000Z')).title).toBe('First');
      expect((await asOwner.doc.getAsOf('d1', '2026-01-02T12:00:00.000Z')).title).toBe('Second');

      // listAsOfBy as system actor (no audience restriction).
      const asSystem = asOwner.asSystem();
      const byFolder = await asSystem.doc.listAsOfBy('folderId', 'f1', '2026-01-02T12:00:00.000Z');
      expect(byFolder.map(r => r.value.id).sort()).toEqual(['d1', 'd2']);

      // Soft delete d1 at v3; getAsOf after v3 throws NotFoundError while v2 remains readable.
      await asOwner.doc.deleteOne('d1');
      await db.prepare("UPDATE doc_history SET recorded_at = '2026-01-03T00:00:00.000Z' WHERE id = 'd1' AND _version = 3").run();
      await expect(asOwner.doc.getAsOf('d1', '2026-01-04T00:00:00.000Z')).rejects.toBeInstanceOf(NotFoundError);
      expect((await asOwner.doc.getAsOf('d1', '2026-01-02T12:00:00.000Z')).title).toBe('Second');

      // pruneHistory refuses cleanly on SQLite.
      await expect(asOwner.doc.pruneHistory(30)).rejects.toThrow(/Postgres-only/);
    } finally {
      db.close();
    }
  });

  test('pruneHistory loops in chunks on Postgres until drained', async () => {
    const calls: { text: string; values: unknown[] }[] = [];
    const answers = [2, 2, 1];
    const pool = {
      async query(config: unknown) {
        const { text, values } = config as { text: string; values: unknown[] };
        calls.push({ text, values });
        return { rows: [{ deleted: answers.shift() ?? 0 }], rowCount: 1 };
      },
      async connect() {
        throw new Error('unexpected connect');
      },
    };
    const pgDef: OrmDefinition = {
      ...makeDocDef(),
      dialect: 'postgres',
      tables: {
        doc: {
          ...makeDocDef().tables.doc!,
          history: {
            table: 'doc_history',
            operation: 'operation',
            data: 'data',
            recordedAt: 'recorded_at',
            keySqlType: 'TEXT',
            pruneFunction: 'doc_prune_history',
          },
        },
      },
    };
    const orm = ormOf<{ doc: DocRepo }>(pool as never, pgDef);
    const total = await orm.doc.pruneHistory(90, 2);
    expect(total).toBe(5);
    expect(calls).toHaveLength(3);
    expect(calls[0]).toEqual({ text: 'SELECT doc_prune_history($1, $2) AS deleted', values: [90, 2] });
  });
});
