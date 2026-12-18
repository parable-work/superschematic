// Development mode's store on Cloudflare D1 (D117, #590): the development
// layout in a D1 database, the tables SqliteStore keeps (./store.ts) and so
// superschematic-rules-dev's, so a database D1 holds reads as a SQLite file
// either host wrote. It takes a D1 binding, or any database of D1's shape:
// prepare(sql).bind(...values) and all, and batch, which runs its
// statements in one transaction, all of them or none.
//
// D1 has no interactive transaction, so a request cannot hold the store's
// one writer from its start, as SqliteStore's BEGIN IMMEDIATE does. It
// runs as the behaviors' adapter runs on D1 (runtime/http/typescript/src/
// rules.ts, sqliteRulesStore and its locks: 'fenced'): the request's reads
// come first, each outside any transaction, and its unit is one batch. The
// batch begins with a fence of each read the request made, which re-runs
// the read and fails the batch when its answer is not the one the request
// read, since the dev handler takes every read as made under the store's
// lock (the Rust Store trait's contract). Each write that must change one
// row is followed by a guard that fails the batch when it changed another
// number. A failed fence or guard raises SQLite's error for a malformed
// JSON path, whose message names it, so the batch rolls back whole and the
// store reads it as a moved row: the host runs the request again from
// fresh reads. A write that must merge a sub-table's or a shared table's
// row reads it first and writes it held to the text it read, so a row
// another request moved in between moves this one.

import type { DueDeadline, Layout, QueuedChange, QueuedEvent, StoreRead, StoreWrite, Unit } from './contract.js';
import { refusalOf, RefusalError, type AsyncStore } from './host.js';
import { encode, JSON_CODEC, raw, RawJson, type Codec } from './json.js';
import { byCodePoint, LAYOUT_VERSION, subTableDdl, TABLES } from './store.js';

/** A value a D1 statement binds. */
export type D1Value = string | number | null | ArrayBuffer | ArrayBufferView;

/** A prepared statement of D1's shape. */
export interface D1PreparedStatement {
  bind(...values: D1Value[]): D1PreparedStatement;
  all(): Promise<{ results: Record<string, unknown>[] }>;
}

/** A database of D1's shape: a D1 binding (env.DB) fits. */
export interface D1Database {
  prepare(sql: string): D1PreparedStatement;
  /** Runs statements in one transaction, all of them or none; rejects with the first one's failure. */
  batch(statements: D1PreparedStatement[]): Promise<unknown>;
}

// The error a failed fence or guard raises: SQLite's for a malformed JSON
// path, which names the path, as rules.ts's SQLITE_MOVED does.
const MOVED = 'rules-handler: a fenced row moved';
// The error a create of an id the table holds raises, the write's index
// after it, so the refusal names the row as SqliteStore's does.
const CONFLICT = 'rules-handler: a row of the id exists at write ';
// The guard after a write that must change one row (?1 the marker).
const CHANGED_ONE = "SELECT CASE WHEN changes() = 1 THEN 1 ELSE json_extract('{}', ?1) END AS fenced";

/** A statement of a batch: its text and its values. */
interface Statement {
  sql: string;
  params: D1Value[];
}

// A read the request made, re-run first in the unit's batch: its
// aggregate's text and values, and the answer it gave.
interface Fence {
  sql: string;
  params: D1Value[];
  answer: string;
}

// A store failure as the request's refusal: busy when D1 says the database
// is, internal for any other.
function failed(error: unknown): RefusalError {
  if (error instanceof RefusalError) {
    return error;
  }
  const message = error instanceof Error ? error.message : String(error);
  if (/database is locked|SQLITE_BUSY|overloaded/i.test(message)) {
    return new RefusalError(refusalOf('busy', `the development store is busy with another writer: ${message}`));
  }
  return new RefusalError(refusalOf('internal', `the development store failed: ${message}`));
}

/** A sub-table's or a shared table's row with a change's values merged into it: a null removes a value. */
function merged(data: Record<string, unknown>, values: Record<string, unknown>): Record<string, unknown> {
  for (const [name, value] of Object.entries(values)) {
    if (value === null) delete data[name];
    else data[name] = value;
  }
  return data;
}

function tuple(...parts: string[]): string {
  return JSON.stringify(parts);
}

/** The development layout in a D1 database. */
export class D1Store implements AsyncStore {
  /** The database, for a test's or an operator's own SQL. */
  readonly db: D1Database;
  readonly #codec: Codec;
  /** The behaviors whose shared sub-tables the store holds, by name: each one's table. */
  readonly #subTables = new Map<string, string>();
  /** D1 holds no transaction open for a request: a batch runs whole, as one unit (AsyncStore.oneUnit). */
  readonly oneUnit = true;
  #namespace = 'default';
  #open = false;
  #fences: Fence[] = [];

  /**
   * The store over a D1 database, its tables created when they are not
   * there, for the behaviors the handler's layout declares
   * (HandlerModule.layout).
   */
  static async open(db: D1Database, layout: Layout, codec: Codec = JSON_CODEC): Promise<D1Store> {
    const store = new D1Store(db, layout, codec);
    // D1 prepares one statement at a time, so the DDL runs as a batch of them.
    const ddl = TABLES.split(';')
      .map(statement => statement.trim())
      .filter(statement => statement !== '');
    for (const table of store.#subTables.values()) {
      // subTableDdl quotes the name itself.
      ddl.push(subTableDdl(table.slice(1, -1)).trim().replace(/;$/, ''));
    }
    try {
      await db.batch([
        ...ddl.map(statement => db.prepare(statement)),
        db.prepare("INSERT INTO dev_meta (key, value) VALUES ('layout', ?1) ON CONFLICT (key) DO NOTHING").bind(LAYOUT_VERSION),
      ]);
    } catch (error) {
      throw failed(error);
    }
    return store;
  }

  private constructor(db: D1Database, layout: Layout, codec: Codec) {
    this.db = db;
    this.#codec = codec;
    for (const behavior of [...layout.behaviors].sort((a, b) => byCodePoint(a.name, b.name))) {
      if (!behavior.rowTables) continue;
      this.#subTables.set(behavior.name, `"dev_sub_${behavior.storageKey}"`);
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

  /** Every namespace holding state in this database, sorted. */
  async namespaces(): Promise<string[]> {
    try {
      const seen = new Set<string>([this.#namespace]);
      // A table at a time: D1 takes few terms of a compound SELECT.
      for (const table of ['dev_schema_versions', 'dev_schema_drafts', 'dev_instances', 'dev_deadlines', 'dev_events', 'dev_changes', 'dev_shared']) {
        for (const row of await this.#all(`SELECT DISTINCT namespace FROM ${table}`)) {
          seen.add(String(row.namespace));
        }
      }
      return [...seen].sort(byCodePoint);
    } catch (error) {
      throw failed(error);
    }
  }

  async #all(sql: string, ...params: D1Value[]): Promise<Record<string, unknown>[]> {
    return (await this.db.prepare(sql).bind(...params).all()).results;
  }

  // snapshot runs a read as one aggregate, each row a JSON array of its
  // columns' values (a TEXT column a JSON string of its text, as it is),
  // and, in a request's transaction, keeps it as a fence its unit re-runs.
  async #snapshot(columns: string, sql: string, params: D1Value[]): Promise<unknown[][]> {
    const aggregate = `SELECT json_group_array(json_array(${columns})) AS answer FROM (${sql})`;
    const answer = String((await this.#all(aggregate, ...params))[0]?.answer ?? '[]');
    if (this.#open) {
      this.#fences.push({ sql: aggregate, params, answer });
    }
    return JSON.parse(answer) as unknown[][];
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

  async #rows(type: string, id?: string): Promise<string[]> {
    const ns = this.#namespace;
    const rows =
      id === undefined
        ? await this.#snapshot('id, version, data, owned', 'SELECT id, version, data, owned FROM dev_instances WHERE namespace = ?1 AND schema = ?2 ORDER BY id', [ns, type])
        : await this.#snapshot('id, version, data, owned', 'SELECT id, version, data, owned FROM dev_instances WHERE namespace = ?1 AND schema = ?2 AND id = ?3', [ns, type, id]);
    return rows
      .map(([rowId, version, data, owned]) => ({ id: String(rowId), text: `{"id":${JSON.stringify(String(rowId))},"version":${Number(version)},"data":${String(data)},"owned":${String(owned)}}` }))
      .sort((a, b) => byCodePoint(a.id, b.id))
      .map(row => row.text);
  }

  // A row's sub-table rows are read a sub-table at a time, each its own
  // fence: D1 takes few terms of a compound SELECT, too few for a UNION
  // over every behavior's.
  async #subRowsText(type: string, id: string, useId: string, table: string): Promise<{ key: string; text: string }[]> {
    const out: { key: string; text: string }[] = [];
    for (const sub of this.#subTables.values()) {
      const rows = await this.#snapshot('key, data', `SELECT key, data FROM ${sub} WHERE namespace = ?1 AND schema = ?2 AND id = ?3 AND use_id = ?4 AND tbl = ?5`, [this.#namespace, type, id, useId, table]);
      for (const [key, data] of rows) {
        out.push({ key: String(key), text: `{"key":${JSON.stringify(String(key))},"values":${String(data)}}` });
      }
    }
    return out.sort((a, b) => byCodePoint(a.key, b.key));
  }

  async #tableSubRowsText(type: string, useId: string, table: string): Promise<string[]> {
    const out: { id: string; key: string; text: string }[] = [];
    for (const sub of this.#subTables.values()) {
      const rows = await this.#snapshot('id, key, data', `SELECT id, key, data FROM ${sub} WHERE namespace = ?1 AND schema = ?2 AND use_id = ?3 AND tbl = ?4`, [this.#namespace, type, useId, table]);
      for (const [id, key, data] of rows) {
        out.push({ id: String(id), key: String(key), text: `{"id":${JSON.stringify(String(id))},"row":{"key":${JSON.stringify(String(key))},"values":${String(data)}}}` });
      }
    }
    return out.sort((a, b) => byCodePoint(a.id, b.id) || byCodePoint(a.key, b.key)).map(entry => entry.text);
  }

  // A shared table's row as it is held: its JSON text and its version.
  async #sharedHeld(type: string, useId: string, table: string, key: string): Promise<{ data: string; version: number } | undefined> {
    const rows = await this.#snapshot(
      'data, version',
      'SELECT data, version FROM dev_shared WHERE namespace = ?1 AND schema = ?2 AND use_id = ?3 AND tbl = ?4 AND key = ?5',
      [this.#namespace, type, useId, table, key],
    );
    const row = rows[0];
    return row === undefined ? undefined : { data: String(row[0]), version: Number(row[1]) };
  }

  // The values of a shared table's row, a null among them left out, as SharedRow::new reads them.
  #sharedValues(data: string): Record<string, unknown> {
    const values = this.#codec.parse(data) as Record<string, unknown>;
    for (const [name, value] of Object.entries(values)) {
      if (value === null) delete values[name];
    }
    return values;
  }

  /** A row's rows of one use's sub-table, in key order. */
  async subRows(type: string, id: string, useId: string, table: string): Promise<{ key: string; values: Record<string, unknown> }[]> {
    return (await this.#subRowsText(type, id, useId, table)).map(entry => this.#codec.parse(entry.text) as { key: string; values: Record<string, unknown> });
  }

  /** The row of a key of a use's shared table, with its version. */
  async sharedRow(type: string, useId: string, table: string, key: string): Promise<{ key: string; values: Record<string, unknown>; version: number } | undefined> {
    const held = await this.#sharedHeld(type, useId, table, key);
    return held === undefined ? undefined : { key, values: this.#sharedValues(held.data), version: held.version };
  }

  /** A row's armed deadlines: each its use, name, time and payload, by use and name. */
  async armed(type: string, id: string): Promise<{ useId: string; name: string; at: number; payload: unknown }[]> {
    const rows = await this.#all('SELECT use_id, name, at, payload FROM dev_deadlines WHERE namespace = ?1 AND schema = ?2 AND id = ?3 ORDER BY use_id, name', this.#namespace, type, id);
    return rows.map(row => ({ useId: String(row.use_id), name: String(row.name), at: Number(row.at), payload: this.#codec.parse(String(row.payload)) }));
  }

  async due(now: number): Promise<DueDeadline[]> {
    try {
      const rows = await this.#all('SELECT schema, id, use_id, name, at, payload FROM dev_deadlines WHERE namespace = ?1 AND due <= ?2 ORDER BY due, schema, id, use_id, name', this.#namespace, now);
      return rows.map(row => ({ type: String(row.schema), id: String(row.id), useId: String(row.use_id), name: String(row.name), at: Number(row.at), payload: raw(String(row.payload)) }));
    } catch (error) {
      throw failed(error);
    }
  }

  async queued(): Promise<QueuedChange[]> {
    try {
      const rows = await this.#all('SELECT seq, schema, id, change FROM dev_changes WHERE namespace = ?1 ORDER BY seq', this.#namespace);
      return rows.map(row => ({ seq: Number(row.seq), type: String(row.schema), id: String(row.id), change: raw(String(row.change)) }));
    } catch (error) {
      throw failed(error);
    }
  }

  async events(after: number): Promise<QueuedEvent[]> {
    try {
      const rows = await this.#all('SELECT seq, schema, id, use_id, kind, at, payload FROM dev_events WHERE namespace = ?1 AND seq > ?2 ORDER BY seq', this.#namespace, after);
      return rows.map(row => ({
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

  /** Begins the request: from here each read is a fence of its unit. */
  begin(): void {
    this.#open = true;
    this.#fences = [];
  }

  /** Ends it: its unit's batch, when it had one, has committed already. */
  commit(): void {
    this.#open = false;
    this.#fences = [];
  }

  rollback(): void {
    this.#open = false;
    this.#fences = [];
  }

  async read(read: StoreRead): Promise<RawJson> {
    try {
      return raw(await this.#read(read));
    } catch (error) {
      throw failed(error);
    }
  }

  async #read(read: StoreRead): Promise<string> {
    const ns = this.#namespace;
    switch (read.kind) {
      case 'live': {
        const rows = await this.#snapshot(
          'schema, version, document',
          `SELECT schema, version, document FROM dev_schema_versions AS v
                         WHERE namespace = ?1 AND version = (SELECT MAX(version) FROM dev_schema_versions WHERE namespace = v.namespace AND schema = v.schema)
                         ORDER BY schema`,
          [ns],
        );
        const versions = rows
          .map(([type, version, document]) => ({ type: String(type), text: `{"type":${JSON.stringify(String(type))},"version":${Number(version)},"document":${String(document)}}` }))
          .sort((a, b) => byCodePoint(a.type, b.type))
          .map(entry => entry.text);
        return `{"live":[${versions.join(',')}]}`;
      }
      case 'draft': {
        const row = (await this.#snapshot('document', 'SELECT document FROM dev_schema_drafts WHERE namespace = ?1 AND schema = ?2', [ns, read.type]))[0];
        return row === undefined ? '{"draft":null}' : `{"draft":{"type":${JSON.stringify(read.type)},"document":${String(row[0])}}}`;
      }
      case 'row':
        return `{"row":${(await this.#rows(read.type, read.id))[0] ?? 'null'}}`;
      case 'rows':
        return `{"rows":[${(await this.#rows(read.type)).join(',')}]}`;
      case 'subRows':
        return `{"subRows":[${(await this.#subRowsText(read.type, read.id, read.useId, read.table)).map(entry => entry.text).join(',')}]}`;
      case 'tableSubRows':
        return `{"tableSubRows":[${(await this.#tableSubRowsText(read.type, read.useId, read.table)).join(',')}]}`;
      case 'sharedRow': {
        const held = await this.#sharedHeld(read.type, read.useId, read.table, read.key);
        return held === undefined ? '{"sharedRow":null}' : `{"sharedRow":${this.#text({ key: read.key, values: this.#sharedValues(held.data), version: held.version })}}`;
      }
      case 'armed': {
        const row = (
          await this.#snapshot('at, payload', 'SELECT at, payload FROM dev_deadlines WHERE namespace = ?1 AND schema = ?2 AND id = ?3 AND use_id = ?4 AND name = ?5', [ns, read.type, read.id, read.useId, read.name])
        )[0];
        return row === undefined ? '{"armed":null}' : `{"armed":{"at":${Number(row[0])},"payload":${String(row[1])}}}`;
      }
      default:
        throw new RefusalError(refusalOf('internal', `the development store answers no read of this kind: ${JSON.stringify(read)}`));
    }
  }

  /**
   * Applies a unit as one batch: the request's fences, then its writes,
   * each that must change one row followed by its guard. False, with none
   * applied, when a fence or a guard failed, and a RefusalError, with none
   * applied, when the unit creates a row of an id the table holds.
   */
  async apply(unit: Unit): Promise<boolean> {
    let statements: Statement[];
    try {
      const planned = await this.#plan(unit);
      if (planned === undefined) {
        return false;
      }
      statements = planned;
    } catch (error) {
      throw failed(error);
    }
    // The reads the batch fences are spent with it: a read after it fences
    // the next unit, if any.
    const fences = this.#fences;
    this.#fences = [];
    const batch = [
      ...fences.map(fence => this.db.prepare(`SELECT CASE WHEN (${fence.sql}) IS ?${fence.params.length + 1} THEN 1 ELSE json_extract('{}', ?${fence.params.length + 2}) END AS fenced`).bind(...fence.params, fence.answer, MOVED)),
      ...statements.map(statement => this.db.prepare(statement.sql).bind(...statement.params)),
    ];
    try {
      await this.db.batch(batch);
      return true;
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      if (message.includes(MOVED)) {
        return false;
      }
      const at = message.indexOf(CONFLICT);
      if (at >= 0) {
        const write = unit.writes[Number.parseInt(message.slice(at + CONFLICT.length), 10)] as Extract<StoreWrite, { write: 'insert' }> | undefined;
        throw new RefusalError(refusalOf('conflict', write === undefined ? 'a row of the id already exists' : `${write.type} ${write.id} already exists`));
      }
      throw failed(error);
    }
  }

  // plan writes a unit's statements: undefined when a row a write merges
  // into is not there, which is a moved row.
  async #plan(unit: Unit): Promise<Statement[] | undefined> {
    const ns = this.#namespace;
    const out: Statement[] = [];
    const run = (sql: string, ...params: D1Value[]) => out.push({ sql, params });
    // one adds a write held to change one row.
    const one = (sql: string, ...params: D1Value[]) => {
      run(sql, ...params);
      run(CHANGED_ONE, MOVED);
    };
    const dropRow = (type: string, id: string) => {
      for (const sub of this.#subTables.values()) {
        run(`DELETE FROM ${sub} WHERE namespace = ?1 AND schema = ?2 AND id = ?3`, ns, type, id);
      }
      run('DELETE FROM dev_deadlines WHERE namespace = ?1 AND schema = ?2 AND id = ?3', ns, type, id);
    };
    // What the unit's earlier writes left of a sub-table's or a shared
    // table's row, by its key: its text and version, or null for none, so a
    // later write of it in the unit merges into what the batch will hold.
    const subRows = new Map<string, string | null>();
    const shared = new Map<string, { data: string; version: number } | null>();

    for (const [index, write] of unit.writes.entries()) {
      switch (write.write) {
        case 'putDraft':
          run(
            `INSERT INTO dev_schema_drafts (namespace, schema, document) VALUES (?1, ?2, ?3)
                     ON CONFLICT (namespace, schema) DO UPDATE SET document = excluded.document`,
            ns,
            write.type,
            this.#text(write.document),
          );
          break;
        case 'putVersion':
          run(
            `SELECT CASE WHEN (SELECT COALESCE(MAX(version), 0) FROM dev_schema_versions WHERE namespace = ?1 AND schema = ?2) = ?3
                     THEN 1 ELSE json_extract('{}', ?4) END AS fenced`,
            ns,
            write.type,
            write.version - 1,
            MOVED,
          );
          run('INSERT INTO dev_schema_versions (namespace, schema, version, document) VALUES (?1, ?2, ?3, ?4)', ns, write.type, write.version, this.#text(write.document));
          run('DELETE FROM dev_schema_drafts WHERE namespace = ?1 AND schema = ?2', ns, write.type);
          break;
        case 'insert':
          run(
            `SELECT CASE WHEN EXISTS (SELECT 1 FROM dev_instances WHERE namespace = ?1 AND schema = ?2 AND id = ?3)
                     THEN json_extract('{}', ?4) ELSE 1 END AS fenced`,
            ns,
            write.type,
            write.id,
            `${CONFLICT}${index}`,
          );
          run('INSERT INTO dev_instances (namespace, schema, id, version, data, owned) VALUES (?1, ?2, ?3, 1, ?4, ?5)', ns, write.type, write.id, this.#text(write.data), this.#text(write.owned));
          break;
        case 'update':
          one(
            `UPDATE dev_instances SET data = ?1, owned = ?2, version = version + 1
                     WHERE namespace = ?3 AND schema = ?4 AND id = ?5 AND version = ?6`,
            this.#text(write.data),
            this.#text(write.owned),
            ns,
            write.type,
            write.id,
            write.expected,
          );
          break;
        case 'rewrite':
          one('UPDATE dev_instances SET data = ?1, owned = ?2 WHERE namespace = ?3 AND schema = ?4 AND id = ?5', this.#text(write.data), this.#text(write.owned), ns, write.type, write.id);
          break;
        case 'delete':
          if (write.expected !== undefined && write.expected !== null) {
            one('DELETE FROM dev_instances WHERE namespace = ?1 AND schema = ?2 AND id = ?3 AND version = ?4', ns, write.type, write.id, write.expected);
          } else {
            one('DELETE FROM dev_instances WHERE namespace = ?1 AND schema = ?2 AND id = ?3', ns, write.type, write.id);
          }
          dropRow(write.type, write.id);
          break;
        case 'gone': {
          // A row of the id the batch finds gone: its sub-table rows and
          // deadlines go, each delete held to the row being gone then.
          const gone = 'NOT EXISTS (SELECT 1 FROM dev_instances WHERE namespace = ?1 AND schema = ?2 AND id = ?3)';
          for (const sub of this.#subTables.values()) {
            run(`DELETE FROM ${sub} WHERE namespace = ?1 AND schema = ?2 AND id = ?3 AND ${gone}`, ns, write.type, write.id);
          }
          run(`DELETE FROM dev_deadlines WHERE namespace = ?1 AND schema = ?2 AND id = ?3 AND ${gone}`, ns, write.type, write.id);
          break;
        }
        case 'subRow': {
          const sub = this.#subTable(write.behavior);
          const at = tuple(sub, write.type, write.id, write.useId, write.table, write.key);
          const change = write.change;
          switch (change.kind) {
            case 'insert': {
              const values: Record<string, unknown> = {};
              for (const [name, value] of Object.entries(change.values)) {
                if (value !== null) values[name] = value;
              }
              const data = this.#text(values);
              one(
                `INSERT INTO ${sub} (namespace, schema, id, use_id, tbl, key, data)
                                 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7) ON CONFLICT DO NOTHING`,
                ns,
                write.type,
                write.id,
                write.useId,
                write.table,
                write.key,
                data,
              );
              subRows.set(at, data);
              break;
            }
            case 'update': {
              let held = subRows.get(at);
              if (held === undefined) {
                const rows = await this.#all(
                  `SELECT data FROM ${sub} WHERE namespace = ?1 AND schema = ?2 AND id = ?3 AND use_id = ?4 AND tbl = ?5 AND key = ?6`,
                  ns,
                  write.type,
                  write.id,
                  write.useId,
                  write.table,
                  write.key,
                );
                held = rows[0] === undefined ? null : String(rows[0].data);
              }
              if (held === null) {
                return undefined;
              }
              const data = this.#text(merged(this.#codec.parse(held) as Record<string, unknown>, change.values));
              one(
                `UPDATE ${sub} SET data = ?1 WHERE namespace = ?2 AND schema = ?3 AND id = ?4 AND use_id = ?5 AND tbl = ?6 AND key = ?7 AND data = ?8`,
                data,
                ns,
                write.type,
                write.id,
                write.useId,
                write.table,
                write.key,
                held,
              );
              subRows.set(at, data);
              break;
            }
            case 'delete':
              one(`DELETE FROM ${sub} WHERE namespace = ?1 AND schema = ?2 AND id = ?3 AND use_id = ?4 AND tbl = ?5 AND key = ?6`, ns, write.type, write.id, write.useId, write.table, write.key);
              subRows.set(at, null);
              break;
            default:
              throw new RefusalError(refusalOf('internal', `the development store takes no sub-table change of this kind: ${JSON.stringify(change)}`));
          }
          break;
        }
        case 'sharedRow': {
          const at = tuple(write.type, write.useId, write.table, write.key);
          const change = write.change;
          switch (change.kind) {
            case 'insert': {
              const data = this.#text(change.values);
              one(
                `INSERT INTO dev_shared (namespace, schema, use_id, tbl, key, data, version)
                     VALUES (?1, ?2, ?3, ?4, ?5, ?6, 1) ON CONFLICT DO NOTHING`,
                ns,
                write.type,
                write.useId,
                write.table,
                write.key,
                data,
              );
              shared.set(at, { data, version: 1 });
              break;
            }
            case 'update': {
              let held = shared.get(at);
              if (held === undefined) {
                const rows = await this.#all(
                  'SELECT data, version FROM dev_shared WHERE namespace = ?1 AND schema = ?2 AND use_id = ?3 AND tbl = ?4 AND key = ?5',
                  ns,
                  write.type,
                  write.useId,
                  write.table,
                  write.key,
                );
                held = rows[0] === undefined ? null : { data: String(rows[0].data), version: Number(rows[0].version) };
              }
              if (held === null) {
                return undefined;
              }
              const data = this.#text(merged(this.#sharedValues(held.data), change.values));
              one(
                `UPDATE dev_shared SET data = ?1, version = version + 1
                         WHERE namespace = ?2 AND schema = ?3 AND use_id = ?4 AND tbl = ?5 AND key = ?6 AND version = ?7 AND data = ?8`,
                data,
                ns,
                write.type,
                write.useId,
                write.table,
                write.key,
                change.expectedVersion,
                held.data,
              );
              shared.set(at, { data, version: change.expectedVersion + 1 });
              break;
            }
            // A delete held to its version (D147): one a writer moved or
            // deleted first deletes nothing, and the command runs again.
            case 'delete':
              one(
                'DELETE FROM dev_shared WHERE namespace = ?1 AND schema = ?2 AND use_id = ?3 AND tbl = ?4 AND key = ?5 AND version = ?6',
                ns,
                write.type,
                write.useId,
                write.table,
                write.key,
                change.expectedVersion,
              );
              shared.set(at, null);
              break;
            default:
              throw new RefusalError(refusalOf('internal', `the development store takes no shared-table change of this kind: ${JSON.stringify(change)}`));
          }
          break;
        }
        case 'dropUse': {
          const sub = this.#subTables.get(write.behavior);
          if (sub !== undefined) {
            run(`DELETE FROM ${sub} WHERE namespace = ?1 AND schema = ?2 AND use_id = ?3`, ns, write.type, write.useId);
          }
          run('DELETE FROM dev_shared WHERE namespace = ?1 AND schema = ?2 AND use_id = ?3', ns, write.type, write.useId);
          break;
        }
        case 'arm':
          run(
            `INSERT INTO dev_deadlines (namespace, schema, id, use_id, name, at, due, payload)
                     VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?6, ?7)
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
          break;
        case 'clear':
          run('DELETE FROM dev_deadlines WHERE namespace = ?1 AND schema = ?2 AND id = ?3 AND use_id = ?4 AND name = ?5', ns, write.type, write.id, write.useId, write.name);
          break;
        case 'clearUse':
          run('DELETE FROM dev_deadlines WHERE namespace = ?1 AND schema = ?2 AND use_id = ?3', ns, write.type, write.useId);
          break;
        case 'spend':
          one('DELETE FROM dev_deadlines WHERE namespace = ?1 AND schema = ?2 AND id = ?3 AND use_id = ?4 AND name = ?5 AND at = ?6', ns, write.type, write.id, write.useId, write.name, write.at);
          break;
        case 'release':
          one('UPDATE dev_deadlines SET due = ?1 WHERE namespace = ?2 AND schema = ?3 AND id = ?4 AND use_id = ?5 AND name = ?6', write.due, ns, write.type, write.id, write.useId, write.name);
          break;
        case 'event':
          run(
            'INSERT INTO dev_events (namespace, schema, id, use_id, kind, at, payload) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)',
            ns,
            write.type,
            write.id,
            write.useId,
            write.kind,
            write.at,
            this.#text(write.payload ?? null),
          );
          break;
        case 'change':
          run('INSERT INTO dev_changes (namespace, schema, id, change) VALUES (?1, ?2, ?3, ?4)', ns, write.type, write.id, this.#text(write.change));
          break;
        case 'dequeue':
          one('DELETE FROM dev_changes WHERE namespace = ?1 AND seq = ?2', ns, write.seq);
          break;
        default:
          throw new RefusalError(refusalOf('internal', `the development store takes no write of this kind: ${JSON.stringify(write)}`));
      }
    }
    return out;
  }
}
