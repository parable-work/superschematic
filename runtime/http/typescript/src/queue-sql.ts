// Shared queue SQL and claim lifecycle. The drivers own the connection,
// transaction boundaries, result formats and database-specific retries.
import {
  ClaimLostError,
  UNREADABLE,
  conflictOf,
  currentQueueTraceparent,
  delayOf,
  errorMessage,
  unset,
  type EnqueueOptions,
  type QueueClaim,
  type QueueDefinition,
  type QueueField,
  type QueueStatements,
  type QueueClaims,
} from './queue-core.js';
import { NoTenantError, currentTenant } from './tenancy.js';

/** The generated statement numbers the delay first, then the supplied fields. */
export function enqueueOf<M, Enqueue, Value>(
  queue: QueueDefinition<M, Enqueue>,
  statements: QueueStatements,
  placeholder: (index: number) => string,
  encode: (value: unknown, field: QueueField) => Value,
  message: Enqueue,
  options?: EnqueueOptions,
  tenantId?: string,
) {
  const tenant = queue.tenantScoped ? (tenantId ?? currentTenant()?.tenantId) : undefined;
  if (queue.tenantScoped && !tenant) {
    throw new NoTenantError(`enqueue on ${queue.table}: tenant-scoped queue requires an active TenantContext`);
  }
  const delay = delayOf(queue.table, statements, options);
  const columns: string[] = [];
  const placeholders: string[] = [];
  const values: (Value | number | string)[] = [];
  const add = (column: string, value: Value | number | string, expression?: string) => {
    columns.push(column);
    values.push(value);
    placeholders.push(expression ?? placeholder(values.length));
  };
  if (delay > 0) add('due_at', delay, statements.dueIn);
  const members = message as Readonly<Record<string, unknown>>;
  for (const field of queue.fields) {
    const value = members[field.name];
    if (unset(value, field)) {
      if (field.default !== undefined) add(field.column, field.default);
      continue;
    }
    try {
      add(field.column, encode(value, field));
    } catch (error) {
      throw new Error(`enqueue on ${queue.table}: field ${field.name}: ${errorMessage(error)}`, { cause: error });
    }
  }
  const traceparent = currentQueueTraceparent();
  if (traceparent !== undefined) add('traceparent', traceparent);
  if (tenant !== undefined) add('"tenant_id"', tenant);
  const text = columns.length === 0
    ? `${statements.insert} DEFAULT VALUES`
    : `${statements.insert} (${columns.join(', ')}) VALUES (${placeholders.join(', ')})${conflictOf(statements)}`;
  return { text, values, delay };
}

type MemberDecoder = (column: unknown, field: QueueField) => unknown;

function claimOf<M, Enqueue>(queue: QueueDefinition<M, Enqueue>, row: readonly unknown[], decode: MemberDecoder): QueueClaim<M> {
  const [id, token, attempt] = row;
  const message: Record<string, unknown> = {};
  queue.fields.forEach((field, i) => {
    const column = row[3 + i];
    if (column === null || column === undefined) return;
    try {
      message[field.name] = decode(column, field);
    } catch (error) {
      throw new Error(`message ${String(id)} of ${queue.table}: field ${field.name}: ${errorMessage(error)}`, { cause: error });
    }
  });
  const traceparent = row[3 + queue.fields.length];
  const tenantId = queue.tenantScoped ? row[4 + queue.fields.length] : undefined;
  return {
    id: String(id),
    token: String(token),
    attempt: Number(attempt),
    ...(typeof traceparent === 'string' && traceparent !== '' ? { traceparent } : {}),
    ...(typeof tenantId === 'string' && tenantId !== '' ? { tenantId } : {}),
    message: message as M,
  };
}

interface ClaimsExecutor {
  claim(count: number, leaseSeconds: number): Promise<readonly (readonly unknown[])[]>;
  update(statement: string, values: (string | number)[]): Promise<number>;
  fail(statement: string, values: (string | number)[]): Promise<{ state?: unknown } | undefined>;
  prune(statement: string, values: number[]): Promise<number>;
  nextDue(statement: string): Promise<unknown>;
}

/** Both dialects support nextDue. Only the Postgres driver adds a session slot. */
export function queueClaims<M, Enqueue>(
  queue: QueueDefinition<M, Enqueue>,
  statements: QueueStatements,
  exec: ClaimsExecutor,
  decode: MemberDecoder,
): QueueClaims<M> {
  const update = async (what: string, statement: string, id: string, token: string, extra: number[] = []): Promise<void> => {
    let changes: number;
    try {
      changes = await exec.update(statement, [id, token, ...extra]);
    } catch (error) {
      throw new Error(`${what} message ${id} on ${queue.table}: ${errorMessage(error)}`, { cause: error });
    }
    if (!changes) throw new ClaimLostError(`${what} message ${id} on ${queue.table}: ${new ClaimLostError().message}`);
  };
  const fail = async (id: string, token: string, cause: string, retries = queue.retries): Promise<boolean> => {
    let row: { state?: unknown } | undefined;
    try {
      row = await exec.fail(statements.fail, [id, token, retries, queue.backoffSeconds, cause, queue.maxBackoffSeconds]);
    } catch (error) {
      throw new Error(`fail message ${id} on ${queue.table}: ${errorMessage(error)}`, { cause: error });
    }
    if (row === undefined) throw new ClaimLostError(`fail message ${id} on ${queue.table}: ${new ClaimLostError().message}`);
    return row.state === 'dead';
  };
  return {
    name: queue.name,
    leaseSeconds: queue.leaseSeconds,
    async claim(n, leaseSeconds = queue.leaseSeconds) {
      if (n <= 0) return [];
      let rows: readonly (readonly unknown[])[];
      try {
        rows = await exec.claim(n, leaseSeconds);
      } catch (error) {
        throw new Error(`claim on ${queue.table}: ${errorMessage(error)}`, { cause: error });
      }
      // Each row is claimed already: one that does not read fails alone.
      const out: QueueClaim<M>[] = [];
      for (const row of rows) {
        try {
          out.push(claimOf(queue, row, decode));
        } catch (error) {
          await fail(String(row[0]), String(row[1]), `${UNREADABLE}: ${errorMessage(error)}`).catch(() => undefined);
        }
      }
      return out;
    },
    complete: (id, token) => update('complete', statements.complete, id, token),
    fail,
    async bury(id, token, cause) {
      // With retries set to -1, every attempt is the last.
      await fail(id, token, cause, -1);
    },
    extend: (id, token, leaseSeconds = queue.leaseSeconds) => update('extend', statements.extend, id, token, [leaseSeconds]),
    release: (id, token) => update('release', statements.release, id, token),
    async prune(limit) {
      if (limit <= 0) return 0;
      try {
        return await exec.prune(statements.prune, [queue.retainSeconds, limit]);
      } catch (error) {
        throw new Error(`prune ${queue.table}: ${errorMessage(error)}`, { cause: error });
      }
    },
    async nextDue() {
      // A definition written before the statement reads no due time, so a
      // worker in drain mode stops once idle, as it did.
      const statement = statements.nextDue;
      if (statement === undefined || statement.trim() === '') return undefined;
      try {
        const seconds = await exec.nextDue(statement);
        if (seconds === null || seconds === undefined) return undefined;
        const n = Number(seconds);
        return Number.isFinite(n) ? Math.max(0, n) : undefined;
      } catch (error) {
        throw new Error(`read when the next message of ${queue.table} is due: ${errorMessage(error)}`, { cause: error });
      }
    },
  };
}
