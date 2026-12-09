import type { BehaviorCaller } from './behavior-routes.js';
import type { Logger } from './logger.js';
import type { Queue } from './queue-core.js';
import type { EventRun } from './rules.js';
import { restoreWorkerTenantContext, withTenant } from './tenancy.js';
import { uuidFromDb } from './uuid.js';
import type { WorkerQueue } from './worker.js';

/*
The dispatcher of a behavior worker's event sinks (#1096). A table whose
behaviors emit events keeps them in an event queue (D104). A schema may bind
an event kind to sinks, as data: an operation of the schema, or a named sink
the host registers. An API's generated package holds what the sinks resolve
to as descriptors (event-sinks.ts), and this module runs them, so a worker
needs the descriptors and the database's repositories and no handler written
for the schema.

One event is one transaction. It first spends the worker's claim of the
event's message (the repository's runEvent), then runs the event's sinks in
the descriptors' order, its operations and then its host sinks, and commits.
Anything that throws rolls all of it back, and the worker fails the message,
which the queue retries after its backoff and marks dead once its retries
are spent, as it does for any handler.

An operation sink runs through the table's repository, which runs it through
the behaviors' core as the worker: the descriptors' caller, the worker's
subject holding the permissions its schema lists. The core checks the
operation's permission and its guards against that caller, and the
repository holds the row to the caller's tenant. Nothing is skipped: a
refusal is the event's failure.

A host sink is called inside the transaction and before it commits. The call
is no part of the database's atomicity, so delivery is at least once: a
commit that fails after the host returned, or a worker that dies in between,
delivers the event again. Each delivery carries the event's id, the same on
every delivery, for the host to tell a repeat by. A host sink no handler is
registered for fails the event, by name.

A message that carries a tenant runs in that tenant (#923), as a queue
worker restores a claimed message's.

It imports nothing from pg or the repositories: it takes them as values.
*/

/** Where a sink's parameter takes its value from: a member of the event, a field of its payload, or a constant the schema writes. */
export type EventSinkSource =
  | { readonly from: 'key' | 'at' | 'id' }
  | { readonly from: 'payload'; readonly field: string; readonly optional?: boolean }
  | { readonly constant: string | number | boolean };

/** An operation sink: the operation, where the repositories hold it, and where its key and parameters come from. */
export interface OperationEventSink {
  readonly target: 'operation';
  /** The operation in the schema, its set and its name (ProblemActions.schedulesReportRun), for a message. */
  readonly name: string;
  /** The member of the repositories that holds the operation's table (problem). */
  readonly repository: string;
  /** The member of that repository that holds the use's operations (schedules). */
  readonly member: string;
  /** The operation's name in its behavior's declaration (reportRun). */
  readonly operation: string;
  /** Where the row's key comes from; absent for an operation of the table as a whole. */
  readonly key?: EventSinkSource;
  /** Where each parameter comes from, by name. */
  readonly params: Readonly<Record<string, EventSinkSource>>;
}

/** A host sink: its name, the type of its payload in the schema, and where each field comes from. */
export interface HostEventSink<Name extends string = string> {
  readonly target: 'host';
  readonly sink: Name;
  readonly payloadType: string;
  readonly payload: Readonly<Record<string, EventSinkSource>>;
}

/** A sink of an event. */
export type EventSinkTarget = OperationEventSink | HostEventSink;

/** The sinks of one event kind of one use, in the order they run: its operations, then its host sinks. */
export interface EventSinkBinding {
  readonly use: string;
  readonly kind: string;
  readonly sinks: readonly EventSinkTarget[];
}

/** A behavior worker's sinks, as its API's package generates them. */
export interface EventSinkDescriptors {
  /** The worker's class and its table. */
  readonly worker: string;
  readonly table: string;
  /** The member of the repositories that holds the table, whose runEvent spends an event's claim. */
  readonly repository: string;
  /** The table's key is a UUID: a sink is given it in its wire form. */
  readonly keyUuid?: boolean;
  /** Who the worker is to the behaviors' core: its subject and the permissions its schema lists. */
  readonly caller: BehaviorCaller;
  readonly events: readonly EventSinkBinding[];
}

/** An event as a worker claimed it from its table's event queue. */
export interface SinkEvent {
  /** The event's id: its message's, the same on every delivery. */
  readonly id: string;
  /** Which attempt this is, from 1. */
  readonly attempt?: number | undefined;
  /** The tenant the event's row belongs to, on a tenant-scoped table. */
  readonly tenantId?: string | undefined;
  readonly message: {
    readonly rowKey: unknown;
    readonly useId: string;
    readonly kind: string;
    readonly at: number | string;
    readonly payload?: unknown;
  };
}

/** What a host sink is handed. */
export interface EventSinkDelivery<Name extends string = string, Payload = unknown> {
  readonly sink: Name;
  /** The event's id, the same on every delivery of it: what a host tells a repeat by. */
  readonly eventId: string;
  readonly worker: string;
  readonly table: string;
  readonly use: string;
  readonly kind: string;
  /** The row's key, a UUID in its wire form. */
  readonly key: unknown;
  /** When the command that emitted the event ran, in epoch milliseconds. */
  readonly at: number;
  readonly attempt?: number;
  readonly tenantId?: string;
  /** The payload the schema declares for the sink, built from the event. */
  readonly payload: Payload;
  /** Aborts when the worker stops and its grace is over. */
  readonly signal?: AbortSignal;
}

/**
 * What a host supplies to take its sinks' events: Sinks is the payload type
 * of each sink by name, which an API's package generates. dispatch resolves
 * once the host has taken the event, and rejects to fail it. A dispatcher
 * that knows no handler for delivery.sink rejects with UnknownEventSinkError.
 */
export interface EventSinkDispatcher<Sinks extends object = Record<string, unknown>> {
  dispatch<Name extends keyof Sinks & string>(delivery: EventSinkDelivery<Name, Sinks[Name]>): Promise<void>;
}

/** A handler per host sink, by name. */
export type EventSinkHandlers<Sinks extends object> = {
  readonly [Name in keyof Sinks & string]: (delivery: EventSinkDelivery<Name, Sinks[Name]>) => Promise<void> | void;
};

/** An event a sink could not take, which fails its message. */
export class EventSinkError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'EventSinkError';
  }
}

/** A host sink the host registered no handler for. */
export class UnknownEventSinkError extends EventSinkError {
  readonly sink: string;
  constructor(sink: string, where: string) {
    super(`${where}: no handler is registered for the host sink ${JSON.stringify(sink)} (#1096)`);
    this.name = 'UnknownEventSinkError';
    this.sink = sink;
  }
}

/** A dispatcher over a handler per sink: one with no handler is UnknownEventSinkError. */
export function eventSinkDispatcher<Sinks extends object>(handlers: EventSinkHandlers<Sinks>): EventSinkDispatcher<Sinks> {
  return {
    async dispatch(delivery) {
      const handler = Object.hasOwn(handlers, delivery.sink) ? (handlers as Readonly<Record<string, unknown>>)[delivery.sink] : undefined;
      if (typeof handler !== 'function') {
        throw new UnknownEventSinkError(delivery.sink, `behavior worker ${delivery.worker}: event ${delivery.kind} of ${delivery.use} on ${delivery.table}`);
      }
      await (handler as (delivery: unknown) => Promise<void> | void)(delivery);
    },
  };
}

/** How dispatchEventSinks runs an event's sinks. */
export interface EventSinkOptions {
  /** The host's dispatcher, which a host sink is handed to; without one an event with a host sink fails. */
  readonly dispatcher?: EventSinkDispatcher<never> | EventSinkDispatcher;
  readonly signal?: AbortSignal;
}

/** The sinks the descriptors bind the event kind of the use to, or undefined. */
export function eventSinksOf(descriptors: EventSinkDescriptors, useId: string, kind: string): EventSinkBinding | undefined {
  return descriptors.events.find(binding => binding.use === useId && binding.kind === kind);
}

type Values = Record<string, unknown>;
type Operation = (...args: unknown[]) => Promise<unknown>;

/**
 * Runs the sinks of an event in tx, a transaction of the repositories: each
 * operation through its repository as the descriptors' caller, then each
 * host sink through options.dispatcher. It throws for an event the
 * descriptors bind no sink to, for an operation the repositories do not
 * hold, for a host sink with no dispatcher or no handler, and whatever a
 * sink throws; the caller's transaction then rolls back.
 */
export async function dispatchEventSinks(descriptors: EventSinkDescriptors, tx: object, event: SinkEvent, options: EventSinkOptions = {}): Promise<void> {
  const { useId, kind } = event.message;
  const where = `behavior worker ${descriptors.worker}: event ${kind} of ${useId} on ${descriptors.table}`;
  const binding = eventSinksOf(descriptors, useId, kind);
  if (!binding || binding.sinks.length === 0) {
    throw new EventSinkError(`${where}: no sink is bound to it (#1096)`);
  }
  const key = eventKey(descriptors, event, where);
  const at = Number(event.message.at);
  const read = (source: EventSinkSource, name: string): unknown => {
    if ('constant' in source) return source.constant;
    switch (source.from) {
      case 'key':
        return key;
      case 'at':
        return at;
      case 'id':
        return event.id;
    }
    const payload = event.message.payload;
    const value = payload !== null && typeof payload === 'object' && Object.hasOwn(payload, source.field) ? (payload as Values)[source.field] : undefined;
    if (value === undefined || value === null) {
      if (source.optional) return undefined;
      throw new EventSinkError(`${where}: its payload has no ${source.field}, which ${name} takes (#1096)`);
    }
    return value;
  };
  const collect = (sources: Readonly<Record<string, EventSinkSource>>): Values => {
    const out: Values = {};
    for (const [name, source] of Object.entries(sources)) {
      const value = read(source, name);
      if (value !== undefined) out[name] = value;
    }
    return out;
  };
  for (const sink of binding.sinks) {
    if (sink.target === 'operation') {
      const repository = (tx as Readonly<Record<string, unknown>>)[sink.repository] as Readonly<Record<string, unknown>> | undefined;
      const use = repository?.[sink.member] as Readonly<Record<string, unknown>> | undefined;
      const operation = use?.[sink.operation];
      if (typeof operation !== 'function') {
        throw new EventSinkError(`${where}: the repositories hold no ${sink.repository}.${sink.member}.${sink.operation}, which ${sink.name} runs; rebuild the database's types (#1096)`);
      }
      const params = collect(sink.params);
      const callOptions = { caller: descriptors.caller };
      if (sink.key) {
        await (operation as Operation).call(use, read(sink.key, 'the key'), params, callOptions);
      } else {
        await (operation as Operation).call(use, params, callOptions);
      }
      continue;
    }
    if (!options.dispatcher) {
      throw new UnknownEventSinkError(sink.sink, where);
    }
    const delivery: EventSinkDelivery = {
      sink: sink.sink,
      eventId: event.id,
      worker: descriptors.worker,
      table: descriptors.table,
      use: useId,
      kind,
      key,
      at,
      ...(event.attempt !== undefined ? { attempt: event.attempt } : {}),
      ...(event.tenantId !== undefined && event.tenantId !== '' ? { tenantId: event.tenantId } : {}),
      payload: collect(sink.payload),
      ...(options.signal ? { signal: options.signal } : {}),
    };
    await (options.dispatcher as EventSinkDispatcher).dispatch(delivery);
  }
}

/** The event's row's key as a sink takes it: a UUID in its wire form. */
function eventKey(descriptors: EventSinkDescriptors, event: SinkEvent, where: string): unknown {
  const key = event.message.rowKey;
  if (!descriptors.keyUuid) return key;
  try {
    return uuidFromDb(key);
  } catch (error) {
    throw new EventSinkError(`${where}: its row key is no UUID: ${(error as Error).message}`);
  }
}

/** The repositories, as runEventSinks opens a transaction of them. */
interface OrmShape {
  inTenant?(tenant: unknown): OrmShape;
  withBehaviorCaller(caller: BehaviorCaller): OrmShape;
  transaction<T>(fn: (tx: object) => Promise<T>): Promise<T>;
}

/** The repository of the worker's table, whose runEvent spends an event's claim. */
interface EventRepository {
  runEvent(event: SinkEvent['message'], options: { claim: { id: string; token: string } }, handle: () => Promise<void>): Promise<EventRun>;
}

/**
 * Handles one claimed event of a behavior worker's event queue by its
 * sinks: in the event's tenant when its message carries one, as the
 * descriptors' caller, in one transaction of orm that spends the claim,
 * runs the sinks and commits, or rolls all of it back when a sink throws.
 * It resolves to whether the claim still held; a lost claim runs nothing.
 */
export function runEventSinks(orm: object, descriptors: EventSinkDescriptors, event: SinkEvent & { readonly token: string }, options: EventSinkOptions = {}): Promise<EventRun> {
  const tenant = event.tenantId !== undefined && event.tenantId !== '' ? restoreWorkerTenantContext(event.tenantId) : undefined;
  const base = orm as OrmShape;
  if (tenant && typeof base.inTenant !== 'function') {
    return Promise.reject(new EventSinkError(`behavior worker ${descriptors.worker}: the event carries a tenant, and the repositories bind none; rebuild the database's types (#1096)`));
  }
  const scoped = (tenant ? base.inTenant!(tenant) : base).withBehaviorCaller(descriptors.caller);
  const run = (): Promise<EventRun> =>
    scoped.transaction(tx => {
      const repository = (tx as Readonly<Record<string, unknown>>)[descriptors.repository] as Partial<EventRepository> | undefined;
      if (typeof repository?.runEvent !== 'function') {
        throw new EventSinkError(`behavior worker ${descriptors.worker}: the repositories hold no ${descriptors.repository}.runEvent, which spends an event's claim; rebuild the database's types (#1096)`);
      }
      return repository.runEvent(event.message, { claim: { id: event.id, token: event.token } }, () => dispatchEventSinks(descriptors, tx, event, options));
    });
  return tenant ? withTenant(tenant, run) : run();
}

/** How eventSinkQueue runs a queue's events. */
export interface EventSinkQueueOptions {
  readonly dispatcher?: EventSinkDispatcher<never> | EventSinkDispatcher;
  readonly logger?: Logger;
}

/**
 * The event queue of a behavior worker as a worker runs it by its sinks
 * alone: queue is the claims of the table's event queue (postgresQueue over
 * its definition), orm the database's repositories, and descriptors the
 * worker's sinks. Each claimed event is handled by runEventSinks; complete
 * does nothing, since the handler completes the message in the transaction
 * that runs it. runWorkers runs it as it runs any queue.
 */
export function eventSinkQueue(queue: Queue<SinkEvent['message']>, orm: object, descriptors: EventSinkDescriptors, options: EventSinkQueueOptions = {}): WorkerQueue {
  const { nextDue, slot } = queue;
  return {
    name: queue.name,
    leaseSeconds: queue.leaseSeconds,
    claim: async (n, leaseSeconds) =>
      (await queue.claim(n, leaseSeconds)).map(claim => ({
        id: claim.id,
        token: claim.token,
        attempt: claim.attempt,
        ...(claim.tenantId !== undefined ? { tenantId: claim.tenantId } : {}),
        handle: async (signal: AbortSignal) => {
          const run = await runEventSinks(
            orm,
            descriptors,
            { id: claim.id, token: claim.token, attempt: claim.attempt, ...(claim.tenantId !== undefined ? { tenantId: claim.tenantId } : {}), message: claim.message },
            { ...(options.dispatcher ? { dispatcher: options.dispatcher } : {}), signal }
          );
          if (!run.ran) options.logger?.info('event ran nothing', { message: claim.id, why: run.why });
        },
      })),
    extend: (id, token, leaseSeconds) => queue.extend(id, token, leaseSeconds),
    complete: async () => {},
    fail: (id, token, cause) => queue.fail(id, token, cause),
    release: (id, token) => queue.release(id, token),
    prune: limit => queue.prune(limit),
    ...(nextDue ? { nextDue: () => nextDue.call(queue) } : {}),
    ...(slot ? { slot: (slots: number) => slot.call(queue, slots) } : {}),
  };
}
