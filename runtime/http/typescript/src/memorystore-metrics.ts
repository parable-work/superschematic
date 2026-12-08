/*
OpenTelemetry metrics for a memory store (D75), matching Go's
runtime/http/go/memorystore/metrics.go:

  - memorystore.connection.up     observable gauge, unit "1",           attrs: store
  - memorystore.publish           counter,          unit "{message}",   attrs: store, declaration, outcome
  - memorystore.receive           counter,          unit "{message}",   attrs: store, declaration
  - memorystore.decode_failure    counter,          unit "{message}",   attrs: store, declaration
  - memorystore.key               counter,          unit "{operation}", attrs: store, declaration, op, outcome

Attributes carry the store prefix and the declaration name alone, never a part
value or full key/channel name. A disabled store records nothing.

This module imports nothing from @opentelemetry/api or node:, so src/index.ts
and src/redis.ts keep @opentelemetry/api as an optional peer dependency and
bundle cleanly for Cloudflare Workers. Structural interfaces match
@opentelemetry/api's MeterProvider, Meter, Counter and ObservableGauge.
*/

/** Gauge: 1 while connected to the memory store, 0 while not, by store. */
export const METRIC_CONNECTION_UP = 'memorystore.connection.up';

/** Counter: messages published to the memory store, by store, declaration and outcome. */
export const METRIC_PUBLISH = 'memorystore.publish';

/** Counter: messages this process received from the memory store, by store and declaration, once per message regardless of local handler count. */
export const METRIC_RECEIVE = 'memorystore.receive';

/** Counter: received messages a typed channel dropped because they did not decode, by store and declaration. */
export const METRIC_DECODE_FAILURE = 'memorystore.decode_failure';

/** Counter: key operations on the memory store, by store, declaration, op and outcome. */
export const METRIC_KEY = 'memorystore.key';

/** Attribute key naming the store prefix. */
export const ATTR_STORE = 'store';

/** Attribute key naming the declaration (never a part or full name). */
export const ATTR_DECLARATION = 'declaration';

/** Attribute key naming a publish or key operation's outcome. */
export const ATTR_OUTCOME = 'outcome';

/** Attribute key naming a key operation's kind. */
export const ATTR_OP = 'op';

/** Outcome of a call the server answered. */
export const OUTCOME_OK = 'ok';

/** Outcome of a call refused while unavailable or whose connection failed. */
export const OUTCOME_UNAVAILABLE = 'unavailable';

/** Outcome of a publish refused for exceeding MAX_MESSAGE_BYTES. */
export const OUTCOME_TOO_LARGE = 'too_large';

/** Outcome of a reply the server refused. */
export const OUTCOME_ERROR = 'error';

/** Outcome of a call whose context or signal ended first. */
export const OUTCOME_CANCELED = 'canceled';

/** Key operation: counter increment. */
export const OP_INCREMENT = 'increment';

/** Key operation: counter read. */
export const OP_COUNT = 'count';

/** Key operation: claim set-if-absent. */
export const OP_CLAIM = 'claim';

/** Key operation: key delete. */
export const OP_DELETE = 'delete';

/** Key operation: a set's member added or renewed. */
export const OP_ADD = 'add';

/** Key operation: a set's member removed. */
export const OP_REMOVE = 'remove';

/** Key operation: a set's live members read. */
export const OP_MEMBERS = 'members';

/** Outcome attribute values for publish and key operations. */
export type MemoryStoreOutcome =
  | typeof OUTCOME_OK
  | typeof OUTCOME_UNAVAILABLE
  | typeof OUTCOME_TOO_LARGE
  | typeof OUTCOME_ERROR
  | typeof OUTCOME_CANCELED;

/** Op attribute values for key operations. */
export type MemoryStoreKeyOp =
  | typeof OP_INCREMENT
  | typeof OP_COUNT
  | typeof OP_CLAIM
  | typeof OP_DELETE
  | typeof OP_ADD
  | typeof OP_REMOVE
  | typeof OP_MEMBERS;

/** Attributes passed to a metric instrument. */
export type MetricAttributes = Record<string, string | number | boolean | undefined>;

/** Options for creating a metric instrument, matching @opentelemetry/api's MetricOptions. */
export interface MetricOptions {
  readonly description?: string;
  readonly unit?: string;
}

/** A synchronous counter instrument, matching @opentelemetry/api's Counter. */
export interface MetricCounter {
  add(value: number, attributes?: MetricAttributes): void;
}

/** The observer passed to an observable gauge callback, matching @opentelemetry/api's ObservableResult. */
export interface MetricObservableResult {
  observe(value: number, attributes?: MetricAttributes): void;
}

/** The callback registered on an observable gauge, matching @opentelemetry/api's ObservableCallback. */
export type MetricObservableCallback = (observableResult: MetricObservableResult) => void | Promise<void>;

/** An asynchronous gauge instrument, matching @opentelemetry/api's ObservableGauge. */
export interface MetricObservableGauge {
  addCallback(callback: MetricObservableCallback): void;
  removeCallback(callback: MetricObservableCallback): void;
}

/** A meter that creates instruments, matching @opentelemetry/api's Meter. */
export interface MetricMeter {
  createCounter(name: string, options?: MetricOptions): MetricCounter;
  createObservableGauge(name: string, options?: MetricOptions): MetricObservableGauge;
}

/** A provider of meters, matching @opentelemetry/api's MeterProvider. */
export interface MeterProvider {
  getMeter(name: string, version?: string): MetricMeter;
}

/** Instrumentation scope of memory store metrics. */
const METER_SCOPE = '@superschematic/http-runtime/memorystore';

let defaultProviderLookup: (() => MeterProvider | undefined) | undefined;

/**
 * Registers the fallback MeterProvider lookup used when a store is constructed
 * without an explicit meterProvider option. telemetry-core wires this to
 * OpenTelemetry's global metrics API while telemetry is installed.
 * @internal
 */
export function setDefaultMeterProvider(lookup: (() => MeterProvider | undefined) | undefined): void {
  defaultProviderLookup = lookup;
}

/**
 * Records metrics for one memory store. Safe to call after close(): close()
 * only unregisters the connection gauge callback.
 * @internal
 */
export interface MemoryStoreMetrics {
  publish(declaration: string, outcome: MemoryStoreOutcome): void;
  receive(declaration: string): void;
  decodeFailure(declaration: string): void;
  key(declaration: string, op: MemoryStoreKeyOp, outcome: MemoryStoreOutcome): void;
  close(): void;
}

const noopMetrics: MemoryStoreMetrics = {
  publish: () => undefined,
  receive: () => undefined,
  decodeFailure: () => undefined,
  key: () => undefined,
  close: () => undefined,
};

/**
 * Registers the five memory store metrics on provider (or the default
 * provider hook when omitted), observing up for memorystore.connection.up
 * until close().
 * @internal
 */
export function createMemoryStoreMetrics(
  provider: MeterProvider | undefined,
  store: string,
  up: () => boolean
): MemoryStoreMetrics {
  const resolved = provider ?? defaultProviderLookup?.();
  if (!resolved) return noopMetrics;
  const meter = resolved.getMeter(METER_SCOPE);
  const publishCounter = meter.createCounter(METRIC_PUBLISH, {
    description: 'Messages published to the memory store, by store, declaration and outcome',
    unit: '{message}',
  });
  const receiveCounter = meter.createCounter(METRIC_RECEIVE, {
    description: 'Messages this process received from the memory store, by store and declaration',
    unit: '{message}',
  });
  const decodeCounter = meter.createCounter(METRIC_DECODE_FAILURE, {
    description: 'Received messages a typed channel dropped because they did not decode, by store and declaration',
    unit: '{message}',
  });
  const keyCounter = meter.createCounter(METRIC_KEY, {
    description: 'Key operations on the memory store, by store, declaration, op and outcome',
    unit: '{operation}',
  });
  const connectionGauge = meter.createObservableGauge(METRIC_CONNECTION_UP, {
    description: '1 while this process is connected to the memory store, 0 while it is not',
    unit: '1',
  });
  let closed = false;
  const callback: MetricObservableCallback = result => {
    if (closed) return;
    result.observe(up() ? 1 : 0, { [ATTR_STORE]: store });
  };
  connectionGauge.addCallback(callback);
  return {
    publish(declaration, outcome) {
      publishCounter.add(1, { [ATTR_STORE]: store, [ATTR_DECLARATION]: declaration, [ATTR_OUTCOME]: outcome });
    },
    receive(declaration) {
      receiveCounter.add(1, { [ATTR_STORE]: store, [ATTR_DECLARATION]: declaration });
    },
    decodeFailure(declaration) {
      decodeCounter.add(1, { [ATTR_STORE]: store, [ATTR_DECLARATION]: declaration });
    },
    key(declaration, op, outcome) {
      keyCounter.add(1, { [ATTR_STORE]: store, [ATTR_DECLARATION]: declaration, [ATTR_OP]: op, [ATTR_OUTCOME]: outcome });
    },
    close() {
      if (closed) return;
      closed = true;
      connectionGauge.removeCallback(callback);
    },
  };
}
