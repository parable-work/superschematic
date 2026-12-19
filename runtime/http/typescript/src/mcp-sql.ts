import type { SqlDatabase, SqlPreparedStatement, SqlValue } from './d1.js';
import type { QueueDefinition } from './queue-core.js';
import { ormDialect } from './orm.js';
import { enqueue, type QueueQueryable } from './queue-orm.js';
import { sqliteOrmPool } from './orm-sqlite.js';
import { enqueueStatement } from './queue-sqlite.js';
import { postgresPlaceholders, quoteIdentifier } from './sql-text.js';
import { NoTenantError, type TenantContext } from './tenancy.js';
import { isHyphenatedUUID, uuidToDb } from './uuid.js';

/*
The statements the durable MCP task and event sets (mcp-tasks-sql.ts,
mcp-events-sql.ts) run, alike on Postgres and on SQLite or D1 (#1106).
Each statement is written once with ? placeholders: the Postgres runner
numbers them $1, $2. A write of several statements runs them in one
transaction, every one or none: a pg transaction on a connection of the
pool's, or a SqlDatabase's batch. A step of such a write may be a queue's
enqueue, which writes the queue's message with the statement its
definition holds for the dialect, so a task and its work message commit
together.

On a tenant-scoped table (tenancy.defaultScoped, #1166, #1269) a
statement is given the tenant whose rows it reads and writes, or the
bypass of a sweep of every tenant's. On Postgres it then runs in a
transaction that sets app.tenant_id (or app.tenant_bypass) first, as the
repositories set it, so the table's row-level security admits the rows;
on SQLite, which has none, the statement's own tenant condition is all.

The values the columns hold are the generated DDL's: a UUID as Postgres's
uuid or SQLite's lowercase hyphenated text, a timestamp as timestamptz or
RFC 3339 text in UTC with milliseconds (what Date.toISOString writes, and
what the SQLite DDL's default writes), JSON as jsonb or text, and BIGINT
as a number. Every read selects a JSON column as text, so both dialects
answer the same.
*/

/** One statement: its SQL, whose placeholders are ?, and its values in order. */
export interface McpSqlStatement {
  readonly sql: string;
  readonly values: readonly SqlValue[];
}

/** A step of an atomic write: a statement, or an enqueue of message on queue. */
export type McpSqlStep = McpSqlStatement | { readonly queue: QueueDefinition<unknown, unknown>; readonly message: unknown };

/** Whose rows a statement on a tenant-scoped table reads and writes (#1166): one tenant's, or, for a sweep, every tenant's. */
export type McpTenantScope = { readonly tenantId: string } | { readonly bypass: true };

/** The statement that sets scope for row-level security, ? its value. */
function tenantSetting(scope: McpTenantScope): McpSqlStatement {
  return 'tenantId' in scope
    ? { sql: "SELECT set_config('app.tenant_id', ?, true)", values: [scope.tenantId] }
    : { sql: "SELECT set_config('app.tenant_bypass', 'on', true)", values: [] };
}

/**
 * The tenant a statement on a table of a durable set names (#1166, #1269):
 * tenant's id when column, the table's tenant column, is set, and
 * undefined for a table of the deployment. A tenant-scoped table with no
 * tenant is refused, as a repository refuses it.
 */
export function tenantIdOf(column: string | undefined, table: string, tenant: TenantContext | undefined): string | undefined {
  if (column === undefined) return undefined;
  if (tenant === undefined) throw new NoTenantError(`mcp: ${table} is tenant-scoped and requires an active TenantContext`);
  return tenant.tenantId;
}

/**
 * The parts of a statement that keep it to a tenant (#1166): with column,
 * a table's quoted tenant column, and tenantId, its condition (and), as a
 * WHERE (where), the column an INSERT names beside the others (column),
 * and the value each part takes, in order; nothing for a table of the
 * deployment, or a sweep of every tenant.
 */
export function ownTenant(column: string | undefined, tenantId: string | undefined): { readonly and: string; readonly where: string; readonly column: string; readonly values: SqlValue[] } {
  if (column === undefined || tenantId === undefined) return { and: '', where: '', column: '', values: [] };
  return { and: ` AND ${column} = ?`, where: ` WHERE ${column} = ?`, column: `, ${column}`, values: [tenantId] };
}

/** The scope a statement of tenantId's runs in on Postgres; none for no tenant. */
export function scopeOf(tenantId: string | undefined): McpTenantScope | undefined {
  return tenantId === undefined ? undefined : { tenantId };
}

/** What a statement answered: its rows and how many rows it changed. */
export interface McpSqlResult {
  readonly rows: readonly Record<string, unknown>[];
  readonly changes: number;
}

/**
 * A transaction a write runs in, one statement at a time: a pg
 * connection's, a SQLite file's (BEGIN IMMEDIATE), or an ORM transaction's
 * (mcpTxOf), so a write commits with the caller's change.
 */
export interface McpSqlTx {
  readonly dialect: 'postgres' | 'sqlite';
  query(sql: string, values: readonly SqlValue[]): Promise<McpSqlResult>;
  /** Writes message into queue in the transaction. */
  enqueue(queue: QueueDefinition<unknown, unknown>, message: unknown): Promise<void>;
}

/** The statements of one database, in its dialect. */
export interface McpSql {
  readonly dialect: 'postgres' | 'sqlite';
  /** Runs one statement alone; with scope, on Postgres, in a transaction of its own that sets the tenant first. */
  query(sql: string, values: readonly SqlValue[], scope?: McpTenantScope): Promise<McpSqlResult>;
  /**
   * Runs steps in order in one transaction; a statement's result, and an
   * empty one for an enqueue, in order. With scope, on Postgres, the
   * transaction sets the tenant first (#1269).
   */
  atomic(steps: readonly McpSqlStep[], scope?: McpTenantScope): Promise<McpSqlResult[]>;
  /**
   * Runs fn in one transaction, which commits when fn resolves and rolls
   * back when it throws; on D1, which runs none, each statement commits
   * alone. With scope, on Postgres, the transaction sets the tenant first.
   */
  transaction<T>(fn: (tx: McpSqlTx) => Promise<T>, scope?: McpTenantScope): Promise<T>;
}

/**
 * The transaction of an ORM, as its transaction() hands it to a callback
 * (or the ORM itself, each statement alone): its queries, in its dialect.
 */
export function mcpTxOf(tx: QueueQueryable): McpSqlTx {
  const dialect = ormDialect(tx);
  return {
    dialect,
    async query(sql, values) {
      const result = await tx.query({ text: dialect === 'postgres' ? postgresPlaceholders(sql) : sql, values: [...values] });
      return { rows: result.rows as Record<string, unknown>[], changes: result.rowCount ?? 0 };
    },
    enqueue: (queue, message) => enqueue(tx, queue, message),
  };
}

/** What the Postgres runner needs of a pg Pool: its queries, and a connection of its own for a transaction. */
export interface McpPgPool {
  query(config: { text: string; values: unknown[] }): Promise<{ rows: unknown[]; rowCount: number | null }>;
  connect(): Promise<McpPgClient>;
}

/** A connection of a pg Pool. */
export interface McpPgClient extends QueueQueryable {
  query(config: { text: string; values: unknown[] }): Promise<{ rows: unknown[]; rowCount: number | null }>;
  release(err?: boolean | Error): void;
}

function isStatement(step: McpSqlStep): step is McpSqlStatement {
  return 'sql' in step;
}

/** The runner over a pg Pool. */
export function postgresMcpSql(pool: McpPgPool): McpSql {
  const on = async (client: { query: McpPgPool['query'] }, sql: string, values: readonly SqlValue[]): Promise<McpSqlResult> => {
    const result = await client.query({ text: postgresPlaceholders(sql), values: [...values] });
    return { rows: result.rows as Record<string, unknown>[], changes: result.rowCount ?? 0 };
  };
  // A queue's enqueue in the transaction runs on its connection as it is:
  // the queries alone, so a tenant-scoped queue's enqueue does not take a
  // connection of its own (queue-orm.ts), which would write outside it.
  const queriesOf = (client: McpPgClient): QueueQueryable => ({ query: config => client.query(config) }) as QueueQueryable;
  const runner: McpSql = {
    dialect: 'postgres',
    query: (sql, values, scope) => (scope === undefined ? on(pool, sql, values) : runner.transaction(tx => tx.query(sql, values), scope)),
    async atomic(steps, scope) {
      const client = await pool.connect();
      let broken = false;
      try {
        await client.query({ text: 'BEGIN', values: [] });
        const out: McpSqlResult[] = [];
        try {
          if (scope !== undefined) {
            const setting = tenantSetting(scope);
            await on(client, setting.sql, setting.values);
          }
          for (const step of steps) {
            if (isStatement(step)) {
              out.push(await on(client, step.sql, step.values));
            } else {
              await enqueue(queriesOf(client), step.queue, step.message);
              out.push({ rows: [], changes: 1 });
            }
          }
          await client.query({ text: 'COMMIT', values: [] });
        } catch (error) {
          try {
            await client.query({ text: 'ROLLBACK', values: [] });
          } catch {
            broken = true;
          }
          throw error;
        }
        return out;
      } finally {
        client.release(broken);
      }
    },
    async transaction(fn, scope) {
      const client = await pool.connect();
      let broken = false;
      try {
        await client.query({ text: 'BEGIN', values: [] });
        try {
          if (scope !== undefined) {
            const setting = tenantSetting(scope);
            await on(client, setting.sql, setting.values);
          }
          const out = await fn({ dialect: 'postgres', query: (sql, values) => on(client, sql, values), enqueue: (queue, message) => enqueue(queriesOf(client), queue, message) });
          await client.query({ text: 'COMMIT', values: [] });
          return out;
        } catch (error) {
          try {
            await client.query({ text: 'ROLLBACK', values: [] });
          } catch {
            broken = true;
          }
          throw error;
        }
      } finally {
        client.release(broken);
      }
    },
  };
  return runner;
}

/** The runner over a SqlDatabase: a SQLite file opened with openSqlite, or a D1 binding. */
export function sqliteMcpSql(db: SqlDatabase): McpSql {
  const prepared = (step: McpSqlStep): SqlPreparedStatement =>
    isStatement(step) ? db.prepare(step.sql).bind(...step.values) : enqueueStatement(db, step.queue, step.message);
  return {
    dialect: 'sqlite',
    async query(sql, values) {
      const result = await db
        .prepare(sql)
        .bind(...values)
        .all();
      return { rows: result.results, changes: result.meta.changes };
    },
    async atomic(steps) {
      const results = await db.batch(steps.map(prepared));
      return results.map((result, i) => (isStatement(steps[i]!) ? { rows: result.results, changes: result.meta.changes } : { rows: [], changes: 1 }));
    },
    // BEGIN IMMEDIATE on a file, in its turn with the repositories over
    // it; nothing on D1.
    transaction: fn =>
      sqliteOrmPool(db).transaction('BEGIN', async client =>
        fn({
          dialect: 'sqlite',
          async query(sql, values) {
            const result = await client.query({ text: sql, values: [...values] });
            return { rows: result.rows as Record<string, unknown>[], changes: result.rowCount ?? 0 };
          },
          async enqueue(queue, message) {
            await enqueueStatement(db, queue, message).run();
          },
        })
      ),
  };
}

/**
 * The runner over an ORM (ormOf, sqliteOrm): each statement through its
 * queries, and a transaction through its transaction(), in its dialect.
 */
export function ormMcpSql(db: object): McpSql {
  const orm = db as QueueQueryable & { transaction<T>(fn: (tx: any) => Promise<T>): Promise<T> };
  const alone = mcpTxOf(orm);
  const scoped = <T>(fn: (tx: McpSqlTx) => Promise<T>, scope: McpTenantScope | undefined): Promise<T> =>
    orm.transaction(async tx => {
      const on = mcpTxOf(tx);
      if (scope !== undefined && on.dialect === 'postgres') {
        const setting = tenantSetting(scope);
        await on.query(setting.sql, setting.values);
      }
      return fn(on);
    });
  return {
    dialect: alone.dialect,
    query: (sql, values, scope) => (scope === undefined || alone.dialect !== 'postgres' ? alone.query(sql, values) : scoped(tx => tx.query(sql, values), scope)),
    atomic: (steps, scope) =>
      scoped(async on => {
        const out: McpSqlResult[] = [];
        for (const step of steps) {
          if (isStatement(step)) out.push(await on.query(step.sql, step.values));
          else {
            await on.enqueue(step.queue, step.message);
            out.push({ rows: [], changes: 1 });
          }
        }
        return out;
      }, scope),
    transaction: (fn, scope) => scoped(fn, scope),
  };
}

/** Whether db is a SqlDatabase rather than a pg Pool. */
export function isSqlDatabase(db: unknown): db is SqlDatabase {
  return typeof db === 'object' && db !== null && typeof (db as SqlDatabase).prepare === 'function' && typeof (db as SqlDatabase).batch === 'function';
}

/** The runner over db, a pg Pool or a SqlDatabase, or db itself when it is one already. */
export function mcpSqlOf(db: McpPgPool | SqlDatabase | McpSql): McpSql {
  if (typeof (db as McpSql).atomic === 'function' && typeof (db as McpSql).dialect === 'string') return db as McpSql;
  return isSqlDatabase(db) ? sqliteMcpSql(db) : postgresMcpSql(db as McpPgPool);
}

/** A quoted SQL name. */
export const quote = quoteIdentifier;

/** A timestamp column's value as milliseconds: pg answers a Date, SQLite the RFC 3339 text. */
export function millisOf(value: unknown): number {
  if (value instanceof Date) return value.getTime();
  if (typeof value === 'number') return value;
  const parsed = Date.parse(String(value));
  if (Number.isNaN(parsed)) throw new Error(`mcp: ${JSON.stringify(value)} is no timestamp`);
  return parsed;
}

/** A timestamp as both dialects' columns take it: RFC 3339 in UTC with milliseconds. */
export function timestampOf(ms: number): string {
  return new Date(ms).toISOString();
}

/** A BIGINT column's value as a number: pg answers a number through the runtime's parsers, or text through its own. */
export function numberOf(value: unknown): number {
  return typeof value === 'number' ? value : Number(value);
}

/** A JSON column's value, selected as text, parsed; undefined for NULL. */
export function jsonOf(value: unknown): unknown {
  if (value === null || value === undefined) return undefined;
  return typeof value === 'string' ? JSON.parse(value) : value;
}

/** The text a JSON column is written from, or null for undefined. */
export function jsonText(value: unknown): string | null {
  return value === undefined ? null : JSON.stringify(value);
}

/** A UUID column's value as lowercase hyphenated text. */
export function uuidText(value: unknown): string {
  return uuidToDb(value);
}

/**
 * The wire id of a row: prefix and the UUID's 32 hex digits, as every
 * runtime's in-memory store makes its ids (tsk_, sub_, evt_).
 */
export function wireId(prefix: string, uuid: unknown): string {
  return prefix + uuidText(uuid).replaceAll('-', '');
}

/** The hyphenated UUID a wire id names, or undefined for text that names none. */
export function uuidOfWireId(prefix: string, id: string): string | undefined {
  let hex = id;
  if (id.startsWith(prefix)) hex = id.slice(prefix.length);
  else if (isHyphenatedUUID(id.toLowerCase())) return id.toLowerCase();
  if (!/^[0-9a-f]{32}$/u.test(hex)) return undefined;
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

/** A new random row key, hyphenated. */
export function newUuid(): string {
  return crypto.randomUUID();
}
