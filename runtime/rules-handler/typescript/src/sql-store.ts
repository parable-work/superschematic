// Shared development layout operations for SQLite and Postgres (D117).
// SQL tags bind each value via the dialect. Only table names and collation
// clauses constructed here enter the statement text. The drivers run the
// resulting steps immediately on SQLite and in order on one pg connection.

import type { DueDeadline, Layout, QueuedChange, QueuedEvent, StoreRead, StoreWrite, Unit } from './contract.js';
import { refusalOf, RefusalError } from './host.js';
import { encode, raw, RawJson, type Codec } from './json.js';
import type { Result, Steps, Timing } from './steps.js';

/** A value a statement binds. */
export type SqlValue = string | number | bigint | null | Uint8Array;

// The SQL, D1 and memory stores stop a write when its fence no longer holds.
export class Moved extends Error {}

/** Code point order, as Rust and SQLite's BINARY collation order text. */
export function byCodePoint(a: string, b: string): number {
  const end = Math.min(a.length, b.length);
  for (let i = 0; i < end;) {
    const x = a.codePointAt(i)!;
    const y = b.codePointAt(i)!;
    if (x !== y) return x - y;
    i += x > 0xffff ? 2 : 1;
  }
  return a.length - b.length;
}

// Number(column) accepts SQLite's integer or bigint and pg's BIGINT text.
type Row = Record<string, unknown>;

/** A sub-table's or a shared table's row with a change's values merged into it: a null removes a value. */
function merged(data: Record<string, unknown>, values: Record<string, unknown>): Record<string, unknown> {
  for (const [name, value] of Object.entries(values)) {
    if (value === null) delete data[name];
    else data[name] = value;
  }
  return data;
}

interface Dialect {
  table(name: string): string;
  bind(position: number): string;
  collation: string;
  failed(error: unknown): RefusalError;
  /** Postgres leaves statement failures to the enclosing transaction. */
  rollbackOnStatementError: boolean;
  rollback: string;
  release: string;
}

class SqlText {
  constructor(readonly text: string) {}
}

type Argument = SqlValue | SqlText;
type Statement = { kind: 'exec'; sql: string } | { kind: 'get' | 'all' | 'run'; sql: string; params: SqlValue[] };
export type SqlSteps<T> = Steps<T, Statement>;

type SubRow = { key: string; values: Record<string, unknown> };
type SharedRow = SubRow & { version: number };
type Armed = { useId: string; name: string; at: number; payload: unknown };

export function createSubTable(quoted: string): string {
  return `CREATE TABLE IF NOT EXISTS ${quoted} (
                   namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL, use_id TEXT NOT NULL, tbl TEXT NOT NULL,
                   key TEXT NOT NULL, data TEXT NOT NULL,
                   PRIMARY KEY (namespace, schema, id, use_id, tbl, key));`;
}

export abstract class SqlStore<Mode extends Timing> {
  readonly #codec: Codec;
  readonly #dialect: Dialect;
  readonly #collation: SqlText;
  readonly #subTables = new Map<string, SqlText>();
  #namespace = 'default';

  protected constructor(layout: Layout, codec: Codec, dialect: Dialect) {
    this.#codec = codec;
    this.#dialect = dialect;
    this.#collation = new SqlText(dialect.collation);
    // The same order as Layout::new's BTreeMap.
    for (const behavior of [...layout.behaviors].sort((a, b) => byCodePoint(a.name, b.name))) {
      if (!behavior.rowTables) continue;
      const key = behavior.storageKey.replaceAll('"', '""');
      this.#subTables.set(behavior.name, this.#t(`"dev_sub_${key}"`));
    }
  }

  protected subTableNames(): string[] {
    return Array.from(this.#subTables.values(), table => table.text);
  }

  protected abstract execute<T>(steps: SqlSteps<T>): Result<T, Mode>;

  // Translate failures at the request boundary, including failed savepoint
  // commands. Direct inspection helpers keep reporting driver errors.
  #request<T>(steps: SqlSteps<T>): Result<T, Mode> {
    return this.execute(this.#checked(steps));
  }

  *#checked<T>(steps: SqlSteps<T>): SqlSteps<T> {
    try {
      return yield* steps;
    } catch (error) {
      throw this.#dialect.failed(error);
    }
  }

  #t(table: string): SqlText {
    return new SqlText(this.#dialect.table(table));
  }

  #statement(kind: 'get' | 'all' | 'run', parts: TemplateStringsArray, args: Argument[]): Statement {
    let sql = parts[0];
    const params: SqlValue[] = [];
    for (const [index, arg] of args.entries()) {
      if (arg instanceof SqlText) {
        sql += arg.text;
      } else {
        params.push(arg);
        sql += this.#dialect.bind(params.length);
      }
      sql += parts[index + 1];
    }
    return { kind, sql, params };
  }

  *#get(parts: TemplateStringsArray, ...args: Argument[]): SqlSteps<Row | undefined> {
    return (yield this.#statement('get', parts, args)) as Row | undefined;
  }

  *#all(parts: TemplateStringsArray, ...args: Argument[]): SqlSteps<Row[]> {
    return (yield this.#statement('all', parts, args)) as Row[];
  }

  *#run(parts: TemplateStringsArray, ...args: Argument[]): SqlSteps<number> {
    return (yield this.#statement('run', parts, args)) as number;
  }

  // A fence holds only if exactly one row changed.
  *#one(parts: TemplateStringsArray, ...args: Argument[]): SqlSteps<void> {
    if ((yield* this.#run(parts, ...args)) !== 1) throw new Moved();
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
  namespaces(): Result<string[], Mode> {
    return this.#request(this.#namespaces());
  }

  *#namespaces(): SqlSteps<string[]> {
    const seen = new Set<string>([this.#namespace]);
    const rows = yield* this.#all`SELECT namespace FROM ${this.#t('dev_schema_versions')}
      UNION SELECT namespace FROM ${this.#t('dev_schema_drafts')}
      UNION SELECT namespace FROM ${this.#t('dev_instances')}
      UNION SELECT namespace FROM ${this.#t('dev_deadlines')}
      UNION SELECT namespace FROM ${this.#t('dev_events')}
      UNION SELECT namespace FROM ${this.#t('dev_changes')}
      UNION SELECT namespace FROM ${this.#t('dev_shared')}`;
    for (const row of rows) {
      seen.add(String(row.namespace));
    }
    return [...seen].sort(byCodePoint);
  }

  #text(value: unknown): string {
    return encode(value, this.#codec);
  }

  #subTable(behavior: string): SqlText {
    const table = this.#subTables.get(behavior);
    if (table === undefined) {
      throw new RefusalError(refusalOf('internal', `the development store keeps no sub-table of ${behavior}, which declares none`));
    }
    return table;
  }

  #rowJson(id: string, row: Row): string {
    return `{"id":${JSON.stringify(id)},"version":${Number(row.version)},"data":${String(row.data)},"owned":${String(row.owned)}}`;
  }

  *#row(type: string, id: string): SqlSteps<string | undefined> {
    const row = yield* this.#get`SELECT version, data, owned FROM ${this.#t('dev_instances')}
      WHERE namespace = ${this.#namespace} AND schema = ${type} AND id = ${id}`;
    return row === undefined ? undefined : this.#rowJson(id, row);
  }

  *#rows(type: string): SqlSteps<string[]> {
    const rows = yield* this.#all`SELECT id, version, data, owned FROM ${this.#t('dev_instances')}
      WHERE namespace = ${this.#namespace} AND schema = ${type}
      ORDER BY id${this.#collation}`;
    return rows.map(row => this.#rowJson(String(row.id), row));
  }

  *#subRowsText(type: string, id: string, useId: string, table: string): SqlSteps<{ key: string; text: string }[]> {
    const out: { key: string; text: string }[] = [];
    for (const subTable of this.#subTables.values()) {
      const rows = yield* this.#all`SELECT key, data FROM ${subTable}
        WHERE namespace = ${this.#namespace} AND schema = ${type} AND id = ${id}
          AND use_id = ${useId} AND tbl = ${table}`;
      for (const row of rows) {
        const key = String(row.key);
        out.push({ key, text: `{"key":${JSON.stringify(key)},"values":${String(row.data)}}` });
      }
    }
    return out.sort((a, b) => byCodePoint(a.key, b.key));
  }

  *#tableSubRowsText(type: string, useId: string, table: string): SqlSteps<string[]> {
    const out: { id: string; key: string; text: string }[] = [];
    for (const subTable of this.#subTables.values()) {
      const rows = yield* this.#all`SELECT id, key, data FROM ${subTable}
        WHERE namespace = ${this.#namespace} AND schema = ${type}
          AND use_id = ${useId} AND tbl = ${table}`;
      for (const row of rows) {
        const id = String(row.id);
        const key = String(row.key);
        out.push({ id, key, text: `{"id":${JSON.stringify(id)},"row":{"key":${JSON.stringify(key)},"values":${String(row.data)}}}` });
      }
    }
    return out.sort((a, b) => byCodePoint(a.id, b.id) || byCodePoint(a.key, b.key)).map(entry => entry.text);
  }

  // The values of a shared table's row with its version, a null among them
  // left out, as SharedRow::new reads them.
  *#shared(type: string, useId: string, table: string, key: string): SqlSteps<{ values: Record<string, unknown>; version: number } | undefined> {
    const row = yield* this.#get`SELECT data, version FROM ${this.#t('dev_shared')}
      WHERE namespace = ${this.#namespace} AND schema = ${type}
        AND use_id = ${useId} AND tbl = ${table} AND key = ${key}`;
    if (row === undefined) return undefined;
    const values = this.#codec.parse(String(row.data)) as Record<string, unknown>;
    for (const [name, value] of Object.entries(values)) {
      if (value === null) delete values[name];
    }
    return { values, version: Number(row.version) };
  }

  /** A row's rows of one use's sub-table, in key order. */
  subRows(type: string, id: string, useId: string, table: string): Result<SubRow[], Mode> {
    return this.execute(this.#subRows(type, id, useId, table));
  }

  *#subRows(type: string, id: string, useId: string, table: string): SqlSteps<SubRow[]> {
    return (yield* this.#subRowsText(type, id, useId, table)).map(entry => this.#codec.parse(entry.text) as SubRow);
  }

  /** The row of a key of a use's shared table, with its version. */
  sharedRow(type: string, useId: string, table: string, key: string): Result<SharedRow | undefined, Mode> {
    return this.execute(this.#sharedRow(type, useId, table, key));
  }

  *#sharedRow(type: string, useId: string, table: string, key: string): SqlSteps<SharedRow | undefined> {
    const held = yield* this.#shared(type, useId, table, key);
    return held === undefined ? undefined : { key, ...held };
  }

  /** A row's armed deadlines: each its use, name, time and payload, by use and name. */
  armed(type: string, id: string): Result<Armed[], Mode> {
    return this.execute(this.#armed(type, id));
  }

  *#armed(type: string, id: string): SqlSteps<Armed[]> {
    const rows = yield* this.#all`SELECT use_id, name, at, payload FROM ${this.#t('dev_deadlines')}
      WHERE namespace = ${this.#namespace} AND schema = ${type} AND id = ${id}
      ORDER BY use_id${this.#collation}, name${this.#collation}`;
    return rows.map(row => ({ useId: String(row.use_id), name: String(row.name), at: Number(row.at), payload: this.#codec.parse(String(row.payload)) }));
  }

  due(now: number): Result<DueDeadline[], Mode> {
    return this.#request(this.#due(now));
  }

  *#due(now: number): SqlSteps<DueDeadline[]> {
    const rows = yield* this.#all`SELECT schema, id, use_id, name, at, payload FROM ${this.#t('dev_deadlines')}
      WHERE namespace = ${this.#namespace} AND due <= ${now}
      ORDER BY due, schema${this.#collation}, id${this.#collation}, use_id${this.#collation}, name${this.#collation}`;
    return rows.map(row => ({
      type: String(row.schema),
      id: String(row.id),
      useId: String(row.use_id),
      name: String(row.name),
      at: Number(row.at),
      payload: raw(String(row.payload)),
    }));
  }

  queued(): Result<QueuedChange[], Mode> {
    return this.#request(this.#queued());
  }

  *#queued(): SqlSteps<QueuedChange[]> {
    const rows = yield* this.#all`SELECT seq, schema, id, change FROM ${this.#t('dev_changes')}
      WHERE namespace = ${this.#namespace}
      ORDER BY seq`;
    return rows.map(row => ({ seq: Number(row.seq), type: String(row.schema), id: String(row.id), change: raw(String(row.change)) }));
  }

  events(after: number): Result<QueuedEvent[], Mode> {
    return this.#request(this.#events(after));
  }

  *#events(after: number): SqlSteps<QueuedEvent[]> {
    const rows = yield* this.#all`SELECT seq, schema, id, use_id, kind, at, payload FROM ${this.#t('dev_events')}
      WHERE namespace = ${this.#namespace} AND seq > ${after}
      ORDER BY seq`;
    return rows.map(row => ({
      seq: Number(row.seq),
      type: String(row.schema),
      id: String(row.id),
      useId: String(row.use_id),
      kind: String(row.kind),
      at: Number(row.at),
      payload: raw(String(row.payload)),
    }));
  }

  read(read: StoreRead): Result<RawJson, Mode> {
    return this.#request(this.#read(read));
  }

  *#read(read: StoreRead): SqlSteps<RawJson> {
    return raw(yield* this.#readText(read));
  }

  *#readText(read: StoreRead): SqlSteps<string> {
    switch (read.kind) {
      case 'live': {
        const versions = this.#t('dev_schema_versions');
        const rows = yield* this.#all`SELECT schema, version, document FROM ${versions} AS v
          WHERE namespace = ${this.#namespace}
            AND version = (SELECT MAX(version) FROM ${versions} WHERE namespace = v.namespace AND schema = v.schema)
          ORDER BY schema${this.#collation}`;
        return `{"live":[${rows.map(row => `{"type":${JSON.stringify(String(row.schema))},"version":${Number(row.version)},"document":${String(row.document)}}`).join(',')}]}`;
      }
      case 'draft': {
        const row = yield* this.#get`SELECT document FROM ${this.#t('dev_schema_drafts')}
          WHERE namespace = ${this.#namespace} AND schema = ${read.type}`;
        return row === undefined ? '{"draft":null}' : `{"draft":{"type":${JSON.stringify(read.type)},"document":${String(row.document)}}}`;
      }
      case 'row':
        return `{"row":${(yield* this.#row(read.type, read.id)) ?? 'null'}}`;
      case 'rows':
        return `{"rows":[${(yield* this.#rows(read.type)).join(',')}]}`;
      case 'subRows':
        return `{"subRows":[${(yield* this.#subRowsText(read.type, read.id, read.useId, read.table)).map(entry => entry.text).join(',')}]}`;
      case 'tableSubRows':
        return `{"tableSubRows":[${(yield* this.#tableSubRowsText(read.type, read.useId, read.table)).join(',')}]}`;
      case 'sharedRow': {
        const held = yield* this.#shared(read.type, read.useId, read.table, read.key);
        return held === undefined ? '{"sharedRow":null}' : `{"sharedRow":${this.#text({ key: read.key, values: held.values, version: held.version })}}`;
      }
      case 'armed': {
        const row = yield* this.#get`SELECT at, payload FROM ${this.#t('dev_deadlines')}
          WHERE namespace = ${this.#namespace} AND schema = ${read.type} AND id = ${read.id}
            AND use_id = ${read.useId} AND name = ${read.name}`;
        return row === undefined ? '{"armed":null}' : `{"armed":{"at":${Number(row.at)},"payload":${String(row.payload)}}}`;
      }
      default:
        throw new RefusalError(refusalOf('internal', `the development store answers no read of this kind: ${JSON.stringify(read)}`));
    }
  }

  apply(unit: Unit): Result<boolean, Mode> {
    return this.#request(this.#apply(unit));
  }

  *#apply(unit: Unit): SqlSteps<boolean> {
    yield { kind: 'exec', sql: 'SAVEPOINT dev_unit' };
    try {
      for (const write of unit.writes) {
        yield* this.#write(write);
      }
    } catch (error) {
      // A failed pg statement aborts the transaction. The host rolls it
      // back. A refusal or a failed fence leaves it usable on both stores.
      if (this.#dialect.rollbackOnStatementError || error instanceof RefusalError || error instanceof Moved) {
        yield { kind: 'exec', sql: this.#dialect.rollback };
      }
      if (error instanceof Moved) return false;
      throw error;
    }
    yield { kind: 'exec', sql: this.#dialect.release };
    return true;
  }

  *#dropRow(type: string, id: string): SqlSteps<void> {
    for (const subTable of this.#subTables.values()) {
      yield* this.#run`DELETE FROM ${subTable} WHERE namespace = ${this.#namespace} AND schema = ${type} AND id = ${id}`;
    }
    yield* this.#run`DELETE FROM ${this.#t('dev_deadlines')}
      WHERE namespace = ${this.#namespace} AND schema = ${type} AND id = ${id}`;
  }

  *#write(write: StoreWrite): SqlSteps<void> {
    const ns = this.#namespace;
    const instances = this.#t('dev_instances');
    const deadlines = this.#t('dev_deadlines');
    const shared = this.#t('dev_shared');
    switch (write.write) {
      case 'putDraft':
        yield* this.#run`INSERT INTO ${this.#t('dev_schema_drafts')} (namespace, schema, document)
          VALUES (${ns}, ${write.type}, ${this.#text(write.document)})
          ON CONFLICT (namespace, schema) DO UPDATE SET document = excluded.document`;
        return;
      case 'putVersion': {
        const versions = this.#t('dev_schema_versions');
        const row = yield* this.#get`SELECT COALESCE(MAX(version), 0) AS live FROM ${versions}
          WHERE namespace = ${ns} AND schema = ${write.type}`;
        if (Number(row?.live ?? 0) !== write.version - 1) {
          throw new Moved();
        }
        yield* this.#run`INSERT INTO ${versions} (namespace, schema, version, document)
          VALUES (${ns}, ${write.type}, ${write.version}, ${this.#text(write.document)})`;
        yield* this.#run`DELETE FROM ${this.#t('dev_schema_drafts')} WHERE namespace = ${ns} AND schema = ${write.type}`;
        return;
      }
      case 'insert': {
        const existing = yield* this.#get`SELECT 1 AS held FROM ${instances}
          WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id}`;
        if (existing !== undefined) {
          throw new RefusalError(refusalOf('conflict', `${write.type} ${write.id} already exists`));
        }
        yield* this.#run`INSERT INTO ${instances} (namespace, schema, id, version, data, owned)
          VALUES (${ns}, ${write.type}, ${write.id}, 1, ${this.#text(write.data)}, ${this.#text(write.owned)})`;
        return;
      }
      case 'update':
        yield* this.#one`UPDATE ${instances} SET data = ${this.#text(write.data)}, owned = ${this.#text(write.owned)}, version = version + 1
          WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id} AND version = ${write.expected}`;
        return;
      case 'rewrite':
        yield* this.#one`UPDATE ${instances} SET data = ${this.#text(write.data)}, owned = ${this.#text(write.owned)}
          WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id}`;
        return;
      case 'delete':
        if (write.expected !== undefined && write.expected !== null) {
          yield* this.#one`DELETE FROM ${instances}
            WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id}
              AND version = ${write.expected}`;
        } else {
          yield* this.#one`DELETE FROM ${instances} WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id}`;
        }
        yield* this.#dropRow(write.type, write.id);
        return;
      case 'gone':
        if ((yield* this.#row(write.type, write.id)) === undefined) {
          yield* this.#dropRow(write.type, write.id);
        }
        return;
      case 'subRow': {
        const subTable = this.#subTable(write.behavior);
        const change = write.change;
        switch (change.kind) {
          case 'insert': {
            const values = merged({}, change.values);
            yield* this.#one`INSERT INTO ${subTable} (namespace, schema, id, use_id, tbl, key, data)
              VALUES (${ns}, ${write.type}, ${write.id}, ${write.useId}, ${write.table}, ${write.key}, ${this.#text(values)})
              ON CONFLICT DO NOTHING`;
            return;
          }
          case 'update': {
            const held = yield* this.#get`SELECT data FROM ${subTable}
              WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id}
                AND use_id = ${write.useId} AND tbl = ${write.table} AND key = ${write.key}`;
            if (held === undefined) {
              throw new Moved();
            }
            const data = merged(this.#codec.parse(String(held.data)) as Record<string, unknown>, change.values);
            yield* this.#one`UPDATE ${subTable} SET data = ${this.#text(data)}
              WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id}
                AND use_id = ${write.useId} AND tbl = ${write.table} AND key = ${write.key}`;
            return;
          }
          case 'delete':
            yield* this.#one`DELETE FROM ${subTable}
              WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id}
                AND use_id = ${write.useId} AND tbl = ${write.table} AND key = ${write.key}`;
            return;
          default:
            throw new RefusalError(refusalOf('internal', `the development store takes no sub-table change of this kind: ${JSON.stringify(change)}`));
        }
      }
      case 'sharedRow': {
        const change = write.change;
        switch (change.kind) {
          case 'insert':
            yield* this.#one`INSERT INTO ${shared} (namespace, schema, use_id, tbl, key, data, version)
              VALUES (${ns}, ${write.type}, ${write.useId}, ${write.table}, ${write.key}, ${this.#text(change.values)}, 1)
              ON CONFLICT DO NOTHING`;
            return;
          case 'update': {
            const held = yield* this.#shared(write.type, write.useId, write.table, write.key);
            if (held === undefined) {
              throw new Moved();
            }
            yield* this.#one`UPDATE ${shared} SET data = ${this.#text(merged(held.values, change.values))}, version = version + 1
              WHERE namespace = ${ns} AND schema = ${write.type}
                AND use_id = ${write.useId} AND tbl = ${write.table} AND key = ${write.key} AND version = ${change.expectedVersion}`;
            return;
          }
          // A delete held to its version (D147): one a writer moved or
          // deleted first deletes nothing, and the command runs again.
          case 'delete':
            yield* this.#one`DELETE FROM ${shared}
              WHERE namespace = ${ns} AND schema = ${write.type}
                AND use_id = ${write.useId} AND tbl = ${write.table} AND key = ${write.key} AND version = ${change.expectedVersion}`;
            return;
          default:
            throw new RefusalError(refusalOf('internal', `the development store takes no shared-table change of this kind: ${JSON.stringify(change)}`));
        }
      }
      case 'dropUse': {
        const subTable = this.#subTables.get(write.behavior);
        if (subTable !== undefined) {
          yield* this.#run`DELETE FROM ${subTable} WHERE namespace = ${ns} AND schema = ${write.type} AND use_id = ${write.useId}`;
        }
        yield* this.#run`DELETE FROM ${shared} WHERE namespace = ${ns} AND schema = ${write.type} AND use_id = ${write.useId}`;
        return;
      }
      case 'arm':
        yield* this.#run`INSERT INTO ${deadlines} (namespace, schema, id, use_id, name, at, due, payload)
          VALUES (${ns}, ${write.type}, ${write.id}, ${write.useId}, ${write.name}, ${write.at}, ${write.at}, ${this.#text(write.payload ?? null)})
          ON CONFLICT (namespace, schema, id, use_id, name)
          DO UPDATE SET at = excluded.at, due = excluded.due, payload = excluded.payload`;
        return;
      case 'clear':
        yield* this.#run`DELETE FROM ${deadlines}
          WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id}
            AND use_id = ${write.useId} AND name = ${write.name}`;
        return;
      case 'clearUse':
        yield* this.#run`DELETE FROM ${deadlines} WHERE namespace = ${ns} AND schema = ${write.type} AND use_id = ${write.useId}`;
        return;
      case 'spend':
        yield* this.#one`DELETE FROM ${deadlines}
          WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id}
            AND use_id = ${write.useId} AND name = ${write.name} AND at = ${write.at}`;
        return;
      case 'release':
        yield* this.#one`UPDATE ${deadlines} SET due = ${write.due}
          WHERE namespace = ${ns} AND schema = ${write.type} AND id = ${write.id}
            AND use_id = ${write.useId} AND name = ${write.name}`;
        return;
      case 'event':
        yield* this.#run`INSERT INTO ${this.#t('dev_events')} (namespace, schema, id, use_id, kind, at, payload)
          VALUES (${ns}, ${write.type}, ${write.id}, ${write.useId}, ${write.kind}, ${write.at}, ${this.#text(write.payload ?? null)})`;
        return;
      case 'change':
        yield* this.#run`INSERT INTO ${this.#t('dev_changes')} (namespace, schema, id, change)
          VALUES (${ns}, ${write.type}, ${write.id}, ${this.#text(write.change)})`;
        return;
      case 'dequeue':
        yield* this.#one`DELETE FROM ${this.#t('dev_changes')} WHERE namespace = ${ns} AND seq = ${write.seq}`;
        return;
      default:
        throw new RefusalError(refusalOf('internal', `the development store takes no write of this kind: ${JSON.stringify(write)}`));
    }
  }
}
