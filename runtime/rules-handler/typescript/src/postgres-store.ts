// Development mode's store in a Postgres schema (D117, #590): the tables and
// the statements superschematic-rules-dev's PgStore keeps
// (runtime/engine/rust/rules-dev/src/pg.rs over src/layout.rs), so a schema
// one host wrote the other reads and writes on. It takes any connection
// whose query resolves to its rows and the rows it changed: pg's Client, or
// a PoolClient held for the store's life (./postgres opens one). This file
// imports nothing, so the entry that does (./postgres) is the only one
// that names pg.
//
// Each request runs in one transaction that takes the schema's advisory
// lock first, under the key PgStore takes, so it holds the store's one
// writer from its start against this host and the Rust one alike. A unit
// applies in a savepoint, whole or not at all. Rows and sub-table rows read
// in their keys' order by code point (COLLATE "C"), as SQLite's do. A read
// answers with the JSON text the columns hold, spliced into its answer as
// it is (RawJson).

import type { Layout } from './contract.js';
import { refusalOf, RefusalError, type AsyncStore } from './host.js';
import { JSON_CODEC, type Codec } from './json.js';
import { createSubTable, SqlStore, type SqlSteps } from './sql-store.js';
import { drive } from './steps.js';
import { LAYOUT_VERSION } from './store.js';

/** What a query resolves to: its rows, each by column, and how many rows it changed. */
export interface PostgresResult {
  rows: Record<string, unknown>[];
  rowCount: number | null;
}

/** A Postgres connection: pg's Client, or a PoolClient the store holds for its life. */
export interface PostgresConnection {
  /** Runs a statement; without values, statements separated by semicolons (the simple protocol). */
  query(text: string, values?: unknown[]): Promise<PostgresResult>;
  /** Closes the connection, when the store owns it. */
  end?(): Promise<void>;
}

/** Whether a name may be a schema's: a letter or _, then letters, digits and _, at most 63 bytes, as PgStore's is_identifier. */
function isIdentifier(name: string): boolean {
  return name.length <= 63 && /^[A-Za-z_][A-Za-z0-9_]*$/.test(name);
}

// A store failure as the request's refusal, internal as PgStore's are.
function failed(error: unknown): RefusalError {
  if (error instanceof RefusalError) {
    return error;
  }
  const message = error instanceof Error ? error.message : String(error);
  return new RefusalError(refusalOf('internal', `the development store failed: ${message}`));
}

/** The development layout in a schema of a Postgres database. */
export class PostgresStore extends SqlStore<'async'> implements AsyncStore {
  /** The connection, for a test's or an operator's own SQL. */
  readonly connection: PostgresConnection;
  /** The schema the tables are in. */
  readonly schema: string;
  readonly #t: (table: string) => string;
  #open = false;

  /**
   * The store in a schema of the database a connection reaches, its schema
   * and tables created when they are not there, for the behaviors the
   * handler's layout declares (HandlerModule.layout).
   */
  static async open(connection: PostgresConnection, schema: string, layout: Layout, codec: Codec = JSON_CODEC): Promise<PostgresStore> {
    const store = new PostgresStore(connection, schema, layout, codec);
    try {
      await connection.query(`CREATE SCHEMA IF NOT EXISTS "${schema}";\n${store.#createTables()}`);
      await connection.query(`INSERT INTO ${store.#t('dev_meta')} (key, value) VALUES ('layout', $1) ON CONFLICT (key) DO NOTHING`, [LAYOUT_VERSION]);
      for (const table of store.subTableNames()) {
        await connection.query(createSubTable(table));
      }
    } catch (error) {
      throw failed(error);
    }
    return store;
  }

  private constructor(connection: PostgresConnection, schema: string, layout: Layout, codec: Codec) {
    if (!isIdentifier(schema)) {
      throw new RefusalError(refusalOf('invalid_argument', `"${schema}" is no schema name: a letter or _, then letters, digits and _`));
    }
    const table = (name: string) => `"${schema}".${name}`;
    super(layout, codec, {
      table,
      bind: position => `$${position}`,
      collation: ' COLLATE "C"',
      failed,
      rollbackOnStatementError: false,
      rollback: 'ROLLBACK TO SAVEPOINT dev_unit; RELEASE SAVEPOINT dev_unit',
      release: 'RELEASE SAVEPOINT dev_unit',
    });
    this.connection = connection;
    this.schema = schema;
    this.#t = table;
  }

  // The DDL of the fixed tables, Layout::create_tables with Postgres's
  // BIGINT and BIGSERIAL.
  #createTables(): string {
    return `CREATE TABLE IF NOT EXISTS ${this.#t('dev_meta')} (key TEXT PRIMARY KEY, value TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS ${this.#t('dev_schema_versions')} (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, version BIGINT NOT NULL, document TEXT NOT NULL,
               PRIMARY KEY (namespace, schema, version));
             CREATE TABLE IF NOT EXISTS ${this.#t('dev_schema_drafts')} (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, document TEXT NOT NULL,
               PRIMARY KEY (namespace, schema));
             CREATE TABLE IF NOT EXISTS ${this.#t('dev_instances')} (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL, version BIGINT NOT NULL,
               data TEXT NOT NULL, owned TEXT NOT NULL,
               PRIMARY KEY (namespace, schema, id));
             CREATE TABLE IF NOT EXISTS ${this.#t('dev_deadlines')} (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL, use_id TEXT NOT NULL, name TEXT NOT NULL,
               at BIGINT NOT NULL, due BIGINT NOT NULL, payload TEXT NOT NULL,
               PRIMARY KEY (namespace, schema, id, use_id, name));
             CREATE INDEX IF NOT EXISTS dev_deadlines_due ON ${this.#t('dev_deadlines')} (namespace, due);
             CREATE TABLE IF NOT EXISTS ${this.#t('dev_events')} (
               seq BIGSERIAL PRIMARY KEY, namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL,
               use_id TEXT NOT NULL, kind TEXT NOT NULL, at BIGINT NOT NULL, payload TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS ${this.#t('dev_changes')} (
               seq BIGSERIAL PRIMARY KEY, namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL,
               change TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS ${this.#t('dev_shared')} (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, use_id TEXT NOT NULL, tbl TEXT NOT NULL, key TEXT NOT NULL,
               data TEXT NOT NULL, version BIGINT NOT NULL,
               PRIMARY KEY (namespace, schema, use_id, tbl, key));`;
  }

  /** Every table but dev_meta, as a statement names it, PgStore's tables(). */
  #tables(): string[] {
    return [
      ...['dev_schema_versions', 'dev_schema_drafts', 'dev_instances', 'dev_deadlines', 'dev_events', 'dev_changes', 'dev_shared'].map(table => this.#t(table)),
      ...this.subTableNames(),
    ];
  }

  /** Deletes every row of every table of the store: a fresh store in a schema that held one. */
  async clear(): Promise<void> {
    try {
      await this.connection.query(`TRUNCATE ${this.#tables().join(', ')}`);
    } catch (error) {
      throw failed(error);
    }
  }

  /** Drops the store's schema and everything in it. */
  async dropSchema(): Promise<void> {
    try {
      await this.connection.query(`DROP SCHEMA IF EXISTS "${this.schema}" CASCADE`);
    } catch (error) {
      throw failed(error);
    }
  }

  /** Closes the connection, when it can be closed. */
  async close(): Promise<void> {
    await this.connection.end?.();
  }

  protected execute<T>(steps: SqlSteps<T>): Promise<T> {
    return drive(steps, async command => {
      if (command.kind === 'exec') {
        // Use pg's simple protocol for the two statements that undo a unit.
        await this.connection.query(command.sql);
        return;
      }
      const result = await this.connection.query(command.sql, command.params);
      switch (command.kind) {
        case 'all': return result.rows;
        case 'get': return result.rows[0];
        case 'run': return result.rowCount ?? 0;
      }
    });
  }

  async begin(): Promise<void> {
    try {
      await this.connection.query('BEGIN');
      this.#open = true;
      // PgStore's key, so the Rust host and this one wait on each other.
      await this.connection.query('SELECT pg_advisory_xact_lock(hashtextextended($1, 0))', [`superschematic-dev:${this.schema}`]);
    } catch (error) {
      throw failed(error);
    }
  }

  async commit(): Promise<void> {
    this.#open = false;
    try {
      await this.connection.query('COMMIT');
    } catch (error) {
      throw failed(error);
    }
  }

  async rollback(): Promise<void> {
    if (!this.#open) return;
    this.#open = false;
    try {
      await this.connection.query('ROLLBACK');
    } catch (error) {
      throw failed(error);
    }
  }
}
