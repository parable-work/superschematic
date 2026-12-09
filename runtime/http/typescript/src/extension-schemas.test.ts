import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import pg from 'pg';
import { ormOf } from './orm-postgres';
import { sqliteOrm } from './orm-sqlite';
import type { Clauses, OrmDefinition, OrmOptions, OrmPool, OrmQueryable } from './orm';
import { SchemaBindingError, boundExtensionSchemasOf, checkExtensionSchemas, schemaPool, searchPathStatement, type SchemaBindingReason } from './schema-binding';
import { openSqlite } from './sqlite';

// Extension schemas (EXTENSION_SCHEMAS spec): the schemas, after the bound
// one, that hold the extensions its tables use. With the bound schema alone
// on the search_path an extension in public is not found: a CITEXT column
// compares as text, with case, and an unqualified pg_trgm or pgcrypto
// function fails. The list is named, checked before any statement, and
// never added to; without it the statements are what they were.

const clauses = new Proxy({}, { get: () => '%s' }) as Clauses;
const empty: OrmDefinition = { clauses, defaultLimit: 100, historyActorCTE: '', clearHistoryActor: '', tables: {} };

/** A pool that records each statement and where it ran: on the pool itself, or on a connection it gave. */
function recording() {
  const onPool: string[] = [];
  const onConnection: string[] = [];
  let connections = 0;
  const run = (into: string[]) => async (config: { text: string }) => {
    into.push(config.text);
    return { rows: [], rowCount: 0 };
  };
  const pool: OrmPool = {
    query: run(onPool) as OrmQueryable['query'],
    async connect() {
      connections++;
      return { query: run(onConnection) as OrmQueryable['query'], release: () => undefined };
    },
  };
  return { pool, onPool, onConnection, statements: () => onPool.length + onConnection.length, connections: () => connections };
}

const SET = 'SET LOCAL search_path TO "tenant_a", "extensions", "public"';

describe('extension schemas', () => {
  test('follow the bound schema on the search_path, in their order, and nothing else is added', () => {
    expect(searchPathStatement('tenant_a', ['extensions', 'public'])).toBe(SET);
    expect(searchPathStatement('tenant_a', ['extensions'])).toBe('SET LOCAL search_path TO "tenant_a", "extensions"');
    // None, and an empty list, are the schema alone, as before.
    expect(searchPathStatement('tenant_a')).toBe('SET LOCAL search_path TO "tenant_a"');
    expect(searchPathStatement('tenant_a', [])).toBe('SET LOCAL search_path TO "tenant_a"');
    expect(checkExtensionSchemas('tenant_a', undefined)).toEqual([]);
    expect(checkExtensionSchemas('tenant_a', ['public', 'extensions'])).toEqual(['public', 'extensions']);
  });

  test('every statement and transaction of an ORM bound with them sets the longer path first', async () => {
    const { pool, onPool, onConnection } = recording();
    const orm = ormOf<Record<string, never>>(pool, empty, { schema: 'tenant_a', extensionSchemas: ['extensions', 'public'] });
    await orm.query('SELECT 1');
    await orm.transaction(async tx => {
      await tx.exec('work');
      await tx.transaction(async inner => inner.exec('nested'));
    });
    expect(onConnection).toEqual(['BEGIN', SET, 'SELECT 1', 'COMMIT', 'BEGIN', SET, 'work', 'SAVEPOINT sp_1', 'nested', 'RELEASE SAVEPOINT sp_1', 'COMMIT']);
    expect(onPool).toEqual([]);
  });

  test('a pool schemaPool bound with them keeps them, and an ORM over it takes them', async () => {
    const { pool, onConnection } = recording();
    const bound = schemaPool(pool, 'tenant_a', { extensionSchemas: ['extensions', 'public'] });
    expect(bound.extensionSchemas).toEqual(['extensions', 'public']);
    expect(boundExtensionSchemasOf(bound)).toEqual(['extensions', 'public']);
    expect(boundExtensionSchemasOf(pool)).toEqual([]);
    expect(schemaPool(bound, 'tenant_a', { extensionSchemas: ['extensions', 'public'] })).toBe(bound);
    await bound.query({ text: 'SELECT 1', values: [] });
    await ormOf<Record<string, never>>(bound, empty, { requireSchema: true }).exec('two');
    await ormOf<Record<string, never>>(bound, empty, { schema: 'tenant_a' }).exec('three');
    expect(onConnection).toEqual(['BEGIN', SET, 'SELECT 1', 'COMMIT', 'BEGIN', SET, 'two', 'COMMIT', 'BEGIN', SET, 'three', 'COMMIT']);
    // A pool bound with other extension schemas, or none, is bound to no other list.
    for (const other of [[], ['extensions'], ['public', 'extensions']]) {
      expect(() => schemaPool(bound, 'tenant_a', { extensionSchemas: other })).toThrow(SchemaBindingError);
      expect(() => ormOf(bound, empty, { schema: 'tenant_a', extensionSchemas: other.length === 0 ? ['x'] : other })).toThrow(SchemaBindingError);
    }
  });

  test('none, an empty list, null or undefined leave every statement as it was', async () => {
    const plain = recording();
    const withEmpty = recording();
    for (const [pool, options] of [
      [plain.pool, {}],
      [withEmpty.pool, { extensionSchemas: [] }],
    ] as [OrmPool, OrmOptions][]) {
      const orm = ormOf<Record<string, never>>(pool, empty, { schema: 'tenant_a', ...options });
      await orm.query('SELECT 1');
      await orm.transaction(async tx => tx.exec('work'));
    }
    expect(withEmpty.onConnection).toEqual(plain.onConnection);
    expect(plain.onConnection[1]).toBe('SET LOCAL search_path TO "tenant_a"');
    // With no schema they bind nothing, as before.
    for (const extensionSchemas of [[], null, undefined]) {
      const { pool, onPool, onConnection } = recording();
      await ormOf<Record<string, never>>(pool, empty, { extensionSchemas: extensionSchemas as never }).exec('one');
      expect(onPool).toEqual(['one']);
      expect(onConnection).toEqual([]);
    }
  });

  const refused: [string, OrmOptions, SchemaBindingReason][] = [
    ['a name with an upper case letter', { schema: 'tenant_a', extensionSchemas: ['Extensions'] }, 'invalid'],
    ['the empty string', { schema: 'tenant_a', extensionSchemas: [''] }, 'empty'],
    ['a name that would end the statement', { schema: 'tenant_a', extensionSchemas: ['x"; SET search_path TO public; --'] }, 'invalid'],
    ['a catalog schema', { schema: 'tenant_a', extensionSchemas: ['pg_catalog'] }, 'invalid'],
    ['a member that is no name', { schema: 'tenant_a', extensionSchemas: [undefined as never] }, 'missing'],
    ['a name given twice', { schema: 'tenant_a', extensionSchemas: ['extensions', 'public', 'extensions'] }, 'invalid'],
    ['the bound schema itself', { schema: 'tenant_a', extensionSchemas: ['extensions', 'tenant_a'] }, 'invalid'],
    ['what is no list', { schema: 'tenant_a', extensionSchemas: 'extensions' as never }, 'invalid'],
    ['a list with no schema', { extensionSchemas: ['extensions'] }, 'unsupported'],
    ['a list with requireSchema and no schema', { extensionSchemas: ['extensions'], requireSchema: true }, 'unsupported'],
    ['a list with a schema that is undefined', { schema: undefined, extensionSchemas: ['extensions'] }, 'unsupported'],
  ];
  for (const [what, options, reason] of refused) {
    test(`refuse ${what} with SchemaBindingError (${reason}), before any statement`, () => {
      const { pool, statements, connections } = recording();
      let thrown: unknown;
      try {
        ormOf(pool, empty, options);
      } catch (error) {
        thrown = error;
      }
      expect(thrown).toBeInstanceOf(SchemaBindingError);
      expect((thrown as SchemaBindingError).reason).toBe(reason);
      expect(statements()).toBe(0);
      expect(connections()).toBe(0);
      if (options.schema !== undefined) {
        expect(() => schemaPool(pool, options.schema!, { extensionSchemas: options.extensionSchemas })).toThrow(SchemaBindingError);
        expect(statements()).toBe(0);
      }
    });
  }

  test('SQLite has no schemas, so a list of them is refused there too', () => {
    const db = openSqlite(':memory:');
    try {
      expect(() => sqliteOrm(db, { ...empty, dialect: 'sqlite' }, { extensionSchemas: ['extensions'] })).toThrow(SchemaBindingError);
      expect(() => sqliteOrm(db, { ...empty, dialect: 'sqlite' }, { extensionSchemas: [] })).not.toThrow();
    } finally {
      db.close();
    }
  });
});

/** The variable that names a Postgres the test below creates a database of its own on; skipped without it. */
const databaseVariable = 'SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL';
const dsn = process.env[databaseVariable] ?? '';

describe.skipIf(dsn === '')(`extensions in a schema of their own, in a database of the test's own (${databaseVariable})`, () => {
  // A database of its own: public of the shared one holds the extensions already.
  const database = `ts_ext_schemas_${process.pid}_${Date.now().toString(36)}`;
  let admin: pg.Client;
  let setup: pg.Client;
  // One connection, so every call takes the same one.
  let pool: pg.Pool;

  const at = (name: string): string => {
    const url = new URL(dsn);
    url.pathname = `/${name}`;
    return url.toString();
  };

  /** The connection's backend and its search_path, read outside any transaction. */
  async function session(): Promise<{ pid: number; searchPath: string }> {
    const client = await pool.connect();
    try {
      return {
        pid: (await client.query('SELECT pg_backend_pid() AS pid')).rows[0].pid,
        searchPath: (await client.query('SHOW search_path')).rows[0].search_path,
      };
    } finally {
      client.release();
    }
  }

  beforeAll(async () => {
    admin = new pg.Client({ connectionString: dsn });
    await admin.connect();
    await admin.query(`CREATE DATABASE ${database}`);
    setup = new pg.Client({ connectionString: at(database) });
    await setup.connect();
    await setup.query('CREATE SCHEMA extensions');
    for (const extension of ['citext', 'pg_trgm', 'pgcrypto']) await setup.query(`CREATE EXTENSION ${extension} SCHEMA extensions`);
    await setup.query('CREATE SCHEMA app');
    await setup.query('CREATE TABLE app.person (id int PRIMARY KEY, email extensions.citext NOT NULL UNIQUE)');
    await setup.query("INSERT INTO app.person (id, email) VALUES (1, 'Ann@Example.com')");
    pool = new pg.Pool({ connectionString: at(database), max: 1 });
  });

  afterAll(async () => {
    await pool?.end();
    await setup?.end();
    await admin?.query(`DROP DATABASE IF EXISTS ${database} WITH (FORCE)`);
    await admin?.end();
  });

  test('no extension is in public: the database is its own', async () => {
    const { rows } = await setup.query("SELECT extname, extnamespace::regnamespace::text AS schema FROM pg_extension WHERE extname IN ('citext', 'pg_trgm', 'pgcrypto') ORDER BY extname");
    expect(rows).toEqual([
      { extname: 'citext', schema: 'extensions' },
      { extname: 'pg_trgm', schema: 'extensions' },
      { extname: 'pgcrypto', schema: 'extensions' },
    ]);
  });

  test("with the extension schema listed a CITEXT equality matches without case; with the schema alone it compares as text", async () => {
    const before = await session();
    const listed = ormOf<Record<string, never>>(pool, empty, { schema: 'app', extensionSchemas: ['extensions'] });
    const alone = ormOf<Record<string, never>>(pool, empty, { schema: 'app' });
    const find = 'SELECT id FROM person WHERE email = $1';
    expect((await listed.query(find, ['ann@example.com'])).rows).toEqual([{ id: 1 }]);
    expect((await listed.query(find, ['ANN@EXAMPLE.COM'])).rows).toEqual([{ id: 1 }]);
    // The hazard the option closes: no error, and no row.
    expect((await alone.query(find, ['ann@example.com'])).rows).toEqual([]);
    expect((await alone.query(find, ['Ann@Example.com'])).rows).toEqual([{ id: 1 }]);
    // The unique index is citext's either way: a login in another case is the same login.
    await expect(listed.exec("INSERT INTO person (id, email) VALUES (2, 'ANN@example.COM')")).rejects.toThrow(/unique/);
    expect((await listed.query<{ schemas: string[] }>('SELECT current_schemas(false)::text[] AS schemas')).rows[0]!.schemas).toEqual(['app', 'extensions']);
    // The pooled connection is as it was.
    expect(await session()).toEqual(before);
    expect(before.searchPath).not.toContain('extensions');
  });

  test("pg_trgm's and pgcrypto's functions resolve through a raw query with the schema listed, and not without", async () => {
    const before = await session();
    const listed = ormOf<Record<string, never>>(pool, empty, { schema: 'app', extensionSchemas: ['extensions'] });
    const alone = ormOf<Record<string, never>>(pool, empty, { schema: 'app' });
    const { rows } = await listed.query<{ s: number; d: string }>("SELECT similarity('postgres', 'postgis') AS s, encode(digest('a', 'sha256'), 'hex') AS d");
    expect(rows[0]!.s).toBeGreaterThan(0);
    expect(rows[0]!.s).toBeLessThan(1);
    expect(rows[0]!.d).toBe('ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb');
    await expect(alone.query("SELECT similarity('postgres', 'postgis') AS s")).rejects.toThrow(/does not exist/);
    // A transaction of its own, and its savepoint, keep the longer path.
    await listed.transaction(async tx => {
      await tx.transaction(async inner => {
        expect((await inner.query<{ schemas: string[] }>('SELECT current_schemas(false)::text[] AS schemas')).rows[0]!.schemas).toEqual(['app', 'extensions']);
      });
    });
    // A pool schemaPool bound with the list sets it too.
    const bound = schemaPool(pool, 'app', { extensionSchemas: ['extensions'] });
    expect((await bound.query({ text: 'SELECT id FROM person WHERE email = $1', values: ['ANN@example.com'] })).rows).toEqual([{ id: 1 }]);
    expect(await session()).toEqual(before);
  });
});
