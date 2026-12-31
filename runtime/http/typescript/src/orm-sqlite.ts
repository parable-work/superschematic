import { AsyncLocalStorage } from 'node:async_hooks';
import type { SqlDatabase, SqlPreparedStatement, SqlValue } from './d1.js';
import { ormOfRuntime, type Orm, type OrmDefinition, type OrmOptions, type OrmPool, type OrmQueryable, type OrmRuntime, type OrmSqlite } from './orm.js';
import { ftsTrigramQuery, searchTextFtsTable, unescapeLikePattern } from './search.js';

/*
The generated repositories on SQLite and D1 (D182): sqliteOrm runs a types
package's ./orm/sqlite definitions, whose statements sqlutil writes in
SQLite's words (the ones the Rust repositories run, D116), over a
SqlDatabase: a D1 binding in a Worker, or openSqlite's connection to a file
under Bun. It imports neither pg nor node:crypto, so a Worker bundles it;
the ./d1 and ./sqlite entries export it.

sqliteOrmPool is the pool the runtime runs on. A statement binds its values
as SQLite stores them: a Date as its RFC 3339 text to the millisecond, as
the schema's defaults write a time (strftime('%Y-%m-%dT%H:%M:%fZ')), so
times compare as text in order; a list, which SQLite holds as a JSON array,
as its JSON text; a bigint as a number, or its text past 2^53 - 1. A row's
UUID, time, list and JSON come back as text, which the codec reads (D79).

A SqlDatabase is one connection, which every statement of the process runs
on, so the pool runs one statement or one transaction at a time, in turn,
every pool over the connection with the others: a statement made while a
transaction runs waits for its end, and one made within it, through the
ORM or a repository of its own, runs in it rather than waiting on it. On
openSqlite's connection, which runs BEGIN and SAVEPOINT
(beginsTransactions), a transaction is BEGIN IMMEDIATE, which
takes the file's write lock as it begins, so it never fails to upgrade a
read lock while another process writes, and SQLite's is serializable
whatever isolation it names; a nested one is a savepoint. D1 runs no
interactive transaction: there a transaction's statements run in turn, each
committed as it runs, and a throw rolls none of them back. A write the
repositories make in one statement (a create, an update, a delete of a row,
a trigger's work with it) is atomic on D1 as anywhere; one of several is
not, and an implementation that needs it so writes a batch.

The pool also gives the repositories a batch in its turn (OrmSqlite), which
runs statements as one unit, a savepoint of a transaction open on a file and
D1's one atomic unit, so a write of several statements all known before the
first runs commits whole on either: createMany's inserts, an upsert's read
of its key with the upsert, an upsert of many rows. The behaviors' core runs
a table's commands over the same database (sqliteRulesStore, D103), whose
change set is one fenced batch. A write whose later statement needs an
earlier one's answer is refused on D1 by name: an upsert that seals an
Encrypted<T> field of the row it updates, and runEvent.
*/

/**
 * The most parameters a statement binds on a SQLite file and on D1
 * (sqlutil.SQLiteMaxParameters and D1MaxParameters): an upsert of many rows
 * writes a batch of as many rows as bind that many (D89).
 */
export const SQLITE_MAX_PARAMETERS = 32766;
export const D1_MAX_PARAMETERS = 100;

/** Why D1 runs a write of dependent statements as no unit, which the repositories refuse one with (D182). */
export const D1_NO_TRANSACTIONS =
  "D1 runs no interactive transaction: a transaction's statements each commit as they run, so a write whose later statement needs an earlier one's answer would commit half; write it as one batch on the binding";

/** A SqlDatabase that runs BEGIN and SAVEPOINT, as openSqlite's connection does: the pool runs an ORM's transactions on it. */
export interface TransactionalSqlDatabase extends SqlDatabase {
  readonly beginsTransactions: true;
}

/** Whether db runs BEGIN and SAVEPOINT. */
function beginsTransactions(db: SqlDatabase): db is TransactionalSqlDatabase {
  return (db as Partial<TransactionalSqlDatabase>).beginsTransactions === true;
}

/** A statement that begins, ends or marks a transaction. */
const CONTROL = /^\s*(BEGIN|COMMIT|END|ROLLBACK|SAVEPOINT|RELEASE)\b/iu;

/** A value as SQLite stores it (D182); throws for a value that is none of them. */
function bindable(value: unknown): SqlValue {
  if (value === undefined || value === null) return null;
  if (value instanceof Date) {
    if (Number.isNaN(value.getTime())) throw new Error('sqlite: an invalid Date binds as no time');
    return value.toISOString();
  }
  switch (typeof value) {
    case 'string':
    case 'number':
    case 'boolean':
      return value;
    case 'bigint':
      return Number.isSafeInteger(Number(value)) ? Number(value) : value.toString();
  }
  if (value instanceof ArrayBuffer || value instanceof Uint8Array) return value;
  if (ArrayBuffer.isView(value)) return new Uint8Array(value.buffer, value.byteOffset, value.byteLength);
  // A list, or a value the codec left as it is: SQLite holds it as JSON.
  return JSON.stringify(value, (_key, v: unknown) => (typeof v === 'bigint' ? Number(v) : v));
}

/**
 * Runs one statement or one transaction of a connection at a time, in
 * turn; a call within the one running runs at once, in it.
 */
class Turns {
  private tail: Promise<void> = Promise.resolve();
  private readonly running = new AsyncLocalStorage<object>();
  private current: object | undefined;

  async run<T>(fn: () => Promise<T>): Promise<T> {
    const held = this.running.getStore();
    if (held !== undefined && held === this.current) return fn();
    let done!: () => void;
    const finished = new Promise<void>(resolve => {
      done = resolve;
    });
    const before = this.tail;
    this.tail = before.then(() => finished);
    await before;
    const token = {};
    this.current = token;
    try {
      return await this.running.run(token, fn);
    } finally {
      this.current = undefined;
      done();
    }
  }
}

/**
 * db, whose statements bind each value as the pool's bind it (bindable):
 * the database the behaviors' core runs on (sqliteRulesStore, D103), whose
 * change sets carry the repositories' values in their codec, a time as a
 * Date and a list as an array.
 */
function bindingDatabase(db: SqlDatabase): SqlDatabase {
  return {
    prepare(sql: string): SqlPreparedStatement {
      const statement = db.prepare(sql);
      return {
        bind: (...values: SqlValue[]) => statement.bind(...values.map(bindable)),
        first: ((column?: string) => (column === undefined ? statement.first() : statement.first(column))) as SqlPreparedStatement['first'],
        all: () => statement.all(),
        run: () => statement.run(),
        raw: ((options?: { readonly columnNames?: boolean }) => statement.raw(options as { readonly columnNames: true })) as SqlPreparedStatement['raw'],
      } as SqlPreparedStatement;
    },
    batch: statements => db.batch(statements),
    exec: sql => db.exec(sql),
  };
}

/** The turns of each connection. */
const turnsOf = new WeakMap<SqlDatabase, Turns>();

/** The turns of db, which every pool over it and every caller of inSqliteTurn share. */
function turnsFor(db: SqlDatabase): Turns {
  let turns = turnsOf.get(db);
  if (turns === undefined) {
    turns = new Turns();
    turnsOf.set(db, turns);
  }
  return turns;
}

/**
 * Runs fn in a turn of its own on db, as a pool's statement or transaction
 * runs: what runs statements of its own on the connection beside the
 * repositories takes its turn with them, so the two never meet in one
 * transaction. The identity store over the file (D116) does, and so do a
 * queue's claims over db (queue-orm.ts's claimsOver, D189), so a claim, a
 * completion or a failure never runs inside a transaction a handler holds
 * open on the same connection, where its rollback would undo it. A call
 * within the running turn runs at once, in it.
 */
export function inSqliteTurn<T>(db: SqlDatabase, fn: () => Promise<T>): Promise<T> {
  return turnsFor(db).run(fn);
}

/** Confirmed FTS5 trigram virtual tables per SqlDatabase connection. */
const ftsTablesOf = new WeakMap<SqlDatabase, Set<string>>();

async function hasSearchFts(db: SqlDatabase, ftsName: string): Promise<boolean> {
  const known = ftsTablesOf.get(db);
  if (known?.has(ftsName)) return true;
  try {
    const result = await db.prepare("SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = ?1").bind(ftsName).all();
    if (result.results.length > 0) {
      let set = known;
      if (set === undefined) {
        set = new Set<string>();
        ftsTablesOf.set(db, set);
      }
      set.add(ftsName);
      return true;
    }
  } catch {
    // Fall back to LIKE if the database cannot answer sqlite_schema.
  }
  return false;
}

function skipSingleQuoted(sql: string, i: number): number {
  i++;
  while (i < sql.length) {
    if (sql[i] === "'") {
      i++;
      if (i < sql.length && sql[i] === "'") {
        i++;
        continue;
      }
      break;
    }
    i++;
  }
  return i;
}

function isIdentChar(code: number): boolean {
  return code === 95 || code === 36 || (code >= 97 && code <= 122) || (code >= 65 && code <= 90) || (code >= 48 && code <= 57);
}

function readQuotedIdent(sql: string, i: number): { raw: string; name: string; end: number } | null {
  let name = '';
  let j = i + 1;
  while (j < sql.length) {
    if (sql[j] === '"') {
      if (j + 1 < sql.length && sql[j + 1] === '"') {
        name += '"';
        j += 2;
        continue;
      }
      return name.length > 0 ? { raw: sql.slice(i, j + 1), name, end: j + 1 } : null;
    }
    name += sql[j]!;
    j++;
  }
  return null;
}

function readBareIdent(sql: string, i: number): { raw: string; name: string; end: number } | null {
  if (i > 0) {
    const prev = sql.charCodeAt(i - 1);
    if (prev === 46 || prev === 34 || isIdentChar(prev)) return null;
  }
  const ch = sql.charCodeAt(i);
  if (!(ch === 95 || (ch >= 97 && ch <= 122) || (ch >= 65 && ch <= 90))) return null;
  let j = i + 1;
  while (j < sql.length && isIdentChar(sql.charCodeAt(j))) j++;
  const ident = sql.slice(i, j);
  return { raw: ident, name: ident, end: j };
}

function readSearchLikeClause(sql: string, pos: number): { paramNum: number; end: number } | null {
  let p = pos;
  if (sql.startsWith('.search_text LIKE ?', p)) {
    p += '.search_text LIKE ?'.length;
  } else if (sql.startsWith('."search_text" LIKE ?', p)) {
    p += '."search_text" LIKE ?'.length;
  } else {
    return null;
  }
  const digitsStart = p;
  while (p < sql.length) {
    const code = sql.charCodeAt(p);
    if (code < 48 || code > 57) break;
    p++;
  }
  if (p === digitsStart) return null;
  const paramNum = Number(sql.slice(digitsStart, p));
  const suffix = " ESCAPE '\\'";
  if (!sql.startsWith(suffix, p)) return null;
  return { paramNum, end: p + suffix.length };
}

function countParamRefs(sql: string, paramNum: number): number {
  const needle = `?${paramNum}`;
  let count = 0;
  for (let i = 0; i < sql.length; ) {
    const ch = sql[i];
    if (ch === "'") {
      i = skipSingleQuoted(sql, i);
      continue;
    }
    if (ch === '"') {
      const quoted = readQuotedIdent(sql, i);
      if (quoted !== null) {
        i = quoted.end;
        continue;
      }
    }
    if (sql.startsWith(needle, i)) {
      const after = i + needle.length;
      const next = after < sql.length ? sql.charCodeAt(after) : -1;
      if (next < 48 || next > 57) {
        count++;
        i = after;
        continue;
      }
    }
    i++;
  }
  return count;
}

/**
 * Rewrites `<tbl>.search_text LIKE ?n ESCAPE '\'` conditions to use the
 * table's FTS5 trigram virtual table (`"<tbl>_search_fts"`) whenever the
 * unescaped search term has at least 3 Unicode code points (and no NUL byte)
 * and the FTS5 virtual table exists in sqlite_schema (D62, #642). Terms
 * shorter than 3 code points, synthetic projection aliases (`_search`), and
 * tables without an FTS5 index fall back transparently to LIKE.
 */
async function rewriteSqliteSearch(db: SqlDatabase, text: string, values: readonly unknown[]): Promise<{ text: string; values: readonly unknown[] }> {
  if (!text.includes('search_text') || !text.includes(' LIKE ?')) return { text, values };
  const checked = new Map<string, boolean>();
  let out = '';
  let outValues: unknown[] | null = null;
  let last = 0;
  for (let i = 0; i < text.length; ) {
    const ch = text[i];
    if (ch === "'") {
      i = skipSingleQuoted(text, i);
      continue;
    }
    let ident: { raw: string; name: string; end: number } | null;
    if (ch === '"') {
      ident = readQuotedIdent(text, i);
      if (ident === null) {
        i++;
        continue;
      }
      if (i > 0) {
        const prev = text.charCodeAt(i - 1);
        if (prev === 46 || prev === 34 || isIdentChar(prev)) {
          i = ident.end;
          continue;
        }
      }
    } else {
      ident = readBareIdent(text, i);
      if (ident === null) {
        i++;
        continue;
      }
    }
    const clause = readSearchLikeClause(text, ident.end);
    if (clause === null) {
      i = ident.end;
      continue;
    }
    if (ident.name === '_search' || clause.paramNum < 1 || clause.paramNum > values.length) {
      i = clause.end;
      continue;
    }
    const rawValue = values[clause.paramNum - 1];
    if (typeof rawValue !== 'string') {
      i = clause.end;
      continue;
    }
    const term = unescapeLikePattern(rawValue);
    if (term === null) {
      i = clause.end;
      continue;
    }
    const ftsQuery = ftsTrigramQuery(term);
    if (ftsQuery === null) {
      i = clause.end;
      continue;
    }
    const ftsName = searchTextFtsTable(ident.name);
    let hasFts = checked.get(ftsName);
    if (hasFts === undefined) {
      hasFts = await hasSearchFts(db, ftsName);
      checked.set(ftsName, hasFts);
    }
    if (!hasFts) {
      i = clause.end;
      continue;
    }
    if (outValues === null) outValues = [...values];
    let bindNum = clause.paramNum;
    if (countParamRefs(text, clause.paramNum) === 1) {
      outValues[clause.paramNum - 1] = ftsQuery;
    } else {
      outValues.push(ftsQuery);
      bindNum = outValues.length;
    }
    const quotedFts = `"${ftsName.replace(/"/gu, '""')}"`;
    out += `${text.slice(last, i)}${ident.raw}.rowid IN (SELECT rowid FROM ${quotedFts} WHERE ${quotedFts} MATCH ?${bindNum})`;
    last = clause.end;
    i = clause.end;
  }
  if (outValues === null) return { text, values };
  return { text: out + text.slice(last), values: outValues };
}

/** Runs a statement on db: its rows, and how many rows it changed, or for a read, read. */
async function statementOn(db: SqlDatabase, text: string, values: readonly unknown[]): Promise<{ rows: unknown[]; rowCount: number }> {
  const rewritten = await rewriteSqliteSearch(db, text, values);
  const result = await db
    .prepare(rewritten.text)
    .bind(...rewritten.values.map(bindable))
    .all();
  const changes = Number(result.meta?.changes ?? 0);
  return { rows: result.results, rowCount: Math.max(changes, result.results.length) };
}

/**
 * The pool the repositories run on over db (D182). A statement that begins,
 * ends or marks a transaction runs on a connection that begins them, as
 * openSqlite's does, BEGIN as BEGIN IMMEDIATE; on D1, which runs none,
 * it runs as nothing.
 */
export function sqliteOrmPool(db: SqlDatabase): OrmPool & { transaction<T>(begin: string, fn: (client: OrmQueryable) => Promise<T>): Promise<T>; readonly sqlite: OrmSqlite } {
  // Every pool over db takes its turns with the others: two ORMs opened
  // over one connection share it.
  const turns = turnsFor(db);
  const interactive = beginsTransactions(db);
  const control = async (text: string): Promise<{ rows: unknown[]; rowCount: number }> => {
    if (!interactive) return { rows: [], rowCount: 0 };
    const statement = /^\s*BEGIN\b/iu.test(text) ? 'BEGIN IMMEDIATE' : text;
    return statementOn(db, statement, []);
  };
  const client: OrmQueryable = {
    async query(config) {
      if (CONTROL.test(config.text)) return control(config.text);
      return statementOn(db, config.text, config.values ?? []);
    },
  };
  const sqlite: OrmSqlite = {
    db: bindingDatabase(db),
    maxParameters: interactive ? SQLITE_MAX_PARAMETERS : D1_MAX_PARAMETERS,
    ...(interactive ? {} : { noTransactions: D1_NO_TRANSACTIONS }),
    // In a transaction open on a file the batch is a savepoint of it
    // (./sqlite-database); on D1 it is the one atomic unit.
    batch: statements =>
      turns.run(async () => {
        const prepared = await Promise.all(
          statements.map(async statement => {
            const rewritten = await rewriteSqliteSearch(db, statement.text, statement.values);
            return db.prepare(rewritten.text).bind(...rewritten.values.map(bindable));
          })
        );
        const results = await db.batch(prepared);
        return results.map(result => ({ rows: result.results as Record<string, unknown>[], rowCount: Math.max(Number(result.meta?.changes ?? 0), result.results.length) }));
      }),
  };
  return {
    sqlite,
    query: config => turns.run(() => client.query(config)),
    // The pool is one connection, taken in turn.
    async connect() {
      throw new Error('sqlite: the pool is one connection, which the repositories take in turn through transaction');
    },
    transaction: (begin, fn) =>
      turns.run(async () => {
        await client.query({ text: begin, values: [] });
        try {
          const out = await fn(client);
          await client.query({ text: 'COMMIT', values: [] });
          return out;
        } catch (error) {
          // A commit that SQLite refuses, for a foreign key that waited until
          // it, leaves the transaction open too.
          try {
            await client.query({ text: 'ROLLBACK', values: [] });
          } catch {
            // The transaction is lost either way; the error that undid it is the one thrown.
          }
          throw error;
        }
      }),
  };
}

/** What the repositories run with on SQLite: no pg types, and field keys read already (FieldKeyring), since a Worker has no node:crypto. */
export const SQLITE_ORM_RUNTIME: OrmRuntime = {};

/**
 * The repositories of a database's tables over db, as its types package's
 * ./orm/sqlite entry describes them, acting as options says, as ormOf does
 * on Postgres. options.fieldKeys is a FieldKeyring, which
 * parseFieldKeys(secret) of ./sqlite reads under Bun (D85); a Worker has no
 * node:crypto to read one with, so a D1 database's Encrypted<T> fields are
 * Postgres's and Bun's alone so far.
 */
export function sqliteOrm<R>(db: SqlDatabase, orm: OrmDefinition, options?: string | null | OrmOptions): Orm<R> {
  if (orm.dialect !== 'sqlite') {
    throw new Error("orm: sqliteOrm runs a definition of SQLite, a types package's ./orm/sqlite entry, and this one is Postgres's; open it with ormOf over a pg pool");
  }
  return ormOfRuntime<R>(sqliteOrmPool(db), orm, SQLITE_ORM_RUNTIME, options);
}
