import type { RequestContext } from './operation.js';
import { HttpProblem, badRequest, gatewayTimeout, notImplemented, problemBody, serviceUnavailable } from './problem.js';
import { databaseError, type TableRequest } from './table-routes.js';
import { uuidValue } from './uuid.js';

/*
The handler of a generated router's batches (#819): the routes the loader
adds beside an update, a delete or a behavior's operation that declares
batch, which run that operation once for each id the request names.

A row runs by the operation's own handler (table-routes.ts,
behavior-routes.ts), handed the batch's transaction in place of the
repositories, in which the handler's own transaction is a savepoint. So a
row is held to all a request to the one-row route is held to: its row
rule, its table's @audience, its tenant, its version, the behaviors' core;
and it leaves the events that request would leave, which are reported once
the batch commits. No statement of a batch writes more than one row of the
operation's.

A row the operation refuses, with a status of 400 to 499, rolls the whole
batch back when onError is abort, the default, and the answer is the
refusal, details.batch naming the row; with continue it rolls its own
savepoint back, and the answer says how each row went, in the order asked.
Any other failure is the batch's, whatever onError says: what a server
could not do is no answer about a row.

A transaction holds the locks of the rows it wrote until it ends, so two
batches over the same rows in opposite orders each wait for the other
until the database ends one of them. The batch it ends runs again from its
start, having written nothing.
*/

/** What a batch runs: the operation, by name, the path parameter that names its row, and, for a behavior's operation, that a row needs a savepoint of its own. */
export interface BatchOperation {
  readonly operation: string;
  readonly key: string;
  /** The operation opens no transaction of its own, so the batch opens the row's savepoint. */
  readonly savepoint?: boolean;
}

/** A row of a batch's answer: the operation's result, or the problem it refused the row with. */
export interface BatchRow {
  readonly id: unknown;
  readonly ok: boolean;
  readonly value?: unknown;
  readonly problem?: BatchProblem;
}

/** Why a batch did not write a row: what the row's own request would have been answered with. */
export interface BatchProblem {
  readonly status: number;
  readonly title: string;
  readonly detail: string;
  readonly code?: string;
  readonly details?: unknown;
  readonly errors?: unknown;
}

/** A batch's answer: one row for each id, in the order asked. */
export interface BatchResult {
  readonly results: BatchRow[];
}

/** The repositories, or a transaction of them, whose own transaction is a savepoint. */
interface Transactional {
  transaction<T>(fn: (tx: object) => Promise<T>): Promise<T>;
}

/** How many times a batch runs that the database ends to break a deadlock, as many as the behaviors' core runs a command whose row keeps moving. */
const MAX_ATTEMPTS = 5;

/** The SQLSTATEs of a transaction the database ended that may be run again: serialization_failure and deadlock_detected. */
const RETRIED: ReadonlySet<string> = new Set(['40001', '40P01']);

/** Why the ORM's database runs no transaction, which orm.ts's repositories on D1 carry (D182). */
const NO_TRANSACTIONS = Symbol.for('superschematic.orm.noTransactions');

/** The refused row of a batch that aborts, thrown through its transaction so it rolls back. */
class RefusedRow extends Error {
  constructor(
    readonly problem: HttpProblem,
    readonly id: unknown,
    readonly index: number
  ) {
    super(problem.message, { cause: problem });
  }
}

/** The request's ids and what it does at a refused row, or the 400 of a request no row answers. */
function asked(ctx: RequestContext, request: TableRequest): { readonly ids: readonly unknown[]; readonly input: unknown; readonly abort: boolean } {
  const input = request.input as { readonly ids: readonly unknown[]; readonly input?: unknown; readonly onError?: unknown };
  const precondition = ctx.headers.get('if-match')?.trim();
  if (precondition && precondition !== '*') {
    throw badRequest('If-Match names the version of one row, and a batch writes several');
  }
  const seen = new Map<unknown, number>();
  input.ids.forEach((id, index) => {
    // Two spellings of one UUID name one row.
    const key = typeof id === 'string' ? (uuidValue(id) ?? id) : id;
    const first = seen.get(key);
    if (first !== undefined) {
      throw badRequest('Request body does not match the declared input', {
        details: { location: 'body', reason: 'validation failed' },
        extensions: { errors: { [`ids[${index}]`]: [{ validator: 'unique', message: `names the row ids[${first}] names` }] } },
      });
    }
    seen.set(key, index);
  });
  return { ids: input.ids, input: input.input, abort: input.onError !== 'continue' };
}

/** The request the operation's own route would decode for the row id names. */
function rowRequest(batch: BatchOperation, request: TableRequest, id: unknown, input: unknown): TableRequest {
  return { path: { ...request.path, [batch.key]: id }, query: {}, ...(input === undefined ? {} : { input }) };
}

/** Whether error is a row's: a refusal of what the request asked, and no failure of the server's. */
function refusesRow(error: unknown): error is HttpProblem {
  return error instanceof HttpProblem && error.status >= 400 && error.status < 500;
}

/** The problem of a refused row, as its own request's answer says it, without the members of a response. */
function problemOf(problem: HttpProblem, ctx: RequestContext): BatchProblem {
  const { title, status, detail, code, details, errors } = problemBody(problem, ctx.requestId);
  return {
    status,
    title,
    detail,
    ...(code !== undefined ? { code } : {}),
    ...(details !== undefined ? { details } : {}),
    ...(errors !== undefined ? { errors } : {}),
  };
}

/** The refused row's problem as the batch's: its status, code and words, and which row it is. */
function abortedBy(row: RefusedRow): HttpProblem {
  const { problem, id, index } = row;
  const details = problem.details;
  const members = details === undefined ? {} : details !== null && typeof details === 'object' && !Array.isArray(details) ? details : { details };
  return new HttpProblem(problem.status, problem.message, {
    ...(problem.code !== undefined ? { code: problem.code } : {}),
    details: { ...members, batch: { id, index } },
    ...(problem.extensions !== undefined ? { extensions: problem.extensions } : {}),
    ...(problem.headers !== undefined ? { headers: problem.headers } : {}),
    cause: problem,
  });
}

/** Waits a little, longer after each attempt, so two batches that met do not meet again. */
function pause(attempt: number): Promise<void> {
  return new Promise(resolve => setTimeout(resolve, Math.random() * 25 * 2 ** attempt));
}

/**
 * Runs run once for each id of the request, in the order asked, in one
 * transaction of orm (#819), and resolves to how each row went. run is the
 * operation's own handler over the repositories it is handed.
 */
export async function batchOperation(
  orm: object,
  batch: BatchOperation,
  ctx: RequestContext,
  request: TableRequest,
  run: (orm: object, row: TableRequest) => Promise<unknown>
): Promise<BatchResult> {
  const { ids, input, abort } = asked(ctx, request);
  const why = (orm as { readonly [NO_TRANSACTIONS]?: string })[NO_TRANSACTIONS];
  if (why !== undefined) throw notImplemented(`A batch runs in one transaction, and ${why}`);
  const one = (tx: object, row: TableRequest): Promise<unknown> => (batch.savepoint ? (tx as Transactional).transaction(inner => run(inner, row)) : run(tx, row));
  for (let attempt = 1; ; attempt++) {
    try {
      return await (orm as Transactional).transaction(async tx => {
        const results: BatchRow[] = [];
        for (const [index, id] of ids.entries()) {
          // The caller is gone or the operation's time is up: nothing is kept.
          if (ctx.signal.aborted) throw gatewayTimeout();
          try {
            const value = await one(tx, rowRequest(batch, request, id, input));
            results.push({ id, ok: true, value });
          } catch (error) {
            if (!refusesRow(error)) throw error;
            if (abort) throw new RefusedRow(error, id, index);
            results.push({ id, ok: false, problem: problemOf(error, ctx) });
          }
        }
        return { results };
      });
    } catch (error) {
      if (error instanceof RefusedRow) throw abortedBy(error);
      if (!RETRIED.has(databaseError(error)?.code ?? '')) throw error;
      if (attempt === MAX_ATTEMPTS) {
        throw serviceUnavailable(`${batch.operation}: other writes held the batch's rows each of the ${MAX_ATTEMPTS} times it ran, and nothing was written; it may be tried again`, {
          code: 'busy',
          cause: error,
        });
      }
      await pause(attempt);
    }
  }
}

/**
 * The check of a batch before its caller confirms it (D98): the request's
 * own refusals, then, for a batch that aborts, the check of each row the
 * operation has, the first refusal the batch's. One that continues is
 * refused for no row.
 */
export async function batchCheck(
  orm: object,
  batch: BatchOperation,
  ctx: RequestContext,
  request: TableRequest,
  check?: (orm: object, row: TableRequest) => Promise<void>
): Promise<void> {
  const { ids, input, abort } = asked(ctx, request);
  if (!abort || !check) return;
  for (const [index, id] of ids.entries()) {
    try {
      await check(orm, rowRequest(batch, request, id, input));
    } catch (error) {
      if (!refusesRow(error)) throw error;
      throw abortedBy(new RefusedRow(error, id, index));
    }
  }
}
