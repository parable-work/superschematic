import { afterEach, beforeEach, describe, expect, test } from 'bun:test';
import { context, diag, propagation, trace } from '@opentelemetry/api';
import { createLogger } from './logger.js';
import { decodeExport } from './otlp.testing.js';
import { startWorkersTelemetry } from './workers-telemetry.js';

// A collector's headers from a Secrets Store secret binding on Workers
// (#644): the cloudflare target binds OTEL_EXPORTER_OTLP_HEADERS as a
// secrets_store_secret when the environment's telemetry names a headers
// secret, and ./workers-telemetry reads it at the first flush. The
// workerd fixture covers the text bindings; these run the entry under Bun
// with a stand-in binding and a recording fetch.

interface Sent {
  readonly url: string;
  readonly headers: Record<string, string>;
  readonly spans: number;
}

let sent: Sent[] = [];
let lines: string[] = [];
const realFetch = globalThis.fetch;

beforeEach(() => {
  sent = [];
  lines = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const headers = Object.fromEntries(new Headers(init?.headers).entries());
    sent.push({ url: String(input), headers, spans: decodeExport(new Uint8Array(init?.body as Uint8Array)).length });
    return new Response(new Uint8Array(), { headers: { 'content-type': 'application/x-protobuf' } });
  }) as typeof fetch;
});

afterEach(() => {
  globalThis.fetch = realFetch;
  trace.disable();
  context.disable();
  propagation.disable();
  diag.disable();
});

/** A Secrets Store secret binding whose get answers each of values in turn, a thrown Error for an Error. */
function secretBinding(...values: (string | Error)[]) {
  const binding = {
    reads: 0,
    async get(): Promise<string> {
      const value = values[Math.min(binding.reads, values.length - 1)]!;
      binding.reads++;
      if (value instanceof Error) throw value;
      return value;
    },
  };
  return binding;
}

/** Starts the telemetry over env, with a logger whose lines the test reads. */
function start(env: Record<string, unknown>) {
  const logger = createLogger({ stack: 'tel-stack', server: 'shop-storefront' }, { write: line => lines.push(line) });
  return startWorkersTelemetry({ OTEL_EXPORTER_OTLP_ENDPOINT: 'https://collector.example', ...env }, { service: 'shop-storefront', stack: 'tel-stack', kind: 'job', logger });
}

describe('headers from a Secrets Store secret', () => {
  test('are read once per isolate, at the first flush, under the traces headers', async () => {
    const secret = secretBinding('x-collector-key=k1,x-team=common');
    const telemetry = start({ OTEL_EXPORTER_OTLP_HEADERS: secret, OTEL_EXPORTER_OTLP_TRACES_HEADERS: 'x-team=traces' });
    expect(telemetry.enabled).toBe(true);
    expect(secret.reads).toBe(0);
    await telemetry.job('SweepCarts', async () => undefined);
    await telemetry.flush();
    await telemetry.job('SweepCarts', async () => undefined);
    await telemetry.flush();
    expect(secret.reads).toBe(1);
    expect(sent).toHaveLength(2);
    for (const export_ of sent) {
      expect(export_.url).toBe('https://collector.example/v1/traces');
      expect(export_.headers['x-collector-key']).toBe('k1');
      expect(export_.headers['x-team']).toBe('traces');
      expect(export_.headers['content-type']).toBe('application/x-protobuf');
      expect(export_.spans).toBe(1);
    }
  });

  test('a read that fails drops that flush and is tried again at the next', async () => {
    const secret = secretBinding(new Error('the store is unavailable'), 'x-collector-key=k1');
    const telemetry = start({ OTEL_EXPORTER_OTLP_HEADERS: secret });
    await telemetry.job('SweepCarts', async () => undefined);
    await telemetry.flush();
    expect(sent).toHaveLength(0);
    expect(lines.join('\n')).toContain('dropped an export of 1 spans: the Secrets Store secret OTEL_EXPORTER_OTLP_HEADERS: the store is unavailable');
    await telemetry.job('SweepCarts', async () => undefined);
    await telemetry.flush();
    expect(secret.reads).toBe(2);
    expect(sent).toHaveLength(1);
    expect(sent[0]!.headers['x-collector-key']).toBe('k1');
  });

  test('a value with a member without = is refused without naming it', async () => {
    const secret = secretBinding('k1-the-token');
    const telemetry = start({ OTEL_EXPORTER_OTLP_HEADERS: secret });
    await telemetry.job('SweepCarts', async () => undefined);
    await telemetry.flush();
    expect(sent).toHaveLength(0);
    const logged = lines.join('\n');
    expect(logged).toContain('OTEL_EXPORTER_OTLP_HEADERS has a member without =');
    expect(logged).not.toContain('k1-the-token');
  });

  test('a text headers variable with a member without = is refused at start without naming it', () => {
    expect(() => start({ OTEL_EXPORTER_OTLP_HEADERS: 'k1-the-token' })).toThrow('OTEL_EXPORTER_OTLP_HEADERS has a member without =');
    try {
      start({ OTEL_EXPORTER_OTLP_HEADERS: 'k1-the-token' });
    } catch (error) {
      expect(String(error)).not.toContain('k1-the-token');
    }
  });
});
