import type { SqlDatabase, SqlValue } from './d1.js';
import { HttpProblem } from './problem.js';
import { subtleSha256Hex } from './sha256.js';
import { postgresPlaceholders, quoteIdentifier as quote } from './sql-text.js';
import { NoTenantError, currentTenant } from './tenancy.js';

/*
Idempotency keys (D140). An operation declared @idempotent answers a
repeated call what the first one answered: a caller sends
`Idempotency-Key`, the route keeps a row per operation, principal and key
in the reserved table of the API's database, and a second request under
the key gets the stored answer with `Idempotent-Replay: true`, never a
second run.

Before the implementation the route inserts a `running` row. If it
inserted, the implementation runs: an answer under 500 is stored as
`done`, and one of 500 or more deletes the row, so a retry runs again. A
`done` row with the same request hash is replayed; another hash is 422
`idempotency_key_reused`; a `running` row younger than the route's time
limit is 409 `idempotency_in_flight` with Retry-After, and an older one is
taken over. The row is not in the implementation's transaction: a crash
after the implementation commits and before the answer is stored leaves
`running`, and a repeat after the time limit runs the implementation
again. It is once per key but for that window.

The Go runtime's idempotency package keeps the same rows and decides each
request alike (runtime/http/testdata/idempotency_parity.json).

Under tenancy the keys table is a tenant's as any other table is
(#1122): with tenancy.defaultScoped it has a tenant column and is unique
by tenant and lookup. Its IdempotencyTable names the column, and the
store writes the active tenant in it, puts it first in the insert's
conflict target and names it in every WHERE, so the same caller's same
key at a second tenant is a row of its own. On Postgres each statement
runs in a transaction that sets the tenant for row-level security; the
sweep, which deletes every tenant's expired rows, sets its bypass.
*/

/** The request header that carries the key. */
export const IDEMPOTENCY_KEY_HEADER = 'Idempotency-Key';
/** The response header of a stored answer. */
export const IDEMPOTENT_REPLAY_HEADER = 'Idempotent-Replay';
/** How long a key's answer is kept when @idempotent names no ttl: 24 hours. */
export const DEFAULT_IDEMPOTENCY_TTL_SECONDS = 24 * 60 * 60;
/** How long a running row holds its key on a route with no @timeout, in seconds. */
export const DEFAULT_IDEMPOTENCY_IN_FLIGHT_SECONDS = 60;
/** How often a server sweeps expired rows, at most, in milliseconds, and how many it deletes. */
export const IDEMPOTENCY_SWEEP_INTERVAL_MS = 60_000;
export const IDEMPOTENCY_SWEEP_LIMIT = 100;

/** The problem codes of the step's refusals. */
export const IdempotencyCode = {
  /** 400: the operation requires a key and the request sent none. */
  REQUIRED: 'idempotency_key_required',
  /** 400: the key is not 1 to 255 printable ASCII characters. */
  INVALID: 'idempotency_key_invalid',
  /** 422: the key was used for another request. */
  REUSED: 'idempotency_key_reused',
  /** 409: the first request under the key is still running. */
  IN_FLIGHT: 'idempotency_in_flight',
} as const;

/** An operation's @idempotent, as its OperationSpec carries it. */
export interface OperationIdempotency {
  /** How long a key's answer is kept, in seconds. */
  readonly ttlSeconds: number;
  /** Whether a request without the header is refused; absent runs it as any other. */
  readonly required?: boolean;
}

/** Whether key is one a caller may send: 1 to 255 printable ASCII characters, space among them. */
export function isIdempotencyKey(key: string): boolean {
  return /^[ -~]{1,255}$/u.test(key);
}

function concat(parts: readonly Uint8Array[]): Uint8Array {
  const whole = new Uint8Array(parts.reduce((size, part) => size + part.byteLength, 0));
  let offset = 0;
  for (const part of parts) {
    whole.set(part, offset);
    offset += part.byteLength;
  }
  return whole;
}

/**
 * What names a row: the SHA-256 of the operation, the principal and the
 * key, each as its length in UTF-8 bytes, a colon and its bytes, so no two
 * triples share a name. A key is one caller's, on one operation: another
 * caller's same key is another row.
 */
export function idempotencyLookup(operation: string, principal: string, key: string): Promise<string> {
  const encoder = new TextEncoder();
  const parts: Uint8Array[] = [];
  for (const text of [operation, principal, key]) {
    const bytes = encoder.encode(text);
    parts.push(encoder.encode(`${bytes.byteLength}:`), bytes);
  }
  return subtleSha256Hex(concat(parts));
}

/**
 * What a request is, for a key to be reused only with the same one: the
 * SHA-256 of its method, a line feed, its path with its query, a line
 * feed, and its body's bytes.
 */
export function idempotencyRequestHash(method: string, pathAndQuery: string, body: Uint8Array): Promise<string> {
  return subtleSha256Hex(concat([new TextEncoder().encode(`${method.toUpperCase()}\n${pathAndQuery}\n`), body]));
}

/** One request under a key, as begin takes it. Times are milliseconds since the epoch. */
export interface IdempotencyAttempt {
  readonly lookup: string;
  readonly operation: string;
  readonly principal: string;
  readonly key: string;
  readonly requestHash: string;
  readonly now: number;
  /** When the key's row expires. */
  readonly expiresAt: number;
  /** A running row that started before this is taken over. */
  readonly takeOverBefore: number;
}

/** What begin decides. */
export type IdempotencyBegin =
  /** The row is this request's: the implementation runs. */
  | { readonly kind: 'started' }
  /** A done row with the same hash: its answer. */
  | { readonly kind: 'replay'; readonly status: number; readonly body: string }
  /** A row with another hash. */
  | { readonly kind: 'mismatch' }
  /** A running row with the same hash, too young to take over: when it started. */
  | { readonly kind: 'running'; readonly startedAt: number };

/** What a read-only peek decides, without inserting or taking over a row (#594). */
export type IdempotencyPeek =
  /** No live row exists for this key (absent, expired, or stale running). */
  | { readonly kind: 'none' }
  /** A done row with the same hash: its answer. */
  | { readonly kind: 'replay'; readonly status: number; readonly body: string }
  /** A row with another hash. */
  | { readonly kind: 'mismatch' }
  /** A running row with the same hash, too young to take over: when it started. */
  | { readonly kind: 'running'; readonly startedAt: number };

/**
 * Where the keys are kept. finish and abandon name the attempt by when it
 * started, so an attempt whose row another took over changes nothing.
 */
export interface IdempotencyStore {
  begin(attempt: IdempotencyAttempt): Promise<IdempotencyBegin>;
  /** Read-only check for an existing live row without inserting or taking over (#594). */
  peek(attempt: IdempotencyAttempt): Promise<IdempotencyPeek>;
  /** Stores the answer of the attempt that started at startedAt, as done. */
  finish(lookup: string, startedAt: number, status: number, body: string): Promise<void>;
  /** Deletes the running row of the attempt that started at startedAt, so a retry runs again. */
  abandon(lookup: string, startedAt: number): Promise<void>;
  /** Deletes up to limit rows that expired at or before now, and answers how many. */
  sweep(now: number, limit: number): Promise<number>;
}

/**
 * The reserved table's name and its columns' (D140), which the build
 * reads from the DB schema's `implements IdempotencyKeys` class and its
 * entrypoint hands the store.
 */
export interface IdempotencyTable {
  readonly table: string;
  readonly columns: {
    readonly lookup: string;
    readonly operation: string;
    readonly principal: string;
    readonly key: string;
    readonly requestHash: string;
    readonly state: string;
    readonly status: string;
    readonly body: string;
    readonly startedAt: string;
    readonly expiresAt: string;
  };
  /**
   * The tenant column of a tenant-scoped table (#1122); absent for a
   * global one. Every statement names the active tenant in it.
   */
  readonly tenant?: string;
}

/**
 * Whose rows a statement on a tenant-scoped table reads and writes
 * (#1122): one tenant's, or, for the sweep, every tenant's.
 */
export type IdempotencyTenantScope = { readonly tenantId: string } | { readonly bypass: true };

/**
 * One statement's rows and how many rows it changed. Placeholders are ?,
 * in order. tenant is set for a tenant-scoped table: a Postgres store runs
 * the statement with the tenant, or the bypass, set for row-level security.
 */
export type IdempotencySql = (
  sql: string,
  values: readonly SqlValue[],
  tenant?: IdempotencyTenantScope
) => Promise<{ readonly rows: readonly Record<string, unknown>[]; readonly changes: number }>;

/** How often begin starts over when another request changes the row under it. */
const BEGIN_ATTEMPTS = 5;

/** The store over one way to run a statement, which each dialect's store supplies. */
export function sqlIdempotencyStore(run: IdempotencySql, names: IdempotencyTable): IdempotencyStore {
  const table = quote(names.table);
  const column = Object.fromEntries(Object.entries(names.columns).map(([member, name]) => [member, quote(name)])) as Record<keyof IdempotencyTable['columns'], string>;
  // A tenant's keys (#1122): each statement names the active tenant, first.
  const tenantColumn = names.tenant === undefined ? undefined : quote(names.tenant);
  const tenantOf = (): string => {
    const tenant = currentTenant();
    if (tenant === undefined) throw new NoTenantError(`no active tenant context: the idempotency keys of ${names.table} are a tenant's`);
    return tenant.tenantId;
  };
  /** A row as a WHERE names it, by its tenant, when the table has one, and its lookup; their values; and the tenant. */
  const row = (lookup: string): { readonly where: string; readonly values: SqlValue[]; readonly tenantId?: string; readonly scope?: IdempotencyTenantScope } => {
    if (tenantColumn === undefined) return { where: `${column.lookup} = ?`, values: [lookup] };
    const tenantId = tenantOf();
    return { where: `${tenantColumn} = ? AND ${column.lookup} = ?`, values: [tenantId, lookup], tenantId, scope: { tenantId } };
  };
  return {
    async begin(attempt) {
      const keyed = row(attempt.lookup);
      // The tenant's column leads the columns, the values and the conflict target.
      const tenant = keyed.tenantId === undefined ? { column: '', value: '', values: [] } : { column: `${tenantColumn}, `, value: '?, ', values: [keyed.tenantId] };
      for (let tries = 0; tries < BEGIN_ATTEMPTS; tries++) {
        const inserted = await run(
          `INSERT INTO ${table} (${tenant.column}${column.lookup}, ${column.operation}, ${column.principal}, ${column.key}, ${column.requestHash}, ${column.state}, ${column.startedAt}, ${column.expiresAt}) VALUES (${tenant.value}?, ?, ?, ?, ?, 'running', ?, ?) ON CONFLICT (${tenant.column}${column.lookup}) DO NOTHING`,
          [...tenant.values, attempt.lookup, attempt.operation, attempt.principal, attempt.key, attempt.requestHash, attempt.now, attempt.expiresAt],
          keyed.scope
        );
        if (inserted.changes === 1) return { kind: 'started' };
        const found = await run(
          `SELECT ${column.requestHash} AS request_hash, ${column.state} AS state, ${column.status} AS status, ${column.body} AS body, ${column.startedAt} AS started_at, ${column.expiresAt} AS expires_at FROM ${table} WHERE ${keyed.where}`,
          keyed.values,
          keyed.scope
        );
        const held = found.rows[0];
        // Swept or abandoned since the insert found it: insert again.
        if (held === undefined) continue;
        const startedAt = Number(held.started_at);
        const expired = Number(held.expires_at) <= attempt.now;
        const stale = held.state === 'running' && startedAt < attempt.takeOverBefore;
        if (!expired && held.request_hash !== attempt.requestHash) return { kind: 'mismatch' };
        if (!expired && held.state === 'done') return { kind: 'replay', status: Number(held.status), body: String(held.body ?? '') };
        if (!expired && !stale) return { kind: 'running', startedAt };
        // An expired row, or a running one past the time limit, becomes
        // this request's, unless another request changed it first.
        const taken = await run(
          `UPDATE ${table} SET ${column.requestHash} = ?, ${column.state} = 'running', ${column.status} = NULL, ${column.body} = NULL, ${column.startedAt} = ?, ${column.expiresAt} = ? WHERE ${keyed.where} AND ${column.startedAt} = ? AND ${column.state} = ?`,
          [attempt.requestHash, attempt.now, attempt.expiresAt, ...keyed.values, startedAt, String(held.state)],
          keyed.scope
        );
        if (taken.changes === 1) return { kind: 'started' };
      }
      // Every try lost its row to another request: one of them is running.
      return { kind: 'running', startedAt: attempt.now };
    },
    async peek(attempt) {
      const keyed = row(attempt.lookup);
      const found = await run(
        `SELECT ${column.requestHash} AS request_hash, ${column.state} AS state, ${column.status} AS status, ${column.body} AS body, ${column.startedAt} AS started_at, ${column.expiresAt} AS expires_at FROM ${table} WHERE ${keyed.where}`,
        keyed.values,
        keyed.scope
      );
      const held = found.rows[0];
      if (held === undefined) return { kind: 'none' };
      const startedAt = Number(held.started_at);
      const expired = Number(held.expires_at) <= attempt.now;
      const stale = held.state === 'running' && startedAt < attempt.takeOverBefore;
      if (!expired && held.request_hash !== attempt.requestHash) return { kind: 'mismatch' };
      if (!expired && held.state === 'done') return { kind: 'replay', status: Number(held.status), body: String(held.body ?? '') };
      if (!expired && !stale) return { kind: 'running', startedAt };
      return { kind: 'none' };
    },
    async finish(lookup, startedAt, status, body) {
      const keyed = row(lookup);
      await run(
        `UPDATE ${table} SET ${column.state} = 'done', ${column.status} = ?, ${column.body} = ? WHERE ${keyed.where} AND ${column.startedAt} = ? AND ${column.state} = 'running'`,
        [status, body, ...keyed.values, startedAt],
        keyed.scope
      );
    },
    async abandon(lookup, startedAt) {
      const keyed = row(lookup);
      await run(`DELETE FROM ${table} WHERE ${keyed.where} AND ${column.startedAt} = ? AND ${column.state} = 'running'`, [...keyed.values, startedAt], keyed.scope);
    },
    async sweep(now, limit) {
      // Every tenant's expired rows, a row named by its tenant and lookup.
      const named = tenantColumn === undefined ? column.lookup : `(${tenantColumn}, ${column.lookup})`;
      const selected = tenantColumn === undefined ? column.lookup : `${tenantColumn}, ${column.lookup}`;
      const swept = await run(
        `DELETE FROM ${table} WHERE ${named} IN (SELECT ${selected} FROM ${table} WHERE ${column.expiresAt} <= ? ORDER BY ${column.expiresAt} LIMIT ?)`,
        [now, limit],
        tenantColumn === undefined ? undefined : { bypass: true }
      );
      return swept.changes;
    },
  };
}

/** What the Postgres store calls: a pg Pool, or a client of one. */
export interface IdempotencyPgQueryable {
  query(config: { text: string; values: unknown[] }): Promise<{ rows: Record<string, unknown>[]; rowCount: number | null }>;
  /**
   * A client of the pool, which a tenant-scoped table's store takes for
   * each statement, to run it in a transaction that sets the tenant for
   * row-level security (#1122).
   */
  connect?(): Promise<IdempotencyPgQueryable & { query(text: string): Promise<unknown>; release(): void }>;
}

/** The store on Postgres, over a pg Pool. */
export function postgresIdempotencyStore(pool: IdempotencyPgQueryable, names: IdempotencyTable): IdempotencyStore {
  return sqlIdempotencyStore(async (sql, values, tenant) => {
    const config = { text: postgresPlaceholders(sql), values: [...values] };
    if (tenant === undefined) {
      const result = await pool.query(config);
      return { rows: result.rows, changes: result.rowCount ?? 0 };
    }
    // The tenant, or the sweep's bypass, holds for the statement's own
    // transaction alone, as the ORM sets it (#1122).
    if (pool.connect === undefined) {
      throw new Error(`postgresIdempotencyStore: the keys of ${names.table} are a tenant's, and the store needs a pool to set the tenant for each statement`);
    }
    const client = await pool.connect();
    try {
      await client.query('BEGIN');
      if ('tenantId' in tenant) {
        await client.query({ text: "SELECT set_config('app.tenant_id', $1, true)", values: [tenant.tenantId] });
      } else {
        await client.query({ text: "SELECT set_config('app.tenant_bypass', 'on', true)", values: [] });
      }
      const result = await client.query(config);
      await client.query('COMMIT');
      return { rows: result.rows, changes: result.rowCount ?? 0 };
    } catch (error) {
      await client.query('ROLLBACK').catch(() => undefined);
      throw error;
    } finally {
      client.release();
    }
  }, names);
}

/** The store on SQLite, or on a D1 binding: a SqlDatabase. */
export function sqliteIdempotencyStore(db: SqlDatabase, names: IdempotencyTable): IdempotencyStore {
  return sqlIdempotencyStore(async (sql, values) => {
    const result = await db
      .prepare(sql)
      .bind(...values)
      .all();
    return { rows: result.results, changes: result.meta.changes };
  }, names);
}

/** An in-memory store, for a test or one process: it keeps no key past a restart, and shares none between replicas. */
export function memoryIdempotencyStore(): IdempotencyStore {
  interface Row {
    requestHash: string;
    state: 'running' | 'done';
    status?: number;
    body?: string;
    startedAt: number;
    expiresAt: number;
  }
  const rows = new Map<string, Row>();
  return {
    async begin(attempt) {
      const row = rows.get(attempt.lookup);
      const fresh = (): IdempotencyBegin => {
        rows.set(attempt.lookup, { requestHash: attempt.requestHash, state: 'running', startedAt: attempt.now, expiresAt: attempt.expiresAt });
        return { kind: 'started' };
      };
      if (row === undefined || row.expiresAt <= attempt.now) return fresh();
      if (row.requestHash !== attempt.requestHash) return { kind: 'mismatch' };
      if (row.state === 'done') return { kind: 'replay', status: row.status ?? 200, body: row.body ?? '' };
      if (row.startedAt < attempt.takeOverBefore) return fresh();
      return { kind: 'running', startedAt: row.startedAt };
    },
    async peek(attempt) {
      const row = rows.get(attempt.lookup);
      if (row === undefined || row.expiresAt <= attempt.now) return { kind: 'none' };
      if (row.requestHash !== attempt.requestHash) return { kind: 'mismatch' };
      if (row.state === 'done') return { kind: 'replay', status: row.status ?? 200, body: row.body ?? '' };
      if (row.startedAt < attempt.takeOverBefore) return { kind: 'none' };
      return { kind: 'running', startedAt: row.startedAt };
    },
    async finish(lookup, startedAt, status, body) {
      const row = rows.get(lookup);
      if (row && row.state === 'running' && row.startedAt === startedAt) rows.set(lookup, { ...row, state: 'done', status, body });
    },
    async abandon(lookup, startedAt) {
      const row = rows.get(lookup);
      if (row && row.state === 'running' && row.startedAt === startedAt) rows.delete(lookup);
    },
    async sweep(now, limit) {
      const expired = [...rows.entries()]
        .filter(([, row]) => row.expiresAt <= now)
        .sort(([, a], [, b]) => a.expiresAt - b.expiresAt)
        .slice(0, limit);
      for (const [lookup] of expired) rows.delete(lookup);
      return expired.length;
    },
  };
}

/** What the step reads of a request. */
export interface IdempotentRequest {
  /** The operation, `<namespace>.<name>`. */
  readonly operation: string;
  /** The caller the key belongs to; '' for a request with none. */
  readonly principal: string;
  readonly method: string;
  /** The request's path with its query. */
  readonly pathAndQuery: string;
  readonly headers: Headers;
  /** Reads the request's body, whole, without consuming what the implementation reads. */
  readonly body: () => Promise<Uint8Array>;
  readonly requestId: string;
  /** The route's time limit in seconds, absent for a route with none. */
  readonly timeoutSeconds?: number;
}

/** When each store was last swept, so a server sweeps one at most once a minute. */
const lastSweep = new WeakMap<IdempotencyStore, number>();

function sweepLater(store: IdempotencyStore, now: number): void {
  if (now - (lastSweep.get(store) ?? 0) < IDEMPOTENCY_SWEEP_INTERVAL_MS) return;
  lastSweep.set(store, now);
  void store.sweep(now, IDEMPOTENCY_SWEEP_LIMIT).catch(() => undefined);
}

/** The stored answer, as the route first gave it, marked a replay. */
function replayResponse(status: number, body: string, requestId: string): Response {
  return new Response(status === 204 || status === 304 ? null : body, {
    status,
    headers: {
      'content-type': status >= 400 ? 'application/problem+json' : 'application/json',
      'cache-control': 'no-store',
      'idempotent-replay': 'true',
      'x-request-id': requestId,
    },
  });
}

/**
 * Runs an @idempotent operation's work under the request's key (D140):
 * work, which never throws, answers the request, and the step stores what
 * it answered or answers what an earlier request stored. now is the clock,
 * milliseconds since the epoch. Refusals throw HttpProblem.
 */
export async function runIdempotent(
  request: IdempotentRequest,
  config: OperationIdempotency,
  store: IdempotencyStore,
  work: () => Promise<Response>,
  now: () => number = Date.now
): Promise<Response> {
  const key = request.headers.get(IDEMPOTENCY_KEY_HEADER);
  if (key === null) {
    if (config.required) throw new HttpProblem(400, `${request.operation} needs an ${IDEMPOTENCY_KEY_HEADER} header`, { code: IdempotencyCode.REQUIRED });
    return work();
  }
  if (!isIdempotencyKey(key)) {
    throw new HttpProblem(400, `${IDEMPOTENCY_KEY_HEADER} is 1 to 255 printable ASCII characters`, { code: IdempotencyCode.INVALID });
  }
  const [lookup, requestHash] = await Promise.all([
    idempotencyLookup(request.operation, request.principal, key),
    request.body().then(body => idempotencyRequestHash(request.method, request.pathAndQuery, body)),
  ]);
  const startedAt = now();
  const inFlightMs = (request.timeoutSeconds ?? DEFAULT_IDEMPOTENCY_IN_FLIGHT_SECONDS) * 1000;
  const begin = await store.begin({
    lookup,
    operation: request.operation,
    principal: request.principal,
    key,
    requestHash,
    now: startedAt,
    // A row expires no sooner than its in-flight limit, so a ttl shorter
    // than the route's time limit never lets a repeat take over a first
    // request that may still be running, nor a sweep delete its row.
    expiresAt: startedAt + Math.max(config.ttlSeconds * 1000, inFlightMs),
    takeOverBefore: startedAt - inFlightMs,
  });
  switch (begin.kind) {
    case 'replay':
      return replayResponse(begin.status, begin.body, request.requestId);
    case 'mismatch':
      throw new HttpProblem(422, `This ${IDEMPOTENCY_KEY_HEADER} was used for another request`, { code: IdempotencyCode.REUSED });
    case 'running': {
      const retryAfter = Math.max(1, Math.ceil((begin.startedAt + inFlightMs - startedAt) / 1000));
      throw new HttpProblem(409, `The first request under this ${IDEMPOTENCY_KEY_HEADER} is still running`, {
        code: IdempotencyCode.IN_FLIGHT,
        details: { retryAfterSeconds: retryAfter },
        headers: { 'retry-after': String(retryAfter) },
      });
    }
    case 'started':
      break;
  }
  sweepLater(store, startedAt);
  let response: Response;
  try {
    response = await work();
  } catch (error) {
    await store.abandon(lookup, startedAt).catch(() => undefined);
    throw error;
  }
  if (response.status >= 500) {
    await store.abandon(lookup, startedAt).catch(() => undefined);
    return response;
  }
  // The answer is the envelope or a problem: JSON, read whole.
  const body = await response.clone().text();
  // The work is done and may have committed: a store that fails to keep
  // its answer must not turn it into a 500, which tells the caller to
  // retry. The row stays running, so a repeat within the in-flight window
  // is 409 and one after it runs again, the window the docs name (Go's
  // step ignores the error too).
  await store.finish(lookup, startedAt, response.status, body).catch(() => undefined);
  return response;
}

/**
 * Read-only idempotency check for route checks (D98, #594): validates the
 * Idempotency-Key header and peeks the store without inserting or taking over
 * a row. Returns the stored replay with Idempotent-Replay: true when present,
 * throws HttpProblem on missing/invalid/mismatch/in-flight, or delegates to
 * work when no live row exists.
 */
export async function peekIdempotent(
  request: IdempotentRequest,
  config: OperationIdempotency,
  store: IdempotencyStore,
  work: () => Promise<Response>,
  now: () => number = Date.now
): Promise<Response> {
  const key = request.headers.get(IDEMPOTENCY_KEY_HEADER);
  if (key === null) {
    if (config.required) throw new HttpProblem(400, `${request.operation} needs an ${IDEMPOTENCY_KEY_HEADER} header`, { code: IdempotencyCode.REQUIRED });
    return work();
  }
  if (!isIdempotencyKey(key)) {
    throw new HttpProblem(400, `${IDEMPOTENCY_KEY_HEADER} is 1 to 255 printable ASCII characters`, { code: IdempotencyCode.INVALID });
  }
  const [lookup, requestHash] = await Promise.all([
    idempotencyLookup(request.operation, request.principal, key),
    request.body().then(body => idempotencyRequestHash(request.method, request.pathAndQuery, body)),
  ]);
  const startedAt = now();
  const inFlightMs = (request.timeoutSeconds ?? DEFAULT_IDEMPOTENCY_IN_FLIGHT_SECONDS) * 1000;
  const peek = await store.peek({
    lookup,
    operation: request.operation,
    principal: request.principal,
    key,
    requestHash,
    now: startedAt,
    expiresAt: startedAt + Math.max(config.ttlSeconds * 1000, inFlightMs),
    takeOverBefore: startedAt - inFlightMs,
  });
  switch (peek.kind) {
    case 'replay':
      return replayResponse(peek.status, peek.body, request.requestId);
    case 'mismatch':
      throw new HttpProblem(422, `This ${IDEMPOTENCY_KEY_HEADER} was used for another request`, { code: IdempotencyCode.REUSED });
    case 'running': {
      const retryAfter = Math.max(1, Math.ceil((peek.startedAt + inFlightMs - startedAt) / 1000));
      throw new HttpProblem(409, `The first request under this ${IDEMPOTENCY_KEY_HEADER} is still running`, {
        code: IdempotencyCode.IN_FLIGHT,
        details: { retryAfterSeconds: retryAfter },
        headers: { 'retry-after': String(retryAfter) },
      });
    }
    case 'none':
      return work();
  }
}
