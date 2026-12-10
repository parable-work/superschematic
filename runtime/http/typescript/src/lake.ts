/**
 * Live Data Lake HTTP protocol (`/.well-known/superschematic-lake` and
 * `/_lake/query`) for exposing read-only SuperSchematic application tables to
 * an external federated query engine without ETL pipelines.
 *
 * - Manifest endpoint publishes the app's declared tables, columns, primary
 *   keys, updated-at columns, and a deterministic revision hash.
 * - Query endpoint authenticates a Bearer reader token using constant-time
 *   comparison, validates every requested table and column against the
 *   declared manifest allowlist, compiles parameterized read-only SQL for
 *   SQLite or PostgreSQL, and enforces strict row limits.
 * - Uses Web-standard APIs only so it bundles cleanly for Cloudflare Workers
 *   (`workerd`), Bun, Node, and Deno.
 */
import { Hono } from 'hono';

import type { SqlDatabase, SqlValue } from './d1.js';

export const LAKE_PROTOCOL_VERSION = '1';
export const DEFAULT_LAKE_MANIFEST_PATH = '/.well-known/superschematic-lake';
export const DEFAULT_LAKE_QUERY_PATH = '/_lake/query';
export const DEFAULT_LAKE_MAX_ROWS = 10_000;

export type LakeDialect = 'sqlite' | 'postgres';

export type LakeColumnType =
  | 'string'
  | 'int64'
  | 'float64'
  | 'boolean'
  | 'timestamp'
  | 'date'
  | 'json';

export interface LakeColumnSchema {
  readonly name: string;
  readonly sqlColumn?: string;
  readonly type: LakeColumnType;
  readonly scalarRef?: string | null;
  readonly nullable: boolean;
}

export interface LakeTableSchema {
  readonly name: string;
  readonly sqlTable: string;
  readonly primaryKey: readonly string[];
  readonly updatedAtColumn?: string | null;
  readonly columns: readonly LakeColumnSchema[];
}

export interface LakeManifest {
  readonly protocolVersion: string;
  readonly service: string;
  readonly revision: string;
  readonly queryEndpoint: string;
  readonly dialect: LakeDialect;
  readonly tables: readonly LakeTableSchema[];
}

export type LakeFilterOp =
  | 'eq'
  | 'ne'
  | 'gt'
  | 'gte'
  | 'lt'
  | 'lte'
  | 'in'
  | 'is_null'
  | 'is_not_null';

export interface LakeQueryFilter {
  readonly column: string;
  readonly op: LakeFilterOp;
  readonly value?: unknown;
  readonly values?: readonly unknown[];
}

export interface LakeQueryRequest {
  readonly table: string;
  readonly columns?: readonly string[];
  readonly filters?: readonly LakeQueryFilter[];
  readonly limit?: number;
}

export interface LakeQueryResponse {
  readonly table: string;
  readonly columns: readonly LakeColumnSchema[];
  readonly rows: readonly (readonly unknown[])[];
}

export interface CompiledLakeQuery {
  readonly sql: string;
  readonly params: readonly unknown[];
  readonly columns: readonly LakeColumnSchema[];
}

export type LakeQueryExecutor = (
  sql: string,
  params: readonly unknown[],
) => Promise<readonly Record<string, unknown>[]>;

export interface LakeRoutesOptions {
  readonly manifest: LakeManifest;
  readonly execute: LakeQueryExecutor;
  /** Expected static Bearer token (e.g. from `LAKE_READER_TOKEN`). */
  readonly bearerToken?: string;
  /** Optional custom async Bearer verifier (overrides `bearerToken`). */
  readonly verifyBearerToken?: (token: string) => boolean | Promise<boolean>;
  /** Maximum rows any single query may return. Defaults to 10,000. */
  readonly maxRows?: number;
  /** Override manifest route path. Defaults to `/.well-known/superschematic-lake`. */
  readonly manifestPath?: string;
  /** Override query route path. Defaults to `manifest.queryEndpoint` or `/_lake/query`. */
  readonly queryPath?: string;
}

export class LakeValidationError extends Error {
  readonly code: string;
  readonly status: number;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'LakeValidationError';
    this.status = status;
    this.code = code;
  }
}

const VALID_SQL_IDENTIFIER = /^[A-Za-z_][A-Za-z0-9_]*$/u;

function quoteIdentifier(ident: string): string {
  if (!VALID_SQL_IDENTIFIER.test(ident)) {
    throw new LakeValidationError(400, 'invalid_identifier', `invalid SQL identifier "${ident}"`);
  }
  return `"${ident}"`;
}

function placeholder(dialect: LakeDialect, index1Based: number): string {
  return dialect === 'postgres' ? `$${index1Based}` : '?';
}

/**
 * Compiles a strictly validated, parameterized read-only `SELECT` query for
 * SQLite or PostgreSQL from a `LakeQueryRequest`. Never interpolates user
 * values or unvalidated identifiers.
 */
export function compileLakeSelectSql(
  manifest: LakeManifest,
  request: LakeQueryRequest,
  maxRows: number = DEFAULT_LAKE_MAX_ROWS,
): CompiledLakeQuery {
  const table = manifest.tables.find(t => t.name === request.table);
  if (!table) {
    throw new LakeValidationError(404, 'unknown_table', `table "${request.table}" is not exposed in the lake manifest`);
  }
  if (table.columns.length === 0) {
    throw new LakeValidationError(400, 'empty_table', `table "${table.name}" has no declared columns`);
  }

  const columnMap = new Map<string, LakeColumnSchema>();
  for (const col of table.columns) {
    columnMap.set(col.name, col);
  }

  let selectedColumns: LakeColumnSchema[];
  if (request.columns && request.columns.length > 0) {
    selectedColumns = [];
    for (const colName of request.columns) {
      const found = columnMap.get(colName);
      if (!found) {
        throw new LakeValidationError(400, 'unknown_column', `unknown column "${colName}" on table "${table.name}"`);
      }
      selectedColumns.push(found);
    }
  } else {
    selectedColumns = [...table.columns];
  }

  const selectList = selectedColumns
    .map(col => `${quoteIdentifier(col.sqlColumn ?? col.name)} AS ${quoteIdentifier(col.name)}`)
    .join(', ');

  const params: unknown[] = [];
  const whereClauses: string[] = [];

  for (const filter of request.filters ?? []) {
    const col = columnMap.get(filter.column);
    if (!col) {
      throw new LakeValidationError(400, 'unknown_filter_column', `unknown filter column "${filter.column}" on table "${table.name}"`);
    }
    const quotedCol = quoteIdentifier(col.sqlColumn ?? col.name);
    switch (filter.op) {
      case 'eq':
      case 'ne':
      case 'gt':
      case 'gte':
      case 'lt':
      case 'lte': {
        if (filter.value === undefined) {
          throw new LakeValidationError(400, 'missing_filter_value', `filter on "${filter.column}" with op "${filter.op}" requires a value`);
        }
        const sqlOp =
          filter.op === 'eq' ? '=' :
          filter.op === 'ne' ? '!=' :
          filter.op === 'gt' ? '>' :
          filter.op === 'gte' ? '>=' :
          filter.op === 'lt' ? '<' : '<=';
        params.push(filter.value);
        whereClauses.push(`${quotedCol} ${sqlOp} ${placeholder(manifest.dialect, params.length)}`);
        break;
      }
      case 'in': {
        if (!Array.isArray(filter.values) || filter.values.length === 0) {
          throw new LakeValidationError(400, 'missing_filter_values', `filter on "${filter.column}" with op "in" requires a non-empty values array`);
        }
        if (filter.values.length > 500) {
          throw new LakeValidationError(400, 'too_many_filter_values', `filter on "${filter.column}" exceeds maximum 500 IN values`);
        }
        const placeholders: string[] = [];
        for (const v of filter.values) {
          params.push(v);
          placeholders.push(placeholder(manifest.dialect, params.length));
        }
        whereClauses.push(`${quotedCol} IN (${placeholders.join(', ')})`);
        break;
      }
      case 'is_null':
        whereClauses.push(`${quotedCol} IS NULL`);
        break;
      case 'is_not_null':
        whereClauses.push(`${quotedCol} IS NOT NULL`);
        break;
      default:
        throw new LakeValidationError(400, 'unsupported_filter_op', `unsupported filter op "${String((filter as { op: unknown }).op)}"`);
    }
  }

  let limit = maxRows;
  if (request.limit !== undefined) {
    if (!Number.isInteger(request.limit) || request.limit < 1) {
      throw new LakeValidationError(400, 'invalid_limit', 'limit must be a positive integer');
    }
    limit = Math.min(request.limit, maxRows);
  }

  let sql = `SELECT ${selectList} FROM ${quoteIdentifier(table.sqlTable)}`;
  if (whereClauses.length > 0) {
    sql += ` WHERE ${whereClauses.join(' AND ')}`;
  }
  params.push(limit);
  sql += ` LIMIT ${placeholder(manifest.dialect, params.length)}`;

  return { sql, params, columns: selectedColumns };
}

function toSqlValue(value: unknown): SqlValue {
  if (
    value === null ||
    typeof value === 'string' ||
    typeof value === 'number' ||
    typeof value === 'boolean'
  ) {
    return value;
  }
  throw new LakeValidationError(
    400,
    'invalid_filter_value',
    `filter parameter must be a JSON primitive (string, number, boolean, or null)`,
  );
}

/** Wraps a `SqlDatabase` (Cloudflare D1, Bun SQLite, Node SQLite) as a `LakeQueryExecutor`. */
export function sqlDatabaseLakeExecutor(db: SqlDatabase): LakeQueryExecutor {
  return async (sql, params) => {
    const stmt = db.prepare(sql).bind(...params.map(toSqlValue));
    const res = await stmt.all<Record<string, unknown>>();
    return res.results;
  };
}

/** Wraps a `pg` `Pool`-compatible object (`query(sql, params)`) as a `LakeQueryExecutor`. */
export function pgPoolLakeExecutor(pool: {
  query<T = Record<string, unknown>>(sql: string, params?: readonly unknown[]): Promise<{ rows: readonly T[] }>;
}): LakeQueryExecutor {
  return async (sql, params) => {
    const res = await pool.query<Record<string, unknown>>(sql, params);
    return res.rows;
  };
}

function constantTimeEqual(a: string, b: string): boolean {
  const enc = new TextEncoder();
  const ab = enc.encode(a);
  const bb = enc.encode(b);
  const maxLen = Math.max(ab.length, bb.length);
  let diff = ab.length ^ bb.length;
  for (let i = 0; i < maxLen; i++) {
    diff |= (ab[i] ?? 0) ^ (bb[i] ?? 0);
  }
  return diff === 0;
}

/**
 * Creates a Hono sub-app serving `GET /.well-known/superschematic-lake` and
 * `POST /_lake/query` (or configured custom paths) with Bearer authentication
 * and read-only parameterized SQL execution.
 */
export function createLakeRoutes(options: LakeRoutesOptions): Hono {
  const app = new Hono();
  const manifestPath = options.manifestPath ?? DEFAULT_LAKE_MANIFEST_PATH;
  const queryPath = options.queryPath ?? options.manifest.queryEndpoint ?? DEFAULT_LAKE_QUERY_PATH;
  const maxRows = options.maxRows ?? DEFAULT_LAKE_MAX_ROWS;

  const verifyAuth = async (authHeader: string | undefined): Promise<boolean> => {
    const trimmed = authHeader?.trim() ?? '';
    if (!trimmed.toLowerCase().startsWith('bearer ')) {
      return false;
    }
    const token = trimmed.slice('bearer '.length).trim();
    if (!token) {
      return false;
    }
    if (options.verifyBearerToken) {
      return Boolean(await options.verifyBearerToken(token));
    }
    if (!options.bearerToken) {
      return false;
    }
    return constantTimeEqual(token, options.bearerToken);
  };

  app.get(manifestPath, async c => {
    if (!(await verifyAuth(c.req.header('Authorization')))) {
      c.header('WWW-Authenticate', 'Bearer error="invalid_token"');
      return c.json({ error: 'unauthorized', error_description: 'a valid lake reader Bearer token is required' }, 401);
    }
    c.header('Cache-Control', 'no-store');
    return c.json(options.manifest, 200);
  });

  app.post(queryPath, async c => {
    if (!(await verifyAuth(c.req.header('Authorization')))) {
      c.header('WWW-Authenticate', 'Bearer error="invalid_token"');
      return c.json({ error: 'unauthorized', error_description: 'a valid lake reader Bearer token is required' }, 401);
    }
    let body: LakeQueryRequest;
    try {
      body = (await c.req.json()) as LakeQueryRequest;
    } catch {
      return c.json({ error: 'invalid_request', error_description: 'request body must be valid JSON' }, 400);
    }
    if (!body || typeof body.table !== 'string' || !body.table.trim()) {
      return c.json({ error: 'invalid_request', error_description: 'table is required' }, 400);
    }
    try {
      const compiled = compileLakeSelectSql(options.manifest, body, maxRows);
      const rawRows = await options.execute(compiled.sql, compiled.params);
      const positionalRows = rawRows.map(row => compiled.columns.map(col => row[col.name] ?? null));
      c.header('Cache-Control', 'no-store');
      const response: LakeQueryResponse = {
        table: body.table,
        columns: compiled.columns,
        rows: positionalRows,
      };
      return c.json(response, 200);
    } catch (err) {
      if (err instanceof LakeValidationError) {
        return c.json({ error: err.code, error_description: err.message }, err.status as 400 | 404);
      }
      return c.json({ error: 'query_failed', error_description: 'live lake query execution failed' }, 500);
    }
  });

  return app;
}
