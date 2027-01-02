import { afterAll, describe, expect, setSystemTime, test } from 'bun:test';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { appendAuditChainEntry, exportAuditChain, verifyAuditChain, type AuditChainTableSpec, type AuditSqlExecutor } from './audit-store.js';
import { WebFieldKeyring, type SqlDatabase, type SqlPreparedStatement, type SqlValue } from './d1.js';
import { FieldKeyring } from './fieldcrypt.js';
import { NotFoundError, PageKeyError, VersionConflictError, audienceConditions, type AuditChainRepository, type Clauses, type Orm, type OrmDefinition, type TableStatements, type UpsertResult } from './orm.js';
import { sqliteOrm, sqliteOrmPool } from './orm-sqlite.js';
import { HOLDS, SEAT } from './row-rule.js';
import { base62UUID, uuidValue } from './uuid.js';
import { RulesRefusal, withRulesCore, type RulesCore, type RulesLayout } from './rules.js';
import { SecretValue } from './secret.js';
import { openSqlite } from './sqlite.js';

/*
The repositories' pool over a SqlDatabase (D182): how it binds a value as
SQLite stores it, runs one statement or one transaction at a time, runs a
transaction as BEGIN IMMEDIATE on openSqlite's connection and as its
statements alone on D1, the audience condition in SQLite's words, a
row's times, which come from the database's clock alone, and a row rule's
list of ids, which json_each reads (#735).
*/

/** A SqlDatabase that records each statement and its values, as D1 would run them, answering no rows. */
function recording(): { db: SqlDatabase; ran: { sql: string; values: SqlValue[] }[] } {
  const ran: { sql: string; values: SqlValue[] }[] = [];
  const statement = (sql: string, values: SqlValue[] = []): SqlPreparedStatement =>
    ({
      bind: (...bound: SqlValue[]) => statement(sql, bound),
      all: async () => {
        ran.push({ sql, values });
        return { results: [], success: true, meta: { duration: 0, changes: 1, last_row_id: 0, changed_db: true } };
      },
    }) as unknown as SqlPreparedStatement;
  return { ran, db: { prepare: sql => statement(sql), batch: async () => [], exec: async () => ({ count: 0, duration: 0 }) } };
}

const dir = mkdtempSync(join(tmpdir(), 'orm-sqlite-test-'));
afterAll(() => rmSync(dir, { recursive: true, force: true }));

describe('sqliteOrmPool', () => {
  test('binds a time as its RFC 3339 text, a list and an object as JSON, and a bigint as a number', async () => {
    const { db, ran } = recording();
    const pool = sqliteOrmPool(db);
    const at = new Date('2026-11-26T10:00:00.123Z');
    await pool.query({ text: 'INSERT INTO t VALUES (?1, ?2, ?3, ?4, ?5, ?6)', values: [at, ['a', 'b'], { kind: 'ref' }, 42n, true, undefined] });
    expect(ran[0]!.values).toEqual(['2026-11-26T10:00:00.123Z', '["a","b"]', '{"kind":"ref"}', 42, true, null]);
  });

  test('runs a transaction on D1, which has none, as its statements alone', async () => {
    const { db, ran } = recording();
    const pool = sqliteOrmPool(db);
    await pool.transaction!('BEGIN ISOLATION LEVEL SERIALIZABLE', async client => {
      await client.query({ text: 'SAVEPOINT sp_1', values: [] });
      await client.query({ text: 'UPDATE t SET a = ?1', values: [1] });
      await client.query({ text: 'RELEASE SAVEPOINT sp_1', values: [] });
    });
    expect(ran.map(r => r.sql)).toEqual(['UPDATE t SET a = ?1']);
  });

  test("runs a transaction on openSqlite's file as BEGIN IMMEDIATE, which a throw rolls back, one at a time", async () => {
    const db = openSqlite(join(dir, 'turns.sqlite'));
    try {
      await db.exec('CREATE TABLE t (n INTEGER)');
      const pool = sqliteOrmPool(db);
      await expect(
        pool.transaction!('BEGIN', async client => {
          await client.query({ text: 'INSERT INTO t VALUES (?1)', values: [1] });
          throw new Error('undone');
        })
      ).rejects.toThrow('undone');
      expect((await pool.query({ text: 'SELECT count(*) AS n FROM t', values: [] })).rows).toEqual([{ n: 0 }]);
      // A statement made while a transaction runs waits for its end, through
      // another pool over the connection too; one made within it, through
      // the pool, runs in it.
      const order: string[] = [];
      let release!: () => void;
      const held = new Promise<void>(resolve => {
        release = resolve;
      });
      const running = pool.transaction!('BEGIN', async client => {
        await client.query({ text: 'INSERT INTO t VALUES (?1)', values: [2] });
        expect((await pool.query({ text: 'SELECT count(*) AS n FROM t', values: [] })).rows).toEqual([{ n: 1 }]);
        await held;
        order.push('transaction');
      });
      const waiting = sqliteOrmPool(db).query({ text: 'SELECT count(*) AS n FROM t', values: [] }).then(result => {
        order.push('statement');
        return result;
      });
      await new Promise(resolve => setTimeout(resolve, 20));
      expect(order).toEqual([]);
      release();
      await running;
      expect((await waiting).rows).toEqual([{ n: 1 }]);
      expect(order).toEqual(['transaction', 'statement']);
    } finally {
      db.close();
    }
  });

  test('rolls back a transaction whose commit SQLite refuses, and runs the next one', async () => {
    const db = openSqlite(join(dir, 'refused.sqlite'));
    try {
      await db.exec('CREATE TABLE parent (id INTEGER PRIMARY KEY)\nCREATE TABLE child (id INTEGER PRIMARY KEY, parent INTEGER REFERENCES parent (id))');
      const pool = sqliteOrmPool(db);
      await expect(
        pool.transaction!('BEGIN', async client => {
          await client.query({ text: 'PRAGMA defer_foreign_keys = ON', values: [] });
          await client.query({ text: 'INSERT INTO child VALUES (1, 7)', values: [] });
        })
      ).rejects.toThrow(/foreign key/iu);
      const next = pool.transaction!('BEGIN', async client => (await client.query({ text: 'SELECT count(*) AS n FROM child', values: [] })).rows);
      expect(await next).toEqual([{ n: 0 }]);
    } finally {
      db.close();
    }
  });

  test('answers a statement the rows it changed, or for a read the rows it read', async () => {
    const db = openSqlite(join(dir, 'counts.sqlite'));
    try {
      await db.exec('CREATE TABLE t (n INTEGER)');
      const pool = sqliteOrmPool(db);
      expect((await pool.query({ text: 'INSERT INTO t VALUES (1), (2), (3)', values: [] })).rowCount).toBe(3);
      expect((await pool.query({ text: 'SELECT n FROM t', values: [] })).rowCount).toBe(3);
      expect((await pool.query({ text: 'DELETE FROM t WHERE n > ?1', values: [1] })).rowCount).toBe(2);
    } finally {
      db.close();
    }
  });
});

describe('the codec on SQLite', () => {
  test("reads a duration in the canonical text SQLite holds, as Postgres's INTERVAL text", async () => {
    const { decodeValue } = await import('./pgcodec.js');
    expect(decodeValue('1h30m0s', { interval: true })).toBe('1h30m0s');
    expect(decodeValue('250ms', { interval: true })).toBe('250ms');
    expect(decodeValue('1:30:00', { interval: true })).toBe('1h30m0s');
    expect(() => decodeValue('soon', { interval: true })).toThrow();
  });
});

describe('audienceConditions on SQLite', () => {
  test("compares the caller's ids with the effective audience's JSON array through json_each", () => {
    const args: unknown[] = ['x'];
    const definition = { effective: 'note.effective_audience', agents: 'note.effective_agents', contains: 'EXISTS (SELECT 1 FROM json_each(%s) WHERE json_each.value IN (%s))', placeholder: '?%d' };
    const conditions = audienceConditions(definition, { subject: '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc', kind: 'agent', actingFor: { kind: 'user', subject: 'TKbHsHDO6x9RCjbs5c2u4' } }, args, 1);
    expect(conditions).toEqual([
      "(note.effective_audience IS NULL OR EXISTS (SELECT 1 FROM json_each(note.effective_audience) WHERE json_each.value IN (?2, ?3))) AND note.effective_agents <> 'none'",
    ]);
    expect(args).toEqual(['x', '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc', '0f8b6c4e-1b2a-4c3d-9e8f-123456789abc']);
  });
});

/** The clauses sqlutil writes for SQLite. */
const clauses: Clauses = {
  eq: '%s = ?%d',
  gt: '%s > ?%d',
  gte: '%s >= ?%d',
  lt: '%s < ?%d',
  lte: '%s <= ?%d',
  ilike: "%s LIKE ?%d ESCAPE '\\'",
  in: '%s IN (%s)',
  isNull: '%s IS NULL',
  isNotNull: '%s IS NOT NULL',
  search: "%s LIKE ?%d ESCAPE '\\'",
  exists: 'EXISTS (%s)',
  notExists: 'NOT EXISTS (%s)',
  set: '%s = ?%d',
  setNull: '%s = NULL',
  pageKey: 'page_key.%s',
  placeholder: '?%d',
  default: '',
  or: ' OR ',
  group: '(%s)',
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
};

test('the SQL audit store and ORM append to and verify the same scoped SQLite chains', async () => {
  const db = openSqlite(join(dir, 'chain.sqlite'));
  try {
    await db.exec('CREATE TABLE chain (id TEXT PRIMARY KEY, scope_id TEXT NOT NULL, action TEXT NOT NULL, seq INTEGER NOT NULL, prev_hash TEXT NOT NULL, entry_hash TEXT NOT NULL, created_at TEXT NOT NULL, UNIQUE(scope_id, seq))');
    const bindings = { id: 'id', scopeId: 'scope_id', action: 'action', seq: 'seq', prevHash: 'prev_hash', entryHash: 'entry_hash', createdAt: 'created_at' };
    const columns = Object.values(bindings).join(', ');
    const definition: OrmDefinition = {
      dialect: 'sqlite', clauses, defaultLimit: 100, historyActorCTE: '', clearHistoryActor: '',
      tables: {
        events: {
          name: 'Event', table: 'chain', key: 'id', uniqueKeys: {},
          auditChain: { scopeField: 'scopeId', scopeColumn: 'scope_id' },
          columns: Object.entries(bindings).map(([name, column]) => ({
            name, column, field: name, qualified: `chain.${column}`, key: name === 'id', required: true, sortable: name === 'seq', filter: ['eq'],
          })),
          statements: {
            columns, qualifiedColumns: columns,
            findMany: 'SELECT %s FROM chain%s%s%s',
            live: '', liveWhere: '', liveCondition: '',
            insert: 'INSERT INTO chain (%s) VALUES (%s) RETURNING %s',
          } as TableStatements,
        },
      },
    };
    type Events = AuditChainRepository<unknown, { id: string; scopeId: string; action: string }, unknown, 'seq', 'seq', string, string>;
    const { events } = sqliteOrm<{ events: Events }>(db, definition);
    const pool = sqliteOrmPool(db);
    const exec: AuditSqlExecutor = { query: (text, values = []) => pool.query({ text, values: [...values] }) };
    const spec: AuditChainTableSpec = { table: 'chain', scopeColumn: 'scope_id', dialect: 'sqlite', extraColumns: [{ column: 'action', field: 'action' }] };
    await appendAuditChainEntry(exec, spec, 'first', { id: 'one', action: 'create' });
    await events.append({ id: 'two', scopeId: 'first', action: 'update' });
    await events.append({ id: 'three', scopeId: 'other', action: 'create' });
    expect(await events.verifyChain('first')).toMatchObject({ entryCount: 2, headSeq: 2 });
    expect(await verifyAuditChain(exec, spec, 'other')).toMatchObject({ entryCount: 1, headSeq: 1 });
    const opts = { now: new Date('2026-11-26T00:00:00Z') };
    expect(await events.exportChain('first', opts)).toEqual(await exportAuditChain(exec, spec, 'first', opts));
  } finally {
    db.close();
  }
});

const noteColumns = '"id", "title", "created_at", "updated_at"';

/** A table with createdAt and updatedAt, its statements as sqlutil writes them on SQLite. */
const clockDefinition: OrmDefinition = {
  dialect: 'sqlite',
  clauses,
  defaultLimit: 100,
  historyActorCTE: '',
  clearHistoryActor: '',
  tables: {
    note: {
      name: 'Note',
      table: 'note',
      key: 'id',
      columns: [
        { name: 'id', column: 'id', field: 'id', qualified: 'note.id', uuid: true, key: true, auto: true, required: true, filter: ['eq', 'in'] },
        { name: 'title', column: 'title', field: 'title', qualified: 'note.title', required: true },
        { name: 'createdAt', column: 'created_at', field: 'createdAt', qualified: 'note.created_at', timestamp: true, audit: 'createdAt', required: true },
        { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: 'note.updated_at', timestamp: true, audit: 'updatedAt', required: true },
      ],
      statements: {
        columns: noteColumns,
        qualifiedColumns: 'note.id, note.title, note.created_at, note.updated_at',
        getOne: `SELECT ${noteColumns} FROM note WHERE id = ?1`,
        getMany: `SELECT ${noteColumns} FROM note WHERE id IN (%s)`,
        live: '',
        liveWhere: '',
        liveCondition: '',
        findOne: 'SELECT %s FROM note%s%s LIMIT 1',
        findMany: 'SELECT %s FROM note%s%s%s',
        count: 'SELECT COUNT(*) FROM note%s',
        page: 'SELECT %s FROM note%s%s LIMIT %d',
        pageAfterKey: 'note.id %s %s',
        pageAfter: '(%s, note.id) %s ((SELECT %s FROM note AS page_key WHERE page_key.id = %s), %s)',
        pageOrder: ' ORDER BY %s %s',
        pageTiebreak: ', note.id %s',
        pageKeyExists: 'SELECT EXISTS (SELECT 1 FROM note WHERE note.id = ?1)',
        insert: 'INSERT INTO note (%s) VALUES (%s) RETURNING %s',
        insertMany: 'INSERT INTO note (%s) VALUES %s RETURNING %s',
        update: 'UPDATE note SET %s WHERE id = ?%d',
        returning: ` RETURNING ${noteColumns}`,
        updateMany: 'UPDATE note SET %s%s',
        updatedAt: "updated_at = strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now')",
        updatedBy: 'updated_by = ?%d',
        upsert: '',
        softDelete: '',
        softDeleteMany: '',
        delete: 'DELETE FROM note WHERE id = ?1',
        deleteMany: 'DELETE FROM note%s',
      },
    },
  },
};

interface NoteRow {
  id: string;
  title: string;
  createdAt: Date;
  updatedAt: Date;
}

interface ClockRepositories {
  readonly note: {
    createOne(input: { title: string }): Promise<NoteRow>;
    getOne(id: string): Promise<NoteRow>;
    updateOne(id: string, update: { title?: string }): Promise<NoteRow>;
    updateMany(filter: { id?: { eq: string } } | null, update: { title?: string }): Promise<number>;
  };
}

describe("a row's times on SQLite", () => {
  test("an update stamps updatedAt from the database's clock, as the insert's default stamps createdAt, so a host clock behind it stamps no row earlier than its insert", async () => {
    const db = openSqlite(join(dir, 'clock.sqlite'));
    try {
      const now = "(strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))";
      const uuid = "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6))))";
      await db.exec(`CREATE TABLE note (id TEXT DEFAULT ${uuid} NOT NULL PRIMARY KEY, title TEXT NOT NULL, created_at TEXT DEFAULT ${now} NOT NULL, updated_at TEXT DEFAULT ${now} NOT NULL)`);
      const orm = sqliteOrm<ClockRepositories>(db, clockDefinition) as Orm<ClockRepositories>;
      // The host's clock an hour behind the database's, which SQLite reads
      // from the system, not from the host's Date.
      setSystemTime(new Date(Date.now() - 60 * 60 * 1000));
      const created = await orm.note.createOne({ title: 'Draft' });
      expect(created.updatedAt.getTime()).toBe(created.createdAt.getTime());
      const updated = await orm.note.updateOne(created.id, { title: 'Final' });
      expect(updated.updatedAt.getTime()).toBeGreaterThanOrEqual(created.createdAt.getTime());
      expect(await orm.note.updateMany({ id: { eq: created.id } }, { title: 'Filed' })).toBe(1);
      const filed = await orm.note.getOne(created.id);
      expect(filed.updatedAt.getTime()).toBeGreaterThanOrEqual(updated.updatedAt.getTime());
      // The stamp is SQLite's default's form, which compares as text in order.
      const { rows } = await sqliteOrmPool(db).query({ text: 'SELECT updated_at FROM note', values: [] });
      expect(rows[0]!.updated_at).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/);
    } finally {
      setSystemTime();
      db.close();
    }
  });
});

/** The clock table with watchers, a list of ids, which a row rule may name (#735). */
const watchColumns = '"id", "title", "created_at", "updated_at", "watchers"';
const clockNote = clockDefinition.tables.note!;
const watchDefinition: OrmDefinition = {
  ...clockDefinition,
  tables: {
    note: {
      ...clockNote,
      columns: [...clockNote.columns, { name: 'watchers', column: 'watchers', field: 'watchers', qualified: 'note.watchers', list: true, uuid: true }],
      statements: { ...clockNote.statements, columns: watchColumns },
    },
  },
};

interface WatchRepositories {
  readonly note: {
    findMany(filter: Record<string, unknown>): Promise<{ rows: { title: string; watchers: string[] | null }[] }>;
  };
}

describe("a row rule's list of ids on SQLite", () => {
  test("keeps the rows whose JSON array holds the id, through json_each, a condition no request's filter names", async () => {
    const db = openSqlite(join(dir, 'watchers.sqlite'));
    try {
      await db.exec('CREATE TABLE note (id TEXT NOT NULL PRIMARY KEY, title TEXT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, watchers TEXT)');
      const kim = '00000000-0000-4000-8000-0000000000a2';
      const lee = '00000000-0000-4000-8000-0000000000a3';
      const insert = (id: string, title: string, watchers: string | null) =>
        sqliteOrmPool(db).query({ text: "INSERT INTO note VALUES (?1, ?2, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z', ?3)", values: [id, title, watchers] });
      await insert('00000000-0000-4000-8000-000000000001', 'both', JSON.stringify([kim, lee]));
      await insert('00000000-0000-4000-8000-000000000002', 'lee', JSON.stringify([lee]));
      await insert('00000000-0000-4000-8000-000000000003', 'none', null);
      const orm = sqliteOrm<WatchRepositories>(db, watchDefinition) as Orm<WatchRepositories>;
      const titles = async (filter: Record<string, unknown>) => (await orm.note.findMany(filter)).rows.map(row => row.title).sort();
      expect(await titles({ watchers: { [HOLDS]: kim } })).toEqual(['both']);
      expect(await titles({ watchers: { [HOLDS]: lee } })).toEqual(['both', 'lee']);
      expect(await titles({ watchers: { [HOLDS]: '00000000-0000-4000-8000-0000000000a1' } })).toEqual([]);
      // A request's filter is JSON, whose member names no symbol: a list keeps no condition of its own.
      expect(await titles(JSON.parse(JSON.stringify({ watchers: { [HOLDS]: kim } })))).toEqual(['both', 'lee', 'none']);
    } finally {
      db.close();
    }
  });
});

describe('a soft-deletable table on SQLite', () => {
  const binColumns = '"id", "title", "meta", "created_at", "updated_at", "deleted_at", "deleted_by"';
  const deletedAtFilter = ['eq', 'ne', 'gt', 'gte', 'lt', 'lte', 'between', 'in', 'notIn', 'isNull'];
  /** The clock table with deletedAt and deletedBy, and a JSON object, which a filter compares by no operator. */
  const binDefinition = (deletedAt: readonly string[] | undefined, restore: boolean): OrmDefinition => ({
    ...clockDefinition,
    tables: {
      note: {
        ...clockNote,
        softDelete: true,
        columns: [
          clockNote.columns[0]!,
          { ...clockNote.columns[1]!, filter: ['eq'] },
          { name: 'meta', column: 'meta', field: 'meta', qualified: 'note.meta', jsonText: true },
          ...clockNote.columns.slice(2),
          { name: 'deletedAt', column: 'deleted_at', field: 'deletedAt', qualified: 'note.deleted_at', timestamp: true, audit: 'deletedAt', ...(deletedAt ? { filter: deletedAt } : {}) },
          { name: 'deletedBy', column: 'deleted_by', field: 'deletedBy', qualified: 'note.deleted_by', audit: 'deletedBy' },
        ],
        statements: {
          ...clockNote.statements,
          columns: binColumns,
          qualifiedColumns: 'note.id, note.title, note.meta, note.created_at, note.updated_at, note.deleted_at, note.deleted_by',
          getOne: `SELECT ${binColumns} FROM note WHERE id = ?1`,
          returning: ` RETURNING ${binColumns}`,
          live: ' AND deleted_at IS NULL',
          liveWhere: ' WHERE deleted_at IS NULL',
          liveCondition: 'note.deleted_at IS NULL',
          softDelete: 'UPDATE note SET deleted_at = ?1, deleted_by = ?2 WHERE id = ?3 AND deleted_at IS NULL',
          softDeleteMany: 'UPDATE note SET deleted_at = ?1, deleted_by = ?2%s',
          ...(restore ? { deleted: ' AND deleted_at IS NOT NULL', deletedCondition: 'note.deleted_at IS NOT NULL' } : {}),
        },
      },
    },
  });

  interface BinRow {
    id: string;
    title: string;
    deletedAt: Date | null;
    deletedBy: string | null;
  }
  interface BinRepositories {
    readonly note: {
      createOne(input: { title: string }): Promise<BinRow>;
      getOne(id: string, options?: { includeDeleted?: boolean }): Promise<BinRow>;
      findOne(filter: Record<string, unknown> | null, options?: Record<string, unknown>): Promise<BinRow | null>;
      findMany(filter: Record<string, unknown> | null, options?: Record<string, unknown>): Promise<{ rows: BinRow[]; total?: number }>;
      findPage(filter: Record<string, unknown> | null, options?: Record<string, unknown>): Promise<{ rows: BinRow[]; next: unknown }>;
      deleteOne(id: string): Promise<void>;
      restore(id: string, patch?: Record<string, unknown>, options?: Record<string, unknown>): Promise<BinRow>;
    };
  }

  const open = async (name: string) => {
    const db = openSqlite(join(dir, name));
    const now = "(strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))";
    const uuid = "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6))))";
    await db.exec(`CREATE TABLE note (id TEXT DEFAULT ${uuid} NOT NULL PRIMARY KEY, title TEXT NOT NULL, meta TEXT, created_at TEXT DEFAULT ${now} NOT NULL, updated_at TEXT DEFAULT ${now} NOT NULL, deleted_at TEXT, deleted_by TEXT)`);
    return db;
  };

  test('a filter on deletedAt tells the deleted rows from the live ones when a read includes deleted rows (#1049)', async () => {
    // The definition as the generator writes it, and as one written before deletedAt took a filter.
    for (const [name, definition] of [
      ['deleted-at.sqlite', binDefinition(deletedAtFilter, true)],
      ['deleted-at-before.sqlite', binDefinition(undefined, true)],
    ] as const) {
      const db = await open(name);
      try {
        const orm = sqliteOrm<BinRepositories>(db, definition, { user: 'u1' }) as Orm<BinRepositories>;
        const kept = await orm.note.createOne({ title: 'kept' });
        const dropped = await orm.note.createOne({ title: 'dropped' });
        await orm.note.deleteOne(dropped.id);
        const titles = async (filter: Record<string, unknown> | null, includeDeleted: boolean) => (await orm.note.findMany(filter, { includeDeleted })).rows.map(row => row.title).sort();
        expect(await titles(null, true)).toEqual(['dropped', 'kept']);
        // The deleted rows alone, and the live ones alone.
        expect(await titles({ deletedAt: { isNull: false } }, true)).toEqual(['dropped']);
        expect(await titles({ deletedAt: { isNull: true } }, true)).toEqual(['kept']);
        // A range of the time a row was deleted at.
        expect(await titles({ deletedAt: { gte: new Date(Date.now() - 60_000) } }, true)).toEqual(['dropped']);
        expect(await titles({ deletedAt: { lt: new Date(Date.now() - 60_000) } }, true)).toEqual([]);
        // Without includeDeleted a read holds live rows alone, whatever the filter keeps.
        expect(await titles({ deletedAt: { isNull: false } }, false)).toEqual([]);
        expect(await titles({ deletedAt: { isNull: true } }, false)).toEqual(['kept']);
        expect(kept.deletedAt).toBeNull();
      } finally {
        db.close();
      }
    }
  });

  test('a filter on a column that has no operators is refused, naming the column, and never dropped (#1049)', async () => {
    const db = await open('no-operators.sqlite');
    try {
      const orm = sqliteOrm<BinRepositories>(db, binDefinition(deletedAtFilter, true), { user: 'u1' }) as Orm<BinRepositories>;
      await orm.note.createOne({ title: 'kept' });
      await expect(orm.note.findMany({ meta: { eq: { a: 1 } } })).rejects.toThrow('orm: Note.meta takes no filter');
      await expect(orm.note.findMany({ deletedBy: { isNull: false } }, { includeDeleted: true })).rejects.toThrow('orm: Note.deletedBy takes no filter');
      // Nested in not, allOf and anyOf too.
      await expect(orm.note.findMany({ allOf: [{ meta: { isNull: true } }] })).rejects.toThrow('orm: Note.meta takes no filter');
      await expect(orm.note.findMany({ anyOf: [{ title: { eq: 'kept' } }, { meta: { isNull: true } }] })).rejects.toThrow('orm: Note.meta takes no filter');
      await expect(orm.note.findMany({ not: { meta: { isNull: true } } })).rejects.toThrow('orm: Note.meta takes no filter');
      // A member that names no value asks for nothing, as one of a column with operators.
      expect((await orm.note.findMany({ meta: {}, title: {} })).rows.map(row => row.title)).toEqual(['kept']);
      expect((await orm.note.findMany({ meta: { eq: undefined }, deletedBy: null })).rows.map(row => row.title)).toEqual(['kept']);
    } finally {
      db.close();
    }
  });

  test('restore clears deletedAt and deletedBy of a deleted row, held to what deleteOne is (#1042)', async () => {
    const db = await open('restore.sqlite');
    try {
      const definition = binDefinition(deletedAtFilter, true);
      const orm = sqliteOrm<BinRepositories>(db, definition, { user: 'u1' }) as Orm<BinRepositories>;
      const note = await orm.note.createOne({ title: 'back' });
      // A live row is no deleted row, and neither is a key no row holds.
      await expect(orm.note.restore(note.id)).rejects.toBeInstanceOf(NotFoundError);
      await expect(orm.note.restore(base62UUID(uuidValue('00000000-0000-4000-8000-0000000000ff')!))).rejects.toBeInstanceOf(NotFoundError);
      await orm.note.deleteOne(note.id);
      await expect(orm.note.getOne(note.id)).rejects.toBeInstanceOf(NotFoundError);
      const deleted = await orm.note.getOne(note.id, { includeDeleted: true });
      expect([deleted.deletedAt instanceof Date, deleted.deletedBy]).toEqual([true, 'u1']);
      // No acting user: the delete's NoUserError, and the row stays deleted.
      const nobody = sqliteOrm<BinRepositories>(db, definition, { user: null }) as Orm<BinRepositories>;
      await expect(nobody.note.deleteOne(note.id)).rejects.toThrow('no acting user');
      await expect(nobody.note.restore(note.id)).rejects.toThrow('no acting user');
      await expect(orm.note.getOne(note.id)).rejects.toBeInstanceOf(NotFoundError);
      await orm.note.restore(note.id);
      const restored = await orm.note.getOne(note.id);
      expect([restored.title, restored.deletedAt, restored.deletedBy]).toEqual(['back', null, null]);
      expect((await orm.note.findMany({ deletedAt: { isNull: false } }, { includeDeleted: true })).rows).toEqual([]);
      // A second restore finds no deleted row, and the row deletes again.
      await expect(orm.note.restore(note.id)).rejects.toBeInstanceOf(NotFoundError);
      await orm.note.deleteOne(note.id);
      await orm.note.restore(note.id);
      expect((await orm.note.getOne(note.id)).deletedAt).toBeNull();
    } finally {
      db.close();
    }
  });

  test('restore sets the own fields of a patch in its one statement, held as an update holds them (#1360)', async () => {
    const db = await open('restore-patch.sqlite');
    try {
      await db.exec('CREATE UNIQUE INDEX note_title ON note (title) WHERE deleted_at IS NULL');
      const orm = sqliteOrm<BinRepositories>(db, binDefinition(deletedAtFilter, true), { user: 'u1' }) as Orm<BinRepositories>;
      const note = await orm.note.createOne({ title: 'taken' });
      await orm.note.deleteOne(note.id);
      await orm.note.createOne({ title: 'taken' });
      // Another live row took the title: a restore fails as any write does, and leaves the row deleted, unless it gives another.
      await expect(orm.note.restore(note.id)).rejects.toThrow(/UNIQUE/);
      await expect(orm.note.restore(note.id, { title: null })).rejects.toThrow('title cannot be null');
      await expect(orm.note.getOne(note.id)).rejects.toBeInstanceOf(NotFoundError);
      const restored = await orm.note.restore(note.id, { title: 'mine' });
      expect([restored.id, restored.title, restored.deletedAt, restored.deletedBy]).toEqual([note.id, 'mine', null, null]);
      // A live row takes no restore's patch.
      await expect(orm.note.restore(note.id, { title: 'again' })).rejects.toBeInstanceOf(NotFoundError);
      expect((await orm.note.getOne(note.id)).title).toBe('mine');
      await expect(orm.note.restore(note.id, {}, { expectedVersion: 1 })).rejects.toThrow(/takes expectedVersion only/);
      await expect(orm.note.restore(note.id, {}, { preconditions: { Lease: {} } })).rejects.toThrow();
    } finally {
      db.close();
    }
  });

  test('deletedOnly reads the deleted rows alone, the last deleted first, a page at a time (#1360)', async () => {
    const db = await open('deleted-only.sqlite');
    try {
      const orm = sqliteOrm<BinRepositories>(db, binDefinition(deletedAtFilter, true), { user: 'u1' }) as Orm<BinRepositories>;
      await orm.note.createOne({ title: 'live' });
      const ids: string[] = [];
      for (const [i, title] of ['a', 'b', 'c'].entries()) {
        const { id } = await orm.note.createOne({ title });
        ids.push(id);
        await orm.note.deleteOne(id);
        await db.prepare('UPDATE note SET deleted_at = ?1 WHERE title = ?2').bind(`2026-01-0${i + 1}T00:00:00.000Z`, title).run();
      }
      const titles = (rows: BinRow[]) => rows.map(row => row.title);
      const found = await orm.note.findMany(null, { deletedOnly: true });
      expect([titles(found.rows), found.total]).toEqual([['c', 'b', 'a'], 3]);
      expect(titles((await orm.note.findMany({ title: { eq: 'live' } }, { deletedOnly: true })).rows)).toEqual([]);
      expect(titles((await orm.note.findMany(null, { deletedOnly: true, orderBy: [{ field: 'title' }] })).rows)).toEqual(['a', 'b', 'c']);
      expect((await orm.note.findOne(null, { deletedOnly: true }))?.title).toBe('c');
      const first = await orm.note.findPage(null, { deletedOnly: true, limit: 2 });
      expect(titles(first.rows)).toEqual(['c', 'b']);
      const second = await orm.note.findPage(null, { deletedOnly: true, limit: 2, after: first.next });
      expect([titles(second.rows), second.next]).toEqual([['a'], null]);
      // The row of the key was restored: it has no place among the deleted ones, so the page says so rather than end the list.
      await orm.note.restore(ids[1]!);
      await expect(orm.note.findPage(null, { deletedOnly: true, limit: 2, after: first.next })).rejects.toBeInstanceOf(PageKeyError);
      const hard = sqliteOrm<BinRepositories>(db, clockDefinition, { user: 'u1' }) as Orm<BinRepositories>;
      await expect(hard.note.findMany(null, { deletedOnly: true })).rejects.toThrow('orm: Note keeps no deleted rows of its own, so it lists none (deletedOnly)');
    } finally {
      db.close();
    }
  });

  test('restore is a soft-deletable table\'s, and its statement the types\' (#1042)', async () => {
    const db = await open('restore-refused.sqlite');
    try {
      const before = sqliteOrm<BinRepositories>(db, binDefinition(deletedAtFilter, false), { user: 'u1' }) as Orm<BinRepositories>;
      const note = await before.note.createOne({ title: 'stays' });
      await before.note.deleteOne(note.id);
      await expect(before.note.restore(note.id)).rejects.toThrow('orm: Note: these types hold no statement for restore: build them again');
      const hard = sqliteOrm<BinRepositories>(db, clockDefinition, { user: 'u1' }) as Orm<BinRepositories>;
      await expect(hard.note.restore(note.id)).rejects.toThrow('orm: Note keeps no deleted rows of its own, so its repository has no restore');
    } finally {
      db.close();
    }
  });
});

describe("a row rule's seat of Seats on SQLite (#681)", () => {
  const seatColumns = '"id", "title", "agent", "lead", "created_at", "updated_at"';
  const seatDefinition: OrmDefinition = {
    ...clockDefinition,
    tables: {
      problem: {
        ...clockNote,
        name: 'Problem',
        table: 'problem',
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'problem.id', key: true, required: true, uuid: true, filter: ['eq', 'in'] },
          { name: 'title', column: 'title', field: 'title', qualified: 'problem.title', required: true, filter: ['eq'] },
          { name: 'agent', column: 'agent', field: 'agent', qualified: 'problem.agent', uuid: true, filter: ['eq'] },
          { name: 'lead', column: 'lead', field: 'lead', qualified: 'problem.lead', filter: ['eq'] },
          { name: 'createdAt', column: 'created_at', field: 'createdAt', qualified: 'problem.created_at', required: true, timestamp: true, audit: 'createdAt' },
          { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: 'problem.updated_at', required: true, timestamp: true, audit: 'updatedAt' },
        ],
        statements: {
          ...clockNote.statements,
          columns: seatColumns,
          qualifiedColumns: 'problem.id, problem.title, problem.agent, problem.lead, problem.created_at, problem.updated_at',
          getOne: `SELECT ${seatColumns} FROM problem WHERE id = ?1`,
          findOne: 'SELECT %s FROM problem%s LIMIT 1',
          findMany: 'SELECT %s FROM problem%s%s%s',
          count: 'SELECT COUNT(*) FROM problem%s',
        },
        seats: {
          table: 'problem_seats_occupants',
          rowColumn: 'problem_seats_occupants.problem_id',
          seatColumn: 'problem_seats_occupants.seat',
          subjectColumn: 'problem_seats_occupants.subject',
          seats: {
            commander: {},
            responsible: { fromField: 'agent' },
            lead: { fromField: 'lead' },
          },
        },
      },
    },
  };

  interface SeatRepositories {
    readonly problem: {
      findMany(filter: Record<string | symbol, unknown>): Promise<{ rows: { title: string }[] }>;
    };
  }

  test('matches occupants sub-table (canonical base62 UUIDs and text) and fromField columns, and strips SEAT over JSON', async () => {
    const db = openSqlite(join(dir, 'seats.sqlite'));
    try {
      await db.exec(
        'CREATE TABLE problem (id TEXT NOT NULL PRIMARY KEY, title TEXT NOT NULL, agent TEXT, lead TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL)\n' +
          'CREATE TABLE problem_seats_occupants (id TEXT NOT NULL PRIMARY KEY, problem_id TEXT NOT NULL, seat TEXT NOT NULL, subject TEXT NOT NULL)'
      );
      const kimHyphen = '00000000-0000-4000-8000-0000000000a2';
      const kimBase62 = base62UUID(uuidValue(kimHyphen)!);
      const leeHyphen = '00000000-0000-4000-8000-0000000000a3';
      const leeBase62 = base62UUID(uuidValue(leeHyphen)!);
      const pool = sqliteOrmPool(db);
      const insertProblem = (id: string, title: string, agent: string | null, lead: string | null) =>
        pool.query({ text: "INSERT INTO problem VALUES (?1, ?2, ?3, ?4, '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')", values: [id, title, agent, lead] });
      const insertOcc = (id: string, pid: string, seat: string, subject: string) =>
        pool.query({ text: 'INSERT INTO problem_seats_occupants VALUES (?1, ?2, ?3, ?4)', values: [id, pid, seat, subject] });

      await insertProblem('00000000-0000-4000-8000-000000000001', 'occ-uuid', null, null);
      await insertProblem('00000000-0000-4000-8000-000000000002', 'from-uuid', kimHyphen, null);
      await insertProblem('00000000-0000-4000-8000-000000000003', 'from-text', null, 'alice');
      await insertProblem('00000000-0000-4000-8000-000000000004', 'occ-text-07', null, null);
      await insertProblem('00000000-0000-4000-8000-000000000005', 'occ-text-7', null, null);

      await insertOcc('o1', '00000000-0000-4000-8000-000000000001', 'commander', kimBase62);
      await insertOcc('o2', '00000000-0000-4000-8000-000000000001', 'responsible', leeBase62);
      await insertOcc('o3', '00000000-0000-4000-8000-000000000004', 'commander', '07');
      await insertOcc('o4', '00000000-0000-4000-8000-000000000005', 'commander', '7');
      await insertOcc('o5', '00000000-0000-4000-8000-000000000003', 'responsible', 'bob');

      const orm = sqliteOrm<SeatRepositories>(db, seatDefinition) as Orm<SeatRepositories>;
      const titles = async (filter: Record<string | symbol, unknown>) => (await orm.problem.findMany(filter)).rows.map(r => r.title).sort();

      // Occupant seat: matches both base62 and hyphenated (upper/lower) UUID callers.
      expect(await titles({ [SEAT]: { seat: 'commander', subject: kimBase62 } })).toEqual(['occ-uuid']);
      expect(await titles({ [SEAT]: { seat: 'commander', subject: kimHyphen } })).toEqual(['occ-uuid']);
      expect(await titles({ [SEAT]: { seat: 'commander', subject: kimHyphen.toUpperCase() } })).toEqual(['occ-uuid']);
      // Plain text subjects "7" and "07" stay distinct (never canonicalized as UUIDs).
      expect(await titles({ [SEAT]: { seat: 'commander', subject: '07' } })).toEqual(['occ-text-07']);
      expect(await titles({ [SEAT]: { seat: 'commander', subject: '7' } })).toEqual(['occ-text-7']);
      // UUID fromField: matches via agent column OR occupants row, and skips UUID fromField for non-UUID caller.
      expect(await titles({ [SEAT]: { seat: 'responsible', subject: kimBase62 } })).toEqual(['from-uuid']);
      expect(await titles({ [SEAT]: { seat: 'responsible', subject: kimHyphen } })).toEqual(['from-uuid']);
      expect(await titles({ [SEAT]: { seat: 'responsible', subject: leeBase62 } })).toEqual(['occ-uuid']);
      expect(await titles({ [SEAT]: { seat: 'responsible', subject: 'bob' } })).toEqual(['from-text']);
      // Text fromField: matches lead column directly.
      expect(await titles({ [SEAT]: { seat: 'lead', subject: 'alice' } })).toEqual(['from-text']);
      // Empty subject matches no rows.
      expect(await titles({ [SEAT]: { seat: 'commander', subject: '' } })).toEqual([]);
      // Unknown seat throws.
      await expect(titles({ [SEAT]: { seat: 'unknown', subject: kimBase62 } })).rejects.toThrow('no Seats seat');
      // JSON round-trip strips the symbol so no HTTP filter can inject SEAT.
      expect(await titles(JSON.parse(JSON.stringify({ [SEAT]: { seat: 'commander', subject: kimBase62 } })))).toEqual([
        'from-text',
        'from-uuid',
        'occ-text-07',
        'occ-text-7',
        'occ-uuid',
      ]);
    } finally {
      db.close();
    }
  });
});

describe('list filters on SQLite', () => {
  const listClauses: Clauses = {
    ...clockDefinition.clauses,
    listContains:
      'EXISTS (SELECT 1 FROM json_tree(%s) AS _r WHERE CASE WHEN _r.parent IS NULL THEN NOT EXISTS (SELECT 1 FROM json_each(?%d) AS _w WHERE NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _c WHERE _c.value = _w.value)) ELSE 0 END)',
    listOverlaps: 'EXISTS (SELECT 1 FROM json_each(%s) AS _a JOIN json_each(?%d) AS _b ON _a.value = _b.value)',
    listEq:
      'EXISTS (SELECT 1 FROM json_tree(%s) AS _r JOIN json_tree(?%d) AS _w ON _r.parent IS NULL AND _w.parent IS NULL WHERE CASE WHEN _r.parent IS NULL AND _w.parent IS NULL THEN json_array_length(_r.value) = json_array_length(_w.value) AND NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _a JOIN json_each(_w.value) AS _b ON _a.key = _b.key WHERE _a.value IS NOT _b.value) ELSE 0 END)',
  };

  const listCols = '"id", "name", "tags", "watchers", "counts", "flags", "durations"';
  const listDefinition: OrmDefinition = {
    ...clockDefinition,
    clauses: listClauses,
    tables: {
      item: {
        name: 'Item',
        table: 'item',
        key: 'id',
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'item.id', key: true, required: true },
          { name: 'name', column: 'name', field: 'name', qualified: 'item.name', required: true },
          { name: 'tags', column: 'tags', field: 'tags', qualified: 'item.tags', list: true, filter: ['contains', 'overlaps', 'eq', 'isNull'] },
          { name: 'watchers', column: 'watchers', field: 'watchers', qualified: 'item.watchers', list: true, uuid: true, filter: ['contains', 'overlaps', 'eq', 'isNull'] },
          { name: 'counts', column: 'counts', field: 'counts', qualified: 'item.counts', list: true, int64: true, filter: ['contains', 'overlaps', 'eq', 'isNull'] },
          { name: 'flags', column: 'flags', field: 'flags', qualified: 'item.flags', list: true, boolean: true, filter: ['contains', 'overlaps', 'eq', 'isNull'] },
          { name: 'durations', column: 'durations', field: 'durations', qualified: 'item.durations', list: true, interval: true, filter: ['contains', 'overlaps', 'eq', 'isNull'] },
        ],
        statements: {
          ...clockNote.statements,
          columns: listCols,
          qualifiedColumns: 'item.id, item.name, item.tags, item.watchers, item.counts, item.flags, item.durations',
          findMany: 'SELECT %s FROM item%s%s%s',
          count: 'SELECT COUNT(*) FROM item%s',
          insert: 'INSERT INTO item (%s) VALUES (%s) RETURNING %s',
        },
      },
    },
  };

  interface ItemRepositories {
    readonly item: {
      createOne(input: Record<string, unknown>): Promise<{ name: string }>;
      findMany(filter: Record<string, unknown>): Promise<{ rows: { name: string }[] }>;
    };
  }

  test('filters string, UUID, integer, boolean and duration arrays by contains, overlaps, eq, empty array and isNull', async () => {
    const db = openSqlite(join(dir, 'list-filters.sqlite'));
    try {
      await db.exec('CREATE TABLE item (id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, tags TEXT, watchers TEXT, counts TEXT, flags TEXT, durations TEXT)');
      const orm = sqliteOrm<ItemRepositories>(db, listDefinition) as Orm<ItemRepositories>;
      const u1 = '00000000-0000-4000-8000-000000000011';
      const u2 = '00000000-0000-4000-8000-000000000022';
      await orm.item.createOne({ id: '1', name: 'ab', tags: ['a', 'b'], watchers: [u1, u2], counts: [10, 20], flags: [true, false], durations: ['1h', '30m'] });
      await orm.item.createOne({ id: '2', name: 'ba', tags: ['b', 'a'], watchers: [u2, u1], counts: [20, 10], flags: [false, true], durations: ['30m'] });
      await orm.item.createOne({ id: '3', name: 'empty', tags: [], watchers: [], counts: [], flags: [], durations: [] });
      await orm.item.createOne({ id: '4', name: 'nulls', tags: null, watchers: null, counts: null, flags: null, durations: null });

      const names = async (filter: Record<string, unknown>) => (await orm.item.findMany(filter)).rows.map(r => r.name).sort();
      expect(await names({ tags: { contains: ['a', 'b'] } })).toEqual(['ab', 'ba']);
      expect(await names({ tags: { eq: ['a', 'b'] } })).toEqual(['ab']);
      expect(await names({ tags: { overlaps: ['b', 'z'] } })).toEqual(['ab', 'ba']);
      expect(await names({ tags: { contains: [] } })).toEqual(['ab', 'ba', 'empty']);
      expect(await names({ tags: { overlaps: [] } })).toEqual([]);
      expect(await names({ tags: { eq: [] } })).toEqual(['empty']);
      expect(await names({ tags: { isNull: true } })).toEqual(['nulls']);
      expect(await names({ tags: { isNull: false } })).toEqual(['ab', 'ba', 'empty']);
      expect(await names({ watchers: { contains: [u1, u2] } })).toEqual(['ab', 'ba']);
      expect(await names({ watchers: { eq: [u1, u2] } })).toEqual(['ab']);
      expect(await names({ counts: { eq: [20, 10] } })).toEqual(['ba']);
      expect(await names({ flags: { eq: [true, false] } })).toEqual(['ab']);
      expect(await names({ durations: { contains: ['1h0m0s'] } })).toEqual(['ab']);
      expect(await names({ durations: { overlaps: ['30m0s'] } })).toEqual(['ab', 'ba']);
    } finally {
      db.close();
    }
  });
});

describe('agent read:* discovery and create reaches on SQLite', () => {
  const RUN = '00000000-0000-4000-8000-0000000000b1';
  const ALICE = '00000000-0000-4000-8000-0000000000a1';
  const BOB = '00000000-0000-4000-8000-0000000000a2';
  const RECORD_COLS = '"id", "name", "effective_audience", "effective_agents"';
  const GRANT_COLS = '"id", "holder", "holder_kind", "role", "target_type", "target_id", "starts_at", "ends_at", "ends_when_field", "ends_when_state", "token_hash", "created_at"';
  const baseDef = clockDefinition.tables.note!;
  const reachDef: OrmDefinition = {
    ...clockDefinition,
    tables: {
      record: {
        name: 'Record',
        table: 'record',
        key: 'id',
        audience: {
          effective: 'record.effective_audience',
          agents: 'record.effective_agents',
          contains: 'EXISTS (SELECT 1 FROM json_each(%s) WHERE json_each.value IN (%s))',
          placeholder: '?%d',
        },
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'record.id', key: true, required: true },
          { name: 'name', column: 'name', field: 'name', qualified: 'record.name', required: true },
          { name: 'effectiveAudience', column: 'effective_audience', field: 'effectiveAudience', qualified: 'record.effective_audience' },
          { name: 'effectiveAgents', column: 'effective_agents', field: 'effectiveAgents', qualified: 'record.effective_agents' },
        ],
        statements: {
          ...baseDef.statements,
          columns: RECORD_COLS,
          qualifiedColumns: 'record.id, record.name, record.effective_audience, record.effective_agents',
          findOne: 'SELECT %s FROM record%s%s LIMIT 1',
          findMany: 'SELECT %s FROM record%s%s%s',
          count: 'SELECT COUNT(*) FROM record%s',
          insert: 'INSERT INTO record (%s) VALUES (%s) RETURNING %s',
          update: 'UPDATE record SET %s WHERE id = ?%d',
          returning: ` RETURNING ${RECORD_COLS}`,
          delete: 'DELETE FROM record WHERE id = ?1',
        },
      },
      accessGrant: {
        name: 'AccessGrant',
        table: 'access_grant',
        key: 'id',
        access: 'grants',
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'access_grant.id', key: true, auto: true, filter: ['eq', 'in'] },
          { name: 'holder', column: 'holder', field: 'holder', qualified: 'access_grant.holder', required: true, filter: ['eq', 'in'] },
          { name: 'holderKind', column: 'holder_kind', field: 'holderKind', qualified: 'access_grant.holder_kind', required: true },
          { name: 'role', column: 'role', field: 'role', qualified: 'access_grant.role', required: true },
          { name: 'targetType', column: 'target_type', field: 'targetType', qualified: 'access_grant.target_type', required: true },
          { name: 'targetId', column: 'target_id', field: 'targetId', qualified: 'access_grant.target_id', required: true },
          { name: 'startsAt', column: 'starts_at', field: 'startsAt', qualified: 'access_grant.starts_at', required: true },
          { name: 'endsAt', column: 'ends_at', field: 'endsAt', qualified: 'access_grant.ends_at' },
          { name: 'endsWhenField', column: 'ends_when_field', field: 'endsWhenField', qualified: 'access_grant.ends_when_field' },
          { name: 'endsWhenState', column: 'ends_when_state', field: 'endsWhenState', qualified: 'access_grant.ends_when_state' },
          { name: 'tokenHash', column: 'token_hash', field: 'tokenHash', qualified: 'access_grant.token_hash', required: true },
          { name: 'createdAt', column: 'created_at', field: 'createdAt', qualified: 'access_grant.created_at', required: true },
        ],
        statements: {
          ...baseDef.statements,
          columns: GRANT_COLS,
          qualifiedColumns: 'access_grant.id, access_grant.holder, access_grant.holder_kind, access_grant.role, access_grant.target_type, access_grant.target_id, access_grant.starts_at, access_grant.ends_at, access_grant.ends_when_field, access_grant.ends_when_state, access_grant.token_hash, access_grant.created_at',
          findOne: 'SELECT %s FROM access_grant%s%s LIMIT 1',
          findMany: 'SELECT %s FROM access_grant%s%s%s',
          count: 'SELECT COUNT(*) FROM access_grant%s',
          insert: 'INSERT INTO access_grant (%s) VALUES (%s) RETURNING %s',
        },
      },
    },
  };

  test('Record:read:* allows audience-bounded discovery reads while refusing mutations, and Record:create grants the newly created row dynamically', async () => {
    const db = openSqlite(join(dir, 'agent-reaches.sqlite'));
    try {
      const uuid = "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6))))";
      await db.exec(
        `CREATE TABLE record (id TEXT NOT NULL PRIMARY KEY, name TEXT NOT NULL, effective_audience TEXT, effective_agents TEXT NOT NULL);\n` +
          `CREATE TABLE access_grant (id TEXT DEFAULT ${uuid} NOT NULL PRIMARY KEY, holder TEXT NOT NULL, holder_kind TEXT NOT NULL, role TEXT NOT NULL, target_type TEXT NOT NULL, target_id TEXT NOT NULL, starts_at TEXT NOT NULL, ends_at TEXT, ends_when_field TEXT, ends_when_state TEXT, token_hash TEXT NOT NULL, created_at TEXT NOT NULL);`
      );
      const orm: any = sqliteOrm(db, reachDef);
      await orm.asSystem().record.createOne({ id: 'rec-public', name: 'Shared Account', effectiveAudience: null, effectiveAgents: 'followRole' });
      await orm.asSystem().record.createOne({ id: 'rec-alice', name: 'Alice Private', effectiveAudience: JSON.stringify([ALICE]), effectiveAgents: 'followRole' });
      await orm.asSystem().record.createOne({ id: 'rec-bob', name: 'Bob Private', effectiveAudience: JSON.stringify([BOB]), effectiveAgents: 'followRole' });
      await orm.asSystem().record.createOne({ id: 'rec-no-agent', name: 'No Agents Allowed', effectiveAudience: null, effectiveAgents: 'none' });
      await orm.asSystem().accessGrant.createOne({
        id: 'grant-source-1',
        holder: RUN,
        holderKind: 'agent',
        role: 'agent-worker',
        targetType: 'Message',
        targetId: 'msg-1',
        startsAt: '2026-12-01T00:00:00.000Z',
        endsAt: null,
        endsWhenField: null,
        endsWhenState: null,
        tokenHash: 'hash-1',
        createdAt: '2026-12-01T00:00:00.000Z',
      });

      const agentPrincipal = {
        subject: RUN,
        kind: 'agent' as const,
        actingFor: { kind: 'user' as const, subject: ALICE },
        permissions: ['records.read', 'records.write'],
        grants: [
          {
            id: 'grant-source-1',
            targetType: 'Message',
            targetId: 'msg-1',
            reaches: { Record: ['read:*', 'create'] },
          },
        ],
      };

      const scoped = orm.as(agentPrincipal);

      // 1. Discovery read via read:* sees public + Alice's private row, hides Bob's private row and effectiveAgents='none'.
      const found = await scoped.record.findMany();
      expect(found.rows.map((r: any) => r.id).sort()).toEqual(['rec-alice', 'rec-public']);

      // 2. Mutation on a row reachable ONLY via read:* is refused.
      await expect(scoped.record.updateOne('rec-public', { name: 'Tampered' })).rejects.toThrow();

      // 3. Creating a row owned/visible to Alice with effectiveAgents='followRole' succeeds via Record:create,
      //    inserts a dynamic AccessGrant for the run, AND allows immediate subsequent updateOne on the created row.
      const created = await scoped.record.createOne({
        id: 'rec-acme',
        name: 'Acme Plan',
        effectiveAudience: JSON.stringify([ALICE]),
        effectiveAgents: 'followRole',
      });
      expect(created.id).toBe('rec-acme');

      const allGrants = await orm.asSystem().accessGrant.findMany({ holder: { eq: RUN } });
      expect(allGrants.rows.some((g: any) => g.targetType === 'Record' && g.targetId === 'rec-acme')).toBe(true);

      const updated = await scoped.record.updateOne('rec-acme', { name: 'Acme Plan Updated' });
      expect(updated.name).toBe('Acme Plan Updated');

      // 4. Record:create still enforces @audience & effectiveAgents='followRole': creating an inaccessible row is refused.
      await expect(
        scoped.record.createOne({
          id: 'rec-bad',
          name: 'Blocked',
          effectiveAudience: JSON.stringify([BOB]),
          effectiveAgents: 'followRole',
        })
      ).rejects.toThrow('audience');
    } finally {
      db.close();
    }
  });
});

describe('multi-field findPage on SQLite', () => {
  const baseDef = clockDefinition.tables.note!;
  const multiDef: OrmDefinition = {
    ...clockDefinition,
    tables: {
      task: {
        name: 'Task',
        table: 'task',
        key: 'id',
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'task.id', key: true, required: true, sortable: true },
          { name: 'rank', column: 'rank', field: 'rank', qualified: 'task.rank', required: true, sortable: true },
          { name: 'due', column: 'due', field: 'due', qualified: 'task.due', sortable: true },
          { name: 'title', column: 'title', field: 'title', qualified: 'task.title', required: true, sortable: true },
        ],
        statements: {
          ...baseDef.statements,
          columns: '"id", "rank", "due", "title"',
          qualifiedColumns: 'task.id, task.rank, task.due, task.title',
          page: 'SELECT %s FROM task%s%s LIMIT %d',
          pageAfterKey: 'task.id %s %s',
          pageAfter: '(%s, task.id) %s ((SELECT %s FROM task AS page_key WHERE page_key.id = %s), %s)',
          pageAfterNulls:
            'WITH _pk AS (SELECT %s AS _v FROM task AS page_key WHERE page_key.id = %s%s) ' +
            'SELECT %s FROM (' +
            'SELECT * FROM (SELECT %s, %s AS _page_sort, task.id AS _page_key FROM task WHERE %s IS NOT NULL AND (SELECT _v IS NOT NULL FROM _pk) AND (%s, task.id) %s ((SELECT _v FROM _pk), %s)%s%s LIMIT %d) AS _v' +
            ' UNION ALL ' +
            'SELECT * FROM (SELECT %s, %s AS _page_sort, task.id AS _page_key FROM task WHERE %s IS NULL AND (SELECT _v IS NOT NULL FROM _pk)%s%s LIMIT %d) AS _n1' +
            ' UNION ALL ' +
            'SELECT * FROM (SELECT %s, %s AS _page_sort, task.id AS _page_key FROM task WHERE %s IS NULL AND (SELECT _v IS NULL FROM _pk) AND %s%s%s LIMIT %d) AS _n2' +
            ' ORDER BY _page_sort %s NULLS LAST, _page_key %s LIMIT %d) AS task',
          pageOrder: ' ORDER BY %s %s',
          pageOrderNulls: ' ORDER BY %s %s NULLS LAST',
          pageTiebreak: ', task.id %s',
          pageKeyExists: 'SELECT EXISTS (SELECT 1 FROM task WHERE task.id = ?1)',
          insert: 'INSERT INTO task (%s) VALUES (%s) RETURNING %s',
        },
        uniqueKeys: {},
      },
    },
  };

  interface TaskRepositories {
    readonly task: {
      createOne(input: Record<string, unknown>): Promise<{ id: string }>;
      findPage(
        filter: Record<string, unknown> | null,
        options: {
          readonly sort?:
            | { readonly field: string; readonly desc?: boolean }
            | readonly { readonly field: string; readonly desc?: boolean }[];
          readonly after?: { readonly id: string } | null;
          readonly limit?: number;
        }
      ): Promise<{ readonly rows: { readonly id: string; readonly title: string }[]; readonly next: { readonly id: string } | null }>;
    };
  }

  test('pages across mixed ASC/DESC terms and nullable columns with NULLS LAST, and rejects missing cursor or duplicate fields', async () => {
    const db = openSqlite(join(dir, 'multi-page.sqlite'));
    try {
      await db.exec('CREATE TABLE task (id TEXT NOT NULL PRIMARY KEY, rank INTEGER NOT NULL, due TEXT, title TEXT NOT NULL)');
      const orm = sqliteOrm<TaskRepositories>(db, multiDef) as Orm<TaskRepositories>;
      for (const row of [
        { id: 't1', rank: 2, due: '2026-05-02', title: 'Beta' },
        { id: 't2', rank: 2, due: '2026-05-01', title: 'Alpha' },
        { id: 't3', rank: 2, due: null, title: 'Gamma' },
        { id: 't4', rank: 2, due: null, title: 'Delta' },
        { id: 't5', rank: 1, due: '2026-05-03', title: 'Epsilon' },
        { id: 't6', rank: 1, due: null, title: 'Zeta' },
      ]) {
        await orm.task.createOne(row);
      }

      const walk = async (sort: readonly { readonly field: string; readonly desc?: boolean }[], limit: number) => {
        const pages: string[][] = [];
        let after: { readonly id: string } | null = null;
        while (pages.length < 10) {
          const page = await orm.task.findPage(null, { sort, after, limit });
          pages.push(page.rows.map(r => r.title));
          if (!page.next) break;
          after = page.next;
        }
        return pages;
      };

      // -rank, due (ASC NULLS LAST), -title:
      // rank 2: Alpha (May 1), Beta (May 2), Gamma (null, G>D), Delta (null)
      // rank 1: Epsilon (May 3), Zeta (null)
      expect(
        await walk(
          [
            { field: 'rank', desc: true },
            { field: 'due', desc: false },
            { field: 'title', desc: true },
          ],
          2
        )
      ).toEqual([
        ['Alpha', 'Beta'],
        ['Gamma', 'Delta'],
        ['Epsilon', 'Zeta'],
      ]);
      // Limit 1 walks across every value/null boundary without dropping or repeating rows.
      expect(
        await walk(
          [
            { field: 'due', desc: true },
            { field: 'title', desc: false },
          ],
          1
        )
      ).toEqual([['Epsilon'], ['Beta'], ['Alpha'], ['Delta'], ['Gamma'], ['Zeta']]);

      // Single-column nullable sort uses the UNION ALL keyset (ASC & DESC, nulls last) and rejects missing cursors.
      expect(await walk([{ field: 'due', desc: false }], 1)).toEqual([['Alpha'], ['Beta'], ['Epsilon'], ['Gamma'], ['Delta'], ['Zeta']]);
      expect(await walk([{ field: 'due', desc: true }], 1)).toEqual([['Epsilon'], ['Beta'], ['Alpha'], ['Zeta'], ['Delta'], ['Gamma']]);
      await expect(
        orm.task.findPage(null, {
          sort: [{ field: 'due', desc: false }],
          after: { id: 'missing' },
          limit: 2,
        })
      ).rejects.toThrow(/no Task row has the key/);

      // Hard-deleted cursor row triggers PageKeyError under multi-field sort.
      await expect(
        orm.task.findPage(null, {
          sort: [
            { field: 'rank', desc: true },
            { field: 'title', desc: false },
          ],
          after: { id: 'missing' },
          limit: 2,
        })
      ).rejects.toThrow(/no Task row has the key/);

      // Duplicate field in multi-field sort is refused.
      await expect(
        orm.task.findPage(null, {
          sort: [
            { field: 'rank', desc: true },
            { field: 'rank', desc: false },
          ],
          limit: 2,
        })
      ).rejects.toThrow(/repeats field/);
    } finally {
      db.close();
    }
  });
});

test('D1 upsertMany keeps input order across column groups and batches in one unit (#1618)', async () => {
  const db = openSqlite(join(dir, 'grouped-upsert.sqlite'));
  try {
    await db.exec("CREATE TABLE note (id TEXT PRIMARY KEY DEFAULT (hex(randomblob(8))), title TEXT NOT NULL, kind TEXT DEFAULT 'memo')");
    await db.exec("INSERT INTO note VALUES ('old', 'Keep', 'a'), ('changed', 'Before', 'b')");
    const units: number[] = [];
    const d1: SqlDatabase = {
      prepare: sql => db.prepare(sql),
      exec: sql => db.exec(sql),
      batch: statements => {
        units.push(statements.length);
        return db.batch(statements);
      },
    };
    const cols = 'id, title, kind';
    const definition: OrmDefinition = {
      ...clockDefinition,
      tables: {
        note: {
          ...clockNote,
          columns: [
            { name: 'id', column: 'id', field: 'id', qualified: 'note.id', key: true, auto: true },
            { name: 'title', column: 'title', field: 'title', qualified: 'note.title', required: true },
            { name: 'kind', column: 'kind', field: 'kind', qualified: 'note.kind' },
          ],
          statements: { ...clockNote.statements, columns: cols, upsert: `INSERT INTO note (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ${cols}` },
          uniqueKeys: { id: { conflict: '(id)', keep: 'id = note.id', rows: `SELECT ${cols} FROM note WHERE (id) IN (VALUES %s)` } },
        },
      },
    };
    interface Note {
      id?: string;
      title: string;
      kind?: string;
    }
    interface NoteRepository {
      upsertMany(inputs: Note[], on: ['id'], fields: ['title'], options: { batch: number; onlyIfChanged?: boolean }): Promise<UpsertResult<Note>[]>;
    }
    const { note } = sqliteOrm<{ note: NoteRepository }>(d1, definition);
    const results = await note.upsertMany(
      [
        { id: 'old', title: 'Keep' },
        { title: 'Generated' },
        { id: 'changed', title: 'After' },
        { title: 'Custom', kind: 'card' },
        { id: 'old', title: 'Later' },
        { id: 'new', title: 'New' },
      ],
      ['id'],
      ['title'],
      { batch: 4, onlyIfChanged: true }
    );
    expect(results.map(({ status, row }) => [status, row.title, row.kind])).toEqual([
      ['unchanged', 'Keep', 'a'],
      ['inserted', 'Generated', 'memo'],
      ['updated', 'After', 'b'],
      ['inserted', 'Custom', 'card'],
      ['updated', 'Later', 'a'],
      ['inserted', 'New', 'memo'],
    ]);
    // Three INSERTs then one, with a before and after read per batch.
    expect(units).toEqual([8]);
    // A duplicate across column groups in a later batch prevents the whole call.
    const duplicate = [{ title: 'One' }, { title: 'Two' }, { id: 'dup', title: 'Three' }, { id: 'dup', title: 'Four', kind: 'card' }];
    await expect(note.upsertMany(duplicate, ['id'], ['title'], { batch: 2 })).rejects.toThrow(/inputs 2 and 3 of one statement hold one id/);
    expect(units).toEqual([8]);
  } finally {
    db.close();
  }
});

describe('expression-key upserts, batched sealing, and behavior upserts on SQLite (#663)', () => {
  test('expression-key upsertOneResult onlyIfChanged and upsertMany match inputs by ordinality and reject collisions in a batch', async () => {
    const db = openSqlite(join(dir, 'expr-upsert.sqlite'));
    try {
      await db.exec(
        'CREATE TABLE category (id TEXT NOT NULL PRIMARY KEY, label TEXT NOT NULL, kind TEXT NOT NULL);\nCREATE UNIQUE INDEX idx_category_lower_label ON category ((lower(label)));'
      );
      const cols = '"id", "label", "kind"';
      const exprDef: OrmDefinition = {
        ...clockDefinition,
        tables: {
          category: {
            name: 'Category',
            table: 'category',
            key: 'id',
            columns: [
              { name: 'id', column: 'id', field: 'id', qualified: 'category.id', key: true, required: true },
              { name: 'label', column: 'label', field: 'label', qualified: 'category.label', required: true },
              { name: 'kind', column: 'kind', field: 'kind', qualified: 'category.kind', required: true },
            ],
            statements: {
              ...clockDefinition.tables.note!.statements,
              columns: cols,
              qualifiedColumns: 'category.id, category.label, category.kind',
              getOne: `SELECT ${cols} FROM category WHERE id = ?1`,
              insert: 'INSERT INTO category (%s) VALUES (%s) RETURNING %s',
              upsert: `INSERT INTO category (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ${cols}`,
            } as TableStatements,
            uniqueKeys: {
              id: { conflict: '(id)', keep: 'id = category.id', rows: `SELECT ${cols} FROM category WHERE (id) IN (VALUES %s)` },
              label: {
                conflict: '((lower(label)))',
                keep: 'label = category.label',
                held: `SELECT ${cols} FROM category WHERE (lower(label)) = (SELECT (lower(label)) FROM (SELECT ?1 AS label) AS category)`,
                expression: true,
              },
            },
          },
        },
      };
      interface CatRow {
        id: string;
        label: string;
        kind: string;
      }
      interface CatRepos {
        readonly category: {
          upsertOneResult(input: CatRow, on: readonly ['label'], update: Partial<CatRow>, opts?: { onlyIfChanged?: boolean }): Promise<UpsertResult<CatRow>>;
          upsertMany(inputs: readonly CatRow[], on: readonly ['label'], fields: readonly ('kind' | 'label')[], opts?: { onlyIfChanged?: boolean }): Promise<UpsertResult<CatRow>[]>;
        };
      }
      const orm = sqliteOrm<CatRepos>(db, exprDef) as Orm<CatRepos>;

      const ins = await orm.category.upsertOneResult({ id: 'c1', label: 'Groceries', kind: 'personal' }, ['label'], { kind: 'personal' }, { onlyIfChanged: true });
      expect(ins.status).toBe('inserted');
      const unch = await orm.category.upsertOneResult({ id: 'c9', label: 'GROCERIES', kind: 'personal' }, ['label'], { kind: 'personal' }, { onlyIfChanged: true });
      expect(unch.status).toBe('unchanged');
      expect(unch.row).toEqual({ id: 'c1', label: 'Groceries', kind: 'personal' });
      const upd = await orm.category.upsertOneResult({ id: 'c9', label: 'groceries', kind: 'work' }, ['label'], { kind: 'work' }, { onlyIfChanged: true });
      expect(upd.status).toBe('updated');
      expect(upd.row).toEqual({ id: 'c1', label: 'Groceries', kind: 'work' });

      const many = await orm.category.upsertMany(
        [
          { id: 'c2', label: 'Travel', kind: 'fun' },
          { id: 'c8', label: 'GROCERIES', kind: 'work' },
          { id: 'c3', label: 'Bills', kind: 'home' },
        ],
        ['label'],
        ['kind'],
        { onlyIfChanged: true }
      );
      expect(many.map(r => [r.status, r.row.id, r.row.label, r.row.kind])).toEqual([
        ['inserted', 'c2', 'Travel', 'fun'],
        ['unchanged', 'c1', 'Groceries', 'work'],
        ['inserted', 'c3', 'Bills', 'home'],
      ]);

      // Empty update reads back all held rows by ordinality.
      const kept = await orm.category.upsertMany(
        [
          { id: 'x1', label: 'BILLS', kind: 'ignored' },
          { id: 'x2', label: 'travel', kind: 'ignored' },
        ],
        ['label'],
        []
      );
      expect(kept.map(r => [r.status, r.row.id, r.row.label, r.row.kind])).toEqual([
        ['unchanged', 'c3', 'Bills', 'home'],
        ['unchanged', 'c2', 'Travel', 'fun'],
      ]);

      // Colliding inputs under lower(label) in one batch are refused before any write.
      await expect(
        orm.category.upsertMany(
          [
            { id: 'c4', label: 'Dining', kind: 'a' },
            { id: 'c5', label: 'DINING', kind: 'b' },
          ],
          ['label'],
          ['kind']
        )
      ).rejects.toThrow(/inputs 0 and 1 of one statement hold one label/);
    } finally {
      db.close();
    }
  });

  test('batched encrypted reseal in upsertMany updates all changed rows in one UPDATE statement and advances @fenced counters', async () => {
    const db = openSqlite(join(dir, 'batched-seal.sqlite'));
    try {
      const now = "(strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))";
      await db.exec(
        `CREATE TABLE vault (id TEXT NOT NULL PRIMARY KEY, service TEXT NOT NULL UNIQUE, secret TEXT NOT NULL, backup TEXT, rotation INTEGER NOT NULL DEFAULT 0, updated_at TEXT DEFAULT ${now} NOT NULL);\n` +
          `CREATE TRIGGER trg_vault_rotation_fence BEFORE UPDATE ON vault FOR EACH ROW WHEN NEW.rotation IS NOT OLD.rotation + 1 AND (NEW.rotation IS NOT OLD.rotation OR NEW.secret IS NOT OLD.secret) BEGIN SELECT RAISE(ABORT, 'vault.rotation is fenced: expected +1'); END;`
      );
      const cols = '"id", "service", "secret", "backup", "rotation", "updated_at"';
      const vaultDef: OrmDefinition = {
        ...clockDefinition,
        tables: {
          vault: {
            name: 'Vault',
            table: 'vault',
            key: 'id',
            columns: [
              { name: 'id', column: 'id', field: 'id', qualified: 'vault.id', uuid: true, key: true, auto: true, required: true },
              { name: 'service', column: 'service', field: 'service', qualified: 'vault.service', required: true },
              { name: 'secret', column: 'secret', field: 'secret', qualified: 'vault.secret', required: true, encrypted: true },
              { name: 'backup', column: 'backup', field: 'backup', qualified: 'vault.backup', encrypted: true },
              { name: 'rotation', column: 'rotation', field: 'rotation', qualified: 'vault.rotation', required: true, int64: true, default: 0 },
              { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: 'vault.updated_at', timestamp: true, audit: 'updatedAt', required: true },
            ],
            statements: {
              ...clockDefinition.tables.note!.statements,
              columns: cols,
              qualifiedColumns: 'vault.id, vault.service, vault.secret, vault.backup, vault.rotation, vault.updated_at',
              getOne: `SELECT ${cols} FROM vault WHERE id = ?1`,
              insert: 'INSERT INTO vault (%s) VALUES (%s) RETURNING %s',
              update: 'UPDATE vault SET %s WHERE id = ?%d',
              returning: ` RETURNING ${cols}`,
              updatedAt: "updated_at = strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now')",
              upsert: `INSERT INTO vault (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ${cols}`,
            } as TableStatements,
            fences: [
              { field: 'rotation', column: 'rotation', covers: ['secret'], bump: 'rotation = vault.rotation + 1', constraint: 'vault_rotation_fence' },
            ],
            uniqueKeys: {
              service: { conflict: '(service)', keep: 'service = vault.service', rows: `SELECT ${cols} FROM vault WHERE (service) IN (VALUES %s)` },
            },
          },
        },
      };
      const updates: string[] = [];
      const wrapped: SqlDatabase & { readonly beginsTransactions: true } = {
        beginsTransactions: true,
        prepare(sql: string) {
          if (sql.includes('UPDATE vault SET')) updates.push(sql);
          return db.prepare(sql);
        },
        batch: stmts => db.batch(stmts),
        exec: sql => db.exec(sql),
      };
      const keyRing = FieldKeyring.parse('AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=');
      interface VaultRow {
        id: string;
        service: string;
        secret: { reveal(): string };
        backup: { reveal(): string } | null;
        rotation: number;
      }
      interface VaultRepos {
        readonly vault: {
          upsertMany(
            inputs: readonly { service: string; secret: string; backup?: string | null }[],
            on: readonly ['service'],
            fields: readonly ('secret' | 'backup')[],
            opts?: { onlyIfChanged?: boolean }
          ): Promise<UpsertResult<VaultRow>[]>;
        };
      }
      const orm = sqliteOrm<VaultRepos>(wrapped, vaultDef, { fieldKeys: keyRing }) as Orm<VaultRepos>;

      const initial = await orm.vault.upsertMany(
        [
          { service: 's1', secret: 'a1', backup: 'b1' },
          { service: 's2', secret: 'a2', backup: 'b2' },
          { service: 's3', secret: 'a3', backup: 'b3' },
        ],
        ['service'],
        ['secret', 'backup']
      );
      expect(initial.map(r => r.status)).toEqual(['inserted', 'inserted', 'inserted']);
      expect(updates.length).toBe(0);

      // Update s1's secret, leave s2 untouched, clear s3's backup -> ONE batched UPDATE!
      updates.length = 0;
      const second = await orm.vault.upsertMany(
        [
          { service: 's1', secret: 'a1-new', backup: 'b1' },
          { service: 's2', secret: 'a2', backup: 'b2' },
          { service: 's3', secret: 'a3', backup: null },
        ],
        ['service'],
        ['secret', 'backup'],
        { onlyIfChanged: true }
      );
      expect(updates.length).toBe(1);
      expect(updates[0]).toContain('WITH _v(');
      expect(second.map(r => [r.status, r.row.secret.reveal(), r.row.backup?.reveal() ?? null, r.row.rotation])).toEqual([
        ['updated', 'a1-new', 'b1', 1],
        ['unchanged', 'a2', 'b2', 0],
        ['updated', 'a3', null, 1],
      ]);
    } finally {
      db.close();
    }
  });

  test('behavior-table upsertMany runs atomically on a SQLite file and refuses on D1', async () => {
    const db = openSqlite(join(dir, 'behavior-upsert.sqlite'));
    try {
      const now = "(strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))";
      const uuid = "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6))))";
      await db.exec(
        `CREATE TABLE item (id TEXT DEFAULT ${uuid} NOT NULL PRIMARY KEY, code TEXT NOT NULL UNIQUE, title TEXT NOT NULL, owner TEXT NOT NULL, status TEXT NOT NULL, updated_at TEXT DEFAULT ${now} NOT NULL, _version INTEGER DEFAULT 1 NOT NULL);\n` +
          `CREATE TRIGGER trg_item_bump AFTER UPDATE ON item FOR EACH ROW WHEN NEW._version = OLD._version BEGIN UPDATE item SET _version = OLD._version + 1 WHERE id = NEW.id; END;`
      );
      const cols = '"id", "code", "title", "owner", "status", "updated_at", "_version"';
      const layout: RulesLayout = {
        types: {
          Item: {
            type: 'Item',
            table: 'item',
            key: { field: 'id', column: 'id', type: 'Identity.UUID' },
            version: '_version',
            own: [
              { field: 'code', column: 'code', type: 'string' },
              { field: 'title', column: 'title', type: 'string' },
              { field: 'owner', column: 'owner', type: 'string' },
            ],
            uses: [{ id: 'status', behavior: 'Workflow', member: 'status', fields: [{ name: 'status', column: 'status' }], operations: [] }],
            spec: { name: 'Item', uses: [], fields: [] },
          },
        },
      };
      // Minimal RulesCore stub: create initializes status='draft'; update reads the row and refuses owner changes.
      const stubCore: RulesCore = {
        run(_spec, command, answers) {
          const action = command.action as { kind: string; key?: string | null; own?: Record<string, unknown>; patch?: Record<string, unknown> };
          if (action.kind === 'create') {
            return {
              done: {
                changed: {
                  rows: [{ kind: 'create', type: 'Item', key: action.key ?? null, own: action.own ?? {}, owned: { status: { status: 'draft' } } }],
                  subRows: [],
                  events: [],
                  deadlines: [],
                  result: null,
                },
              },
            };
          }
          if (action.kind === 'update') {
            const key = action.key!;
            const read = answers?.reads?.find(r => r.request.kind === 'row' && r.request.key === key);
            if (!read) return { read: [{ kind: 'row', type: 'Item', key }] };
            const row = (read.answer as { row: { version: number; own: Record<string, unknown>; owned: Record<string, Record<string, unknown>> } | null }).row;
            if (!row) return { done: { refused: { status: 404, code: 'not_found', message: 'not found' } } };
            if (action.patch?.owner !== undefined && action.patch.owner !== row.own.owner) {
              return {
                done: {
                  refused: { status: 422, code: 'invalid_instance', message: 'owner is constant', details: { issues: [{ path: 'owner', rule: 'constant' }] } },
                },
              };
            }
            return {
              done: {
                changed: {
                  rows: [{ kind: 'update', type: 'Item', key, expectedVersion: row.version, own: { ...row.own, ...action.patch }, owned: row.owned }],
                  subRows: [],
                  events: [],
                  deadlines: [],
                  result: null,
                },
              },
            };
          }
          throw new Error(`unexpected action ${action.kind}`);
        },
      };

      const behaviorDef: OrmDefinition = {
        ...clockDefinition,
        rules: layout,
        tables: {
          item: {
            name: 'Item',
            table: 'item',
            key: 'id',
            columns: [
              { name: 'id', column: 'id', field: 'id', qualified: 'item.id', uuid: true, key: true, auto: true, required: true },
              { name: 'code', column: 'code', field: 'code', qualified: 'item.code', required: true },
              { name: 'title', column: 'title', field: 'title', qualified: 'item.title', required: true },
              { name: 'owner', column: 'owner', field: 'owner', qualified: 'item.owner', required: true },
              { name: 'status', column: 'status', field: 'status', qualified: 'item.status', required: true },
              { name: 'updatedAt', column: 'updated_at', field: 'updatedAt', qualified: 'item.updated_at', timestamp: true, audit: 'updatedAt', required: true },
              { name: '_version', column: '_version', field: '_version', qualified: 'item._version', int64: true, auto: true, required: true, internal: true },
            ],
            statements: {
              ...clockDefinition.tables.note!.statements,
              columns: cols,
              qualifiedColumns: 'item.id, item.code, item.title, item.owner, item.status, item.updated_at, item._version',
              getOne: `SELECT ${cols} FROM item WHERE id = ?1`,
              findOne: 'SELECT %s FROM item%s%s LIMIT 1',
              insert: 'INSERT INTO item (%s) VALUES (%s) RETURNING %s',
              upsert: `INSERT INTO item (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ${cols}`,
            } as TableStatements,
            uniqueKeys: {
              code: { conflict: '(code)', keep: 'code = item.code', rows: `SELECT ${cols} FROM item WHERE (code) IN (VALUES %s)` },
            },
          },
        },
      };
      interface ItemRow {
        id: string;
        code: string;
        title: string;
        owner: string;
        status: string;
        _version: number;
      }
      interface ItemRepos {
        readonly item: {
          upsertMany(
            inputs: readonly { code: string; title: string; owner: string }[],
            on: readonly ['code'],
            fields: readonly ('title' | 'owner')[],
            opts?: { onlyIfChanged?: boolean }
          ): Promise<UpsertResult<ItemRow>[]>;
        };
      }
      const orm = sqliteOrm<ItemRepos>(db, behaviorDef, withRulesCore(null, () => stubCore)) as Orm<ItemRepos>;

      const first = await orm.item.upsertMany(
        [
          { code: 'k1', title: 'Kettle', owner: 'ann' },
          { code: 'k2', title: 'Mug', owner: 'bob' },
        ],
        ['code'],
        ['title']
      );
      expect(first.map(r => [r.status, r.row.code, r.row.status, r.row._version])).toEqual([
        ['inserted', 'k1', 'draft', 1],
        ['inserted', 'k2', 'draft', 1],
      ]);

      // Update k1 and insert k3 in one transaction.
      const second = await orm.item.upsertMany(
        [
          { code: 'k1', title: 'Teapot', owner: 'ann' },
          { code: 'k3', title: 'Cup', owner: 'cy' },
        ],
        ['code'],
        ['title'],
        { onlyIfChanged: true }
      );
      expect(second.map(r => [r.status, r.row.code, r.row.title, r.row._version])).toEqual([
        ['updated', 'k1', 'Teapot', 2],
        ['inserted', 'k3', 'Cup', 1],
      ]);

      // Second input refuses owner change -> entire batch rolls back (k4 is NOT inserted).
      await expect(
        orm.item.upsertMany(
          [
            { code: 'k4', title: 'Jug', owner: 'dan' },
            { code: 'k1', title: 'Teapot', owner: 'mallory' },
          ],
          ['code'],
          ['owner']
        )
      ).rejects.toBeInstanceOf(RulesRefusal);
      const count = (await sqliteOrmPool(db).query({ text: 'SELECT count(*) AS n FROM item WHERE code = ?1', values: ['k4'] })).rows[0] as { n: number };
      expect(count.n).toBe(0);

      // D1 binding (no beginsTransactions) refuses behavior-table upsertMany.
      const { db: d1 } = recording();
      const d1Orm = sqliteOrm<ItemRepos>(d1, behaviorDef, withRulesCore(null, () => stubCore)) as Orm<ItemRepos>;
      await expect(d1Orm.item.upsertMany([{ code: 'k5', title: 'Tray', owner: 'ann' }], ['code'], ['title'])).rejects.toThrow(/D1 runs no interactive transaction/);
    } finally {
      db.close();
    }
  });
});

describe('FTS5 trigram searchText on SQLite (D62, #642)', () => {
  test('uses FTS5 trigram index for >=3-char terms, falls back to LIKE for <3-char terms, syncs via triggers, and preserves projection searches', async () => {
    const db = openSqlite(join(dir, 'search-fts.sqlite'));
    try {
      for (const ddl of [
        `CREATE TABLE "note" ("id" TEXT PRIMARY KEY, "title" TEXT NOT NULL, "tag" TEXT NOT NULL, "search_text" TEXT GENERATED ALWAYS AS (COALESCE("title", '')) VIRTUAL)`,
        `CREATE VIRTUAL TABLE "note_search_fts" USING fts5(search_text, content='note', content_rowid='rowid', tokenize='trigram')`,
        `CREATE TRIGGER "note_search_fts_insert" AFTER INSERT ON "note" FOR EACH ROW BEGIN INSERT INTO "note_search_fts" (rowid, search_text) VALUES (NEW.rowid, NEW."search_text"); END`,
        `CREATE TRIGGER "note_search_fts_update" AFTER UPDATE ON "note" FOR EACH ROW WHEN OLD."search_text" IS NOT NEW."search_text" OR OLD.rowid IS NOT NEW.rowid BEGIN INSERT INTO "note_search_fts" ("note_search_fts", rowid, search_text) VALUES ('delete', OLD.rowid, OLD."search_text"); INSERT INTO "note_search_fts" (rowid, search_text) VALUES (NEW.rowid, NEW."search_text"); END`,
        `CREATE TRIGGER "note_search_fts_delete" AFTER DELETE ON "note" FOR EACH ROW BEGIN INSERT INTO "note_search_fts" ("note_search_fts", rowid, search_text) VALUES ('delete', OLD.rowid, OLD."search_text"); END`,
        `CREATE VIEW "note_view" AS SELECT "id", "title", "tag" FROM "note"`,
        `CREATE TABLE "lineItem" ("id" TEXT PRIMARY KEY, "title" TEXT NOT NULL, "search_text" TEXT GENERATED ALWAYS AS (COALESCE("title", '')) VIRTUAL)`,
        `CREATE VIRTUAL TABLE "lineItem_search_fts" USING fts5(search_text, content='lineItem', content_rowid='rowid', tokenize='trigram')`,
        `CREATE TRIGGER "lineItem_search_fts_insert" AFTER INSERT ON "lineItem" FOR EACH ROW BEGIN INSERT INTO "lineItem_search_fts" (rowid, search_text) VALUES (NEW.rowid, NEW."search_text"); END`,
      ]) {
        await db.prepare(ddl).run();
      }

      const executed: { sql: string; values: SqlValue[] }[] = [];
      const tracingDb: SqlDatabase = {
        prepare(sql: string) {
          const stmt = db.prepare(sql);
          const wrap = (bound: SqlPreparedStatement, values: SqlValue[]): SqlPreparedStatement => ({
            bind: (...next: SqlValue[]) => wrap(bound.bind(...next), next),
            first: ((col?: string) => (col === undefined ? bound.first() : bound.first(col))) as SqlPreparedStatement['first'],
            all: async () => {
              executed.push({ sql, values });
              return bound.all();
            },
            run: () => bound.run(),
            raw: ((opts?: { readonly columnNames?: boolean }) => bound.raw(opts as { readonly columnNames: true })) as SqlPreparedStatement['raw'],
          });
          return wrap(stmt, []);
        },
        batch: stmts => db.batch(stmts),
        exec: sql => db.exec(sql),
      };

      const searchDef: OrmDefinition = {
        ...clockDefinition,
        tables: {
          note: {
            name: 'Note',
            table: 'note',
            key: 'id',
            search: 'note.search_text',
            columns: [
              { name: 'id', column: 'id', field: 'id', qualified: 'note.id', key: true, required: true, filter: ['eq'] },
              { name: 'title', column: 'title', field: 'title', qualified: 'note.title', required: true },
              { name: 'tag', column: 'tag', field: 'tag', qualified: 'note.tag', required: true },
            ],
            statements: {
              ...clockNote.statements,
              columns: '"id", "title", "tag"',
              qualifiedColumns: '"note"."id", "note"."title", "note"."tag"',
              getOne: 'SELECT "id", "title", "tag" FROM note WHERE id = ?1',
              findOne: 'SELECT %s FROM note%s%s LIMIT 1',
              findMany: 'SELECT %s FROM note%s%s%s',
              count: 'SELECT COUNT(*) FROM note%s',
              insert: 'INSERT INTO note (%s) VALUES (%s) RETURNING %s',
              update: 'UPDATE note SET %s WHERE id = ?%d',
              returning: ' RETURNING "id", "title", "tag"',
              delete: 'DELETE FROM note WHERE id = ?1',
              deleteMany: 'DELETE FROM note%s',
            },
          },
          noteView: {
            name: 'NoteView',
            table: 'note_view',
            key: 'id',
            search: 'note.search_text',
            searchProbe: 'note_view.id IN (SELECT note.id FROM note%s)',
            columns: [
              { name: 'id', column: 'id', field: 'id', qualified: 'note_view.id', key: true, required: true },
              { name: 'title', column: 'title', field: 'title', qualified: 'note_view.title', required: true },
              { name: 'tag', column: 'tag', field: 'tag', qualified: 'note_view.tag', required: true },
            ],
            statements: {
              ...clockNote.statements,
              columns: '"id", "title", "tag"',
              qualifiedColumns: '"note_view"."id", "note_view"."title", "note_view"."tag"',
              findMany: 'SELECT %s FROM note_view%s%s%s',
              count: 'SELECT COUNT(*) FROM note_view%s',
            },
          },
          collapsedView: {
            name: 'CollapsedView',
            table: 'note_view',
            key: 'id',
            search: '_search.search_text',
            searchProbe: 'note_view.id IN (SELECT _search._key FROM (SELECT base.id AS _key, COALESCE(base.search_text, \'\') AS search_text FROM note AS base) AS _search%s)',
            columns: [
              { name: 'id', column: 'id', field: 'id', qualified: 'note_view.id', key: true, required: true },
              { name: 'title', column: 'title', field: 'title', qualified: 'note_view.title', required: true },
              { name: 'tag', column: 'tag', field: 'tag', qualified: 'note_view.tag', required: true },
            ],
            statements: {
              ...clockNote.statements,
              columns: '"id", "title", "tag"',
              qualifiedColumns: '"note_view"."id", "note_view"."title", "note_view"."tag"',
              findMany: 'SELECT %s FROM note_view%s%s%s',
              count: 'SELECT COUNT(*) FROM note_view%s',
            },
          },
          lineItem: {
            name: 'LineItem',
            table: '"lineItem"',
            key: 'id',
            search: '"lineItem".search_text',
            columns: [
              { name: 'id', column: 'id', field: 'id', qualified: '"lineItem".id', key: true, required: true },
              { name: 'title', column: 'title', field: 'title', qualified: '"lineItem".title', required: true },
            ],
            statements: {
              ...clockNote.statements,
              columns: '"id", "title"',
              qualifiedColumns: '"lineItem"."id", "lineItem"."title"',
              findMany: 'SELECT %s FROM "lineItem"%s%s%s',
              count: 'SELECT COUNT(*) FROM "lineItem"%s',
              insert: 'INSERT INTO "lineItem" (%s) VALUES (%s) RETURNING %s',
            },
          },
        },
      };

      interface SearchRepos {
        readonly note: {
          createOne(input: { id: string; title: string; tag: string }): Promise<{ id: string; title: string; tag: string }>;
          updateOne(id: string, update: { title?: string; tag?: string }): Promise<{ id: string; title: string; tag: string }>;
          deleteMany(filter: { searchText?: string }): Promise<number>;
          findMany(filter: { searchText?: string }): Promise<{ rows: { id: string; title: string }[]; total: number }>;
        };
        readonly noteView: {
          findMany(filter: { searchText?: string }): Promise<{ rows: { id: string; title: string }[]; total: number }>;
        };
        readonly collapsedView: {
          findMany(filter: { searchText?: string }): Promise<{ rows: { id: string; title: string }[]; total: number }>;
        };
        readonly lineItem: {
          createOne(input: { id: string; title: string }): Promise<{ id: string; title: string }>;
          findMany(filter: { searchText?: string }): Promise<{ rows: { id: string; title: string }[]; total: number }>;
        };
      }

      const orm = sqliteOrm<SearchRepos>(tracingDb, searchDef) as Orm<SearchRepos>;
      await orm.note.createOne({ id: 'n1', title: 'Red Anvil', tag: 'tool' });
      await orm.note.createOne({ id: 'n2', title: 'Blue Hammer', tag: 'tool' });
      await orm.note.createOne({ id: 'n3', title: '50%_off\\ "quote" AND OR -dash foo*bar a:b', tag: 'promo' });
      await orm.note.createOne({ id: 'n4', title: '500 off axb go', tag: 'misc' });
      await orm.note.createOne({ id: 'n5', title: '\u{1F528}\u{1F528}\u{1F528} \u{1F44D}\u{1F3FD} \u{8D64}\u{3044}\u{5E8A}', tag: 'uni' });
      await orm.lineItem.createOne({ id: 'li1', title: 'Quoted Table Widget' });

      const ids = async (q: string) => {
        const found = await orm.note.findMany({ searchText: q });
        expect(found.total).toBe(found.rows.length);
        return found.rows.map(r => r.id).sort();
      };

      executed.length = 0;
      expect(await ids('anvil')).toEqual(['n1']);
      const ftsRun = executed.find(e => e.sql.includes('FROM note') && e.sql.includes('note_search_fts'));
      expect(ftsRun).toBeDefined();
      const plan = (await db.prepare(`EXPLAIN QUERY PLAN ${ftsRun!.sql}`).bind(...ftsRun!.values).all()).results as { detail: string }[];
      const planText = plan.map(r => r.detail).join('\n');
      expect(planText).toContain('note_search_fts VIRTUAL TABLE INDEX');
      expect(planText).toContain('SEARCH note USING INTEGER PRIMARY KEY');

      // Short (<3 code points) falls back to LIKE; mixed uses FTS5 + LIKE together.
      expect(await ids('go')).toEqual(['n4']);
      expect(await ids('a')).toEqual(['n1', 'n2', 'n3', 'n4']);
      expect(await ids('OR')).toEqual(['n3']);
      expect(await ids('go 500')).toEqual(['n4']);
      // Punctuation & FTS5 operators match literally.
      expect(await ids('AND')).toEqual(['n3']);
      expect(await ids('50%')).toEqual(['n3']);
      expect(await ids('a_b')).toEqual([]);
      expect(await ids('50%_off\\')).toEqual(['n3']);
      expect(await ids('"quote"')).toEqual(['n3']);
      expect(await ids('-dash')).toEqual(['n3']);
      expect(await ids('foo*bar')).toEqual(['n3']);
      expect(await ids('a:b')).toEqual(['n3']);
      // Unicode code point length: 2-emoji and thumbs-up+skin-tone use LIKE, 3-emoji and 3-CJK use FTS5.
      expect(await ids('\u{1F528}\u{1F528}')).toEqual(['n5']);
      expect(await ids('\u{1F528}\u{1F528}\u{1F528}')).toEqual(['n5']);
      expect(await ids('\u{1F44D}\u{1F3FD}')).toEqual(['n5']);
      expect(await ids('\u{8D64}\u{3044}\u{5E8A}')).toEqual(['n5']);
      // Quoted table name uses "lineItem_search_fts".
      expect((await orm.lineItem.findMany({ searchText: 'widget' })).rows.map(r => r.id)).toEqual(['li1']);
      // Projection searchProbe works on both source-table FTS5 and collapsed _search LIKE.
      expect((await orm.noteView.findMany({ searchText: 'anvil' })).rows.map(r => r.id)).toEqual(['n1']);
      expect((await orm.noteView.findMany({ searchText: 'go' })).rows.map(r => r.id)).toEqual(['n4']);
      expect((await orm.collapsedView.findMany({ searchText: 'anvil' })).rows.map(r => r.id)).toEqual(['n1']);

      // Trigger sync on search-field update, non-search-field update, and delete + integrity-check.
      await orm.note.updateOne('n1', { title: 'Green Wrench' });
      expect(await ids('anvil')).toEqual([]);
      expect(await ids('wrench')).toEqual(['n1']);
      await orm.note.updateOne('n1', { tag: 'updated-tag' });
      expect(await ids('wrench')).toEqual(['n1']);
      expect(await orm.note.deleteMany({ searchText: 'hammer' })).toBe(1);
      expect(await ids('hammer')).toEqual([]);
      await db.exec(`INSERT INTO "note_search_fts" ("note_search_fts") VALUES ('integrity-check')`);
    } finally {
      db.close();
    }
  });
});

describe('Encrypted<T> fields and mergeInto on D1 (WebCrypto, #611)', () => {
  const dir = mkdtempSync(join(tmpdir(), 'orm-d1-crypt-'));
  afterAll(() => rmSync(dir, { recursive: true, force: true }));

  const key1 = 'AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=';
  const key2 = 'ZWZnaGlqa2xtbm9wcXJzdHV2d3h5ent8fX5/gIGCg4Q=';

  test('seals, opens, updates, decodes raw queries, and reencrypts via WebCrypto on a D1-like SqlDatabase', async () => {
    const file = openSqlite(join(dir, 'd1-vault.sqlite'));
    try {
      await file.exec(`CREATE TABLE secret_note (id TEXT NOT NULL PRIMARY KEY, title TEXT NOT NULL, body TEXT NOT NULL, extra TEXT)`);
      // Strip beginsTransactions to simulate a Cloudflare D1 binding.
      const d1: SqlDatabase = {
        prepare: sql => file.prepare(sql),
        batch: stmts => file.batch(stmts),
        exec: sql => file.exec(sql),
      };
      const cols = '"id", "title", "body", "extra"';
      const secretNoteDef = {
        name: 'SecretNote',
        table: 'secret_note',
        key: 'id',
        columns: [
          { name: 'id', column: 'id', field: 'id', qualified: 'secret_note.id', uuid: true, key: true, auto: true, required: true, sortable: true },
          { name: 'title', column: 'title', field: 'title', qualified: 'secret_note.title', required: true, sortable: true, filter: ['eq'] },
          { name: 'body', column: 'body', field: 'body', qualified: 'secret_note.body', required: true, encrypted: true },
          { name: 'extra', column: 'extra', field: 'extra', qualified: 'secret_note.extra', encrypted: true },
        ],
        statements: {
          columns: cols,
          qualifiedColumns: 'secret_note.id, secret_note.title, secret_note.body, secret_note.extra',
          selectColumn: '%s',
          getOne: `SELECT ${cols} FROM secret_note WHERE id = ?1`,
          getOneFields: 'SELECT %s FROM secret_note WHERE id = ?1',
          getMany: `SELECT ${cols} FROM secret_note WHERE id IN (%s)`,
          live: '',
          liveWhere: '',
          liveCondition: '',
          findOne: 'SELECT %s FROM secret_note%s%s LIMIT 1',
          findMany: 'SELECT %s FROM secret_note%s%s%s',
          count: 'SELECT count(*) AS n FROM secret_note%s',
          page: 'SELECT %s FROM secret_note%s%s LIMIT %d',
          pageAfterKey: 'secret_note.id %s %s',
          pageAfter: '%s %s (SELECT %s FROM secret_note AS page_key WHERE page_key.id = %s)',
          pageOrder: ' ORDER BY %s %s',
          pageTiebreak: ', secret_note.id %s',
          pageKeyExists: 'SELECT 1 FROM secret_note WHERE id = ?1',
          insert: 'INSERT INTO secret_note (%s) VALUES (%s) RETURNING %s',
          insertMany: 'INSERT INTO secret_note (%s) VALUES %s RETURNING %s',
          update: 'UPDATE secret_note SET %s WHERE id = ?%d',
          returning: ` RETURNING ${cols}`,
          updateMany: 'UPDATE secret_note SET %s%s',
          updatedAt: '',
          updatedBy: '',
          upsert: '',
          softDelete: '',
          softDeleteMany: '',
          delete: 'DELETE FROM secret_note WHERE id = ?1',
          deleteMany: 'DELETE FROM secret_note%s',
          stale: 'SELECT id, body, extra FROM secret_note WHERE body NOT LIKE ?1 OR (extra IS NOT NULL AND extra NOT LIKE ?1) ORDER BY id LIMIT ?2',
          reseal: 'UPDATE secret_note SET body = ?1, extra = ?2 WHERE id = ?3 AND body IS NOT DISTINCT FROM ?4 AND extra IS NOT DISTINCT FROM ?5',
        } as TableStatements,
        uniqueKeys: {},
      };
      const def: OrmDefinition = {
        ...clockDefinition,
        tables: { secretNote: secretNoteDef },
      };
      interface SecretNoteRow {
        id: string;
        title: string;
        body: SecretValue<string>;
        extra: SecretValue<string> | null;
      }
      interface SecretNoteRepos {
        readonly secretNote: {
          createOne(input: { title: string; body: string | SecretValue<string>; extra?: string | null }): Promise<SecretNoteRow>;
          createMany(inputs: readonly { title: string; body: string; extra?: string | null }[]): Promise<SecretNoteRow[]>;
          getOne(id: string): Promise<SecretNoteRow>;
          getManyByIds(ids: readonly string[]): Promise<Map<string, SecretNoteRow>>;
          findOne(filter: Record<string, unknown>): Promise<SecretNoteRow | null>;
          findMany(filter: Record<string, unknown> | null): Promise<{ rows: SecretNoteRow[] }>;
          findPage(filter: Record<string, unknown> | null, opts?: { limit?: number }): Promise<{ rows: SecretNoteRow[] }>;
          updateOne(id: string, update: { title?: string; body?: string; extra?: string | null }): Promise<SecretNoteRow>;
          reencrypt(opts?: { batch?: number }): Promise<number>;
        };
      }

      // Open directly with a SecretValue (auto-parsed via WebCrypto, zero node:crypto).
      const orm1 = sqliteOrm<SecretNoteRepos>(d1, def, { fieldKeys: new SecretValue(key1) }) as Orm<SecretNoteRepos>;
      const first = await orm1.secretNote.createOne({ title: 'one', body: 'alpha-secret', extra: 'bonus-1' });
      expect(first.body).toBeInstanceOf(SecretValue);
      expect(first.body.reveal()).toBe('alpha-secret');
      expect(first.extra?.reveal()).toBe('bonus-1');

      const batch = await orm1.secretNote.createMany([
        { title: 'two', body: 'beta-secret', extra: null },
        { title: 'three', body: 'gamma-secret', extra: 'bonus-3' },
      ]);
      expect(batch.map(r => [r.title, r.body.reveal(), r.extra?.reveal() ?? null])).toEqual([
        ['two', 'beta-secret', null],
        ['three', 'gamma-secret', 'bonus-3'],
      ]);

      // Stored values in SQLite are v1 envelopes under key1, readable by node:crypto FieldKeyring too.
      const rawRow = await file.prepare('SELECT id, body, extra FROM secret_note WHERE title = ?1').bind('one').first<{ id: string; body: string; extra: string }>();
      const nodeRing1 = FieldKeyring.parse(key1);
      expect(rawRow!.body.startsWith(`v1:${nodeRing1.currentId}:`)).toBe(true);
      expect(rawRow!.body).not.toContain('alpha-secret');
      expect(nodeRing1.open({ table: 'SecretNote', field: 'body', row: rawRow!.id }, rawRow!.body)).toBe('alpha-secret');

      // getOne, getManyByIds, findOne, findMany, findPage, query({ decode }) all open asynchronously.
      expect((await orm1.secretNote.getOne(first.id)).body.reveal()).toBe('alpha-secret');
      const byIds = await orm1.secretNote.getManyByIds([first.id, batch[0]!.id]);
      expect(byIds.get(first.id)!.body.reveal()).toBe('alpha-secret');
      expect(byIds.get(batch[0]!.id)!.body.reveal()).toBe('beta-secret');
      expect((await orm1.secretNote.findOne({ title: { eq: 'two' } }))!.body.reveal()).toBe('beta-secret');
      expect((await orm1.secretNote.findMany(null)).rows.length).toBe(3);
      expect((await orm1.secretNote.findPage(null, { limit: 2 })).rows.every(r => r.body instanceof SecretValue)).toBe(true);
      const rawDecoded = await orm1.query<SecretNoteRow>('SELECT id, title, body, extra FROM secret_note WHERE title = ?1', ['one'], { decode: secretNoteDef });
      expect(rawDecoded.rows[0]!.body.reveal()).toBe('alpha-secret');

      // updateOne reseals under the row's key.
      const updated = await orm1.secretNote.updateOne(first.id, { body: 'alpha-updated' });
      expect(updated.body.reveal()).toBe('alpha-updated');

      // Key rotation with WebFieldKeyring: reencrypt reseals all 3 rows under key2.
      const rotatedRing = WebFieldKeyring.parse(`${key2},${key1}`);
      const orm2 = sqliteOrm<SecretNoteRepos>(d1, def, { fieldKeys: rotatedRing }) as Orm<SecretNoteRepos>;
      expect((await orm2.secretNote.getOne(first.id)).body.reveal()).toBe('alpha-updated');
      expect(await orm2.secretNote.reencrypt({ batch: 2 })).toBe(3);
      expect(await orm2.secretNote.reencrypt({ batch: 2 })).toBe(0);

      // Verify raw rows now carry key2's prefix and decrypt with key2 alone.
      const ormKey2Only = sqliteOrm<SecretNoteRepos>(d1, def, { fieldKeys: key2 }) as Orm<SecretNoteRepos>;
      const allAfter = await ormKey2Only.secretNote.findMany(null);
      expect(allAfter.rows.map(r => [r.title, r.body.reveal()]).sort()).toEqual([
        ['one', 'alpha-updated'],
        ['three', 'gamma-secret'],
        ['two', 'beta-secret'],
      ]);
      const rawAfter = await file.prepare('SELECT body FROM secret_note').all<{ body: string }>();
      expect(rawAfter.results.every(r => r.body.startsWith(`v1:${rotatedRing.currentId}:`))).toBe(true);
    } finally {
      file.close();
    }
  });

  test('refuses mergeInto on D1 (no interactive transactions) before running any statement', async () => {
    const { db: d1, ran } = recording();
    const mergeDef: OrmDefinition = {
      ...clockDefinition,
      tables: {
        note: {
          ...clockDefinition.tables.note!,
          merge: {
            lock: 'SELECT ("id" = ?1) FROM "note" WHERE "id" IN (?1, ?2) ORDER BY "id"',
            steps: [],
          },
        },
      },
    };
    const orm = sqliteOrm<{ readonly note: { mergeInto(input: { from: string; into: string }): Promise<unknown> } }>(d1, mergeDef);
    await expect(orm.note.mergeInto({ from: 'a', into: 'b' })).rejects.toThrow(/D1 runs no interactive transaction/);
    expect(ran.length).toBe(0);
  });

  test('BYTEA columns round-trip canonical base64 through SQLite BLOB cells (D79)', async () => {
    const db = openSqlite(join(dir, 'bytea.sqlite'));
    try {
      await db.exec('CREATE TABLE blob_item (id TEXT PRIMARY KEY, payload BLOB)');
      const cols = '"id", "payload"';
      const blobDef: OrmDefinition = {
        ...clockDefinition,
        tables: {
          blobItem: {
            name: 'BlobItem',
            table: 'blob_item',
            key: 'id',
            columns: [
              { name: 'id', column: 'id', field: 'id', qualified: 'blob_item.id', key: true, required: true },
              { name: 'payload', column: 'payload', field: 'payload', qualified: 'blob_item.payload', binary: true },
            ],
            statements: {
              ...clockDefinition.tables.note!.statements,
              columns: cols,
              qualifiedColumns: 'blob_item.id, blob_item.payload',
              getOne: `SELECT ${cols} FROM blob_item WHERE id = ?1`,
              insert: `INSERT INTO blob_item (%s) VALUES (%s) RETURNING ${cols}`,
              update: 'UPDATE blob_item SET %s WHERE id = ?%d',
              returning: ` RETURNING ${cols}`,
            },
            uniqueKeys: { id: { conflict: '(id)', keep: 'id = blob_item.id' } },
          },
        },
      };
      interface BlobRepo {
        createOne(input: { id: string; payload?: string | null }): Promise<{ id: string; payload: string | null }>;
        getOne(id: string): Promise<{ id: string; payload: string | null }>;
        updateOne(id: string, update: { payload?: string | null }): Promise<{ id: string; payload: string | null }>;
      }
      const orm = sqliteOrm<{ blobItem: BlobRepo }>(db, blobDef);
      const b64 = btoa(String.fromCharCode(0x00, 0x01, 0xfe, 0xff, 0x42));
      const created = await orm.blobItem.createOne({ id: 'b1', payload: b64 });
      expect(created.payload).toBe(b64);
      const got = await orm.blobItem.getOne('b1');
      expect(got.payload).toBe(b64);
      const raw = await db.prepare('SELECT typeof(payload) AS kind FROM blob_item WHERE id = ?1').bind('b1').first<{ kind: string }>();
      expect(raw?.kind).toBe('blob');
      const cleared = await orm.blobItem.updateOne('b1', { payload: null });
      expect(cleared.payload).toBeNull();
    } finally {
      db.close();
    }
  });

  test('updateOneIfVersion and deleteOneIfVersion distinguish 404 missing from 409 VersionConflictError on SQLite (#679)', async () => {
    const db = openSqlite(join(dir, 'version-fencing.sqlite'));
    try {
      await db.exec('CREATE TABLE hard_doc (id TEXT NOT NULL PRIMARY KEY, title TEXT NOT NULL, _version INTEGER NOT NULL DEFAULT 1)');
      await db.exec('CREATE TABLE soft_doc (id TEXT NOT NULL PRIMARY KEY, title TEXT NOT NULL, deleted_at TEXT, _version INTEGER NOT NULL DEFAULT 1)');
      await db.exec('CREATE TRIGGER hard_doc_bump AFTER UPDATE ON hard_doc WHEN NEW._version = OLD._version BEGIN UPDATE hard_doc SET _version = OLD._version + 1 WHERE id = NEW.id; END');
      await db.exec('CREATE TRIGGER soft_doc_bump AFTER UPDATE ON soft_doc WHEN NEW._version = OLD._version BEGIN UPDATE soft_doc SET _version = OLD._version + 1 WHERE id = NEW.id; END');

      const hardCols = '"id", "title", "_version"';
      const softCols = '"id", "title", "deleted_at", "_version"';
      const versionDef: OrmDefinition = {
        ...clockDefinition,
        tables: {
          hardDoc: {
            name: 'HardDoc',
            table: 'hard_doc',
            key: 'id',
            columns: [
              { name: 'id', column: 'id', field: 'id', qualified: 'hard_doc.id', key: true, required: true },
              { name: 'title', column: 'title', field: 'title', qualified: 'hard_doc.title', required: true },
              { name: '_version', column: '_version', field: '_version', qualified: 'hard_doc._version', int64: true, auto: true, required: true, internal: true },
            ],
            statements: {
              ...clockNote.statements,
              columns: hardCols,
              qualifiedColumns: 'hard_doc.id, hard_doc.title, hard_doc._version',
              getOne: `SELECT ${hardCols} FROM hard_doc WHERE id = ?1`,
              findOne: 'SELECT %s FROM hard_doc%s%s LIMIT 1',
              findMany: 'SELECT %s FROM hard_doc%s%s%s',
              count: 'SELECT COUNT(*) FROM hard_doc%s',
              insert: 'INSERT INTO hard_doc (%s) VALUES (%s) RETURNING %s',
              update: 'UPDATE hard_doc SET %s WHERE id = ?%d',
              returning: ` RETURNING ${hardCols}`,
              delete: 'DELETE FROM hard_doc WHERE id = ?1',
              version: 'SELECT "_version" FROM hard_doc WHERE id = ?1',
              versionFence: ' AND "_version" = ?%d',
              deleteIfVersion: 'DELETE FROM hard_doc WHERE id = ?1 AND "_version" = ?2',
            },
          },
          softDoc: {
            name: 'SoftDoc',
            table: 'soft_doc',
            key: 'id',
            softDelete: true,
            columns: [
              { name: 'id', column: 'id', field: 'id', qualified: 'soft_doc.id', key: true, required: true },
              { name: 'title', column: 'title', field: 'title', qualified: 'soft_doc.title', required: true },
              { name: 'deletedAt', column: 'deleted_at', field: 'deletedAt', qualified: 'soft_doc.deleted_at', timestamp: true, audit: 'deletedAt' },
              { name: '_version', column: '_version', field: '_version', qualified: 'soft_doc._version', int64: true, auto: true, required: true, internal: true },
            ],
            statements: {
              ...clockNote.statements,
              columns: softCols,
              qualifiedColumns: 'soft_doc.id, soft_doc.title, soft_doc.deleted_at, soft_doc._version',
              getOne: `SELECT ${softCols} FROM soft_doc WHERE id = ?1 AND "deleted_at" IS NULL`,
              findOne: 'SELECT %s FROM soft_doc%s%s LIMIT 1',
              findMany: 'SELECT %s FROM soft_doc%s%s%s',
              count: 'SELECT COUNT(*) FROM soft_doc%s',
              live: ' AND "deleted_at" IS NULL',
              liveWhere: ' WHERE "deleted_at" IS NULL',
              liveCondition: '"deleted_at" IS NULL',
              insert: 'INSERT INTO soft_doc (%s) VALUES (%s) RETURNING %s',
              update: 'UPDATE soft_doc SET %s WHERE id = ?%d AND "deleted_at" IS NULL',
              returning: ` RETURNING ${softCols}`,
              softDelete: 'UPDATE soft_doc SET "deleted_at" = ?1 WHERE id = ?2 AND "deleted_at" IS NULL',
              softDeleteIfVersion: 'UPDATE soft_doc SET "deleted_at" = ?1 WHERE id = ?2 AND "deleted_at" IS NULL AND "_version" = ?3',
              delete: 'DELETE FROM soft_doc WHERE id = ?1',
              deleteIfVersion: 'DELETE FROM soft_doc WHERE id = ?1 AND "_version" = ?2',
              version: 'SELECT "_version" FROM soft_doc WHERE id = ?1 AND "deleted_at" IS NULL',
              versionFence: ' AND "_version" = ?%d',
            },
          },
        },
      };

      type DocRow = { id: string; title: string; _version: number };
      interface DocRepos {
        readonly hardDoc: {
          createOne(input: { id: string; title: string }): Promise<DocRow>;
          getOne(id: string): Promise<DocRow>;
          updateOneIfVersion(id: string, expectedVersion: number, update: { title: string }): Promise<DocRow>;
          deleteOneIfVersion(id: string, expectedVersion: number): Promise<void>;
        };
        readonly softDoc: {
          createOne(input: { id: string; title: string }): Promise<DocRow>;
          getOne(id: string): Promise<DocRow>;
          updateOneIfVersion(id: string, expectedVersion: number, update: { title: string }): Promise<DocRow>;
          deleteOneIfVersion(id: string, expectedVersion: number): Promise<void>;
        };
      }

      const orm = (sqliteOrm<DocRepos>(db, versionDef) as Orm<DocRepos>).withUser('00000000-0000-4000-8000-000000000001');
      const h1 = await orm.hardDoc.createOne({ id: 'h1', title: 'v1' });
      expect(h1._version).toBe(1);

      // Matching version updates and advances _version.
      await orm.hardDoc.updateOneIfVersion('h1', 1, { title: 'v2' });
      const afterUpdate = await orm.hardDoc.getOne('h1');
      expect(afterUpdate.title).toBe('v2');
      expect(afterUpdate._version).toBe(2);

      // Stale version raises VersionConflictError (not NotFoundError).
      await expect(orm.hardDoc.updateOneIfVersion('h1', 1, { title: 'stale' })).rejects.toBeInstanceOf(VersionConflictError);
      await expect(orm.hardDoc.deleteOneIfVersion('h1', 1)).rejects.toBeInstanceOf(VersionConflictError);

      // Missing row raises NotFoundError (not VersionConflictError).
      await expect(orm.hardDoc.updateOneIfVersion('missing', 1, { title: 'x' })).rejects.toBeInstanceOf(NotFoundError);
      await expect(orm.hardDoc.deleteOneIfVersion('missing', 1)).rejects.toBeInstanceOf(NotFoundError);

      // Matching version deletes the row.
      await orm.hardDoc.deleteOneIfVersion('h1', 2);
      await expect(orm.hardDoc.getOne('h1')).rejects.toBeInstanceOf(NotFoundError);

      // Soft-delete table: stale version -> VersionConflictError, matching version -> soft-deleted, then NotFoundError.
      const s1 = await orm.softDoc.createOne({ id: 's1', title: 'soft-v1' });
      expect(s1._version).toBe(1);
      await orm.softDoc.updateOneIfVersion('s1', 1, { title: 'soft-v2' });
      expect((await orm.softDoc.getOne('s1'))._version).toBe(2);
      await expect(orm.softDoc.deleteOneIfVersion('s1', 1)).rejects.toBeInstanceOf(VersionConflictError);
      await orm.softDoc.deleteOneIfVersion('s1', 2);
      await expect(orm.softDoc.deleteOneIfVersion('s1', 2)).rejects.toBeInstanceOf(NotFoundError);
      await expect(orm.softDoc.updateOneIfVersion('s1', 2, { title: 'gone' })).rejects.toBeInstanceOf(NotFoundError);
    } finally {
      db.close();
    }
  });
});
