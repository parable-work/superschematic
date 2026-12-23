// The host loop over a store that answers at once, as
// superschematic-rules-handler's serve and run_due run it in Rust
// (runtime/engine/rust/rules-handler/src/serve.rs): each request in one
// transaction, its reads answered, its unit applied whole, run again from
// fresh state when a fence did not hold, up to the layout's maxAttempts
// times, then refused as busy. The runner runs what the change queue holds
// and the deadlines due, each a request of its own. A batch (#1317) runs
// an item at a time in the one transaction, each item's unit applied before
// the next reads, and an item refused rolls back the ones before it.
//
// A store's answer to a read may be the JSON text it holds (RawJson), which
// the loop splices into the module's input as it is, so a row's fields
// reach the handler as the store keeps them.

import type { Answer, BatchItem, Caller, Context, DueDeadline, HttpResponseJson, Policy, QueuedChange, QueuedEvent, Refusal, HandlerRequest, Step, StoreAnswer, StoreRead, Unit } from './contract.js';
import { encode, JSON_CODEC, RawJson, type Codec } from './json.js';
import { compute, FORMULAS_USE, pendingOf, refusedSources, settlingCaller, staleRows, type FormulaSettling } from './formulas.js';
import type { HandlerModule } from './wasm.js';

/** The HTTP status each refusal code answers with, the engine's. */
const STATUS: Record<string, number> = {
  invalid_argument: 400,
  forbidden: 403,
  not_found: 404,
  conflict: 409,
  incompatible_change: 409,
  vetoed: 409,
  precondition_failed: 412,
  invalid_schema: 422,
  invalid_instance: 422,
  behavior_error: 500,
  internal: 500,
  busy: 503,
};

/** A refusal of a code, as the core's Refusal::new makes it (an internal one of the class Error). */
export function refusalOf(code: string, message: string): Refusal {
  return { code, status: STATUS[code] ?? 500, class: code === 'internal' ? 'Error' : 'EngineError', message };
}

/** A refusal a store or the host loop throws: a unit that cannot apply as it stands, or a store that failed. */
export class RefusalError extends Error {
  readonly refusal: Refusal;

  constructor(refusal: Refusal) {
    super(refusal.message);
    this.name = 'RefusalError';
    this.refusal = refusal;
  }
}

/**
 * What a store does for a host that drives the handler in one process,
 * the handler's Store trait: each request in one transaction, which holds
 * the store's one writer from its start. Every method answers at once.
 * A failure is a RefusalError: busy for a writer it waited on too long,
 * internal for any other.
 */
export interface Store {
  /** The active namespace this store reads and writes; defaults to "default". */
  namespace?(): string;
  /** Selects the active namespace for subsequent reads, writes, and queue queries. */
  setNamespace?(namespace: string): void;
  /** Every namespace holding state in this store, for draining queues across namespaces. */
  namespaces?(): string[];
  /** The deadlines due at a time, earliest first: what the runner runs. */
  due(now: number): DueDeadline[];
  /** The change queue's messages, first in first out. */
  queued(): QueuedChange[];
  /** The event queue's messages after a number, in the order written. */
  events(after: number): QueuedEvent[];
  /** Begins the request's transaction. */
  begin(): void;
  /** Commits it. */
  commit(): void;
  /** Rolls it back; nothing when none is open. */
  rollback(): void;
  /** Answers one read in the transaction: the answer, or its JSON text. */
  read(read: StoreRead): StoreAnswer | RawJson;
  /**
   * Applies a unit in the transaction: true when every write applied,
   * false, with none applied, when a fence did not hold (a row moved), and
   * a thrown RefusalError, with none applied, when the unit cannot apply as
   * it stands (a row of the id exists).
   */
  apply(unit: Unit): boolean;
  /** True for a store that applies one unit a request (AsyncStore.oneUnit); a store that holds a transaction open leaves it out. */
  readonly oneUnit?: boolean;
}

/**
 * An asynchronous store for backends whose reads and writes return Promises
 * (Postgres, Cloudflare D1, Workers, browsers). Every synchronous Store also
 * satisfies AsyncStore.
 */
export interface AsyncStore {
  /** The active namespace this store reads and writes; defaults to "default". */
  namespace?(): string | Promise<string>;
  /** Selects the active namespace for subsequent reads, writes, and queue queries. */
  setNamespace?(namespace: string): void | Promise<void>;
  /** Every namespace holding state in this store, for draining queues across namespaces. */
  namespaces?(): string[] | Promise<string[]>;
  /** The deadlines due at a time, earliest first: what the runner runs. */
  due(now: number): DueDeadline[] | Promise<DueDeadline[]>;
  /** The change queue's messages, first in first out. */
  queued(): QueuedChange[] | Promise<QueuedChange[]>;
  /** The event queue's messages after a number, in the order written. */
  events(after: number): QueuedEvent[] | Promise<QueuedEvent[]>;
  /** Begins the request's transaction. */
  begin(): void | Promise<void>;
  /** Commits it. */
  commit(): void | Promise<void>;
  /** Rolls it back; nothing when none is open. */
  rollback(): void | Promise<void>;
  /** Answers one read in the transaction: the answer, or its JSON text. */
  read(read: StoreRead): StoreAnswer | RawJson | Promise<StoreAnswer | RawJson>;
  /** Applies a unit in the transaction: true when applied, false when a fence moved. */
  apply(unit: Unit): boolean | Promise<boolean>;
  /**
   * True for a store that applies one unit a request and holds no
   * transaction open from a request's reads to its writes (Cloudflare D1).
   * A batch (#1317) runs whole on it, as one unit, and is refused when an
   * item reads what an item before it wrote; on any other store its items
   * run one at a time in the request's transaction.
   */
  readonly oneUnit?: boolean;
}

/** What a request came to: its answer or its refusal, and, when asked for, the HTTP response the handler wrote it as. */
export type Outcome =
  | { readonly ok: true; readonly response: unknown; readonly http?: HttpResponseJson }
  | { readonly ok: false; readonly refusal: Refusal; readonly http?: HttpResponseJson };

/** What a run of a request takes beside it. */
export interface ServeOptions {
  /** The access policy the handler asks; "allowAll" unless given. */
  readonly policy?: Policy;
  /** How the module's documents are read and written; JSON's unless given. */
  readonly codec?: Codec;
  /** A routed request's answer and id, for the HTTP response the handler writes. */
  readonly respond?: { readonly answer: Answer; readonly requestId: string };
  /**
   * The host's formula evaluator (#1314). With it a define takes a
   * Formulas field that gives its source, and a request that leaves a row
   * with a stale formula settles the row's sources in its own transaction.
   * Without it the handler refuses such a define.
   */
  readonly formulas?: FormulaSettling;
}

// A run whose unit's fence did not hold.
const MOVED = Symbol('moved');

// A run whose unit applied: what it came to, and the unit.
interface Attempt {
  readonly outcome: Outcome;
  readonly unit: Unit;
}

// headOf is the module's input for a request, up to its answers. A host
// with an evaluator says so with "sources": the sources of a define's
// document its evaluator refuses, and none for any other request.
function headOf(request: HandlerRequest, context: Context, options: ServeOptions, codec: Codec, respond: ServeOptions['respond']): string {
  const sources = options.formulas === undefined ? undefined : request.kind === 'define' ? refusedSources(options.formulas.evaluator, request.document) : {};
  return (
    `{"request":${encode(request, codec)},"context":${encode(context, codec)},"policy":${encode(options.policy ?? 'allowAll', codec)}` +
    (sources === undefined ? '' : `,"sources":${encode(sources, codec)}`) +
    (respond === undefined ? '' : `,"respond":${encode(respond, codec)}`)
  );
}

// The requests that settle a row's formulas: its pending, as the caller
// that settles, and the settle of what was computed.
function pendingRequest(row: { type: string; id: string }): HandlerRequest {
  return { kind: 'operation', type: row.type, id: row.id, use: FORMULAS_USE, operation: 'pending', params: {} };
}

function settleRequest(row: { type: string; id: string }, basis: string, computed: { values: unknown; errors: unknown }): HandlerRequest {
  return { kind: 'operation', type: row.type, id: row.id, use: FORMULAS_USE, operation: 'settle', params: { basis, values: computed.values, errors: computed.errors } };
}

// rowOf is the row a create or an update answers with: the one of the
// request's type its unit wrote. None for any other request.
function rowOf(request: HandlerRequest, unit: Unit): { type: string; id: string } | undefined {
  if (request.kind === 'update') return { type: request.type, id: request.id };
  if (request.kind !== 'create') return undefined;
  const written = unit.writes.find(write => write.write === 'insert' && write.type === request.type);
  return written === undefined || written.write !== 'insert' ? undefined : { type: written.type, id: written.id };
}

// settleFormulas settles, in the store's transaction, the sources of each
// row the attempt's unit left with a stale formula (#1314): the row's
// pending, read as the settling caller, its sources computed by the
// evaluator, and the settle of them. A create or an update then answers
// with the row as the settle left it. A pending or a settle the handler
// refuses leaves the row stale, as a host with no evaluator would: the
// write stands, and a later settle computes it. MOVED when a fence did not
// hold, which runs the request again.
function settleFormulas(handler: HandlerModule, store: Store, attempt: Attempt, request: HandlerRequest, context: Context, options: ServeOptions, maxReadRounds: number, codec: Codec): Outcome | typeof MOVED {
  const formulas = options.formulas;
  const rows = formulas === undefined || !attempt.outcome.ok ? [] : staleRows(attempt.unit);
  if (formulas === undefined || rows.length === 0) return attempt.outcome;
  const as = (caller: Caller): Context => ({ caller, now: context.now, ...(context.namespace === undefined ? {} : { namespace: context.namespace }), ...formulas.fresh() });
  const run = (asked: HandlerRequest, asContext: Context, respond: ServeOptions['respond']): Attempt | typeof MOVED =>
    attemptOnce(handler, store, asked, headOf(asked, asContext, options, codec, respond), maxReadRounds, codec);
  // Who settles each type's rows: the settling caller with the permission
  // the type's config names, read from its describe once a request.
  const callers = new Map<string, Caller | undefined>();
  let settled = false;
  for (const row of rows) {
    if (!callers.has(row.type)) {
      const described = run({ kind: 'describe', type: row.type }, as(formulas.caller), undefined);
      if (described === MOVED) return MOVED;
      callers.set(row.type, described.outcome.ok ? settlingCaller(formulas.caller, described.outcome.response) : undefined);
    }
    const caller = callers.get(row.type);
    if (caller === undefined) continue;
    const pending = run(pendingRequest(row), as(caller), undefined);
    if (pending === MOVED) return MOVED;
    const listed = pending.outcome.ok ? pendingOf(pending.outcome.response) : undefined;
    const computed = listed === undefined ? undefined : compute(formulas.evaluator, listed.items);
    if (listed === undefined || computed === undefined) continue;
    const settle = run(settleRequest(row, listed.basis, computed), as(caller), undefined);
    if (settle === MOVED) return MOVED;
    settled ||= settle.outcome.ok;
  }
  const answered = settled ? rowOf(request, attempt.unit) : undefined;
  if (answered === undefined) return attempt.outcome;
  const again = run({ kind: 'get', type: answered.type, id: answered.id }, context, options.respond);
  if (again === MOVED) return MOVED;
  return again.outcome.ok ? again.outcome : attempt.outcome;
}

async function settleFormulasAsync(handler: HandlerModule, store: AsyncStore, attempt: Attempt, request: HandlerRequest, context: Context, options: ServeOptions, maxReadRounds: number, codec: Codec): Promise<Outcome | typeof MOVED> {
  const formulas = options.formulas;
  const rows = formulas === undefined || !attempt.outcome.ok ? [] : staleRows(attempt.unit);
  if (formulas === undefined || rows.length === 0) return attempt.outcome;
  const as = (caller: Caller): Context => ({ caller, now: context.now, ...(context.namespace === undefined ? {} : { namespace: context.namespace }), ...formulas.fresh() });
  const run = (asked: HandlerRequest, asContext: Context, respond: ServeOptions['respond']): Promise<Attempt | typeof MOVED> =>
    attemptOnceAsync(handler, store, asked, headOf(asked, asContext, options, codec, respond), maxReadRounds, codec);
  // Who settles each type's rows: the settling caller with the permission
  // the type's config names, read from its describe once a request.
  const callers = new Map<string, Caller | undefined>();
  let settled = false;
  for (const row of rows) {
    if (!callers.has(row.type)) {
      const described = await run({ kind: 'describe', type: row.type }, as(formulas.caller), undefined);
      if (described === MOVED) return MOVED;
      callers.set(row.type, described.outcome.ok ? settlingCaller(formulas.caller, described.outcome.response) : undefined);
    }
    const caller = callers.get(row.type);
    if (caller === undefined) continue;
    const pending = await run(pendingRequest(row), as(caller), undefined);
    if (pending === MOVED) return MOVED;
    const listed = pending.outcome.ok ? pendingOf(pending.outcome.response) : undefined;
    const computed = listed === undefined ? undefined : compute(formulas.evaluator, listed.items);
    if (listed === undefined || computed === undefined) continue;
    const settle = await run(settleRequest(row, listed.basis, computed), as(caller), undefined);
    if (settle === MOVED) return MOVED;
    settled ||= settle.outcome.ok;
  }
  const answered = settled ? rowOf(request, attempt.unit) : undefined;
  if (answered === undefined) return attempt.outcome;
  const again = await run({ kind: 'get', type: answered.type, id: answered.id }, context, options.respond);
  if (again === MOVED) return MOVED;
  return again.outcome.ok ? again.outcome : attempt.outcome;
}

// A batch (#1317) a host runs an item at a time: one of two items or more,
// on a store that holds the request's transaction open.
type Batch = Extract<HandlerRequest, { kind: 'batch' }>;

function batchOf(request: HandlerRequest, store: { readonly oneUnit?: boolean }): Batch | undefined {
  return request.kind === 'batch' && store.oneUnit !== true && request.items.length > 1 && (request.offset ?? 0) === 0 && request.total === undefined ? request : undefined;
}

// itemOf is one item of a batch as the batch of one the handler runs: it
// says where the item stands, so the handler draws the item's own id and
// names it in a refusal.
function itemOf(batch: Batch, offset: number): HandlerRequest {
  return { kind: 'batch', items: [batch.items[offset] as BatchItem], offset, total: batch.items.length };
}

// A batch an item refused: the refusal, which takes back what the items
// before it wrote.
interface Undone {
  readonly undone: Outcome;
}

function isUndone(tried: Outcome | typeof MOVED | Undone): tried is Undone {
  return tried !== MOVED && 'undone' in tried;
}

// attemptBatch runs a batch's items one at a time in the store's
// transaction, each one's unit applied before the next reads, so an item
// reads what the ones before it wrote. The formulas the items left stale
// settle once, after the last, and a create or an update whose row had one
// answers with the row as the settle left it.
function attemptBatch(handler: HandlerModule, store: Store, batch: Batch, context: Context, options: ServeOptions, maxReadRounds: number, codec: Codec): Outcome | typeof MOVED | Undone {
  const results: unknown[] = [];
  const rows: ({ type: string; id: string } | undefined)[] = [];
  const unit: Unit = { writes: [] };
  for (const [offset, item] of batch.items.entries()) {
    const one = itemOf(batch, offset);
    const attempt = attemptOnce(handler, store, one, headOf(one, context, options, codec, undefined), maxReadRounds, codec);
    if (attempt === MOVED) return MOVED;
    if (!attempt.outcome.ok) return { undone: attempt.outcome };
    results.push(...(attempt.outcome.response as { results: unknown[] }).results);
    rows.push(rowOf(item, attempt.unit));
    unit.writes.push(...attempt.unit.writes);
  }
  const whole: Attempt = { outcome: { ok: true, response: { results } }, unit };
  if (options.formulas === undefined || staleRows(unit).length === 0) return whole.outcome;
  if (settleFormulas(handler, store, whole, batch, context, options, maxReadRounds, codec) === MOVED) return MOVED;
  for (const [index, row] of rows.entries()) {
    if (row === undefined) continue;
    const asked: HandlerRequest = { kind: 'get', type: row.type, id: row.id };
    const again = attemptOnce(handler, store, asked, headOf(asked, context, options, codec, undefined), maxReadRounds, codec);
    if (again === MOVED) return MOVED;
    if (again.outcome.ok) results[index] = again.outcome.response;
  }
  return whole.outcome;
}

async function attemptBatchAsync(handler: HandlerModule, store: AsyncStore, batch: Batch, context: Context, options: ServeOptions, maxReadRounds: number, codec: Codec): Promise<Outcome | typeof MOVED | Undone> {
  const results: unknown[] = [];
  const rows: ({ type: string; id: string } | undefined)[] = [];
  const unit: Unit = { writes: [] };
  for (const [offset, item] of batch.items.entries()) {
    const one = itemOf(batch, offset);
    const attempt = await attemptOnceAsync(handler, store, one, headOf(one, context, options, codec, undefined), maxReadRounds, codec);
    if (attempt === MOVED) return MOVED;
    if (!attempt.outcome.ok) return { undone: attempt.outcome };
    results.push(...(attempt.outcome.response as { results: unknown[] }).results);
    rows.push(rowOf(item, attempt.unit));
    unit.writes.push(...attempt.unit.writes);
  }
  const whole: Attempt = { outcome: { ok: true, response: { results } }, unit };
  if (options.formulas === undefined || staleRows(unit).length === 0) return whole.outcome;
  if ((await settleFormulasAsync(handler, store, whole, batch, context, options, maxReadRounds, codec)) === MOVED) return MOVED;
  for (const [index, row] of rows.entries()) {
    if (row === undefined) continue;
    const asked: HandlerRequest = { kind: 'get', type: row.type, id: row.id };
    const again = await attemptOnceAsync(handler, store, asked, headOf(asked, context, options, codec, undefined), maxReadRounds, codec);
    if (again === MOVED) return MOVED;
    if (again.outcome.ok) results[index] = again.outcome.response;
  }
  return whole.outcome;
}

/**
 * Runs one request to its outcome over a store, in a transaction of its
 * own: committed when its unit applies (a refused request's unit, a
 * deadline's spend, among them), rolled back otherwise.
 */
export function serve(handler: HandlerModule, store: Store, request: HandlerRequest, context: Context, options: ServeOptions = {}): Outcome {
  const codec = options.codec ?? JSON_CODEC;
  const { maxAttempts, maxReadRounds } = handler.layout();
  store.setNamespace?.(context.namespace ?? 'default');
  const head = headOf(request, context, options, codec, options.respond);
  const batch = batchOf(request, store);
  try {
    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      store.begin();
      let outcome: Outcome | typeof MOVED | Undone;
      try {
        if (batch !== undefined) {
          outcome = attemptBatch(handler, store, batch, context, options, maxReadRounds, codec);
        } else {
          const attempt = attemptOnce(handler, store, request, head, maxReadRounds, codec);
          outcome = attempt === MOVED ? MOVED : settleFormulas(handler, store, attempt, request, context, options, maxReadRounds, codec);
        }
      } catch (error) {
        store.rollback();
        throw error;
      }
      if (outcome === MOVED) {
        store.rollback();
        continue;
      }
      if (isUndone(outcome)) {
        store.rollback();
        return outcome.undone;
      }
      store.commit();
      return outcome;
    }
  } catch (error) {
    // A store's refusal (a row of the id exists, a busy writer, a failed
    // statement) is the request's.
    if (error instanceof RefusalError) {
      return { ok: false, refusal: error.refusal };
    }
    throw error;
  }
  return {
    ok: false,
    refusal: refusalOf('busy', `${request.kind}: the rows kept moving while the request ran; it ran ${maxAttempts} times and nothing was written, so it may be tried again`),
  };
}

// attemptOnce runs a request once in the store's transaction: its outcome
// and its unit when the unit applied, MOVED when a fence did not hold.
function attemptOnce(handler: HandlerModule, store: Store, request: HandlerRequest, head: string, maxReadRounds: number, codec: Codec): Attempt | typeof MOVED {
  const answers: string[] = [];
  for (let round = 0; round < maxReadRounds; round++) {
    const step = codec.parse(handler.call('run', `${head},"answers":{"reads":[${answers.join(',')}]}}`)) as Step;
    if ('read' in step) {
      for (const read of step.read) {
        answers.push(`[${encode(read, codec)},${encode(store.read(read), codec)}]`);
      }
      continue;
    }
    const done = step.done;
    if (done.unit.writes.length > 0 && !store.apply(done.unit)) {
      return MOVED;
    }
    const http = done.http === undefined ? {} : { http: done.http };
    return { outcome: 'refused' in done ? { ok: false, refusal: done.refused, ...http } : { ok: true, response: done.response, ...http }, unit: done.unit };
  }
  throw new RefusalError(refusalOf('internal', `${request.kind}: the request still asked for reads after ${maxReadRounds} rounds`));
}

/** One change or deadline the runner ran, and what it came to. */
export interface Ran {
  readonly request: HandlerRequest;
  readonly outcome: Outcome;
}

/** A request's id and a fresh version 4 UUID, for each request the runner runs. */
export type Fresh = () => { request: string; id: string };

/**
 * Runs what the change queue holds, first in first out and at most the
 * layout's changesInTurn at a time, then the deadlines due at now, earliest
 * first, then the changes still there and the ones those queued, and on,
 * until neither holds any or the layout's maxRuns have run: each a
 * request of its own as caller, at now.
 */
export function runDue(handler: HandlerModule, store: Store, now: number, caller: Caller, fresh: Fresh, options: ServeOptions = {}): Ran[] {
  const { maxRuns, changesInTurn } = handler.layout();
  const ran: Ran[] = [];
  const namespace = store.namespace?.() ?? 'default';
  const context = (): Context => ({ caller, now, namespace, ...fresh() });
  for (;;) {
    let progressed = false;
    let changes = 0;
    for (;;) {
      const first = store.queued()[0];
      if (first === undefined) {
        break;
      }
      if (ran.length >= maxRuns) {
        return ran;
      }
      if (changes === changesInTurn) {
        break;
      }
      changes += 1;
      const request: HandlerRequest = { kind: 'change', type: first.type, id: first.id, change: first.change, seq: first.seq };
      ran.push({ request, outcome: serve(handler, store, request, context(), options) });
      progressed = true;
    }
    for (const due of store.due(now)) {
      if (ran.length >= maxRuns) {
        return ran;
      }
      const request: HandlerRequest = { kind: 'deadline', type: due.type, id: due.id, use: due.useId, name: due.name, at: due.at, payload: due.payload };
      ran.push({ request, outcome: serve(handler, store, request, context(), options) });
      progressed = true;
    }
    if (!progressed || store.queued().length === 0) {
      return ran;
    }
  }
}

/**
 * Runs one request to its outcome over an asynchronous store, in a transaction
 * of its own: committed when its unit applies, rolled back otherwise.
 */
export async function serveAsync(
  handler: HandlerModule,
  store: AsyncStore,
  request: HandlerRequest,
  context: Context,
  options: ServeOptions = {},
): Promise<Outcome> {
  const codec = options.codec ?? JSON_CODEC;
  const { maxAttempts, maxReadRounds } = handler.layout();
  await store.setNamespace?.(context.namespace ?? 'default');
  const head = headOf(request, context, options, codec, options.respond);
  const batch = batchOf(request, store);
  try {
    for (let attempt = 0; attempt < maxAttempts; attempt++) {
      await store.begin();
      let outcome: Outcome | typeof MOVED | Undone;
      try {
        if (batch !== undefined) {
          outcome = await attemptBatchAsync(handler, store, batch, context, options, maxReadRounds, codec);
        } else {
          const attempt = await attemptOnceAsync(handler, store, request, head, maxReadRounds, codec);
          outcome = attempt === MOVED ? MOVED : await settleFormulasAsync(handler, store, attempt, request, context, options, maxReadRounds, codec);
        }
      } catch (error) {
        await store.rollback();
        throw error;
      }
      if (outcome === MOVED) {
        await store.rollback();
        continue;
      }
      if (isUndone(outcome)) {
        await store.rollback();
        return outcome.undone;
      }
      await store.commit();
      return outcome;
    }
  } catch (error) {
    if (error instanceof RefusalError) {
      return { ok: false, refusal: error.refusal };
    }
    throw error;
  }
  return {
    ok: false,
    refusal: refusalOf('busy', `${request.kind}: the rows kept moving while the request ran; it ran ${maxAttempts} times and nothing was written, so it may be tried again`),
  };
}

async function attemptOnceAsync(
  handler: HandlerModule,
  store: AsyncStore,
  request: HandlerRequest,
  head: string,
  maxReadRounds: number,
  codec: Codec,
): Promise<Attempt | typeof MOVED> {
  const answers: string[] = [];
  for (let round = 0; round < maxReadRounds; round++) {
    const step = codec.parse(handler.call('run', `${head},"answers":{"reads":[${answers.join(',')}]}}`)) as Step;
    if ('read' in step) {
      for (const read of step.read) {
        const answer = await store.read(read);
        answers.push(`[${encode(read, codec)},${encode(answer, codec)}]`);
      }
      continue;
    }
    const done = step.done;
    if (done.unit.writes.length > 0 && !(await store.apply(done.unit))) {
      return MOVED;
    }
    const http = done.http === undefined ? {} : { http: done.http };
    return { outcome: 'refused' in done ? { ok: false, refusal: done.refused, ...http } : { ok: true, response: done.response, ...http }, unit: done.unit };
  }
  throw new RefusalError(refusalOf('internal', `${request.kind}: the request still asked for reads after ${maxReadRounds} rounds`));
}

/**
 * Runs what the change queue holds and the deadlines due at now over an
 * asynchronous store, as runDue does.
 */
export async function runDueAsync(
  handler: HandlerModule,
  store: AsyncStore,
  now: number,
  caller: Caller,
  fresh: Fresh,
  options: ServeOptions = {},
): Promise<Ran[]> {
  const { maxRuns, changesInTurn } = handler.layout();
  const ran: Ran[] = [];
  const namespace = (await store.namespace?.()) ?? 'default';
  const context = (): Context => ({ caller, now, namespace, ...fresh() });
  for (;;) {
    let progressed = false;
    let changes = 0;
    for (;;) {
      const queued = await store.queued();
      const first = queued[0];
      if (first === undefined) {
        break;
      }
      if (ran.length >= maxRuns) {
        return ran;
      }
      if (changes === changesInTurn) {
        break;
      }
      changes += 1;
      const request: HandlerRequest = { kind: 'change', type: first.type, id: first.id, change: first.change, seq: first.seq };
      ran.push({ request, outcome: await serveAsync(handler, store, request, context(), options) });
      progressed = true;
    }
    for (const due of await store.due(now)) {
      if (ran.length >= maxRuns) {
        return ran;
      }
      const request: HandlerRequest = { kind: 'deadline', type: due.type, id: due.id, use: due.useId, name: due.name, at: due.at, payload: due.payload };
      ran.push({ request, outcome: await serveAsync(handler, store, request, context(), options) });
      progressed = true;
    }
    if (!progressed || (await store.queued()).length === 0) {
      return ran;
    }
  }
}
