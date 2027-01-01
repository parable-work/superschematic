import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import pg from 'pg';
import * as main from './index';
import { postgresRunner } from './identity/postgres';
import { postgresMcpSql } from './mcp-sql';
import { ormOf } from './orm-postgres';
import { sqliteOrm } from './orm-sqlite';
import type { Clauses, OrmDefinition, OrmOptions, OrmPool, OrmQueryable, TableDefinition, TableStatements } from './orm';
import { enqueue, postgresQueue, type QueueDefinition } from './postgres';
import { MAX_SCHEMA_NAME_BYTES, SchemaBindingError, boundSchemaOf, checkSchemaName, isSchemaName, schemaPool, searchPathStatement, type SchemaBindingReason } from './schema-binding';
import { openSqlite } from './sqlite';
import { createTestTenantContext, withTenant } from './tenancy';

// An ORM bound to a schema (#1094): the name's rule, the typed refusal
// before any statement, the transaction each statement runs in, and, on a
// Postgres, that two schemas of one database read their own rows over one
// connection, which returns to its pool with the search_path it had.

/** Every clause, as a format the fill reads. */
const clauses = new Proxy({}, { get: () => '%s' }) as Clauses;

const empty: OrmDefinition = { clauses, defaultLimit: 100, historyActorCTE: '', clearHistoryActor: '', tables: {} };

const noteStatements = {
  columns: 'id, title',
  qualifiedColumns: 'id, title',
  getOne: 'SELECT id, title FROM note WHERE id = $1',
  getMany: 'SELECT id, title FROM note WHERE id IN (%s)',
  findOne: 'SELECT %s FROM note%s%s LIMIT 1',
  findMany: 'SELECT %s FROM note%s%s%s',
  count: 'SELECT COUNT(*) FROM note%s',
  live: '',
  liveWhere: '',
  liveCondition: '',
} as unknown as TableStatements;

const note: TableDefinition = {
  name: 'Note',
  table: 'note',
  key: 'id',
  columns: [
    { name: 'id', column: 'id', field: 'id', qualified: 'note.id', key: true, required: true },
    { name: 'title', column: 'title', field: 'title', qualified: 'note.title', required: true },
  ],
  statements: noteStatements,
  uniqueKeys: {},
};

const notes: OrmDefinition = { ...empty, tables: { note } };

// A chain with one head for the whole table, independent of tenants.
const audit: OrmDefinition = {
  ...empty,
  clauses: { ...clauses, placeholder: '$%d' },
  tables: {
    log: {
      name: 'Log',
      table: 'audit_entry',
      key: 'seq',
      auditChain: {},
      columns: [
        { name: 'seq', column: 'seq', field: 'seq', qualified: 'audit_entry.seq', key: true, required: true },
        { name: 'prevHash', column: 'prev_hash', field: 'prevHash', qualified: 'audit_entry.prev_hash', required: true },
        { name: 'entryHash', column: 'entry_hash', field: 'entryHash', qualified: 'audit_entry.entry_hash', required: true },
      ],
      statements: { columns: 'seq, prev_hash, entry_hash', insert: 'INSERT INTO audit_entry (%s) VALUES (%s) RETURNING %s' } as TableStatements,
      uniqueKeys: {},
    },
  },
};

type AuditOrm = { log: { append(input: object): Promise<{ seq: number }> } };

type NoteOrm = { note: { getOne(id: string): Promise<{ id: string; title: string }> } };

/** A pool that records each statement and where it ran: on the pool itself, or on a connection it gave. */
function recording(rows: Record<string, unknown>[] = [], fail?: (text: string) => Error | undefined) {
  const onPool: string[] = [];
  const onConnection: string[] = [];
  const released: (Error | boolean | undefined)[] = [];
  let connections = 0;
  const run = (into: string[]) => async (config: { text: string; values: unknown[] }) => {
    into.push(config.text);
    const error = fail?.(config.text);
    if (error) throw error;
    return { rows, rowCount: rows.length };
  };
  const pool: OrmPool = {
    query: run(onPool),
    async connect() {
      connections++;
      return { query: run(onConnection), release: (err?: Error | boolean) => void released.push(err) };
    },
  };
  return { pool, onPool, onConnection, released, connections: () => connections, statements: () => onPool.length + onConnection.length };
}

describe("a schema's name", () => {
  test('is lowercase letters, digits and underscores, at most 63 bytes, not pg_ and not information_schema', () => {
    for (const name of ['public', 'tenant_a', '_private', 'a', 't1', 'pg', 'pgx_1', 'information_schema_2', 'a'.repeat(MAX_SCHEMA_NAME_BYTES)]) {
      expect(checkSchemaName(name)).toBe(name);
      expect(isSchemaName(name)).toBe(true);
    }
    const refused: [unknown, SchemaBindingReason][] = [
      [undefined, 'missing'],
      [null, 'missing'],
      ['', 'empty'],
      [' ', 'invalid'],
      ['Tenant', 'invalid'],
      ['tenant-a', 'invalid'],
      ['tenant a', 'invalid'],
      ['1tenant', 'invalid'],
      ['tenant.a', 'invalid'],
      ['tenant"; DROP SCHEMA public; --', 'invalid'],
      ['"tenant"', 'invalid'],
      ['tenant\n', 'invalid'],
      ['tenant, public', 'invalid'],
      ['$user', 'invalid'],
      ['ténant', 'invalid'],
      ['pg_catalog', 'invalid'],
      ['pg_temp', 'invalid'],
      ['pg_', 'invalid'],
      ['information_schema', 'invalid'],
      ['a'.repeat(MAX_SCHEMA_NAME_BYTES + 1), 'invalid'],
      [7, 'invalid'],
      [['tenant_a'], 'invalid'],
      [{ toString: () => 'tenant_a' }, 'invalid'],
    ];
    for (const [name, reason] of refused) {
      expect(isSchemaName(name)).toBe(false);
      let thrown: unknown;
      try {
        checkSchemaName(name);
      } catch (error) {
        thrown = error;
      }
      expect(thrown).toBeInstanceOf(SchemaBindingError);
      expect((thrown as SchemaBindingError).reason).toBe(reason);
      expect((thrown as SchemaBindingError).name).toBe('SchemaBindingError');
    }
  });

  test("is quoted in the statement that sets a transaction's search_path, to the schema alone", () => {
    expect(searchPathStatement('tenant_a')).toBe('SET LOCAL search_path TO "tenant_a"');
    expect(searchPathStatement('public')).toBe('SET LOCAL search_path TO "public"');
    expect(() => searchPathStatement('tenant_a, public')).toThrow(SchemaBindingError);
  });

  test("the package's index exports the error, and it is the one the repositories throw", () => {
    expect(main.SchemaBindingError).toBe(SchemaBindingError);
    expect(main.checkSchemaName).toBe(checkSchemaName);
    const { pool } = recording();
    expect(() => ormOf(pool, empty, { schema: '' })).toThrow(main.SchemaBindingError);
  });
});

describe('an ORM opened with a schema that is none', () => {
  const refused: [string, OrmOptions, SchemaBindingReason][] = [
    ['a schema member that is undefined', { schema: undefined }, 'missing'],
    ['a schema member that is null', { schema: null as never }, 'missing'],
    ['requireSchema and no schema', { requireSchema: true }, 'missing'],
    ['requireSchema and a schema that is undefined', { schema: undefined, requireSchema: true }, 'missing'],
    ['the empty string', { schema: '' }, 'empty'],
    ['the empty string under requireSchema', { schema: '', requireSchema: true }, 'empty'],
    ['a name with an upper case letter', { schema: 'Tenant' }, 'invalid'],
    ['a name that would end the statement', { schema: 'a"; SET search_path TO public; --' }, 'invalid'],
    ['a list of schemas', { schema: 'tenant_a, public' }, 'invalid'],
    ['a catalog schema', { schema: 'pg_catalog' }, 'invalid'],
    ['information_schema', { schema: 'information_schema' }, 'invalid'],
    ['a name over 63 bytes', { schema: 'a'.repeat(64) }, 'invalid'],
    ['a number', { schema: 3 as never }, 'invalid'],
  ];
  for (const [what, options, reason] of refused) {
    test(`throws SchemaBindingError (${reason}) for ${what}, before any statement`, () => {
      const { pool, statements, connections } = recording();
      let thrown: unknown;
      try {
        ormOf<NoteOrm>(pool, notes, options);
      } catch (error) {
        thrown = error;
      }
      expect(thrown).toBeInstanceOf(SchemaBindingError);
      expect((thrown as SchemaBindingError).reason).toBe(reason);
      // Nothing reached the pool, and nothing ran on public in its place.
      expect(statements()).toBe(0);
      expect(connections()).toBe(0);
    });
  }

  test('SQLite has no schemas: its ORM throws for a schema, and for requireSchema, and runs nothing', async () => {
    const db = openSqlite(':memory:');
    try {
      const sqlite: OrmDefinition = { ...empty, dialect: 'sqlite' };
      for (const options of [{ schema: 'tenant_a' }, { schema: 'main' }, { requireSchema: true }, { schema: undefined }] as OrmOptions[]) {
        let thrown: unknown;
        try {
          sqliteOrm(db, sqlite, options);
        } catch (error) {
          thrown = error;
        }
        expect(thrown).toBeInstanceOf(SchemaBindingError);
        expect((thrown as SchemaBindingError).reason).toBe('unsupported');
      }
      // Without either it opens as it did.
      expect((await sqliteOrm<Record<string, never>>(db, sqlite).query('SELECT 1 AS one')).rows).toEqual([{ one: 1 }]);
      expect((await sqliteOrm<Record<string, never>>(db, sqlite, {}).query('SELECT 1 AS one')).rows).toEqual([{ one: 1 }]);
    } finally {
      db.close();
    }
  });
});

describe('an ORM bound to a schema', () => {
  const SET = 'SET LOCAL search_path TO "tenant_a"';

  test("runs a repository's one statement in a transaction of its own, the search_path first", async () => {
    const id = '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc';
    const { pool, onPool, onConnection, released } = recording([{ id, title: 'Mix' }]);
    const orm = ormOf<NoteOrm>(pool, notes, { schema: 'tenant_a' });
    expect(await orm.note.getOne(id)).toEqual({ id, title: 'Mix' });
    expect(onConnection).toEqual(['BEGIN', SET, 'SELECT id, title FROM note WHERE id = $1', 'COMMIT']);
    // Nothing ran on the pool itself, where no search_path was set.
    expect(onPool).toEqual([]);
    expect(released).toEqual([false]);
  });

  test('runs a raw query and an exec each in a transaction of its own', async () => {
    const { pool, onPool, onConnection } = recording();
    const orm = ormOf<Record<string, never>>(pool, empty, { schema: 'tenant_a' });
    await orm.query('SELECT 1');
    await orm.query({ text: 'SELECT 2', values: [] });
    await orm.exec('UPDATE t SET x = 1');
    expect(onConnection).toEqual(['BEGIN', SET, 'SELECT 1', 'COMMIT', 'BEGIN', SET, 'SELECT 2', 'COMMIT', 'BEGIN', SET, 'UPDATE t SET x = 1', 'COMMIT']);
    expect(onPool).toEqual([]);
  });

  test("sets the search_path first in a transaction, at its isolation level, and once for its savepoints", async () => {
    const { pool, onPool, onConnection } = recording();
    const orm = ormOf<Record<string, never>>(pool, empty, { schema: 'tenant_a' });
    await orm.transaction(
      async tx => {
        await tx.exec('first');
        await tx.transaction(async inner => inner.exec('second'));
        await expect(tx.transaction(async () => Promise.reject(new Error('fails')))).rejects.toThrow('fails');
        await tx.exec('after');
      },
      { isolation: 'serializable', readOnly: true }
    );
    expect(onConnection).toEqual([
      'BEGIN ISOLATION LEVEL SERIALIZABLE READ ONLY',
      SET,
      'first',
      'SAVEPOINT sp_1',
      'second',
      'RELEASE SAVEPOINT sp_1',
      'SAVEPOINT sp_1',
      'ROLLBACK TO SAVEPOINT sp_1',
      'RELEASE SAVEPOINT sp_1',
      'after',
      'COMMIT',
    ]);
    expect(onPool).toEqual([]);
  });

  test("keeps its schema when it acts as another: withUser, as, asSystem, inTenant, withBehaviorCaller", async () => {
    const { pool, onPool, onConnection } = recording();
    const orm = ormOf<Record<string, never>>(pool, empty, { schema: 'tenant_a' });
    const tenant = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
    for (const acting of [orm.withUser(null), orm.as(null), orm.asSystem(), orm.inTenant(tenant), orm.withBehaviorCaller(null)]) {
      onConnection.length = 0;
      await acting.exec('SELECT 1');
      expect(onConnection.slice(0, 2)).toEqual(['BEGIN', SET]);
      expect(onConnection.at(-1)).toBe('COMMIT');
    }
    expect(onPool).toEqual([]);
  });

  test("sets a tenant's set_config after the search_path, in the same transaction", async () => {
    const { pool, onPool, onConnection } = recording();
    const orm = ormOf<Record<string, never>>(pool, empty, { schema: 'tenant_a' });
    const tenant = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
    await withTenant(tenant, () => orm.transaction(async tx => tx.exec('work')));
    expect(onConnection).toEqual(['BEGIN', SET, "SELECT set_config('app.tenant_id', $1, true)", 'work', 'COMMIT']);
    expect(onPool).toEqual([]);
  });

  test('rolls back a statement that fails and returns its connection, and one whose search_path cannot be set runs nothing', async () => {
    const failing = recording([], text => (text === 'boom' ? new Error('no') : undefined));
    const orm = ormOf<Record<string, never>>(failing.pool, empty, { schema: 'tenant_a' });
    await expect(orm.exec('boom')).rejects.toThrow('no');
    expect(failing.onConnection).toEqual(['BEGIN', SET, 'boom', 'ROLLBACK']);
    expect(failing.released).toEqual([false]);

    // A schema that is not there: the SET fails, and the work never runs.
    const absent = recording([], text => (text === SET ? new Error('schema "tenant_a" does not exist') : undefined));
    const none = ormOf<Record<string, never>>(absent.pool, empty, { schema: 'tenant_a' });
    await expect(none.exec('work')).rejects.toThrow('does not exist');
    expect(absent.onConnection).toEqual(['BEGIN', SET, 'ROLLBACK']);
    expect(absent.onPool).toEqual([]);
  });

  test('requireSchema is met by a schema, and by a pool schemaPool bound', async () => {
    const { pool, onConnection } = recording();
    await ormOf<Record<string, never>>(pool, empty, { schema: 'tenant_a', requireSchema: true }).exec('one');
    await ormOf<Record<string, never>>(schemaPool(pool, 'tenant_a'), empty, { requireSchema: true }).exec('two');
    await ormOf<Record<string, never>>(schemaPool(pool, 'tenant_a'), empty).exec('three');
    expect(onConnection).toEqual(['BEGIN', SET, 'one', 'COMMIT', 'BEGIN', SET, 'two', 'COMMIT', 'BEGIN', SET, 'three', 'COMMIT']);
    // A pool bound to one schema opens no ORM of another.
    expect(() => ormOf(schemaPool(pool, 'tenant_a'), empty, { schema: 'tenant_b' })).toThrow(SchemaBindingError);
  });
});

describe('an ORM opened with no schema', () => {
  test('runs its statements as it did: one on the pool, and a transaction with no search_path', async () => {
    const id = '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc';
    for (const options of [undefined, null, id, {}, { user: null }, { requireSchema: false }] as (string | null | undefined | OrmOptions)[]) {
      const { pool, onPool, onConnection } = recording([{ id, title: 'Mix' }]);
      const orm = ormOf<NoteOrm>(pool, notes, options);
      await orm.note.getOne(id);
      await orm.exec('UPDATE t SET x = 1');
      expect(onPool).toEqual(['SELECT id, title FROM note WHERE id = $1', 'UPDATE t SET x = 1']);
      expect(onConnection).toEqual([]);
      await orm.transaction(async tx => tx.exec('work'));
      expect(onConnection).toEqual(['BEGIN', 'work', 'COMMIT']);
    }
  });
});

describe('a pool bound to a schema', () => {
  const SET = 'SET LOCAL search_path TO "tenant_a"';

  test('names its schema, binds once, and is bound to no other', () => {
    const { pool, statements } = recording();
    const bound = schemaPool(pool, 'tenant_a');
    expect(bound.schema).toBe('tenant_a');
    expect(boundSchemaOf(bound)).toBe('tenant_a');
    expect(boundSchemaOf(pool)).toBeUndefined();
    expect(schemaPool(bound, 'tenant_a')).toBe(bound);
    expect(() => schemaPool(bound, 'tenant_b')).toThrow(SchemaBindingError);
    expect(() => schemaPool(pool, '')).toThrow(SchemaBindingError);
    expect(() => schemaPool(pool, undefined as never)).toThrow(SchemaBindingError);
    expect(statements()).toBe(0);
  });

  test('runs a statement given as a config, or as a text and its values, in a transaction of its own', async () => {
    const given: unknown[][] = [];
    const run: string[] = [];
    const pool: OrmPool = {
      query: () => Promise.reject(new Error('ran on the pool itself')),
      async connect() {
        return {
          query: ((...args: unknown[]) => {
            const first = args[0] as string | { text: string };
            run.push(typeof first === 'string' ? first : first.text);
            if (run.at(-1) === 'SELECT $1') given.push(args);
            return Promise.resolve({ rows: [], rowCount: 0 });
          }) as OrmQueryable['query'],
          release: () => undefined,
        };
      },
    };
    const bound = schemaPool(pool, 'tenant_a') as unknown as { query(...args: unknown[]): Promise<unknown> };
    await bound.query({ text: 'SELECT $1', values: [1] });
    await bound.query('SELECT $1', [2]);
    expect(given).toEqual([[{ text: 'SELECT $1', values: [1] }], ['SELECT $1', [2]]]);
    expect(run).toEqual(['BEGIN', SET, 'SELECT $1', 'COMMIT', 'BEGIN', SET, 'SELECT $1', 'COMMIT']);
  });

  test('gives no connection of its own: a session cannot be bound, so LISTEN and a session lock are refused', async () => {
    const { pool, statements, connections } = recording();
    const bound = schemaPool(pool, 'tenant_a');
    let thrown: unknown;
    try {
      await bound.connect();
    } catch (error) {
      thrown = error;
    }
    expect(thrown).toBeInstanceOf(SchemaBindingError);
    expect((thrown as SchemaBindingError).reason).toBe('unsupported');
    expect(statements()).toBe(0);
    expect(connections()).toBe(0);
  });

  const queue = (tenantScoped: boolean): QueueDefinition<{ note: string }> =>
    ({
      name: 'jobs',
      database: 'db',
      table: 'jobs_queue',
      fields: [{ name: 'note', column: 'note' }],
      leaseSeconds: 30,
      retries: 2,
      backoffSeconds: 1,
      maxBackoffSeconds: 60,
      retainSeconds: 0,
      ...(tenantScoped ? { tenantScoped: true } : {}),
      statements: {
        enqueue: 'INSERT INTO jobs_queue (%s) VALUES (%s)',
        expire: 'expire',
        claim: 'claim',
        complete: 'complete',
        fail: 'fail',
        extend: 'extend',
        release: 'release',
        prune: 'prune',
        slot: 'SELECT pg_try_advisory_lock($1)',
      },
    }) as unknown as QueueDefinition<{ note: string }>;

  test("runs a queue's claims in its schema, a tenant's set_config after the search_path, and refuses a slot's session lock", async () => {
    const plain = recording();
    const claims = postgresQueue(schemaPool(plain.pool, 'tenant_a'), queue(false));
    await claims.claim(1);
    expect(plain.onConnection).toEqual(['BEGIN', SET, 'expire', 'COMMIT', 'BEGIN', SET, 'claim', 'COMMIT']);
    expect(plain.onPool).toEqual([]);

    const scoped = recording();
    const scopedClaims = postgresQueue(schemaPool(scoped.pool, 'tenant_a'), queue(true));
    await scopedClaims.claim(1);
    expect(scoped.onConnection).toEqual(['BEGIN', SET, "SELECT set_config('app.tenant_bypass', 'on', true)", 'expire', 'claim', 'COMMIT']);
    expect(scoped.onPool).toEqual([]);

    // A slot's lock is the session's (D145): it cannot be bound.
    await expect(scopedClaims.slot!(1)).rejects.toBeInstanceOf(SchemaBindingError);
    expect(scoped.onConnection.includes('SELECT pg_try_advisory_lock($1)')).toBe(false);
  });

  test("runs an enqueue in its schema, a tenant's in one transaction", async () => {
    const plain = recording();
    await enqueue(schemaPool(plain.pool, 'tenant_a'), queue(false), { note: 'a' });
    expect(plain.onConnection.slice(0, 2)).toEqual(['BEGIN', SET]);
    expect(plain.onConnection).toHaveLength(4);
    expect(plain.onConnection.at(-1)).toBe('COMMIT');
    expect(plain.onPool).toEqual([]);

    const scoped = recording();
    const tenant = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
    await withTenant(tenant, () => enqueue(schemaPool(scoped.pool, 'tenant_a'), queue(true), { note: 'a' }));
    expect(scoped.onConnection.slice(0, 3)).toEqual(['BEGIN', SET, "SELECT set_config('app.tenant_id', $1, true)"]);
    expect(scoped.onConnection).toHaveLength(5);
    expect(scoped.onConnection.at(-1)).toBe('COMMIT');
    expect(scoped.onPool).toEqual([]);

    // Through the ORM, an enqueue is one of its statements.
    const through = recording();
    await enqueue(ormOf<Record<string, never>>(through.pool, empty, { schema: 'tenant_a' }), queue(false), { note: 'a' });
    expect(through.onConnection.slice(0, 2)).toEqual(['BEGIN', SET]);
    expect(through.onPool).toEqual([]);
  });

  test("runs the identity store's statements and its transactions in its schema", async () => {
    const { pool, onPool, onConnection } = recording();
    const runner = postgresRunner(schemaPool(pool, 'tenant_a'));
    const work = function* () {
      yield { kind: 'rows', sql: 'SELECT 1 WHERE x = ?', params: [1] } as never;
      return 'done';
    };
    expect(await runner.run(work as never, false)).toBe('done');
    expect(onConnection).toEqual(['BEGIN', SET, 'SELECT 1 WHERE x = $1', 'COMMIT']);
    onConnection.length = 0;
    expect(await runner.run(work as never, true)).toBe('done');
    expect(onConnection).toEqual(['BEGIN', SET, 'SELECT 1 WHERE x = $1', 'COMMIT']);
    onConnection.length = 0;
    const tenant = createTestTenantContext('00000000-0000-4000-8000-0000000000a1');
    await withTenant(tenant, () => runner.run(work as never, false));
    expect(onConnection).toEqual(['BEGIN', SET, "SELECT set_config('app.tenant_id', $1, true)", 'SELECT 1 WHERE x = $1', 'COMMIT']);
    expect(onPool).toEqual([]);
  });
});

test('an unscoped audit append holds the lock, reads the head and inserts on one connection, reusing an open transaction', async () => {
  const { pool, onConnection, onPool, connections } = recording([{ seq: 1, entry_hash: 'a'.repeat(64) }]);
  const orm = ormOf<AuditOrm>(pool, audit);
  await orm.log.append({});
  await orm.transaction(tx => tx.log.append({}));
  const append = ['BEGIN', 'SELECT pg_advisory_xact_lock', 'SELECT "seq"', 'INSERT INTO audit_entry', 'COMMIT'];
  expect(onPool).toEqual([]);
  expect(connections()).toBe(2);
  expect(onConnection.map(sql => append.find(prefix => sql.startsWith(prefix)))).toEqual([...append, ...append]);
});

test('a plain pool uses connect even if the host has a different transaction API', async () => {
  const { pool, onConnection, released } = recording();
  const adapter = {
    ...pool,
    transaction() {
      throw new Error("host's own transaction");
    },
  };
  const db = postgresMcpSql(adapter);
  await db.atomic([{ sql: 'SELECT ?', values: [1] }], { tenantId: 'north' });
  expect(onConnection).toEqual(['BEGIN', "SELECT set_config('app.tenant_id', $1, true)", 'SELECT $1', 'COMMIT']);
  onConnection.length = 0;
  await postgresMcpSql(schemaPool(adapter, 'tenant_a')).atomic([{ sql: 'SELECT ?', values: [1] }]);
  expect(onConnection).toEqual(['BEGIN', 'SET LOCAL search_path TO "tenant_a"', 'SELECT $1', 'COMMIT']);
  expect(released).toEqual([false, false]);
});

test('a failed MCP rollback discards the broken connection and preserves the original error', async () => {
  const rollback = new Error('lost connection');
  const { pool, onConnection, released } = recording([], text => (text === 'ROLLBACK' ? rollback : undefined));
  const db = postgresMcpSql(schemaPool(pool, 'tenant_a'));
  await expect(db.transaction(() => Promise.reject(new Error('failed write')), { bypass: true })).rejects.toThrow('failed write');
  expect(onConnection).toEqual(['BEGIN', 'SET LOCAL search_path TO "tenant_a"', "SELECT set_config('app.tenant_bypass', 'on', true)", 'ROLLBACK']);
  expect(released).toEqual([rollback]);
});

/** The variable that names a Postgres the tests below run against; they are skipped without it. */
const databaseVariable = 'SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL';
const dsn = process.env[databaseVariable] ?? '';

describe.skipIf(dsn === '')(`two schemas of one database over one connection (${databaseVariable})`, () => {
  const suffix = `${process.pid}_${Date.now().toString(36)}`;
  const a = `sb_a_${suffix}`;
  const b = `sb_b_${suffix}`;
  let admin: pg.Client;
  // One connection, so every statement of both schemas takes the same one.
  let pool: pg.Pool;

  /** The connection's backend and its search_path, read outside any transaction. */
  async function session(): Promise<{ pid: number; searchPath: string }> {
    const client = await pool.connect();
    try {
      const pid = (await client.query('SELECT pg_backend_pid() AS pid')).rows[0].pid as number;
      const searchPath = (await client.query('SHOW search_path')).rows[0].search_path as string;
      return { pid, searchPath };
    } finally {
      client.release();
    }
  }

  beforeAll(async () => {
    admin = new pg.Client({ connectionString: dsn });
    await admin.connect();
    for (const [schema, title] of [
      [a, 'of a'],
      [b, 'of b'],
    ] as const) {
      await admin.query(`CREATE SCHEMA ${schema}`);
      await admin.query(`CREATE TABLE ${schema}.note (id text PRIMARY KEY, title text NOT NULL)`);
      await admin.query(`INSERT INTO ${schema}.note (id, title) VALUES ('1', $1)`, [title]);
    }
    // A table b alone has: a's ORM must not find it.
    await admin.query(`CREATE TABLE ${b}.only_b (id text PRIMARY KEY)`);
    pool = new pg.Pool({ connectionString: dsn, max: 1 });
  });

  afterAll(async () => {
    await pool?.end();
    await admin?.query(`DROP SCHEMA IF EXISTS ${a} CASCADE`);
    await admin?.query(`DROP SCHEMA IF EXISTS ${b} CASCADE`);
    await admin?.end();
  });

  test('each ORM reads its own schema, interleaved, and the connection returns with the search_path it had', async () => {
    const before = await session();
    const ormA = ormOf<NoteOrm>(pool, notes, { schema: a, requireSchema: true });
    const ormB = ormOf<NoteOrm>(pool, notes, { schema: b, requireSchema: true });
    const reads = await Promise.all(Array.from({ length: 40 }, (_, i) => (i % 2 === 0 ? ormA : ormB).note.getOne('1')));
    reads.forEach((row, i) => expect(row.title).toBe(i % 2 === 0 ? 'of a' : 'of b'));

    // The same backend ran them, and inside a call its search_path is the schema alone.
    const inA = (await ormA.query<{ pid: number; schemas: string[] }>('SELECT pg_backend_pid() AS pid, current_schemas(false)::text[] AS schemas')).rows[0]!;
    expect(inA.pid).toBe(before.pid);
    expect(inA.schemas).toEqual([a]);
    const inB = (await ormB.query<{ pid: number; schemas: string[] }>('SELECT pg_backend_pid() AS pid, current_schemas(false)::text[] AS schemas')).rows[0]!;
    expect(inB.pid).toBe(before.pid);
    expect(inB.schemas).toEqual([b]);

    // The pooled connection is as it was: no session-level search_path.
    const after = await session();
    expect(after).toEqual(before);
    expect(after.searchPath.includes(a) || after.searchPath.includes(b)).toBe(false);
  });

  test('writes land in the schema they were made in, in a transaction and its savepoints, and a rollback leaves the connection clean', async () => {
    const before = await session();
    const ormA = ormOf<NoteOrm>(pool, notes, { schema: a });
    const ormB = ormOf<NoteOrm>(pool, notes, { schema: b });
    await ormA.transaction(async tx => {
      await tx.exec("INSERT INTO note (id, title) VALUES ('2', 'second of a')");
      await expect(
        tx.transaction(async inner => {
          await inner.exec("INSERT INTO note (id, title) VALUES ('3', 'undone')");
          throw new Error('undo');
        })
      ).rejects.toThrow('undo');
      // After the savepoint's rollback the search_path is still the schema's.
      expect((await tx.query<{ schemas: string[] }>('SELECT current_schemas(false)::text[] AS schemas')).rows[0]!.schemas).toEqual([a]);
    });
    expect((await ormA.query('SELECT id FROM note ORDER BY id')).rows).toEqual([{ id: '1' }, { id: '2' }]);
    expect((await ormB.query('SELECT id FROM note ORDER BY id')).rows).toEqual([{ id: '1' }]);

    // A statement that fails rolls its transaction back.
    await expect(ormA.exec("INSERT INTO note (id, title) VALUES ('1', 'duplicate')")).rejects.toThrow();
    await expect(ormA.transaction(async tx => tx.exec('SELECT * FROM no_such_table'))).rejects.toThrow();
    expect(await session()).toEqual(before);
  });

  test('nothing falls back to another schema: a table one schema lacks is not found', async () => {
    const before = await session();
    const ormA = ormOf<Record<string, never>>(pool, empty, { schema: a });
    const ormB = ormOf<Record<string, never>>(pool, empty, { schema: b });
    expect((await ormB.query('SELECT count(*)::int AS n FROM only_b')).rows).toEqual([{ n: 0 }]);
    await expect(ormA.query('SELECT count(*)::int AS n FROM only_b')).rejects.toThrow(/only_b/);
    // An ORM with no schema runs on the connection's own search_path, which names neither.
    const unbound = ormOf<Record<string, never>>(pool, empty);
    await expect(unbound.query('SELECT id FROM note')).rejects.toThrow(/note/);
    expect((await unbound.query<{ schemas: string[] }>('SELECT current_schemas(false)::text[] AS schemas')).rows[0]!.schemas).not.toContain(a);
    // pg's own pool.query ends a connection whose statement failed, so the
    // backend may be another: its search_path is the same.
    expect((await session()).searchPath).toBe(before.searchPath);
  });

  test('a schema that is not there fails its statement, and the connection stays clean', async () => {
    const before = await session();
    const orm = ormOf<Record<string, never>>(pool, empty, { schema: `sb_none_${suffix}` });
    // SET LOCAL takes any name, so the read fails for its table, not on public's.
    await expect(orm.query('SELECT id FROM note')).rejects.toThrow(/note/);
    expect(await session()).toEqual(before);
  });

  test("a bound pool's statements run in its schema, and it gives no session to LISTEN on", async () => {
    const before = await session();
    const bound = schemaPool(pool, a);
    const read = await bound.query({ text: 'SELECT title FROM note WHERE id = $1', values: ['1'] });
    expect(read.rows).toEqual([{ title: 'of a' }]);
    await expect(bound.connect()).rejects.toBeInstanceOf(SchemaBindingError);
    expect(await session()).toEqual(before);
  });

  test('MCP statements, atomic batches and callbacks share the bound schema and set only their own tenant', async () => {
    const before = await session();
    const db = postgresMcpSql(schemaPool(pool, a));
    const read = "SELECT title, NULLIF(current_setting('app.tenant_id', true), '') AS tenant FROM note WHERE id = ?";
    const scoped = { tenantId: 'north' };
    expect((await db.query(read, ['1'], scoped)).rows).toEqual([{ title: 'of a', tenant: 'north' }]);
    const results = await db.atomic([{ sql: read, values: ['1'] }, { sql: read, values: ['1'] }], scoped);
    for (const result of results) expect(result.rows).toEqual([{ title: 'of a', tenant: 'north' }]);
    await expect(db.transaction(async tx => {
      await tx.query('UPDATE note SET title = ? WHERE id = ?', ['rolled back', '1']);
      const bypass = await tx.query("SELECT current_setting('app.tenant_bypass') AS bypass", []);
      expect(bypass.rows).toEqual([{ bypass: 'on' }]);
      throw new Error('rollback');
    }, { bypass: true })).rejects.toThrow('rollback');
    expect((await db.query(read, ['1'])).rows).toEqual([{ title: 'of a', tenant: null }]);
    expect(await session()).toEqual(before);
  });

  test('concurrent unscoped audit appends form one chain across pooled connections', async () => {
    await admin.query(`CREATE TABLE ${a}.audit_entry (seq integer PRIMARY KEY, prev_hash text NOT NULL, entry_hash text NOT NULL)`);
    const writers = new pg.Pool({ connectionString: dsn, max: 4 });
    try {
      const orm = ormOf<AuditOrm>(writers, audit, { schema: a });
      await Promise.all(Array.from({ length: 16 }, () => orm.log.append({})));
      const { rows } = await admin.query(`SELECT seq, prev_hash, entry_hash FROM ${a}.audit_entry ORDER BY seq`);
      expect(rows.map(row => row.seq)).toEqual(Array.from({ length: 16 }, (_, i) => i + 1));
      for (let i = 1; i < rows.length; i++) expect(rows[i].prev_hash).toBe(rows[i - 1].entry_hash);
    } finally {
      await writers.end();
    }
  });
});
