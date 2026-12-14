// Development mode's store over SQLite (D117): the development layout in a
// SQLite database, the tables and the statements superschematic-rules-dev's
// SqliteStore keeps (runtime/engine/rust/rules-dev/src/lib.rs), so a file
// one host wrote the other reads. It takes a connection of any synchronous
// SQLite binding whose statements bind positional parameters: bun:sqlite's
// Database (./sqlite opens one), node:sqlite's DatabaseSync, or a
// Worker's or a browser's once it is wrapped to this shape.
//
// | Table | What it holds |
// |-------|---------------|
// | dev_schema_versions | each type's published versions: the type (schema), the number, the schema document |
// | dev_schema_drafts | each type's version defined and not published yet |
// | dev_instances | the rows: the type, the id, the version, the own fields as one JSON column (data) and the owned fields as another (owned) |
// | dev_sub_<behavior> | one shared sub-table per behavior that keeps sub-table rows per row, keyed by type, id, use, table and key |
// | dev_shared | the rows of the uses' shared tables, keyed by type, use, table and key, each with its version |
// | dev_deadlines | the armed deadlines: the row, the use, the name, the time armed and when due |
// | dev_events | the event queue (D104), in the order written |
// | dev_changes | the change queue (D103): each heard write, run after the commit |
//
// Each request runs in one transaction begun IMMEDIATE, so it holds the
// database's one writer from its start. A unit applies in a savepoint,
// whole or not at all. A read answers with the JSON text the columns hold,
// spliced into its answer as it is (RawJson).

import type { DueDeadline, Layout, QueuedChange, QueuedEvent, StoreRead, StoreWrite, Unit } from './contract.js';
import { refusalOf, RefusalError, type Store } from './host.js';
import { encode, JSON_CODEC, raw, RawJson, type Codec } from './json.js';

/** The version of the layout this store writes, kept in dev_meta: rules-dev's LAYOUT_VERSION. */
export const LAYOUT_VERSION = '2';

/** A value a statement binds. */
export type SqlValue = string | number | bigint | null | Uint8Array;

/** A prepared statement of a synchronous SQLite binding. */
export interface SqliteStatement {
  /** Every row, each an object by column name. */
  all(...params: SqlValue[]): unknown[];
  /** The first row, or null or undefined for none. */
  get(...params: SqlValue[]): unknown;
  /** Runs a write: how many rows it changed. */
  run(...params: SqlValue[]): { changes: number | bigint };
}

/** A synchronous SQLite connection: bun:sqlite's Database and node:sqlite's DatabaseSync both fit. */
export interface SqliteConnection {
  exec(sql: string): unknown;
  prepare(sql: string): SqliteStatement;
}

/** The fixed tables' DDL on SQLite, rules-dev's Layout::sqlite: the D1 store (./d1-store.ts) runs it a statement at a time. */
export const TABLES = `CREATE TABLE IF NOT EXISTS dev_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS dev_schema_versions (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, version INTEGER NOT NULL, document TEXT NOT NULL,
               PRIMARY KEY (namespace, schema, version));
             CREATE TABLE IF NOT EXISTS dev_schema_drafts (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, document TEXT NOT NULL,
               PRIMARY KEY (namespace, schema));
             CREATE TABLE IF NOT EXISTS dev_instances (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL, version INTEGER NOT NULL,
               data TEXT NOT NULL, owned TEXT NOT NULL,
               PRIMARY KEY (namespace, schema, id));
             CREATE TABLE IF NOT EXISTS dev_deadlines (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL, use_id TEXT NOT NULL, name TEXT NOT NULL,
               at INTEGER NOT NULL, due INTEGER NOT NULL, payload TEXT NOT NULL,
               PRIMARY KEY (namespace, schema, id, use_id, name));
             CREATE INDEX IF NOT EXISTS dev_deadlines_due ON dev_deadlines (namespace, due);
             CREATE TABLE IF NOT EXISTS dev_events (
               seq INTEGER PRIMARY KEY AUTOINCREMENT, namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL,
               use_id TEXT NOT NULL, kind TEXT NOT NULL, at INTEGER NOT NULL, payload TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS dev_changes (
               seq INTEGER PRIMARY KEY AUTOINCREMENT, namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL,
               change TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS dev_shared (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, use_id TEXT NOT NULL, tbl TEXT NOT NULL, key TEXT NOT NULL,
               data TEXT NOT NULL, version INTEGER NOT NULL,
               PRIMARY KEY (namespace, schema, use_id, tbl, key));`;

/** The DDL of a behavior's shared sub-table on SQLite. */
export function subTableDdl(table: string): string {
  return `CREATE TABLE IF NOT EXISTS "${table}" (
                   namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL, use_id TEXT NOT NULL, tbl TEXT NOT NULL,
                   key TEXT NOT NULL, data TEXT NOT NULL,
                   PRIMARY KEY (namespace, schema, id, use_id, tbl, key));`;
}

// A store failure as the request's refusal: busy while another writer holds
// the database past the busy timeout, internal for any other.
function failed(error: unknown): RefusalError {
  if (error instanceof RefusalError) {
    return error;
  }
  const message = error instanceof Error ? error.message : String(error);
  const code = (error as { code?: unknown; errcode?: unknown } | null)?.code;
  const errcode = (error as { errcode?: unknown } | null)?.errcode;
  if (code === 'SQLITE_BUSY' || errcode === 5 || /database is locked|SQLITE_BUSY/i.test(message)) {
    return new RefusalError(refusalOf('busy', `the development store is busy with another writer: ${message}`));
  }
  return new RefusalError(refusalOf('internal', `the development store failed: ${message}`));
}

// Why a write stopped short: a fence that did not hold. The Postgres and D1
// stores (./postgres-store.ts, ./d1-store.ts) stop on it too.
export class Moved extends Error {}

/** Code point order, as Rust and SQLite's BINARY collation order text. */
export function byCodePoint(a: string, b: string): number {
  const left = [...a];
  const right = [...b];
  for (let i = 0; i < Math.min(left.length, right.length); i++) {
    const x = left[i]!.codePointAt(0)!;
    const y = right[i]!.codePointAt(0)!;
    if (x !== y) return x - y;
  }
  return left.length - right.length;
}

type Row = Record<string, unknown>;

function count(changes: number | bigint): number {
  return typeof changes === 'bigint' ? Number(changes) : changes;
}

/** The development layout in a SQLite database. */
export class SqliteStore implements Store {
  /** The connection, for a test's or an operator's own SQL. */
  readonly connection: SqliteConnection;
  readonly #codec: Codec;
  /** The behaviors whose shared sub-tables the store holds, by name: each one's table. */
  readonly #subTables = new Map<string, string>();
  readonly #statements = new Map<string, SqliteStatement>();
  #namespace = 'default';
  #open = false;

  /**
   * The store over a connection, its tables created when they are not
   * there, for the behaviors the handler's layout declares
   * (HandlerModule.layout).
   */
  constructor(connection: SqliteConnection, layout: Layout, codec: Codec = JSON_CODEC) {
    this.connection = connection;
    this.#codec = codec;
    try {
      connection.exec('PRAGMA busy_timeout = 5000');
      connection.exec(TABLES);
      this.#run("INSERT INTO dev_meta (key, value) VALUES ('layout', ?) ON CONFLICT (key) DO NOTHING", LAYOUT_VERSION);
      for (const behavior of [...layout.behaviors].sort((a, b) => byCodePoint(a.name, b.name))) {
        if (!behavior.rowTables) continue;
        const table = `dev_sub_${behavior.storageKey}`;
        connection.exec(subTableDdl(table));
        this.#subTables.set(behavior.name, table);
      }
    } catch (error) {
      throw failed(error);
    }
  }

  /** The active namespace this store reads and writes. */
  namespace(): string {
    return this.#namespace;
  }

  /** Selects the active namespace for subsequent reads, writes, and queue queries. */
  setNamespace(namespace: string): void {
    this.#namespace = namespace === '' ? 'default' : namespace;
  }

  /** Every namespace holding state in this SQLite database, sorted. */
  namespaces(): string[] {
    try {
      const seen = new Set<string>([this.#namespace]);
      const rows = this.#all(
        `SELECT namespace FROM dev_schema_versions
         UNION SELECT namespace FROM dev_schema_drafts
         UNION SELECT namespace FROM dev_instances
         UNION SELECT namespace FROM dev_deadlines
         UNION SELECT namespace FROM dev_events
         UNION SELECT namespace FROM dev_changes
         UNION SELECT namespace FROM dev_shared`,
      );
      for (const row of rows) {
        seen.add(String(row.namespace));
      }
      return [...seen].sort(byCodePoint);
    } catch (error) {
      throw failed(error);
    }
  }

  /** Closes the connection, when it can be closed. */
  close(): void {
    this.#statements.clear();
    (this.connection as Partial<{ close(): void }>).close?.();
  }

  #statement(sql: string): SqliteStatement {
    let statement = this.#statements.get(sql);
    if (statement === undefined) {
      statement = this.connection.prepare(sql);
      this.#statements.set(sql, statement);
    }
    return statement;
  }

  #all(sql: string, ...params: SqlValue[]): Row[] {
    return this.#statement(sql).all(...params) as Row[];
  }

  #get(sql: string, ...params: SqlValue[]): Row | undefined {
    return (this.#statement(sql).get(...params) as Row | null | undefined) ?? undefined;
  }

  #run(sql: string, ...params: SqlValue[]): number {
    return count(this.#statement(sql).run(...params).changes);
  }

  // one runs a write and holds it to change one row.
  #one(sql: string, ...params: SqlValue[]): void {
    if (this.#run(sql, ...params) !== 1) {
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
    return `{"id":${JSON.stringify(id)},"version":${Number(row.version)},"data":${String(row.data)},"owned":${String(row.owned)}}`;
  }

  #row(type: string, id: string): string | undefined {
    const row = this.#get('SELECT version, data, owned FROM dev_instances WHERE namespace = ? AND schema = ? AND id = ?', this.#namespace, type, id);
    return row === undefined ? undefined : this.#rowJson(id, row);
  }

  #rows(type: string): string[] {
    return this.#all('SELECT id, version, data, owned FROM dev_instances WHERE namespace = ? AND schema = ? ORDER BY id', this.#namespace, type).map(row =>
      this.#rowJson(String(row.id), row),
    );
  }

  #subRowsText(type: string, id: string, useId: string, table: string): { key: string; text: string }[] {
    const out: { key: string; text: string }[] = [];
    for (const subTable of this.#subTables.values()) {
      for (const row of this.#all(
        `SELECT key, data FROM "${subTable}" WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND tbl = ? ORDER BY key`,
        this.#namespace,
        type,
        id,
        useId,
        table,
      )) {
        const key = String(row.key);
        out.push({ key, text: `{"key":${JSON.stringify(key)},"values":${String(row.data)}}` });
      }
    }
    return out.sort((a, b) => byCodePoint(a.key, b.key));
  }

  #tableSubRowsText(type: string, useId: string, table: string): string[] {
    const out: { id: string; key: string; text: string }[] = [];
    for (const subTable of this.#subTables.values()) {
      for (const row of this.#all(
        `SELECT id, key, data FROM "${subTable}" WHERE namespace = ? AND schema = ? AND use_id = ? AND tbl = ? ORDER BY id, key`,
        this.#namespace,
        type,
        useId,
        table,
      )) {
        const id = String(row.id);
        const key = String(row.key);
        out.push({ id, key, text: `{"id":${JSON.stringify(id)},"row":{"key":${JSON.stringify(key)},"values":${String(row.data)}}}` });
      }
    }
    return out.sort((a, b) => byCodePoint(a.id, b.id) || byCodePoint(a.key, b.key)).map(entry => entry.text);
  }

  // The values of a shared table's row with its version, a null among them
  // left out, as SharedRow::new reads them.
  #shared(type: string, useId: string, table: string, key: string): { values: Record<string, unknown>; version: number } | undefined {
    const row = this.#get('SELECT data, version FROM dev_shared WHERE namespace = ? AND schema = ? AND use_id = ? AND tbl = ? AND key = ?', this.#namespace, type, useId, table, key);
    if (row === undefined) return undefined;
    const values = this.#codec.parse(String(row.data)) as Record<string, unknown>;
    for (const [name, value] of Object.entries(values)) {
      if (value === null) delete values[name];
    }
    return { values, version: Number(row.version) };
  }

  /** A row's rows of one use's sub-table, in key order. */
  subRows(type: string, id: string, useId: string, table: string): { key: string; values: Record<string, unknown> }[] {
    return this.#subRowsText(type, id, useId, table).map(entry => this.#codec.parse(entry.text) as { key: string; values: Record<string, unknown> });
  }

  /** The row of a key of a use's shared table, with its version. */
  sharedRow(type: string, useId: string, table: string, key: string): { key: string; values: Record<string, unknown>; version: number } | undefined {
    const held = this.#shared(type, useId, table, key);
    return held === undefined ? undefined : { key, ...held };
  }

  /** A row's armed deadlines: each its use, name, time and payload, by use and name. */
  armed(type: string, id: string): { useId: string; name: string; at: number; payload: unknown }[] {
    return this.#all('SELECT use_id, name, at, payload FROM dev_deadlines WHERE namespace = ? AND schema = ? AND id = ? ORDER BY use_id, name', this.#namespace, type, id).map(row => ({
      useId: String(row.use_id),
      name: String(row.name),
      at: Number(row.at),
      payload: this.#codec.parse(String(row.payload)),
    }));
  }

  due(now: number): DueDeadline[] {
    try {
      return this.#all('SELECT schema, id, use_id, name, at, payload FROM dev_deadlines WHERE namespace = ? AND due <= ? ORDER BY due, schema, id, use_id, name', this.#namespace, now).map(row => ({
        type: String(row.schema),
        id: String(row.id),
        useId: String(row.use_id),
        name: String(row.name),
        at: Number(row.at),
        payload: raw(String(row.payload)),
      }));
    } catch (error) {
      throw failed(error);
    }
  }

  queued(): QueuedChange[] {
    try {
      return this.#all('SELECT seq, schema, id, change FROM dev_changes WHERE namespace = ? ORDER BY seq', this.#namespace).map(row => ({
        seq: Number(row.seq),
        type: String(row.schema),
        id: String(row.id),
        change: raw(String(row.change)),
      }));
    } catch (error) {
      throw failed(error);
    }
  }

  events(after: number): QueuedEvent[] {
    try {
      return this.#all('SELECT seq, schema, id, use_id, kind, at, payload FROM dev_events WHERE namespace = ? AND seq > ? ORDER BY seq', this.#namespace, after).map(row => ({
        seq: Number(row.seq),
        type: String(row.schema),
        id: String(row.id),
        useId: String(row.use_id),
        kind: String(row.kind),
        at: Number(row.at),
        payload: raw(String(row.payload)),
      }));
    } catch (error) {
      throw failed(error);
    }
  }

  begin(): void {
    try {
      this.connection.exec('BEGIN IMMEDIATE');
      this.#open = true;
    } catch (error) {
      throw failed(error);
    }
  }

  commit(): void {
    try {
      this.connection.exec('COMMIT');
      this.#open = false;
    } catch (error) {
      throw failed(error);
    }
  }

  rollback(): void {
    if (!this.#open) return;
    this.#open = false;
    try {
      this.connection.exec('ROLLBACK');
    } catch (error) {
      // SQLite rolls a transaction back itself after some failures.
      if (!/no transaction is active/i.test(error instanceof Error ? error.message : String(error))) {
        throw failed(error);
      }
    }
  }

  read(read: StoreRead): RawJson {
    try {
      return raw(this.#read(read));
    } catch (error) {
      throw failed(error);
    }
  }

  #read(read: StoreRead): string {
    switch (read.kind) {
      case 'live': {
        const versions = this.#all(
          `SELECT schema, version, document FROM dev_schema_versions AS v
                         WHERE namespace = ? AND version = (SELECT MAX(version) FROM dev_schema_versions WHERE namespace = v.namespace AND schema = v.schema)
                         ORDER BY schema`,
          this.#namespace,
        ).map(row => `{"type":${JSON.stringify(String(row.schema))},"version":${Number(row.version)},"document":${String(row.document)}}`);
        return `{"live":[${versions.join(',')}]}`;
      }
      case 'draft': {
        const row = this.#get('SELECT document FROM dev_schema_drafts WHERE namespace = ? AND schema = ?', this.#namespace, read.type);
        return row === undefined ? '{"draft":null}' : `{"draft":{"type":${JSON.stringify(read.type)},"document":${String(row.document)}}}`;
      }
      case 'row':
        return `{"row":${this.#row(read.type, read.id) ?? 'null'}}`;
      case 'rows':
        return `{"rows":[${this.#rows(read.type).join(',')}]}`;
      case 'subRows':
        return `{"subRows":[${this.#subRowsText(read.type, read.id, read.useId, read.table)
          .map(entry => entry.text)
          .join(',')}]}`;
      case 'tableSubRows':
        return `{"tableSubRows":[${this.#tableSubRowsText(read.type, read.useId, read.table).join(',')}]}`;
      case 'sharedRow': {
        const held = this.#shared(read.type, read.useId, read.table, read.key);
        return held === undefined ? '{"sharedRow":null}' : `{"sharedRow":${this.#text({ key: read.key, values: held.values, version: held.version })}}`;
      }
      case 'armed': {
        const row = this.#get('SELECT at, payload FROM dev_deadlines WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND name = ?', this.#namespace, read.type, read.id, read.useId, read.name);
        return row === undefined ? '{"armed":null}' : `{"armed":{"at":${Number(row.at)},"payload":${String(row.payload)}}}`;
      }
      default:
        throw new RefusalError(refusalOf('internal', `the development store answers no read of this kind: ${JSON.stringify(read)}`));
    }
  }

  apply(unit: Unit): boolean {
    try {
      this.connection.exec('SAVEPOINT dev_unit');
    } catch (error) {
      throw failed(error);
    }
    try {
      for (const write of unit.writes) {
        this.#apply(write);
      }
    } catch (error) {
      try {
        this.connection.exec('ROLLBACK TO dev_unit; RELEASE dev_unit');
      } catch (undo) {
        throw failed(undo);
      }
      if (error instanceof Moved) {
        return false;
      }
      throw failed(error);
    }
    try {
      this.connection.exec('RELEASE dev_unit');
    } catch (error) {
      throw failed(error);
    }
    return true;
  }

  #dropRow(type: string, id: string): void {
    for (const subTable of this.#subTables.values()) {
      this.#run(`DELETE FROM "${subTable}" WHERE namespace = ? AND schema = ? AND id = ?`, this.#namespace, type, id);
    }
    this.#run('DELETE FROM dev_deadlines WHERE namespace = ? AND schema = ? AND id = ?', this.#namespace, type, id);
  }

  #apply(write: StoreWrite): void {
    const ns = this.#namespace;
    switch (write.write) {
      case 'putDraft':
        this.#run(
          `INSERT INTO dev_schema_drafts (namespace, schema, document) VALUES (?, ?, ?)
                     ON CONFLICT (namespace, schema) DO UPDATE SET document = excluded.document`,
          ns,
          write.type,
          this.#text(write.document),
        );
        return;
      case 'putVersion': {
        const live = Number(this.#get('SELECT COALESCE(MAX(version), 0) AS live FROM dev_schema_versions WHERE namespace = ? AND schema = ?', ns, write.type)?.live ?? 0);
        if (live !== write.version - 1) {
          throw new Moved();
        }
        this.#run('INSERT INTO dev_schema_versions (namespace, schema, version, document) VALUES (?, ?, ?, ?)', ns, write.type, write.version, this.#text(write.document));
        this.#run('DELETE FROM dev_schema_drafts WHERE namespace = ? AND schema = ?', ns, write.type);
        return;
      }
      case 'insert': {
        if (this.#get('SELECT 1 AS held FROM dev_instances WHERE namespace = ? AND schema = ? AND id = ?', ns, write.type, write.id) !== undefined) {
          throw new RefusalError(refusalOf('conflict', `${write.type} ${write.id} already exists`));
        }
        this.#run('INSERT INTO dev_instances (namespace, schema, id, version, data, owned) VALUES (?, ?, ?, 1, ?, ?)', ns, write.type, write.id, this.#text(write.data), this.#text(write.owned));
        return;
      }
      case 'update':
        this.#one(
          `UPDATE dev_instances SET data = ?, owned = ?, version = version + 1
                 WHERE namespace = ? AND schema = ? AND id = ? AND version = ?`,
          this.#text(write.data),
          this.#text(write.owned),
          ns,
          write.type,
          write.id,
          write.expected,
        );
        return;
      case 'rewrite':
        this.#one('UPDATE dev_instances SET data = ?, owned = ? WHERE namespace = ? AND schema = ? AND id = ?', this.#text(write.data), this.#text(write.owned), ns, write.type, write.id);
        return;
      case 'delete':
        if (write.expected !== undefined && write.expected !== null) {
          this.#one('DELETE FROM dev_instances WHERE namespace = ? AND schema = ? AND id = ? AND version = ?', ns, write.type, write.id, write.expected);
        } else {
          this.#one('DELETE FROM dev_instances WHERE namespace = ? AND schema = ? AND id = ?', ns, write.type, write.id);
        }
        this.#dropRow(write.type, write.id);
        return;
      case 'gone':
        if (this.#row(write.type, write.id) === undefined) {
          this.#dropRow(write.type, write.id);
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
            this.#one(
              `INSERT INTO "${subTable}" (namespace, schema, id, use_id, tbl, key, data)
                                 VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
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
            const held = this.#get(`SELECT data FROM "${subTable}" WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND tbl = ? AND key = ?`, ns, write.type, write.id, write.useId, write.table, write.key);
            if (held === undefined) {
              throw new Moved();
            }
            const data = this.#codec.parse(String(held.data)) as Record<string, unknown>;
            for (const [name, value] of Object.entries(change.values)) {
              if (value === null) delete data[name];
              else data[name] = value;
            }
            this.#one(
              `UPDATE "${subTable}" SET data = ? WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND tbl = ? AND key = ?`,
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
            this.#one(`DELETE FROM "${subTable}" WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND tbl = ? AND key = ?`, ns, write.type, write.id, write.useId, write.table, write.key);
            return;
          default:
            throw new RefusalError(refusalOf('internal', `the development store takes no sub-table change of this kind: ${JSON.stringify(change)}`));
        }
      }
      case 'sharedRow': {
        const change = write.change;
        switch (change.kind) {
          case 'insert':
            this.#one(
              `INSERT INTO dev_shared (namespace, schema, use_id, tbl, key, data, version)
                     VALUES (?, ?, ?, ?, ?, ?, 1) ON CONFLICT DO NOTHING`,
              ns,
              write.type,
              write.useId,
              write.table,
              write.key,
              this.#text(change.values),
            );
            return;
          case 'update': {
            const held = this.#shared(write.type, write.useId, write.table, write.key);
            if (held === undefined) {
              throw new Moved();
            }
            const data = held.values;
            for (const [name, value] of Object.entries(change.values)) {
              if (value === null) delete data[name];
              else data[name] = value;
            }
            this.#one(
              `UPDATE dev_shared SET data = ?, version = version + 1
                         WHERE namespace = ? AND schema = ? AND use_id = ? AND tbl = ? AND key = ? AND version = ?`,
              this.#text(data),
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
            this.#one(
              'DELETE FROM dev_shared WHERE namespace = ? AND schema = ? AND use_id = ? AND tbl = ? AND key = ? AND version = ?',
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
          this.#run(`DELETE FROM "${subTable}" WHERE namespace = ? AND schema = ? AND use_id = ?`, ns, write.type, write.useId);
        }
        this.#run('DELETE FROM dev_shared WHERE namespace = ? AND schema = ? AND use_id = ?', ns, write.type, write.useId);
        return;
      }
      case 'arm':
        this.#run(
          `INSERT INTO dev_deadlines (namespace, schema, id, use_id, name, at, due, payload)
                     VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                     ON CONFLICT (namespace, schema, id, use_id, name)
                     DO UPDATE SET at = excluded.at, due = excluded.due, payload = excluded.payload`,
          ns,
          write.type,
          write.id,
          write.useId,
          write.name,
          write.at,
          write.at,
          this.#text(write.payload ?? null),
        );
        return;
      case 'clear':
        this.#run('DELETE FROM dev_deadlines WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND name = ?', ns, write.type, write.id, write.useId, write.name);
        return;
      case 'clearUse':
        this.#run('DELETE FROM dev_deadlines WHERE namespace = ? AND schema = ? AND use_id = ?', ns, write.type, write.useId);
        return;
      case 'spend':
        this.#one('DELETE FROM dev_deadlines WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND name = ? AND at = ?', ns, write.type, write.id, write.useId, write.name, write.at);
        return;
      case 'release':
        this.#one('UPDATE dev_deadlines SET due = ? WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND name = ?', write.due, ns, write.type, write.id, write.useId, write.name);
        return;
      case 'event':
        this.#run('INSERT INTO dev_events (namespace, schema, id, use_id, kind, at, payload) VALUES (?, ?, ?, ?, ?, ?, ?)', ns, write.type, write.id, write.useId, write.kind, write.at, this.#text(write.payload ?? null));
        return;
      case 'change':
        this.#run('INSERT INTO dev_changes (namespace, schema, id, change) VALUES (?, ?, ?, ?)', ns, write.type, write.id, this.#text(write.change));
        return;
      case 'dequeue':
        this.#one('DELETE FROM dev_changes WHERE namespace = ? AND seq = ?', ns, write.seq);
        return;
      default:
        throw new RefusalError(refusalOf('internal', `the development store takes no write of this kind: ${JSON.stringify(write)}`));
    }
  }
}

interface MemoryVersion {
  type: string;
  version: number;
  document: string;
}

interface MemoryRow {
  id: string;
  version: number;
  data: string;
  owned: string;
}

interface MemorySubRow {
  behavior: string;
  type: string;
  id: string;
  useId: string;
  table: string;
  key: string;
  data: string;
}

interface MemorySharedRow {
  type: string;
  useId: string;
  table: string;
  key: string;
  data: string;
  version: number;
}

interface MemoryDeadline {
  type: string;
  id: string;
  useId: string;
  name: string;
  at: number;
  due: number;
  payload: string;
}

interface MemoryEvent {
  seq: number;
  type: string;
  id: string;
  useId: string;
  kind: string;
  at: number;
  payload: string;
}

interface MemoryChange {
  seq: number;
  type: string;
  id: string;
  change: string;
}

interface MemoryState {
  versions: Map<string, MemoryVersion[]>;
  drafts: Map<string, string>;
  rows: Map<string, Map<string, MemoryRow>>;
  subRows: Map<string, MemorySubRow>;
  shared: Map<string, MemorySharedRow>;
  deadlines: Map<string, MemoryDeadline>;
  events: MemoryEvent[];
  changes: Map<number, MemoryChange>;
  nextSeq: number;
}

function emptyMemoryState(): MemoryState {
  return {
    versions: new Map(),
    drafts: new Map(),
    rows: new Map(),
    subRows: new Map(),
    shared: new Map(),
    deadlines: new Map(),
    events: [],
    changes: new Map(),
    nextSeq: 0,
  };
}

function cloneMemoryState(state: MemoryState): MemoryState {
  const versions = new Map<string, MemoryVersion[]>();
  for (const [k, list] of state.versions) {
    versions.set(k, list.map(entry => ({ ...entry })));
  }
  const rows = new Map<string, Map<string, MemoryRow>>();
  for (const [type, map] of state.rows) {
    const copy = new Map<string, MemoryRow>();
    for (const [id, row] of map) {
      copy.set(id, { ...row });
    }
    rows.set(type, copy);
  }
  const subRows = new Map<string, MemorySubRow>();
  for (const [k, v] of state.subRows) {
    subRows.set(k, { ...v });
  }
  const shared = new Map<string, MemorySharedRow>();
  for (const [k, v] of state.shared) {
    shared.set(k, { ...v });
  }
  const deadlines = new Map<string, MemoryDeadline>();
  for (const [k, v] of state.deadlines) {
    deadlines.set(k, { ...v });
  }
  const changes = new Map<number, MemoryChange>();
  for (const [k, v] of state.changes) {
    changes.set(k, { ...v });
  }
  return {
    versions,
    drafts: new Map(state.drafts),
    rows,
    subRows,
    shared,
    deadlines,
    events: state.events.map(e => ({ ...e })),
    changes,
    nextSeq: state.nextSeq,
  };
}

function tupleKey(...parts: string[]): string {
  return JSON.stringify(parts);
}

/**
 * The development layout in memory, with no SQLite dependency: suitable for
 * tests, browsers, Workers, and wrapping as an AsyncStore. Transactions
 * snapshot the state on begin, keep changes on commit, and restore on
 * rollback; units apply atomically via a cloned state.
 */
export class MemoryStore implements Store {
  readonly #codec: Codec;
  #active = 'default';
  readonly #namespaces = new Map<string, MemoryState>();
  #saved: { namespace: string; state: MemoryState | undefined } | undefined;

  constructor(codec: Codec = JSON_CODEC) {
    this.#codec = codec;
  }

  /** The active namespace this store reads and writes. */
  namespace(): string {
    return this.#active;
  }

  /** Selects the active namespace for subsequent reads, writes, and queue queries. */
  setNamespace(namespace: string): void {
    this.#active = namespace === '' ? 'default' : namespace;
  }

  /** Every namespace holding state in this store, sorted. */
  namespaces(): string[] {
    const seen = new Set<string>([this.#active, ...this.#namespaces.keys()]);
    return [...seen].sort(byCodePoint);
  }

  #peek(): MemoryState | undefined {
    return this.#namespaces.get(this.#active);
  }

  #text(value: unknown): string {
    return encode(value, this.#codec);
  }

  #rowJson(row: MemoryRow): string {
    return `{"id":${JSON.stringify(row.id)},"version":${row.version},"data":${row.data},"owned":${row.owned}}`;
  }

  /** A stored row, parsed, for tests and inspection. */
  row(type: string, id: string): { id: string; version: number; data: Record<string, unknown>; owned: Record<string, Record<string, unknown>> } | undefined {
    const found = this.#peek()?.rows.get(type)?.get(id);
    if (found === undefined) return undefined;
    return this.#codec.parse(this.#rowJson(found)) as {
      id: string;
      version: number;
      data: Record<string, unknown>;
      owned: Record<string, Record<string, unknown>>;
    };
  }

  /** A row's rows of one use's sub-table, in key order. */
  subRows(type: string, id: string, useId: string, table: string): { key: string; values: Record<string, unknown> }[] {
    return this.#subRowsEntries(type, id, useId, table).map(entry => ({
      key: entry.key,
      values: this.#codec.parse(entry.data) as Record<string, unknown>,
    }));
  }

  /** The row of a key of a use's shared table, with its version. */
  sharedRow(type: string, useId: string, table: string, key: string): { key: string; values: Record<string, unknown>; version: number } | undefined {
    const held = this.#peek()?.shared.get(tupleKey(type, useId, table, key));
    if (held === undefined) return undefined;
    const values = this.#codec.parse(held.data) as Record<string, unknown>;
    for (const [name, value] of Object.entries(values)) {
      if (value === null) delete values[name];
    }
    return { key: held.key, values, version: held.version };
  }

  /** A row's armed deadlines: each its use, name, time and payload, by use and name. */
  armed(type: string, id: string): { useId: string; name: string; at: number; payload: unknown }[] {
    const state = this.#peek();
    if (state === undefined) return [];
    return [...state.deadlines.values()]
      .filter(entry => entry.type === type && entry.id === id)
      .sort((a, b) => byCodePoint(a.useId, b.useId) || byCodePoint(a.name, b.name))
      .map(entry => ({
        useId: entry.useId,
        name: entry.name,
        at: entry.at,
        payload: this.#codec.parse(entry.payload),
      }));
  }

  #subRowsEntries(type: string, id: string, useId: string, table: string): MemorySubRow[] {
    const state = this.#peek();
    if (state === undefined) return [];
    return [...state.subRows.values()]
      .filter(entry => entry.type === type && entry.id === id && entry.useId === useId && entry.table === table)
      .sort((a, b) => byCodePoint(a.key, b.key));
  }

  due(now: number): DueDeadline[] {
    const state = this.#peek();
    if (state === undefined) return [];
    return [...state.deadlines.values()]
      .filter(entry => entry.due <= now)
      .sort(
        (a, b) =>
          a.due - b.due ||
          byCodePoint(a.type, b.type) ||
          byCodePoint(a.id, b.id) ||
          byCodePoint(a.useId, b.useId) ||
          byCodePoint(a.name, b.name),
      )
      .map(entry => ({
        type: entry.type,
        id: entry.id,
        useId: entry.useId,
        name: entry.name,
        at: entry.at,
        payload: raw(entry.payload),
      }));
  }

  queued(): QueuedChange[] {
    const state = this.#peek();
    if (state === undefined) return [];
    return [...state.changes.values()]
      .sort((a, b) => a.seq - b.seq)
      .map(entry => ({
        seq: entry.seq,
        type: entry.type,
        id: entry.id,
        change: raw(entry.change),
      }));
  }

  events(after: number): QueuedEvent[] {
    const state = this.#peek();
    if (state === undefined) return [];
    return state.events
      .filter(entry => entry.seq > after)
      .map(entry => ({
        seq: entry.seq,
        type: entry.type,
        id: entry.id,
        useId: entry.useId,
        kind: entry.kind,
        at: entry.at,
        payload: raw(entry.payload),
      }));
  }

  begin(): void {
    const existing = this.#peek();
    this.#saved = {
      namespace: this.#active,
      state: existing === undefined ? undefined : cloneMemoryState(existing),
    };
  }

  commit(): void {
    this.#saved = undefined;
  }

  rollback(): void {
    if (this.#saved !== undefined) {
      if (this.#saved.state === undefined) {
        this.#namespaces.delete(this.#saved.namespace);
      } else {
        this.#namespaces.set(this.#saved.namespace, this.#saved.state);
      }
      this.#saved = undefined;
    }
  }

  read(read: StoreRead): RawJson {
    return raw(this.#read(read));
  }

  #read(read: StoreRead): string {
    const state = this.#peek();
    switch (read.kind) {
      case 'live': {
        if (state === undefined) return '{"live":[]}';
        const versions = [...state.versions.entries()]
          .sort(([a], [b]) => byCodePoint(a, b))
          .map(([, list]) => list[list.length - 1])
          .filter((entry): entry is MemoryVersion => entry !== undefined)
          .map(entry => `{"type":${JSON.stringify(entry.type)},"version":${entry.version},"document":${entry.document}}`);
        return `{"live":[${versions.join(',')}]}`;
      }
      case 'draft': {
        const doc = state?.drafts.get(read.type);
        return doc === undefined ? '{"draft":null}' : `{"draft":{"type":${JSON.stringify(read.type)},"document":${doc}}}`;
      }
      case 'row': {
        const found = state?.rows.get(read.type)?.get(read.id);
        return `{"row":${found === undefined ? 'null' : this.#rowJson(found)}}`;
      }
      case 'rows': {
        const map = state?.rows.get(read.type);
        const list = map === undefined ? [] : [...map.values()].sort((a, b) => byCodePoint(a.id, b.id)).map(row => this.#rowJson(row));
        return `{"rows":[${list.join(',')}]}`;
      }
      case 'subRows': {
        const list = this.#subRowsEntries(read.type, read.id, read.useId, read.table).map(
          entry => `{"key":${JSON.stringify(entry.key)},"values":${entry.data}}`,
        );
        return `{"subRows":[${list.join(',')}]}`;
      }
      case 'tableSubRows': {
        if (state === undefined) return '{"tableSubRows":[]}';
        const list = [...state.subRows.values()]
          .filter(entry => entry.type === read.type && entry.useId === read.useId && entry.table === read.table)
          .sort((a, b) => byCodePoint(a.id, b.id) || byCodePoint(a.key, b.key))
          .map(entry => `{"id":${JSON.stringify(entry.id)},"row":{"key":${JSON.stringify(entry.key)},"values":${entry.data}}}`);
        return `{"tableSubRows":[${list.join(',')}]}`;
      }
      case 'sharedRow': {
        const held = this.sharedRow(read.type, read.useId, read.table, read.key);
        return held === undefined ? '{"sharedRow":null}' : `{"sharedRow":${this.#text(held)}}`;
      }
      case 'armed': {
        const entry = state?.deadlines.get(tupleKey(read.type, read.id, read.useId, read.name));
        return entry === undefined ? '{"armed":null}' : `{"armed":{"at":${entry.at},"payload":${entry.payload}}}`;
      }
      default:
        throw new RefusalError(refusalOf('internal', `the development store answers no read of this kind: ${JSON.stringify(read)}`));
    }
  }

  apply(unit: Unit): boolean {
    const existing = this.#peek();
    const next = existing === undefined ? emptyMemoryState() : cloneMemoryState(existing);
    try {
      for (const write of unit.writes) {
        this.#applyOne(next, write);
      }
    } catch (error) {
      if (error instanceof Moved) {
        return false;
      }
      throw error;
    }
    this.#namespaces.set(this.#active, next);
    return true;
  }

  #dropRow(state: MemoryState, type: string, id: string): void {
    for (const [key, entry] of state.subRows) {
      if (entry.type === type && entry.id === id) {
        state.subRows.delete(key);
      }
    }
    for (const [key, entry] of state.deadlines) {
      if (entry.type === type && entry.id === id) {
        state.deadlines.delete(key);
      }
    }
  }

  #applyOne(state: MemoryState, write: StoreWrite): void {
    switch (write.write) {
      case 'putDraft':
        state.drafts.set(write.type, this.#text(write.document));
        return;
      case 'putVersion': {
        const list = state.versions.get(write.type) ?? [];
        const live = list.length === 0 ? 0 : list[list.length - 1]!.version;
        if (live !== write.version - 1) {
          throw new Moved();
        }
        list.push({ type: write.type, version: write.version, document: this.#text(write.document) });
        state.versions.set(write.type, list);
        state.drafts.delete(write.type);
        return;
      }
      case 'insert': {
        let rows = state.rows.get(write.type);
        if (rows === undefined) {
          rows = new Map();
          state.rows.set(write.type, rows);
        }
        if (rows.has(write.id)) {
          throw new RefusalError(refusalOf('conflict', `${write.type} ${write.id} already exists`));
        }
        rows.set(write.id, { id: write.id, version: 1, data: this.#text(write.data), owned: this.#text(write.owned) });
        return;
      }
      case 'update': {
        const row = state.rows.get(write.type)?.get(write.id);
        if (row === undefined || row.version !== write.expected) {
          throw new Moved();
        }
        row.data = this.#text(write.data);
        row.owned = this.#text(write.owned);
        row.version += 1;
        return;
      }
      case 'rewrite': {
        const row = state.rows.get(write.type)?.get(write.id);
        if (row === undefined) {
          throw new Moved();
        }
        row.data = this.#text(write.data);
        row.owned = this.#text(write.owned);
        return;
      }
      case 'delete': {
        const rows = state.rows.get(write.type);
        const row = rows?.get(write.id);
        if (row === undefined || (write.expected !== undefined && write.expected !== null && row.version !== write.expected)) {
          throw new Moved();
        }
        rows!.delete(write.id);
        this.#dropRow(state, write.type, write.id);
        return;
      }
      case 'gone':
        if (state.rows.get(write.type)?.get(write.id) === undefined) {
          this.#dropRow(state, write.type, write.id);
        }
        return;
      case 'subRow': {
        const at = tupleKey(write.behavior, write.type, write.id, write.useId, write.table, write.key);
        const change = write.change;
        switch (change.kind) {
          case 'insert': {
            if (state.subRows.has(at)) {
              throw new Moved();
            }
            const values: Record<string, unknown> = {};
            for (const [name, value] of Object.entries(change.values)) {
              if (value !== null) values[name] = value;
            }
            state.subRows.set(at, {
              behavior: write.behavior,
              type: write.type,
              id: write.id,
              useId: write.useId,
              table: write.table,
              key: write.key,
              data: this.#text(values),
            });
            return;
          }
          case 'update': {
            const held = state.subRows.get(at);
            if (held === undefined) {
              throw new Moved();
            }
            const data = this.#codec.parse(held.data) as Record<string, unknown>;
            for (const [name, value] of Object.entries(change.values)) {
              if (value === null) delete data[name];
              else data[name] = value;
            }
            held.data = this.#text(data);
            return;
          }
          case 'delete':
            if (!state.subRows.delete(at)) {
              throw new Moved();
            }
            return;
          default:
            throw new RefusalError(refusalOf('internal', `the development store takes no sub-table change of this kind: ${JSON.stringify(change)}`));
        }
      }
      case 'sharedRow': {
        const at = tupleKey(write.type, write.useId, write.table, write.key);
        const change = write.change;
        switch (change.kind) {
          case 'insert': {
            if (state.shared.has(at)) {
              throw new Moved();
            }
            state.shared.set(at, {
              type: write.type,
              useId: write.useId,
              table: write.table,
              key: write.key,
              data: this.#text(change.values),
              version: 1,
            });
            return;
          }
          case 'update': {
            const held = state.shared.get(at);
            if (held === undefined || held.version !== change.expectedVersion) {
              throw new Moved();
            }
            const data = this.#codec.parse(held.data) as Record<string, unknown>;
            for (const [name, value] of Object.entries(change.values)) {
              if (value === null) delete data[name];
              else data[name] = value;
            }
            held.data = this.#text(data);
            held.version += 1;
            return;
          }
          case 'delete': {
            const held = state.shared.get(at);
            if (held === undefined || held.version !== change.expectedVersion) {
              throw new Moved();
            }
            state.shared.delete(at);
            return;
          }
          default:
            throw new RefusalError(refusalOf('internal', `the development store takes no shared-table change of this kind: ${JSON.stringify(change)}`));
        }
      }
      case 'dropUse':
        for (const [key, entry] of state.subRows) {
          if (entry.behavior === write.behavior && entry.type === write.type && entry.useId === write.useId) {
            state.subRows.delete(key);
          }
        }
        for (const [key, entry] of state.shared) {
          if (entry.type === write.type && entry.useId === write.useId) {
            state.shared.delete(key);
          }
        }
        return;
      case 'arm':
        state.deadlines.set(tupleKey(write.type, write.id, write.useId, write.name), {
          type: write.type,
          id: write.id,
          useId: write.useId,
          name: write.name,
          at: write.at,
          due: write.at,
          payload: this.#text(write.payload ?? null),
        });
        return;
      case 'clear':
        state.deadlines.delete(tupleKey(write.type, write.id, write.useId, write.name));
        return;
      case 'clearUse':
        for (const [key, entry] of state.deadlines) {
          if (entry.type === write.type && entry.useId === write.useId) {
            state.deadlines.delete(key);
          }
        }
        return;
      case 'spend': {
        const at = tupleKey(write.type, write.id, write.useId, write.name);
        const held = state.deadlines.get(at);
        if (held === undefined || held.at !== write.at) {
          throw new Moved();
        }
        state.deadlines.delete(at);
        return;
      }
      case 'release': {
        const held = state.deadlines.get(tupleKey(write.type, write.id, write.useId, write.name));
        if (held === undefined) {
          throw new Moved();
        }
        held.due = write.due;
        return;
      }
      case 'event':
        state.nextSeq += 1;
        state.events.push({
          seq: state.nextSeq,
          type: write.type,
          id: write.id,
          useId: write.useId,
          kind: write.kind,
          at: write.at,
          payload: this.#text(write.payload ?? null),
        });
        return;
      case 'change':
        state.nextSeq += 1;
        state.changes.set(state.nextSeq, {
          seq: state.nextSeq,
          type: write.type,
          id: write.id,
          change: this.#text(write.change),
        });
        return;
      case 'dequeue':
        if (!state.changes.delete(write.seq)) {
          throw new Moved();
        }
        return;
      default:
        throw new RefusalError(refusalOf('internal', `the development store takes no write of this kind: ${JSON.stringify(write)}`));
    }
  }
}
