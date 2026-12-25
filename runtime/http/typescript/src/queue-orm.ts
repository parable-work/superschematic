import type { SqlDatabase } from './d1.js';
import { AccessRefusedError, actsAsLink, ormDialect, ormTenantScope } from './orm.js';
import { inSqliteTurn } from './orm-sqlite.js';
import { schemaPoolOf } from './schema-binding.js';
import { NoTenantError, currentTenant } from './tenancy.js';
import {
  canonicalUUID,
  conflictOf,
  currentQueueTraceparent,
  delayOf,
  errorMessage,
  unset,
  type EnqueueOptions,
  type Queue,
  type QueueDefinition,
  type QueueField,
  type SqliteQueue,
} from './queue-core.js';
import { sqliteEnqueueOf, sqliteQueue } from './queue-sqlite.js';
import { queueWakeKey, wakeAfterEnqueue } from './queue-wake.js';
import { decimalText, vectorText } from './pgcodec.js';
import { intervalText, pointText } from './pgtext.js';
import type { WorkerMessage, WorkerQueue } from './worker.js';

/*
A queue's enqueue in the caller's transaction and a worker's claims, in the
dialect of the database they run on (D53, D80, D189). It imports no driver,
so the ./d1 and ./sqlite entries export it beside ./postgres, and the
platform's features that enqueue in a transaction and drain a queue (the
notifier, D153; the inbound path, D157; the agent dispatcher, D158) run on
Postgres, SQLite and D1 alike.

enqueue writes a message in the transaction client runs, the caller's. On
an ORM or a transaction that sqliteOrm opened (ormDialect 'sqlite'), it
writes the queue's statement on SQLite (queue-sqlite.ts's sqliteEnqueueOf)
on the transaction's connection: on openSqlite's file it commits with the
transaction, and on D1, which holds no transaction open, it is committed as
it runs, as each of the transaction's statements is (D182). On anything
else it writes the statement on Postgres on a pg client: a pool, a
connection, or an ORM over one, whose query takes a pg query config. Either
way the enqueue then sends the queue's wake (D145, D151), a hint that never
fails it.

claimsOver is the claims of a queue a worker makes over what it is given:
a SqlDatabase (a D1 binding, or openSqlite's connection), whose claims are
sqliteQueue's, each taking the connection's turn with the repositories'; a queue's claims already made; or a pg pool, whose claims
are postgresQueue's, which ./postgres's queue client serves it once it is
loaded (servePostgresClaims), since it alone imports pg. workerQueueOf
makes a worker's queue of the claims, each message handed to a handler.
*/

/** The query config the queue client passes pg. */
export interface QueueQueryConfig {
  readonly text: string;
  readonly values: unknown[];
  readonly rowMode?: 'array';
  readonly types?: { getTypeParser(oid: number, format?: 'text' | 'binary'): unknown };
}

/**
 * What the queue client needs of a pg Pool, PoolClient or Client, or of an
 * ORM or a transaction: an enqueue takes the client of the caller's
 * transaction, and the claims a pool.
 */
export interface QueueQueryable {
  query(config: QueueQueryConfig): Promise<{ rows: unknown[]; rowCount: number | null }>;
}

/**
 * What a queue's claims need of a pg Pool: its queries, and, for a worker
 * in drain mode, a connection of its own to hold its slot's lock on (D145),
 * which a Pool's connect gives. connect is typed loosely so that every pg
 * Pool, and a test's stand-in with a query alone, is one; slot checks what
 * it resolves to.
 */
export interface QueuePool extends QueueQueryable {
  connect?(): Promise<unknown>;
}

/**
 * What a worker's queue is claimed over: a pg pool (postgresQueue's
 * claims), a SqlDatabase (sqliteQueue's), or a queue's claims already made.
 */
export type QueueSource = QueuePool | SqlDatabase | Queue<unknown>;

/**
 * Writes message into queue in the transaction client runs, the caller's:
 * the message is due once the transaction commits, and never if it rolls
 * back (on D1, which commits each statement as it runs, once the statement
 * has run). Each member the message sets writes its column, a JSON column
 * its JSON text; one it leaves unset takes the column's default, and an
 * enum with a schema default writes that default, as the Go ORM writes
 * them. With options.delaySeconds the message is due that long after the
 * database's clock, and no worker claims it before (D80). The statement is
 * SQLite's on an ORM or a transaction of sqliteOrm's, and Postgres's on
 * anything else.
 *
 * A share link with no other credential enqueues nothing (#1360): on
 * repositories that act for one it throws AccessRefusedError, and a handler
 * the build opened to links enqueues what the server itself has to say
 * through orm.asSystem().
 */
export async function enqueue<M, Enqueue = M>(
  client: QueueQueryable,
  queue: QueueDefinition<M, Enqueue>,
  message: Enqueue,
  options?: EnqueueOptions,
): Promise<void> {
  if (actsAsLink(client)) throw new AccessRefusedError('a share link enqueues no message as itself');
  const tenantId = ormTenantScope(client).tenant?.tenantId ?? currentTenant()?.tenantId;
  const isSqlite = ormDialect(client) === 'sqlite';
  const { text, values, delay } = isSqlite
    ? sqliteEnqueueOf(queue, message, options, tenantId)
    : postgresEnqueueOf(queue, message, options, tenantId);
  try {
    const connectable = client as {
      connect?: () => Promise<{ query(config: { text: string; values: unknown[] }): Promise<unknown>; release(err?: boolean): void }>;
    };
    const bound = isSqlite ? undefined : schemaPoolOf(client);
    if (bound && queue.tenantScoped && tenantId !== undefined) {
      // A pool bound to a schema (#1094) runs the transaction itself, its
      // search_path set before the tenant's.
      await bound.transaction('BEGIN', async session => {
        await session.query({ text: "SELECT set_config('app.tenant_id', $1, true)", values: [tenantId] });
        await session.query({ text, values });
      });
    } else if (!isSqlite && queue.tenantScoped && tenantId !== undefined && typeof connectable.connect === 'function') {
      const session = await connectable.connect();
      let begun = false;
      try {
        await session.query({ text: 'BEGIN', values: [] });
        begun = true;
        await session.query({ text: "SELECT set_config('app.tenant_id', $1, true)", values: [tenantId] });
        await session.query({ text, values });
        await session.query({ text: 'COMMIT', values: [] });
        begun = false;
        session.release();
      } catch (err) {
        let broken = false;
        if (begun) {
          try {
            await session.query({ text: 'ROLLBACK', values: [] });
          } catch {
            broken = true;
          }
        }
        session.release(broken);
        throw err;
      }
    } else {
      await client.query({ text, values });
    }
  } catch (error) {
    throw new Error(`enqueue on ${queue.table}: ${errorMessage(error)}`, { cause: error });
  }
  // Where the queue's worker runs in drain mode and its platform gives a
  // wake, the enqueue starts it (D145), and where it drains at a Cron
  // Trigger's firings, a message due before the next firing starts a run
  // that waits for it (D151): sent once the statement has run, awaited by
  // nothing, and never a failure of the enqueue. The due time is this
  // process's clock plus the delay, near the database's.
  wakeAfterEnqueue(queueWakeKey(queue.database, queue.name), delay > 0 ? Date.now() + delay * 1000 : undefined);
}

/** The text and values of the statement that writes message into queue on Postgres, $1 the delay's seconds when it has one. */
function postgresEnqueueOf<M, Enqueue = M>(
  queue: QueueDefinition<M, Enqueue>,
  message: Enqueue,
  options?: EnqueueOptions,
  tenantId?: string,
): { readonly text: string; readonly values: unknown[]; readonly delay: number } {
  const activeTenantId = queue.tenantScoped ? (tenantId ?? currentTenant()?.tenantId) : undefined;
  if (queue.tenantScoped && (activeTenantId === undefined || activeTenantId === '')) {
    throw new NoTenantError(`enqueue on ${queue.table}: tenant-scoped queue requires an active TenantContext`);
  }
  const delay = delayOf(queue.table, queue.statements, options);
  const columns: string[] = [];
  const placeholders: string[] = [];
  const values: unknown[] = [];
  if (delay > 0) {
    // due_at goes first: the statement numbers the delay's seconds $1.
    columns.push('due_at');
    placeholders.push(queue.statements.dueIn ?? '');
    values.push(delay);
  }
  const members = message as unknown as Readonly<Record<string, unknown>>;
  for (const field of queue.fields) {
    const value = members[field.name];
    if (unset(value, field)) {
      if (field.default === undefined) continue;
      columns.push(field.column);
      values.push(field.default);
      placeholders.push(`$${values.length}`);
      continue;
    }
    columns.push(field.column);
    try {
      values.push(columnValue(value, field));
    } catch (error) {
      throw new Error(`enqueue on ${queue.table}: field ${field.name}: ${errorMessage(error)}`, { cause: error });
    }
    placeholders.push(`$${values.length}`);
  }
  const traceparent = currentQueueTraceparent();
  if (traceparent !== undefined) {
    columns.push('traceparent');
    values.push(traceparent);
    placeholders.push(`$${values.length}`);
  }
  if (activeTenantId !== undefined) {
    columns.push('"tenant_id"');
    values.push(activeTenantId);
    placeholders.push(`$${values.length}`);
  }
  const text =
    columns.length === 0
      ? `${queue.statements.insert} DEFAULT VALUES`
      : `${queue.statements.insert} (${columns.join(', ')}) VALUES (${placeholders.join(', ')})${conflictOf(queue.statements)}`;
  return { text, values, delay };
}

/** What a member a message sets writes to its column on Postgres: its JSON text, a location's point or list of points, a duration's interval or list of intervals, a decimal's canonical text, a vector's pgvector text, or itself. */
function columnValue(value: unknown, field: QueueField): unknown {
  if (field.json) return JSON.stringify(value);
  if (field.point) return field.list ? mapList(value, pointText) : pointText(value);
  if (field.interval) return field.list ? mapList(value, intervalText) : intervalText(value);
  if (field.numeric) return field.list ? mapList(value, decimalText) : decimalText(value);
  if (field.vector) return field.list ? mapList(value, vectorText) : vectorText(value);
  // A UUID, hyphenated or base62, goes hyphenated, as Go and Rust send it.
  if (field.uuid) return field.list && Array.isArray(value) ? value.map(canonicalUUID) : canonicalUUID(value);
  return value;
}

/** Converts each element of a list value through convert, naming the index on failure. */
function mapList(value: unknown, convert: (element: unknown) => string): string[] {
  if (!Array.isArray(value)) throw new Error(`${JSON.stringify(value)} is no list`);
  return value.map((element, i) => {
    try {
      return convert(element);
    } catch (error) {
      throw new Error(`element ${i}: ${errorMessage(error)}`, { cause: error });
    }
  });
}

/** The claims of a queue over a pg pool, which ./postgres's queue client serves. */
type PostgresClaims = <M, Enqueue = M>(pool: QueuePool, queue: QueueDefinition<M, Enqueue>) => Queue<M>;

let postgresClaims: PostgresClaims | undefined;

/** Serves claimsOver the claims of a queue over a pg pool: ./postgres's queue client (queue.ts) calls it as it loads. */
export function servePostgresClaims(claims: PostgresClaims): void {
  postgresClaims = claims;
}

/** Whether source is a queue's claims already made. */
function isQueue(source: QueueSource): source is Queue<unknown> {
  return typeof (source as Partial<Queue<unknown>>).claim === 'function' && typeof (source as Partial<Queue<unknown>>).complete === 'function';
}

/** Whether source is a SqlDatabase: a D1 binding, or openSqlite's connection. */
function isSqlDatabase(source: QueueSource): source is SqlDatabase {
  return typeof (source as Partial<SqlDatabase>).prepare === 'function' && typeof (source as Partial<SqlDatabase>).batch === 'function';
}

/**
 * The claims of queue a worker makes over source: sqliteQueue's over a
 * SqlDatabase, source itself when it is a queue's claims, and
 * postgresQueue's over a pg pool, which needs ./postgres loaded.
 */
export function claimsOver<M, Enqueue = M>(source: SqlDatabase, queue: QueueDefinition<M, Enqueue>): SqliteQueue<M>;
export function claimsOver<M, Enqueue = M>(source: QueueSource, queue: QueueDefinition<M, Enqueue>): Queue<M>;
export function claimsOver<M, Enqueue = M>(source: QueueSource, queue: QueueDefinition<M, Enqueue>): Queue<M> {
  if (isQueue(source)) return source as Queue<M>;
  if (isSqlDatabase(source)) return inTurns(source, sqliteQueue(source, queue));
  if (postgresClaims === undefined) {
    throw new Error(`claim ${queue.table}: the claims over a pg pool are ./postgres's queue client's; import @superschematic/http-runtime/postgres, or pass a SqlDatabase or a queue's claims`);
  }
  return postgresClaims(source, queue);
}

/**
 * claims, each of whose statements takes db's turn with the repositories'
 * (inSqliteTurn): a SqlDatabase is one connection, and a claim made while a
 * handler's transaction is open on it would otherwise run inside it.
 */
function inTurns<M>(db: SqlDatabase, claims: SqliteQueue<M>): SqliteQueue<M> {
  return {
    name: claims.name,
    leaseSeconds: claims.leaseSeconds,
    claim: (n, leaseSeconds) => inSqliteTurn(db, () => claims.claim(n, leaseSeconds)),
    complete: (id, token) => inSqliteTurn(db, () => claims.complete(id, token)),
    fail: (id, token, cause) => inSqliteTurn(db, () => claims.fail(id, token, cause)),
    bury: (id, token, cause) => inSqliteTurn(db, () => claims.bury!(id, token, cause)),
    extend: (id, token, leaseSeconds) => inSqliteTurn(db, () => claims.extend(id, token, leaseSeconds)),
    release: (id, token) => inSqliteTurn(db, () => claims.release(id, token)),
    prune: limit => inSqliteTurn(db, () => claims.prune(limit)),
    nextDue: () => inSqliteTurn(db, () => claims.nextDue()),
  };
}

/**
 * A worker's queue of claims, each claimed message handed to handle with
 * its id, the same each time the message is claimed, and prune, when given, run beside the queue's own (a feature's retention of
 * its rows, the dispatch queue's deliveries). A queue on SQLite has no
 * slots (D145), so the worker's queue has none there.
 */
export function workerQueueOf<M>(claims: Queue<M>, handle: (message: M, id: string) => Promise<void>, prune?: (limit: number) => Promise<number>): WorkerQueue {
  return {
    name: claims.name,
    leaseSeconds: claims.leaseSeconds,
    claim: async (n, leaseSeconds) =>
      (await claims.claim(n, leaseSeconds)).map((claim): WorkerMessage => ({
        id: claim.id,
        token: claim.token,
        attempt: claim.attempt,
        ...(claim.traceparent !== undefined ? { traceparent: claim.traceparent } : {}),
        ...(claim.tenantId !== undefined ? { tenantId: claim.tenantId } : {}),
        handle: () => handle(claim.message, claim.id),
      })),
    extend: (id, token, leaseSeconds) => claims.extend(id, token, leaseSeconds),
    complete: (id, token) => claims.complete(id, token),
    fail: (id, token, cause) => claims.fail(id, token, cause),
    ...(claims.bury ? { bury: (id: string, token: string, cause: string) => claims.bury!(id, token, cause) } : {}),
    release: (id, token) => claims.release(id, token),
    prune: prune ? async limit => (await claims.prune(limit)) + (await prune(limit)) : limit => claims.prune(limit),
    ...(claims.slot ? { slot: (slots: number) => claims.slot!(slots) } : {}),
    ...(claims.nextDue ? { nextDue: () => claims.nextDue!() } : {}),
  };
}
