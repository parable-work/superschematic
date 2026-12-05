/*
What trace export on Bun (./telemetry) and on Workers (./workers-telemetry)
share (D67, and D64 amended): reading OpenTelemetry's variables, with the
refusals of a value the runtime does not support, and the hooks an
entrypoint wires, the server middleware, a calls edge's fetch, a job's span
and a worker's message span, over a tracer provider the entry builds. It
imports OpenTelemetry's API, core and SDK packages, each of which runs on
Bun and in workerd alike, and nothing from node:, so each entry adds its
own context manager and exporter.
*/

import {
  context,
  diag,
  DiagLogLevel,
  isSpanContextValid,
  metrics,
  propagation,
  ROOT_CONTEXT,
  SpanKind,
  SpanStatusCode,
  trace,
  type Attributes,
  type ContextManager,
  type MeterProvider,
  type Span,
  type TextMapGetter,
  type TextMapPropagator,
  type TextMapSetter,
} from '@opentelemetry/api';
import { CompositePropagator, W3CBaggagePropagator, W3CTraceContextPropagator } from '@opentelemetry/core';
import {
  AlwaysOffSampler,
  AlwaysOnSampler,
  ParentBasedSampler,
  TraceIdRatioBasedSampler,
  type Sampler,
  type TracerProvider,
} from '@opentelemetry/sdk-trace';
import type { Context as HonoContext, MiddlewareHandler } from 'hono';
import { matchedRoutes } from 'hono/route';
import { setLogRecordSink, setLogTraceContextReader, withoutLogSink, type Logger } from './logger.js';
import { setDefaultMeterProvider } from './memorystore-metrics.js';
import { setQueueTraceparentProvider } from './queue-core.js';
import { setWorkerMetricsRecorder } from './worker.js';

/** The one OTLP protocol the runtime exports over. */
export const OTLP_PROTOCOL = 'http/protobuf';

/** The resource attribute that names the deployable's kind. */
export const KIND_ATTRIBUTE = 'superschematic.deployable.kind';

/** The span attribute that names the job a job's span runs. */
export const JOB_ATTRIBUTE = 'superschematic.job';

/** Metric name for HTTP server request duration in seconds. */
export const METRIC_HTTP_SERVER_DURATION = 'http.server.request.duration';

/** Metric name for queue claim counts by queue and outcome. */
export const METRIC_QUEUE_CLAIMS = 'superschematic.queue.claims';

/** Metric name for queue message terminal/retry outcomes by queue and outcome. */
export const METRIC_QUEUE_OUTCOMES = 'superschematic.queue.outcomes';

/** Metric name for queue message handler duration in seconds. */
export const METRIC_QUEUE_PROCESS_DURATION = 'superschematic.queue.process.duration';

/** The instrumentation scope of the runtime's telemetry. */
export const TELEMETRY_SCOPE = '@superschematic/http-runtime/telemetry';

/** How long shutdown waits for telemetry still buffered to reach the collector. */
export const FLUSH_TIMEOUT_MS = 5_000;

/** The paths the middleware makes no span for: the platform's probes. */
const HEALTH_PATHS = new Set(['/healthz', '/readyz']);

/** What the generated entrypoint knows of its deployable: its resource's defaults. */
export interface TelemetryDefaults {
  /** The deployable's name, the default service.name. */
  readonly service: string;
  /** The stack's name, service.namespace. */
  readonly stack?: string;
  /** The deployable's kind. */
  readonly kind?: 'server' | 'job' | 'worker' | 'deriver';
  /** Logs that export is on and what the SDK reports, such as an export that failed. */
  readonly logger?: Logger;
}

/** A worker's message, as the claim loop hands it to a handler. */
export interface TracedMessage {
  readonly id: string;
  readonly attempt: number;
  readonly traceparent?: string;
}

/** A fetch, as an SDK client takes it. */
export type Fetch = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

/** The variables the runtime reads, by name: process.env on Bun, a Worker's string bindings on Workers. */
export type TelemetryEnv = Readonly<Record<string, string | undefined>>;

/** One signal's endpoint configuration. */
export interface SignalConfig {
  readonly on: boolean;
  readonly endpoint: string;
  readonly endpointVariable: string;
}

/** The variables read, and what export is. */
export interface TelemetryConfig {
  readonly on: boolean;
  /** The traces endpoint variable's value, and which variable it was (empty if traces are off). */
  readonly endpoint: string;
  readonly endpointVariable: string;
  readonly traces: SignalConfig;
  readonly metrics: SignalConfig;
  readonly logs: SignalConfig;
  readonly sampler: Sampler;
  readonly propagator: TextMapPropagator;
}

/** The resource attributes the defaults give, before OTEL_RESOURCE_ATTRIBUTES and OTEL_SERVICE_NAME. */
export function defaultAttributes(defaults: TelemetryDefaults): Attributes {
  const attributes: Attributes = { 'service.name': defaults.service };
  if (defaults.stack) attributes['service.namespace'] = defaults.stack;
  if (defaults.kind) attributes[KIND_ATTRIBUTE] = defaults.kind;
  return attributes;
}

/** Sends what OpenTelemetry's SDK reports, an export that failed among it, to the logger as warnings. */
export function logDiagnostics(logger: Logger | undefined): void {
  if (!logger) return;
  diag.setLogger(
    {
      error: (msg, ...args) => withoutLogSink(() => logger.warn('telemetry', { error: [msg, ...args.map(String)].join(' ') })),
      warn: (msg, ...args) => withoutLogSink(() => logger.warn('telemetry', { error: [msg, ...args.map(String)].join(' ') })),
      info: () => undefined,
      debug: () => undefined,
      verbose: () => undefined,
    },
    DiagLogLevel.WARN
  );
}

const headerGetter: TextMapGetter<Headers> = {
  keys: headers => [...headers.keys()],
  get: (headers, key) => headers.get(key) ?? undefined,
};

const headerSetter: TextMapSetter<Headers> = {
  set: (headers, key, value) => headers.set(key, value),
};

const recordGetter: TextMapGetter<Record<string, string>> = {
  keys: carrier => Object.keys(carrier),
  get: (carrier, key) => carrier[key.toLowerCase()],
};

const recordSetter: TextMapSetter<Record<string, string>> = {
  set: (carrier, key, value) => {
    carrier[key.toLowerCase()] = value;
  },
};

/** Optional providers installed alongside the tracer provider. */
export interface InstallTelemetryOptions {
  readonly meterProvider?: MeterProvider;
}

let installedTracerProvider = false;
let installedMeterProvider = false;

/** The hooks an entrypoint wires, over the global tracer once export is on. */
export interface TelemetryHooks {
  /**
   * Hono middleware, registered first: a server span per request but
   * /healthz and /readyz, the child of an incoming traceparent, named by
   * its method and the route template that took it.
   */
  middleware(): MiddlewareHandler;
  /** Wraps a fetch: a client span per call, whose context the call carries in traceparent and tracestate. */
  traced(base: Fetch): Fetch;
  /** Runs a job's method in a span named after its @job class. */
  job<T>(name: string, run: () => Promise<T>): Promise<T>;
  /** Runs a worker's handler on a message of queue in a span: process <queue>. */
  message<T>(queue: string, message: TracedMessage, handle: () => Promise<T>): Promise<T>;
}

/** The hooks with export off: each only calls through. */
export const offHooks: TelemetryHooks = {
  middleware: () => (_c, next) => next(),
  traced: base => base,
  job: (_name, run) => run(),
  message: (_queue, _message, handle) => handle(),
};

/**
 * Installs provider, contextManager, optional meterProvider and the config's
 * propagator as the globals, wires log trace correlation, queue traceparent
 * capture and worker metrics, and returns the hooks over them.
 */
export function installTelemetry(
  provider: TracerProvider | undefined,
  contextManager: ContextManager,
  config: TelemetryConfig,
  options?: InstallTelemetryOptions
): TelemetryHooks {
  context.setGlobalContextManager(contextManager.enable());
  propagation.setGlobalPropagator(config.propagator);
  installedTracerProvider = false;
  if (provider !== undefined) {
    trace.setGlobalTracerProvider(provider);
    installedTracerProvider = true;
  }
  installedMeterProvider = false;
  if (options?.meterProvider !== undefined) {
    installedMeterProvider = metrics.setGlobalMeterProvider(options.meterProvider);
  }
  setDefaultMeterProvider(() => metrics.getMeterProvider());
  setLogTraceContextReader(() => {
    const span = trace.getSpan(context.active());
    if (!span) return undefined;
    const sc = span.spanContext();
    if (!isSpanContextValid(sc)) return undefined;
    return { traceId: sc.traceId, spanId: sc.spanId };
  });
  setQueueTraceparentProvider(() => {
    const span = trace.getSpan(context.active());
    if (!span || !isSpanContextValid(span.spanContext())) return undefined;
    const carrier: Record<string, string> = {};
    propagation.inject(context.active(), carrier, recordSetter);
    return carrier.traceparent || undefined;
  });

  const meter = metrics.getMeter(TELEMETRY_SCOPE);
  const httpDuration =
    typeof meter.createHistogram === 'function'
      ? meter.createHistogram(METRIC_HTTP_SERVER_DURATION, { unit: 's', description: 'Duration of inbound HTTP server requests.' })
      : undefined;
  const queueClaims =
    typeof meter.createCounter === 'function'
      ? meter.createCounter(METRIC_QUEUE_CLAIMS, { unit: '{message}', description: 'Number of queue messages claimed by workers.' })
      : undefined;
  const queueOutcomes =
    typeof meter.createCounter === 'function'
      ? meter.createCounter(METRIC_QUEUE_OUTCOMES, { unit: '{message}', description: 'Number of queue messages reaching a terminal or retry outcome.' })
      : undefined;
  const queueDuration =
    typeof meter.createHistogram === 'function'
      ? meter.createHistogram(METRIC_QUEUE_PROCESS_DURATION, { unit: 's', description: 'Duration of queue message handler executions.' })
      : undefined;

  setWorkerMetricsRecorder({
    recordClaim: (queue, count, outcome) => {
      queueClaims?.add(count, { 'messaging.destination.name': queue, outcome });
    },
    recordOutcome: (queue, outcome) => {
      queueOutcomes?.add(1, { 'messaging.destination.name': queue, outcome });
    },
  });

  const tracer = () => trace.getTracer(TELEMETRY_SCOPE);
  return {
    middleware: () => async (c, next) => {
      if (HEALTH_PATHS.has(c.req.path)) return next();
      const method = c.req.method;
      const scheme = new URL(c.req.url).protocol.replace(/:$/u, '');
      const started = performance.now();
      const parent = propagation.extract(ROOT_CONTEXT, c.req.raw.headers, headerGetter);
      const span = tracer().startSpan(
        method,
        { kind: SpanKind.SERVER, attributes: { 'http.request.method': method, 'url.path': c.req.path, 'url.scheme': scheme } },
        parent
      );
      try {
        await context.with(trace.setSpan(parent, span), next);
      } catch (error) {
        failed(span, error);
        throw error;
      } finally {
        const route = routeOf(c);
        if (route) {
          span.updateName(`${method} ${route}`);
          span.setAttribute('http.route', route);
        }
        const status = c.res?.status;
        if (status !== undefined) {
          span.setAttribute('http.response.status_code', status);
          if (status >= 500) span.setStatus({ code: SpanStatusCode.ERROR });
        }
        const metricAttrs: Attributes = { 'http.request.method': method, 'url.scheme': scheme };
        if (route) metricAttrs['http.route'] = route;
        if (status !== undefined) metricAttrs['http.response.status_code'] = status;
        httpDuration?.record((performance.now() - started) / 1000, metricAttrs);
        span.end();
      }
    },
    traced: base => async (input, init) => {
      const request = input instanceof Request ? input : undefined;
      const method = (init?.method ?? request?.method ?? 'GET').toUpperCase();
      const url = new URL(request?.url ?? (input instanceof URL ? input.href : String(input)));
      const span = tracer().startSpan(method, {
        kind: SpanKind.CLIENT,
        attributes: {
          'http.request.method': method,
          'url.full': spanURL(url),
          'server.address': url.hostname,
          ...(url.port ? { 'server.port': Number(url.port) } : {}),
        },
      });
      const headers = new Headers(init?.headers ?? request?.headers);
      propagation.inject(trace.setSpan(context.active(), span), headers, headerSetter);
      try {
        const response = await base(input, { ...init, headers });
        span.setAttribute('http.response.status_code', response.status);
        if (response.status >= 500) span.setStatus({ code: SpanStatusCode.ERROR });
        return response;
      } catch (error) {
        failed(span, error);
        throw error;
      } finally {
        span.end();
      }
    },
    job: (name, run) =>
      tracer().startActiveSpan(name, { kind: SpanKind.INTERNAL, attributes: { [JOB_ATTRIBUTE]: name } }, ROOT_CONTEXT, span => settle(span, run)),
    message: (queue, message, handle) => {
      const parent =
        message.traceparent !== undefined && message.traceparent !== ''
          ? propagation.extract(ROOT_CONTEXT, { traceparent: message.traceparent }, recordGetter)
          : ROOT_CONTEXT;
      const started = performance.now();
      return tracer().startActiveSpan(
        `process ${queue}`,
        {
          kind: SpanKind.CONSUMER,
          attributes: {
            'messaging.system': 'superschematic',
            'messaging.operation.name': 'process',
            'messaging.operation.type': 'process',
            'messaging.destination.name': queue,
            'messaging.message.id': message.id,
            'superschematic.message.attempt': message.attempt,
          },
        },
        parent,
        async span => {
          let outcome: 'ok' | 'error' = 'ok';
          try {
            return await settle(span, handle);
          } catch (error) {
            outcome = 'error';
            throw error;
          } finally {
            queueDuration?.record((performance.now() - started) / 1000, { 'messaging.destination.name': queue, outcome });
          }
        }
      );
    },
  };
}

/**
 * The URL a client span records as url.full: the call's, with no userinfo,
 * query or fragment, which may carry a credential or personal data.
 */
export function spanURL(url: URL): string {
  const out = new URL(url.href);
  out.username = '';
  out.password = '';
  out.search = '';
  out.hash = '';
  return out.href;
}

/**
 * An endpoint as a log line names it: its origin and path, with no
 * userinfo, query or fragment, which may carry the collector's credential.
 */
export function loggedEndpoint(endpoint: string): string {
  try {
    return spanURL(new URL(endpoint));
  } catch {
    return '(no URL)';
  }
}

/** Removes the globals installTelemetry set. */
export function uninstallTelemetry(): void {
  setLogRecordSink(undefined);
  setLogTraceContextReader(undefined);
  setQueueTraceparentProvider(undefined);
  setWorkerMetricsRecorder(undefined);
  setDefaultMeterProvider(undefined);
  if (installedMeterProvider) {
    metrics.disable();
    installedMeterProvider = false;
  }
  if (installedTracerProvider) {
    trace.disable();
    installedTracerProvider = false;
  }
  propagation.disable();
  context.disable();
}

/** Ends span with run's outcome, recording its error. */
async function settle<T>(span: Span, run: () => Promise<T>): Promise<T> {
  try {
    return await run();
  } catch (error) {
    failed(span, error);
    throw error;
  } finally {
    span.end();
  }
}

function failed(span: Span, error: unknown): void {
  span.recordException(error instanceof Error ? error : String(error));
  span.setStatus({ code: SpanStatusCode.ERROR, message: error instanceof Error ? error.message : String(error) });
}

/**
 * The route template of the handler that answered c, as the other runtimes
 * write it (`/api/orders/{id}`), or undefined when no route took it: Hono's
 * matched route at the last handler that ran, unless it is a middleware.
 */
function routeOf(c: HonoContext): string | undefined {
  let route: { path: string; method: string } | undefined;
  try {
    route = matchedRoutes(c).at(c.req.routeIndex);
  } catch {
    return undefined;
  }
  if (!route || route.method === 'ALL') return undefined;
  return route.path.replace(/:([^/{}?]+)(\{[^/]*\})?\??/gu, '{$1}');
}

const OFF_SIGNAL: SignalConfig = { on: false, endpoint: '', endpointVariable: 'OTEL_EXPORTER_OTLP_ENDPOINT' };

/** Reads the variables the entries list, and refuses what the runtime does not support. */
export function readConfig(env: TelemetryEnv): TelemetryConfig {
  const get = (name: string): string => (env[name] ?? '').trim();
  const baseEndpoint = get('OTEL_EXPORTER_OTLP_ENDPOINT');
  const signal = (specificVar: string): SignalConfig => {
    const specific = get(specificVar);
    if (specific !== '') return { on: true, endpoint: specific, endpointVariable: specificVar };
    if (baseEndpoint !== '') return { on: true, endpoint: baseEndpoint, endpointVariable: 'OTEL_EXPORTER_OTLP_ENDPOINT' };
    return OFF_SIGNAL;
  };
  const traces = signal('OTEL_EXPORTER_OTLP_TRACES_ENDPOINT');
  const metricsSignal = signal('OTEL_EXPORTER_OTLP_METRICS_ENDPOINT');
  const logsSignal = signal('OTEL_EXPORTER_OTLP_LOGS_ENDPOINT');
  const disabled = get('OTEL_SDK_DISABLED').toLowerCase() === 'true';
  if (disabled || (!traces.on && !metricsSignal.on && !logsSignal.on)) {
    return {
      on: false,
      endpoint: '',
      endpointVariable: 'OTEL_EXPORTER_OTLP_ENDPOINT',
      traces: OFF_SIGNAL,
      metrics: OFF_SIGNAL,
      logs: OFF_SIGNAL,
      sampler: new AlwaysOffSampler(),
      propagator: new CompositePropagator(),
    };
  }
  const problems: string[] = [];
  const checkedEndpoints = new Set<string>();
  for (const sig of [traces, metricsSignal, logsSignal]) {
    if (!sig.on || checkedEndpoints.has(sig.endpointVariable)) continue;
    checkedEndpoints.add(sig.endpointVariable);
    let url: URL | undefined;
    try {
      url = new URL(sig.endpoint);
    } catch {
      url = undefined;
    }
    if (!url || (url.protocol !== 'http:' && url.protocol !== 'https:') || url.host === '') {
      problems.push(`${sig.endpointVariable} is ${JSON.stringify(sig.endpoint)}: it is no http or https URL`);
    }
  }
  const protocolVars: string[] = ['OTEL_EXPORTER_OTLP_PROTOCOL'];
  if (traces.on) protocolVars.push('OTEL_EXPORTER_OTLP_TRACES_PROTOCOL');
  if (metricsSignal.on) protocolVars.push('OTEL_EXPORTER_OTLP_METRICS_PROTOCOL');
  if (logsSignal.on) protocolVars.push('OTEL_EXPORTER_OTLP_LOGS_PROTOCOL');
  for (const name of protocolVars) {
    const value = get(name);
    if (value !== '' && value !== OTLP_PROTOCOL) {
      problems.push(`${name} is ${JSON.stringify(value)}; the runtime exports over ${OTLP_PROTOCOL} alone`);
    }
  }
  const sampler = readSampler(get, problems);
  const propagator = readPropagators(get('OTEL_PROPAGATORS'), problems);
  if (problems.length > 0) throw new Error(problems.join('; '));
  return {
    on: true,
    endpoint: traces.endpoint,
    endpointVariable: traces.endpointVariable,
    traces,
    metrics: metricsSignal,
    logs: logsSignal,
    sampler,
    propagator,
  };
}

function readSampler(get: (name: string) => string, problems: string[]): Sampler {
  const name = get('OTEL_TRACES_SAMPLER');
  const ratio = (): number => {
    const arg = get('OTEL_TRACES_SAMPLER_ARG');
    if (arg === '') return 1;
    const r = Number(arg);
    if (!Number.isFinite(r) || r < 0 || r > 1) {
      problems.push(`OTEL_TRACES_SAMPLER_ARG is ${JSON.stringify(arg)}; it is a number from 0 to 1`);
      return 1;
    }
    return r;
  };
  switch (name) {
    case '':
    case 'parentbased_always_on':
      return new ParentBasedSampler({ root: new AlwaysOnSampler() });
    case 'always_on':
      return new AlwaysOnSampler();
    case 'always_off':
      return new AlwaysOffSampler();
    case 'parentbased_always_off':
      return new ParentBasedSampler({ root: new AlwaysOffSampler() });
    case 'traceidratio':
      return new TraceIdRatioBasedSampler(ratio());
    case 'parentbased_traceidratio':
      return new ParentBasedSampler({ root: new TraceIdRatioBasedSampler(ratio()) });
  }
  problems.push(
    `OTEL_TRACES_SAMPLER is ${JSON.stringify(name)}; the runtime samples with always_on, always_off, traceidratio, parentbased_always_on, parentbased_always_off or parentbased_traceidratio`
  );
  return new AlwaysOffSampler();
}

function readPropagators(value: string, problems: string[]): TextMapPropagator {
  const names = [...new Set((value === '' ? 'tracecontext,baggage' : value).split(',').map(name => name.trim()).filter(name => name !== ''))];
  const propagators: TextMapPropagator[] = [];
  for (const name of names) {
    if (name === 'tracecontext') propagators.push(new W3CTraceContextPropagator());
    else if (name === 'baggage') propagators.push(new W3CBaggagePropagator());
    else if (name !== 'none') problems.push(`OTEL_PROPAGATORS names ${JSON.stringify(name)}; the runtime propagates tracecontext and baggage, or none`);
  }
  return new CompositePropagator({ propagators: names.includes('none') ? [] : propagators });
}

/**
 * Reads a list of key=value pairs, as OTEL_RESOURCE_ATTRIBUTES and the
 * headers variables hold them, each part percent-decoded. A member without
 * = is a problem, named by the variable, and by the member unless redact
 * says the value is a credential's, as a headers variable's may be (#644).
 */
export function readPairs(variable: string, value: string, problems: string[], redact = false): [string, string][] {
  const out: [string, string][] = [];
  for (const member of value.split(',')) {
    if (member.trim() === '') continue;
    const at = member.indexOf('=');
    if (at < 0) {
      problems.push(redact ? `${variable} has a member without =` : `${variable} has a member without =: ${JSON.stringify(member.trim())}`);
      continue;
    }
    const decode = (s: string): string => {
      try {
        return decodeURIComponent(s.trim());
      } catch {
        return s.trim();
      }
    };
    out.push([decode(member.slice(0, at)), decode(member.slice(at + 1))]);
  }
  return out;
}
