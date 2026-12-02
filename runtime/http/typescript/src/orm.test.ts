import { describe, expect, test } from 'bun:test';
import { ormOf } from './orm-postgres';
import { sqliteOrm } from './orm-sqlite';
import { openSqlite } from './sqlite';
import {
  fenceBumps,
  NotFoundError,
  READ_METHODS,
  VersionConflictError,
  type Clauses,
  type FenceDefinition,
  type OrmDefinition,
  type OrmPool,
  type OrmQueryable,
  type OrmTx,
  type TableDefinition,
  type TableStatements,
  type WriteOptions,
} from './orm';
import type { RowField } from './pgcodec';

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
