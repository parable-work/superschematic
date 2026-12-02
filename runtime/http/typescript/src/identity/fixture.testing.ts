// What the identity tests share: the fixture's descriptor and DDL
// (runtime/http/testdata/identity, fixture-user-model-db), and the
// databases a store test runs on: SQLite through node:sqlite and through
// bun:sqlite always, and over the SqlDatabase of a file a server's
// repositories share (D116), and Postgres when
// SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL names one, each test in a schema
// of its own. tsconfig.json leaves it out of the build.
import { Database as BunDatabase } from 'bun:sqlite';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { DatabaseSync } from 'node:sqlite';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import pg from 'pg';
import { openSqlite, sqliteDatabaseOf } from '../sqlite';
import type { SqlDatabase, SqlPreparedStatement, SqlValue } from '../d1';
import {
  bunSqlite,
  d1IdentityStore,
  nodeSqlite,
  postgresIdentityStore,
  sqlDatabaseIdentityStore,
  sqliteIdentityStore,
  type SqlIdentityStore,
  type SqliteClient,
  type SqliteModuleDatabase,
} from './index';

const fixtureDir = new URL('../../../testdata/identity/', import.meta.url);

/**
 * The fixture's identity descriptor, as JSON text. A fixture written before
 * the descriptor named user.nameScalar and role.keyScalar gets the fixture
 * schema's types for them (its display name is an Identity.Name, its role
 * key an Identity.UUID); one that names them is read as it is.
 */
export const descriptorJSON = (() => {
  const d = JSON.parse(readFileSync(new URL('fixture-user-model-db.json', fixtureDir), 'utf8')) as Record<string, any>;
  d.user.nameScalar ??= 'Identity.Name';
  if (d.role) d.role.keyScalar ??= 'Identity.UUID';
  return JSON.stringify(d, null, 2);
})();
export const sqliteDDL = readFileSync(new URL('sqlite/create.sql', fixtureDir), 'utf8');
export const postgresDDL = readFileSync(new URL('create.sql', fixtureDir), 'utf8');

/** The variable that names the Postgres the tests also run against. */
export const postgresURLEnv = 'SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL';
export const postgresURL = process.env[postgresURLEnv] ?? '';

/** The fixture's descriptor, edited by edit. */
export function descriptorWith(edit: (d: Record<string, any>) => void): string {
  const d = JSON.parse(descriptorJSON) as Record<string, any>;
  edit(d);
  return JSON.stringify(d);
}

/** A database holding the fixture's tables. */
export interface TestDatabase {
  readonly name: 'node:sqlite' | 'bun:sqlite' | 'SqlDatabase' | 'D1' | 'postgres';
  /** A store over the database, from the fixture's descriptor or another. */
  store(descriptor?: string): SqlIdentityStore;
  /** Runs a statement written with ? placeholders and returns its rows. */
  query(sql: string, params?: string[]): Promise<Record<string, unknown>[]>;
  close(): Promise<void>;
}

/** The ways a test opens a database. */
export interface DatabaseKind {
  readonly name: TestDatabase['name'];
  open(ddl?: string): Promise<TestDatabase>;
}

function sqliteDatabase(name: 'node:sqlite' | 'bun:sqlite', db: SqliteModuleDatabase & { close(): void }, client: SqliteClient, ddl: string): TestDatabase {
  client.exec('PRAGMA foreign_keys = ON');
  client.exec(ddl);
  return {
    name,
    store: descriptor => sqliteIdentityStore(client, descriptor ?? descriptorJSON),
    query: async (sql, params = []) => client.all(sql, params),
    close: async () => db.close(),
  };
}

let schemas = 0;

async function postgresDatabase(ddl: string): Promise<TestDatabase & { pool: pg.Pool }> {
  const admin = new pg.Client({ connectionString: postgresURL });
  await admin.connect();
  // An extension's name is unique in the database, so create the DDL's
  // extensions once in public, where every schema's search path finds them.
  for (const extension of ['pgcrypto', 'citext']) {
    try {
      await admin.query(`CREATE EXTENSION IF NOT EXISTS ${extension} SCHEMA public`);
    } catch (error) {
      if ((error as { code?: string }).code !== '23505') throw error;
    }
  }
  const schema = `identity_ts_${process.pid}_${Date.now()}_${schemas++}`;
  await admin.query(`CREATE SCHEMA ${schema}`);
  const pool = new pg.Pool({ connectionString: postgresURL, options: `-c search_path=${schema},public` });
  await pool.query(ddl);
  return {
    name: 'postgres',
    pool,
    store: descriptor => postgresIdentityStore(pool, descriptor ?? descriptorJSON),
    async query(sql, params = []) {
      let n = 0;
      return (await pool.query(sql.replace(/\?/gu, () => `$${++n}`), params)).rows;
    },
    async close() {
      await pool.end();
      await admin.query(`DROP SCHEMA ${schema} CASCADE`);
      await admin.end();
    },
  };
}

/** A SQLite file through openSqlite, the SqlDatabase a server's repositories run on, ddl applied. */
function sqlDatabase(ddl: string): TestDatabase {
  const dir = mkdtempSync(join(tmpdir(), 'identity-sqldatabase-'));
  const file = join(dir, 'users.db');
  const raw = new BunDatabase(file, { create: true });
  raw.exec(ddl);
  raw.close();
  const db = openSqlite(file);
  return {
    name: 'SqlDatabase',
    store: descriptor => sqlDatabaseIdentityStore(db, descriptor ?? descriptorJSON),
    query: async (sql, params = []) => (await db.prepare(sql).bind(...params).all()).results,
    close: async () => {
      db.close();
      rmSync(dir, { recursive: true, force: true });
    },
  };
}

const TX_CONTROL = /^\s*(BEGIN|COMMIT|END|ROLLBACK|SAVEPOINT|RELEASE)\b/iu;

/**
 * An in-memory SqlDatabase that mimics Cloudflare D1's constraints over
 * bun:sqlite: rejects any BEGIN/COMMIT/ROLLBACK/SAVEPOINT/RELEASE in prepare
 * or exec, runs batch(...) atomically in one SQLite transaction, and has no
 * beginsTransactions marker. An optional fail hook can reject a specific SQL
 * statement inside single queries or batches to verify atomic rollback.
 */
export function openMockD1(
  ddl: string,
  options: { readonly failOn?: (sql: string) => Error | undefined } = {}
): { readonly db: SqlDatabase; readonly raw: BunDatabase; close(): void } {
  const raw = new BunDatabase(':memory:');
  raw.exec('PRAGMA foreign_keys = ON');
  raw.exec(ddl);
  const inner = sqliteDatabaseOf(
    {
      prepare: sql => raw.prepare(sql),
      exec: sql => raw.run(sql),
      close: () => raw.close(),
      get inTransaction() {
        return raw.inTransaction;
      },
    },
    ':d1-memory:'
  );
  const checkSql = (sql: string): void => {
    if (TX_CONTROL.test(sql)) {
      throw new Error(`D1_ERROR: transactions are not supported (${sql.trim()})`);
    }
    const injected = options.failOn?.(sql);
    if (injected) throw injected;
  };
  const wrapStmt = (stmt: SqlPreparedStatement, sql: string): SqlPreparedStatement & { readonly __inner: SqlPreparedStatement; readonly __sql: string } => ({
    __inner: stmt,
    __sql: sql,
    bind: (...values: SqlValue[]) => wrapStmt(stmt.bind(...values), sql),
    first: ((column?: string) => {
      checkSql(sql);
      return column === undefined ? stmt.first() : stmt.first(column);
    }) as SqlPreparedStatement['first'],
    all: async () => {
      checkSql(sql);
      return stmt.all();
    },
    run: async () => {
      checkSql(sql);
      return stmt.run();
    },
    raw: ((opts?: { readonly columnNames?: boolean }) => {
      checkSql(sql);
      return stmt.raw(opts as { readonly columnNames: true });
    }) as SqlPreparedStatement['raw'],
  });
  const db: SqlDatabase = {
    prepare(sql: string) {
      if (TX_CONTROL.test(sql)) {
        throw new Error(`D1_ERROR: transactions are not supported (${sql.trim()})`);
      }
      return wrapStmt(inner.prepare(sql), sql);
    },
    async batch<T = Record<string, unknown>>(statements: readonly SqlPreparedStatement[]) {
      const wrapped = statements as readonly (SqlPreparedStatement & { readonly __inner: SqlPreparedStatement; readonly __sql: string })[];
      for (const s of wrapped) {
        if (TX_CONTROL.test(s.__sql)) {
          throw new Error(`D1_ERROR: transactions are not supported (${s.__sql.trim()})`);
        }
      }
      if (!options.failOn) {
        return inner.batch<T>(wrapped.map(s => s.__inner));
      }
      // Execute inside one atomic SQLite transaction so an injected failure
      // partway through rolls back earlier statements, as D1 does.
      raw.exec('BEGIN IMMEDIATE');
      try {
        const out = [];
        for (const s of wrapped) {
          const injected = options.failOn(s.__sql);
          if (injected) throw injected;
          out.push(await s.__inner.all<T>());
        }
        raw.exec('COMMIT');
        return out;
      } catch (error) {
        if (raw.inTransaction) raw.exec('ROLLBACK');
        throw error;
      }
    },
    async exec(sql: string) {
      for (const line of sql.split('\n')) {
        if (TX_CONTROL.test(line)) {
          throw new Error(`D1_ERROR: transactions are not supported (${line.trim()})`);
        }
      }
      return inner.exec(sql);
    },
  };
  return { db, raw, close: () => inner.close() };
}

/** A mock Cloudflare D1 database (no interactive transactions, atomic batch), ddl applied. */
function d1Database(ddl: string): TestDatabase {
  const mock = openMockD1(ddl);
  return {
    name: 'D1',
    store: descriptor => d1IdentityStore(mock.db, descriptor ?? descriptorJSON),
    query: async (sql, params = []) => (await mock.db.prepare(sql).bind(...params).all()).results,
    close: async () => mock.close(),
  };
}

/** node:sqlite, bun:sqlite, a file's SqlDatabase, mock D1 and, when postgresURLEnv names one, Postgres. */
export const databaseKinds: DatabaseKind[] = [
  {
    name: 'node:sqlite',
    async open(ddl = sqliteDDL) {
      const db = new DatabaseSync(':memory:');
      return sqliteDatabase('node:sqlite', db, nodeSqlite(db), ddl);
    },
  },
  {
    name: 'bun:sqlite',
    async open(ddl = sqliteDDL) {
      const db = new BunDatabase(':memory:');
      return sqliteDatabase('bun:sqlite', db as unknown as SqliteModuleDatabase & { close(): void }, bunSqlite(db as unknown as SqliteModuleDatabase), ddl);
    },
  },
  { name: 'SqlDatabase', open: async (ddl = sqliteDDL) => sqlDatabase(ddl) },
  { name: 'D1', open: async (ddl = sqliteDDL) => d1Database(ddl) },
  ...(postgresURL !== '' ? [{ name: 'postgres' as const, open: (ddl = postgresDDL) => postgresDatabase(ddl) }] : []),
];

/** A fixed instant plus ms milliseconds, as both dialects keep it. */
export function at(ms = 0): Date {
  return new Date(Date.UTC(2026, 9, 8, 12, 0, 0) + ms);
}

export const SECOND = 1000;
export const MINUTE = 60 * SECOND;
export const HOUR = 60 * MINUTE;
