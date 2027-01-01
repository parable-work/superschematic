import pg from 'pg';
import {
  errorMessage,
  formatDuration,
  jsonMemberValue,
  messageUUID,
  type PostgresQueue,
  type QueueField,
  type QueueDefinition,
} from './queue-core.js';
import { servePostgresClaims, type QueuePool, type QueueQueryable } from './queue-orm.js';
import { decimalText, decodeVector, postgresTypeParsers, withTypeParsers } from './pgcodec.js';
import { parseArray, parseInterval, parsePoint } from './pgtext.js';
import { withTenantTransaction, type TransactionPool } from './schema-binding.js';
import { queueClaims } from './queue-sql.js';
import { currentTenant } from './tenancy.js';

export { ClaimLostError, formatDuration, parseDuration } from './queue-core.js';
export { intervalText, parseArray, parseInterval, parsePoint, pointText } from './pgtext.js';
export { parseQueueWakes, QUEUE_WAKES_VARIABLE, queueWaker, queueWakesSettled, setProcessQueueWaker, WAKE_INTERVAL_MS, wakeRunId } from './queue-wake.js';
export type { QueueWake, QueueWakeBinding, QueueWakeHost, QueueWaker } from './queue-wake.js';
export type { EnqueueOptions, PostgresQueue, Queue, QueueClaim, QueueDefinition, QueueField, QueueStatements } from './queue-core.js';
// The enqueue in the caller's transaction, in its database's dialect, and
// a worker's claims over what it is given (D189), which import no driver.
export { claimsOver, enqueue, workerQueueOf } from './queue-orm.js';
export type { QueuePool, QueueQueryable, QueueQueryConfig, QueueSource } from './queue-orm.js';

/*
The queue client of a TypeScript API (D53, section 8.8 of
docs/stack-model.md), the TypeScript twin of the Go ORM's queues.go. There
is no TypeScript ORM, so a DB service's TypeScript types package carries
each of its queues as data, in its ./queues entry: the table, the
arguments, the column each field of the message writes, and the statements
on Postgres, which the generator writes from the one source the Go ORM's
come from. This module runs them over pg, and is part of the package's
./postgres entry, so the main entry never imports pg.

enqueue writes a message in the caller's transaction, so it commits with
the writes that caused it, or not at all. postgresQueue claims, completes,
fails, extends, releases and prunes messages for a worker: a claim takes up
to n messages that are ready and due, or claimed past their claim's expiry,
with FOR UPDATE SKIP LOCKED, gives each a new claim token and one more
attempt, and first marks dead each message whose last attempt's claim
expired. Each change but the claim and the prune refuses a token that no
longer claims the message with ClaimLostError. A failed message waits the
backoff, doubled for each attempt before it and capped at the maximum
backoff (D68), and a prune deletes a batch of the messages done for the
queue's retention, never a dead one. Delivery is at least once, and times
are the database's clock.

A claimed row's values reach the message as the TypeScript types hold
them: a timestamp a Date, a date its YYYY-MM-DD text, a 64-bit integer a
number, a JSON column the value it holds, a list an array, a POINT a
location, {lat, lon}, and an INTERVAL a duration's text in the scalar
core's canonical form (1h30m0s, 1.5s, 250us).

A location crosses as Postgres's (x,y), x the longitude and y the
latitude, and a duration as its whole microseconds, written
[-]H:MM:SS.ffffff, so the sign holds for the whole duration and a
nanosecond remainder is truncated toward zero, as the Go ORM's
time.Duration crosses through pgx. An interval with days or months reads
as their hours, a day 24 and a month 30 days, as pgx reads it.
*/

/** A connection a pool gave: release(true) ends it, and with it the session and its locks. */
interface QueueSession extends QueueQueryable {
  release(destroy?: boolean): void;
}

/**
 * Whether error is the unique violation of a queue's index of claimed or of ready messages by key (D80): a claim
 * on a queue that holds one claim per key meets it when another worker's claim of the key commits first, and a
 * fail or a release on a queue that keeps one ready message per key when a concurrent enqueue of the key does.
 * The claim then takes nothing, and the fail or the release runs once more, when the ready message it sees takes
 * its place, as the Go ORM's and the Rust client's do.
 */
function keyHeld(error: unknown): boolean {
  return (error as { code?: unknown } | null)?.code === '23505';
}

/** Runs query once more when it meets a key another write holds (keyHeld). */
async function onceMoreOnKeyHeld<T>(query: () => Promise<T>): Promise<T> {
  try {
    return await query();
  } catch (error) {
    if (!keyHeld(error)) throw error;
    return query();
  }
}

/** The claims of queue over pool, for a worker. */
export function postgresQueue<M, Enqueue = M>(pool: QueuePool, queue: QueueDefinition<M, Enqueue>): PostgresQueue<M> {
  // Tenant-scoped Postgres queue tables enforce FORCE ROW LEVEL SECURITY.
  // Run worker queue queries inside a short transaction setting app.tenant_id
  // (when an explicit TenantContext is active) or app.tenant_bypass = 'on'
  // (for platform workers claiming across tenants) so SET LOCAL never leaks
  // across pooled connections.
  const runWithRLS = async <T>(fn: (runner: QueueQueryable) => Promise<T>): Promise<T> => {
    if (!queue.tenantScoped || typeof pool.connect !== 'function') {
      return fn(pool);
    }
    const scope = currentTenant() ?? { bypass: true as const };
    return withTenantTransaction(pool as TransactionPool, scope, client => fn(client as unknown as QueueQueryable));
  };
  const { statements } = queue;
  const write = (text: string, values: unknown[]) =>
    onceMoreOnKeyHeld(() => runWithRLS(runner => runner.query({ text, values })));
  const claims = queueClaims(queue, statements, {
    async claim(count, leaseSeconds) {
      try {
        const result = await runWithRLS(async runner => {
          await runner.query({ text: statements.expire, values: [queue.retries] });
          return runner.query({ text: statements.claim, values: [count, leaseSeconds], rowMode: 'array', types: queueTypes });
        });
        return result.rows as unknown[][];
      } catch (error) {
        if (keyHeld(error)) return [];
        throw error;
      }
    },
    async update(text, values) {
      return (await write(text, values)).rowCount ?? 0;
    },
    async fail(text, values) {
      return (await write(text, values)).rows[0] as { state?: unknown } | undefined;
    },
    async prune(text, values) {
      const result = await runWithRLS(runner => runner.query({ text, values }));
      return result.rowCount ?? 0;
    },
    async nextDue(text) {
      const { rows } = await runWithRLS(runner => runner.query({ text, values: [], rowMode: 'array' }));
      return (rows[0] as unknown[] | undefined)?.[0];
    },
  }, postgresMemberValue);
  return {
    ...claims,
    async slot(slots) {
      const statement = queue.statements.slot;
      if (statement === undefined) {
        throw new Error(`take a slot of ${queue.table}: the queue's definition holds no slot statement; build its DB service again to write one`);
      }
      const none = `take a slot of ${queue.table}: the queue's client gives no connection of its own to hold the slot's lock on; give postgresQueue a pool`;
      if (pool.connect === undefined) throw new Error(none);
      // The lock is the session's, so the slot keeps one connection, and
      // giving it back ends that connection: a worker that dies gives its
      // slot back as its connection ends.
      const connected = (await pool.connect()) as Partial<QueueSession> | null | undefined;
      if (typeof connected?.query !== 'function' || typeof connected.release !== 'function') throw new Error(none);
      const session = connected as QueueSession;
      try {
        for (let slot = 1; slot <= slots; slot++) {
          const { rows } = await session.query({ text: statement, values: [slot], rowMode: 'array' });
          const held = (rows[0] as unknown[] | undefined)?.[0];
          if (held === true || held === 't') {
            return () => {
              session.release(true);
              return Promise.resolve();
            };
          }
        }
      } catch (error) {
        session.release(true);
        throw new Error(`take a slot of ${queue.table}: ${errorMessage(error)}`, { cause: error });
      }
      session.release();
      return undefined;
    },
  };
}

function postgresMemberValue(column: unknown, field: QueueField): unknown {
  // Leave JSON text intact until the field's shape is known. A JSON string
  // must be decoded just once.
  if (field.json) return jsonMemberValue(column, field);
  // pg leaves arrays of unfamiliar types, such as citext[], as text.
  let value = field.list && typeof column === 'string' ? parseArray(column) : column;
  if (field.uuid) value = messageUUID(value, field.list);
  const decode = field.numeric ? decimalText : field.vector ? decodeVector : undefined;
  if (!decode) return value;
  return field.list && Array.isArray(value)
    ? value.map(element => (element === null ? null : decode(element)))
    : decode(value);
}

// Share the pool's checked BIGINT, decimal, date and local timestamp
// handling. A claim additionally decodes locations and durations and reads
// JSON columns as text for the queue's per-field validation.
const queueTypes = withTypeParsers(pg.types, {
  ...postgresTypeParsers,
  114: value => value, // json
  3802: value => value, // jsonb
  600: parsePoint,
  1017: value => parseArray(value).map(element => (element === null ? null : parsePoint(element))),
  1186: value => formatDuration(parseInterval(value)),
  1187: value => parseArray(value).map(element => (element === null ? null : formatDuration(parseInterval(element)))),
});

// A worker's claims over a pg pool are this client's (queue-orm.ts's
// claimsOver), which the notifier, the inbound path and the agent
// dispatcher make without importing pg themselves.
servePostgresClaims(postgresQueue);
