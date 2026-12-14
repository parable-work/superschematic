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

import type { DueDeadline, Layout, QueuedChange, QueuedEvent, StoreRead, StoreWrite, Unit } from './contract.js';
import { refusalOf, RefusalError, type AsyncStore } from './host.js';
import { encode, JSON_CODEC, raw, RawJson, type Codec } from './json.js';
import { byCodePoint, LAYOUT_VERSION, Moved } from './store.js';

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

type Row = Record<string, unknown>;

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

// A whole number column: pg reads a BIGINT as its text.
function int(value: unknown): number {
  return Number(value);
}

/** A sub-table's or a shared table's row with a change's values merged into it: a null removes a value. */
function merged(data: Record<string, unknown>, values: Record<string, unknown>): Record<string, unknown> {
  for (const [name, value] of Object.entries(values)) {
    if (value === null) delete data[name];
    else data[name] = value;
  }
  return data;
}

/** The development layout in a schema of a Postgres database. */
export class PostgresStore implements AsyncStore {
  /** The connection, for a test's or an operator's own SQL. */
  readonly connection: PostgresConnection;
  /** The schema the tables are in. */
  readonly schema: string;
  readonly #codec: Codec;
  /** A table's name as a statement names it: "<schema>".<table>. */
  readonly #prefix: string;
  /** The behaviors whose shared sub-tables the store holds, by name: each one's table, quoted as a statement names it. */
  readonly #subTables = new Map<string, string>();
  #namespace = 'default';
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
      for (const table of store.#subTables.values()) {
        await connection.query(
          `CREATE TABLE IF NOT EXISTS ${table} (
                   namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL, use_id TEXT NOT NULL, tbl TEXT NOT NULL,
                   key TEXT NOT NULL, data TEXT NOT NULL,
                   PRIMARY KEY (namespace, schema, id, use_id, tbl, key));`,
        );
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
    this.connection = connection;
    this.schema = schema;
    this.#codec = codec;
    this.#prefix = `"${schema}".`;
    // Sorted by name, as Layout::new's BTreeMap holds them.
    for (const behavior of [...layout.behaviors].sort((a, b) => byCodePoint(a.name, b.name))) {
      if (!behavior.rowTables) continue;
      this.#subTables.set(behavior.name, `${this.#prefix}"dev_sub_${behavior.storageKey}"`);
    }
  }

  #t(table: string): string {
    return `${this.#prefix}${table}`;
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
      ...this.#subTables.values(),
    ];
  }

  /** The active namespace this store reads and writes. */
  namespace(): string {
    return this.#namespace;
  }

  /** Selects the active namespace for subsequent reads, writes, and queue queries. */
  setNamespace(namespace: string): void {
    this.#namespace = namespace === '' ? 'default' : namespace;
  }

  /** Every namespace holding state in this schema, sorted. */
  async namespaces(): Promise<string[]> {
    try {
      const seen = new Set<string>([this.#namespace]);
      const rows = await this.#all(
        `SELECT namespace FROM ${this.#t('dev_schema_versions')}
         UNION SELECT namespace FROM ${this.#t('dev_schema_drafts')}
         UNION SELECT namespace FROM ${this.#t('dev_instances')}
         UNION SELECT namespace FROM ${this.#t('dev_deadlines')}
         UNION SELECT namespace FROM ${this.#t('dev_events')}
         UNION SELECT namespace FROM ${this.#t('dev_changes')}
         UNION SELECT namespace FROM ${this.#t('dev_shared')}`,
      );
      for (const row of rows) {
        seen.add(String(row.namespace));
      }
      return [...seen].sort(byCodePoint);
    } catch (error) {
      throw failed(error);
    }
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

  async #all(sql: string, ...params: unknown[]): Promise<Row[]> {
    return (await this.connection.query(sql, params)).rows;
  }

  async #get(sql: string, ...params: unknown[]): Promise<Row | undefined> {
    return (await this.#all(sql, ...params))[0];
  }

  async #run(sql: string, ...params: unknown[]): Promise<number> {
    return (await this.connection.query(sql, params)).rowCount ?? 0;
  }

  // one runs a write and holds it to change one row.
  async #one(sql: string, ...params: unknown[]): Promise<void> {
    if ((await this.#run(sql, ...params)) !== 1) {
      throw new Moved();
    }
  }

  #text(value: unknown): string {
    return encode(value, this.#codec);
  }

  #subTable(behavior: string): string {
    const table = this.#subTables.get(behavior);
    if (table === undefined) {
      throw new RefusalError(refusalOf('internal', `the development store keeps no sub-table of ${behavior}, which declares none`));
    }
    return table;
  }

  #rowJson(id: string, row: Row): string {
    return `{"id":${JSON.stringify(id)},"version":${int(row.version)},"data":${String(row.data)},"owned":${String(row.owned)}}`;
  }

  async #row(type: string, id: string): Promise<string | undefined> {
    const row = await this.#get(`SELECT version, data, owned FROM ${this.#t('dev_instances')} WHERE namespace = $1 AND schema = $2 AND id = $3`, this.#namespace, type, id);
    return row === undefined ? undefined : this.#rowJson(id, row);
  }

  async #rows(type: string): Promise<string[]> {
    const rows = await this.#all(`SELECT id, version, data, owned FROM ${this.#t('dev_instances')} WHERE namespace = $1 AND schema = $2 ORDER BY id COLLATE "C"`, this.#namespace, type);
    return rows.map(row => this.#rowJson(String(row.id), row));
  }

  async #subRowsText(type: string, id: string, useId: string, table: string): Promise<{ key: string; text: string }[]> {
    const out: { key: string; text: string }[] = [];
    for (const subTable of this.#subTables.values()) {
      for (const row of await this.#all(`SELECT key, data FROM ${subTable} WHERE namespace = $1 AND schema = $2 AND id = $3 AND use_id = $4 AND tbl = $5`, this.#namespace, type, id, useId, table)) {
        const key = String(row.key);
        out.push({ key, text: `{"key":${JSON.stringify(key)},"values":${String(row.data)}}` });
      }
    }
    return out.sort((a, b) => byCodePoint(a.key, b.key));
  }

  async #tableSubRowsText(type: string, useId: string, table: string): Promise<string[]> {
    const out: { id: string; key: string; text: string }[] = [];
    for (const subTable of this.#subTables.values()) {
      for (const row of await this.#all(`SELECT id, key, data FROM ${subTable} WHERE namespace = $1 AND schema = $2 AND use_id = $3 AND tbl = $4`, this.#namespace, type, useId, table)) {
        const id = String(row.id);
        const key = String(row.key);
        out.push({ id, key, text: `{"id":${JSON.stringify(id)},"row":{"key":${JSON.stringify(key)},"values":${String(row.data)}}}` });
      }
    }
    return out.sort((a, b) => byCodePoint(a.id, b.id) || byCodePoint(a.key, b.key)).map(entry => entry.text);
  }

  // The values of a shared table's row with its version, a null among them
  // left out, as SharedRow::new reads them.
  async #shared(type: string, useId: string, table: string, key: string): Promise<{ values: Record<string, unknown>; version: number } | undefined> {
    const row = await this.#get(
      `SELECT data, version FROM ${this.#t('dev_shared')} WHERE namespace = $1 AND schema = $2 AND use_id = $3 AND tbl = $4 AND key = $5`,
      this.#namespace,
      type,
      useId,
      table,
      key,
    );
    if (row === undefined) return undefined;
    const values = this.#codec.parse(String(row.data)) as Record<string, unknown>;
    for (const [name, value] of Object.entries(values)) {
      if (value === null) delete values[name];
    }
    return { values, version: int(row.version) };
  }

  /** A row's rows of one use's sub-table, in key order. */
  async subRows(type: string, id: string, useId: string, table: string): Promise<{ key: string; values: Record<string, unknown> }[]> {
    return (await this.#subRowsText(type, id, useId, table)).map(entry => this.#codec.parse(entry.text) as { key: string; values: Record<string, unknown> });
  }

  /** The row of a key of a use's shared table, with its version. */
  async sharedRow(type: string, useId: string, table: string, key: string): Promise<{ key: string; values: Record<string, unknown>; version: number } | undefined> {
    const held = await this.#shared(type, useId, table, key);
    return held === undefined ? undefined : { key, ...held };
  }

  /** A row's armed deadlines: each its use, name, time and payload, by use and name. */
  async armed(type: string, id: string): Promise<{ useId: string; name: string; at: number; payload: unknown }[]> {
    const rows = await this.#all(
      `SELECT use_id, name, at, payload FROM ${this.#t('dev_deadlines')} WHERE namespace = $1 AND schema = $2 AND id = $3 ORDER BY use_id COLLATE "C", name COLLATE "C"`,
      this.#namespace,
      type,
      id,
    );
    return rows.map(row => ({ useId: String(row.use_id), name: String(row.name), at: int(row.at), payload: this.#codec.parse(String(row.payload)) }));
  }

  async due(now: number): Promise<DueDeadline[]> {
    try {
      const rows = await this.#all(
        `SELECT schema, id, use_id, name, at, payload FROM ${this.#t('dev_deadlines')} WHERE namespace = $1 AND due <= $2
         ORDER BY due, schema COLLATE "C", id COLLATE "C", use_id COLLATE "C", name COLLATE "C"`,
        this.#namespace,
        now,
      );
      return rows.map(row => ({
        type: String(row.schema),
        id: String(row.id),
        useId: String(row.use_id),
        name: String(row.name),
        at: int(row.at),
        payload: raw(String(row.payload)),
      }));
    } catch (error) {
      throw failed(error);
    }
  }

  async queued(): Promise<QueuedChange[]> {
    try {
      const rows = await this.#all(`SELECT seq, schema, id, change FROM ${this.#t('dev_changes')} WHERE namespace = $1 ORDER BY seq`, this.#namespace);
      return rows.map(row => ({ seq: int(row.seq), type: String(row.schema), id: String(row.id), change: raw(String(row.change)) }));
    } catch (error) {
      throw failed(error);
    }
  }

  async events(after: number): Promise<QueuedEvent[]> {
    try {
      const rows = await this.#all(
        `SELECT seq, schema, id, use_id, kind, at, payload FROM ${this.#t('dev_events')} WHERE namespace = $1 AND seq > $2 ORDER BY seq`,
        this.#namespace,
        after,
      );
      return rows.map(row => ({
        seq: int(row.seq),
        type: String(row.schema),
        id: String(row.id),
        useId: String(row.use_id),
        kind: String(row.kind),
        at: int(row.at),
        payload: raw(String(row.payload)),
      }));
    } catch (error) {
      throw failed(error);
    }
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

  async read(read: StoreRead): Promise<RawJson> {
    try {
      return raw(await this.#read(read));
    } catch (error) {
      throw failed(error);
    }
  }

  async #read(read: StoreRead): Promise<string> {
    switch (read.kind) {
      case 'live': {
        const versions = this.#t('dev_schema_versions');
        const rows = await this.#all(
          `SELECT schema, version, document FROM ${versions} AS v
                     WHERE namespace = $1
                       AND version = (SELECT MAX(version) FROM ${versions} WHERE namespace = $1 AND schema = v.schema)
                     ORDER BY schema COLLATE "C"`,
          this.#namespace,
        );
        return `{"live":[${rows.map(row => `{"type":${JSON.stringify(String(row.schema))},"version":${int(row.version)},"document":${String(row.document)}}`).join(',')}]}`;
      }
      case 'draft': {
        const row = await this.#get(`SELECT document FROM ${this.#t('dev_schema_drafts')} WHERE namespace = $1 AND schema = $2`, this.#namespace, read.type);
        return row === undefined ? '{"draft":null}' : `{"draft":{"type":${JSON.stringify(read.type)},"document":${String(row.document)}}}`;
      }
      case 'row':
        return `{"row":${(await this.#row(read.type, read.id)) ?? 'null'}}`;
      case 'rows':
        return `{"rows":[${(await this.#rows(read.type)).join(',')}]}`;
      case 'subRows':
        return `{"subRows":[${(await this.#subRowsText(read.type, read.id, read.useId, read.table)).map(entry => entry.text).join(',')}]}`;
      case 'tableSubRows':
        return `{"tableSubRows":[${(await this.#tableSubRowsText(read.type, read.useId, read.table)).join(',')}]}`;
      case 'sharedRow': {
        const held = await this.#shared(read.type, read.useId, read.table, read.key);
        return held === undefined ? '{"sharedRow":null}' : `{"sharedRow":${this.#text({ key: read.key, values: held.values, version: held.version })}}`;
      }
      case 'armed': {
        const row = await this.#get(
          `SELECT at, payload FROM ${this.#t('dev_deadlines')} WHERE namespace = $1 AND schema = $2 AND id = $3 AND use_id = $4 AND name = $5`,
          this.#namespace,
          read.type,
          read.id,
          read.useId,
          read.name,
        );
        return row === undefined ? '{"armed":null}' : `{"armed":{"at":${int(row.at)},"payload":${String(row.payload)}}}`;
      }
      default:
        throw new RefusalError(refusalOf('internal', `the development store answers no read of this kind: ${JSON.stringify(read)}`));
    }
  }

  async apply(unit: Unit): Promise<boolean> {
    try {
      await this.connection.query('SAVEPOINT dev_unit');
    } catch (error) {
      throw failed(error);
    }
    try {
      for (const write of unit.writes) {
        await this.#apply(write);
      }
    } catch (error) {
      if (!(error instanceof Moved) && !(error instanceof RefusalError)) {
        // A failed statement aborts the transaction; the host rolls it back.
        throw failed(error);
      }
      try {
        await this.connection.query('ROLLBACK TO SAVEPOINT dev_unit; RELEASE SAVEPOINT dev_unit');
      } catch (undo) {
        throw failed(undo);
      }
      if (error instanceof Moved) {
        return false;
      }
      throw error;
    }
    try {
      await this.connection.query('RELEASE SAVEPOINT dev_unit');
    } catch (error) {
      throw failed(error);
    }
    return true;
  }

  async #dropRow(type: string, id: string): Promise<void> {
    for (const subTable of this.#subTables.values()) {
      await this.#run(`DELETE FROM ${subTable} WHERE namespace = $1 AND schema = $2 AND id = $3`, this.#namespace, type, id);
    }
    await this.#run(`DELETE FROM ${this.#t('dev_deadlines')} WHERE namespace = $1 AND schema = $2 AND id = $3`, this.#namespace, type, id);
  }

  async #apply(write: StoreWrite): Promise<void> {
    const ns = this.#namespace;
    const instances = this.#t('dev_instances');
    const deadlines = this.#t('dev_deadlines');
    const shared = this.#t('dev_shared');
    switch (write.write) {
      case 'putDraft':
        await this.#run(
          `INSERT INTO ${this.#t('dev_schema_drafts')} (namespace, schema, document) VALUES ($1, $2, $3)
                     ON CONFLICT (namespace, schema) DO UPDATE SET document = excluded.document`,
          ns,
          write.type,
          this.#text(write.document),
        );
        return;
      case 'putVersion': {
        const versions = this.#t('dev_schema_versions');
        const live = int((await this.#get(`SELECT COALESCE(MAX(version), 0) AS live FROM ${versions} WHERE namespace = $1 AND schema = $2`, ns, write.type))?.live ?? 0);
        if (live !== write.version - 1) {
          throw new Moved();
        }
        await this.#run(`INSERT INTO ${versions} (namespace, schema, version, document) VALUES ($1, $2, $3, $4)`, ns, write.type, write.version, this.#text(write.document));
        await this.#run(`DELETE FROM ${this.#t('dev_schema_drafts')} WHERE namespace = $1 AND schema = $2`, ns, write.type);
        return;
      }
      case 'insert': {
        if ((await this.#get(`SELECT 1 AS held FROM ${instances} WHERE namespace = $1 AND schema = $2 AND id = $3`, ns, write.type, write.id)) !== undefined) {
          throw new RefusalError(refusalOf('conflict', `${write.type} ${write.id} already exists`));
        }
        await this.#run(`INSERT INTO ${instances} (namespace, schema, id, version, data, owned) VALUES ($1, $2, $3, 1, $4, $5)`, ns, write.type, write.id, this.#text(write.data), this.#text(write.owned));
        return;
      }
      case 'update':
        await this.#one(
          `UPDATE ${instances} SET data = $1, owned = $2, version = version + 1
                     WHERE namespace = $3 AND schema = $4 AND id = $5 AND version = $6`,
          this.#text(write.data),
          this.#text(write.owned),
          ns,
          write.type,
          write.id,
          write.expected,
        );
        return;
      case 'rewrite':
        await this.#one(`UPDATE ${instances} SET data = $1, owned = $2 WHERE namespace = $3 AND schema = $4 AND id = $5`, this.#text(write.data), this.#text(write.owned), ns, write.type, write.id);
        return;
      case 'delete':
        if (write.expected !== undefined && write.expected !== null) {
          await this.#one(`DELETE FROM ${instances} WHERE namespace = $1 AND schema = $2 AND id = $3 AND version = $4`, ns, write.type, write.id, write.expected);
        } else {
          await this.#one(`DELETE FROM ${instances} WHERE namespace = $1 AND schema = $2 AND id = $3`, ns, write.type, write.id);
        }
        await this.#dropRow(write.type, write.id);
        return;
      case 'gone':
        if ((await this.#row(write.type, write.id)) === undefined) {
          await this.#dropRow(write.type, write.id);
        }
        return;
      case 'subRow': {
        const subTable = this.#subTable(write.behavior);
        const change = write.change;
        switch (change.kind) {
          case 'insert': {
            const values: Record<string, unknown> = {};
            for (const [name, value] of Object.entries(change.values)) {
              if (value !== null) values[name] = value;
            }
            await this.#one(
              `INSERT INTO ${subTable} (namespace, schema, id, use_id, tbl, key, data)
                                 VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`,
              ns,
              write.type,
              write.id,
              write.useId,
              write.table,
              write.key,
              this.#text(values),
            );
            return;
          }
          case 'update': {
            const held = await this.#get(
              `SELECT data FROM ${subTable} WHERE namespace = $1 AND schema = $2 AND id = $3 AND use_id = $4 AND tbl = $5 AND key = $6`,
              ns,
              write.type,
              write.id,
              write.useId,
              write.table,
              write.key,
            );
            if (held === undefined) {
              throw new Moved();
            }
            const data = merged(this.#codec.parse(String(held.data)) as Record<string, unknown>, change.values);
            await this.#one(
              `UPDATE ${subTable} SET data = $1 WHERE namespace = $2 AND schema = $3 AND id = $4 AND use_id = $5 AND tbl = $6 AND key = $7`,
              this.#text(data),
              ns,
              write.type,
              write.id,
              write.useId,
              write.table,
              write.key,
            );
            return;
          }
          case 'delete':
            await this.#one(`DELETE FROM ${subTable} WHERE namespace = $1 AND schema = $2 AND id = $3 AND use_id = $4 AND tbl = $5 AND key = $6`, ns, write.type, write.id, write.useId, write.table, write.key);
            return;
          default:
            throw new RefusalError(refusalOf('internal', `the development store takes no sub-table change of this kind: ${JSON.stringify(change)}`));
        }
      }
      case 'sharedRow': {
        const change = write.change;
        switch (change.kind) {
          case 'insert':
            await this.#one(
              `INSERT INTO ${shared} (namespace, schema, use_id, tbl, key, data, version)
                         VALUES ($1, $2, $3, $4, $5, $6, 1) ON CONFLICT DO NOTHING`,
              ns,
              write.type,
              write.useId,
              write.table,
              write.key,
              this.#text(change.values),
            );
            return;
          case 'update': {
            const held = await this.#shared(write.type, write.useId, write.table, write.key);
            if (held === undefined) {
              throw new Moved();
            }
            await this.#one(
              `UPDATE ${shared} SET data = $1, version = version + 1
                         WHERE namespace = $2 AND schema = $3 AND use_id = $4 AND tbl = $5 AND key = $6 AND version = $7`,
              this.#text(merged(held.values, change.values)),
              ns,
              write.type,
              write.useId,
              write.table,
              write.key,
              change.expectedVersion,
            );
            return;
          }
          // A delete held to its version (D147): one a writer moved or
          // deleted first deletes nothing, and the command runs again.
          case 'delete':
            await this.#one(
              `DELETE FROM ${shared} WHERE namespace = $1 AND schema = $2 AND use_id = $3 AND tbl = $4 AND key = $5 AND version = $6`,
              ns,
              write.type,
              write.useId,
              write.table,
              write.key,
              change.expectedVersion,
            );
            return;
          default:
            throw new RefusalError(refusalOf('internal', `the development store takes no shared-table change of this kind: ${JSON.stringify(change)}`));
        }
      }
      case 'dropUse': {
        const subTable = this.#subTables.get(write.behavior);
        if (subTable !== undefined) {
          await this.#run(`DELETE FROM ${subTable} WHERE namespace = $1 AND schema = $2 AND use_id = $3`, ns, write.type, write.useId);
        }
        await this.#run(`DELETE FROM ${shared} WHERE namespace = $1 AND schema = $2 AND use_id = $3`, ns, write.type, write.useId);
        return;
      }
      case 'arm':
        await this.#run(
          `INSERT INTO ${deadlines} (namespace, schema, id, use_id, name, at, due, payload)
                     VALUES ($1, $2, $3, $4, $5, $6, $6, $7)
                     ON CONFLICT (namespace, schema, id, use_id, name)
                     DO UPDATE SET at = excluded.at, due = excluded.due, payload = excluded.payload`,
          ns,
          write.type,
          write.id,
          write.useId,
          write.name,
          write.at,
          this.#text(write.payload ?? null),
        );
        return;
      case 'clear':
        await this.#run(`DELETE FROM ${deadlines} WHERE namespace = $1 AND schema = $2 AND id = $3 AND use_id = $4 AND name = $5`, ns, write.type, write.id, write.useId, write.name);
        return;
      case 'clearUse':
        await this.#run(`DELETE FROM ${deadlines} WHERE namespace = $1 AND schema = $2 AND use_id = $3`, ns, write.type, write.useId);
        return;
      case 'spend':
        await this.#one(`DELETE FROM ${deadlines} WHERE namespace = $1 AND schema = $2 AND id = $3 AND use_id = $4 AND name = $5 AND at = $6`, ns, write.type, write.id, write.useId, write.name, write.at);
        return;
      case 'release':
        await this.#one(`UPDATE ${deadlines} SET due = $1 WHERE namespace = $2 AND schema = $3 AND id = $4 AND use_id = $5 AND name = $6`, write.due, ns, write.type, write.id, write.useId, write.name);
        return;
      case 'event':
        await this.#run(
          `INSERT INTO ${this.#t('dev_events')} (namespace, schema, id, use_id, kind, at, payload) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
          ns,
          write.type,
          write.id,
          write.useId,
          write.kind,
          write.at,
          this.#text(write.payload ?? null),
        );
        return;
      case 'change':
        await this.#run(`INSERT INTO ${this.#t('dev_changes')} (namespace, schema, id, change) VALUES ($1, $2, $3, $4)`, ns, write.type, write.id, this.#text(write.change));
        return;
      case 'dequeue':
        await this.#one(`DELETE FROM ${this.#t('dev_changes')} WHERE namespace = $1 AND seq = $2`, ns, write.seq);
        return;
      default:
        throw new RefusalError(refusalOf('internal', `the development store takes no write of this kind: ${JSON.stringify(write)}`));
    }
  }
}
