/*
An OTLP/HTTP trace, metric, and log receiver in the test's process (D67): a Bun
server that takes the export requests startTelemetry's exporters send, in
protobuf, and keeps their spans, metrics, and log records. It decodes the
protobuf wire format itself, reading the fields a test checks and skipping the
rest, so the tests need no protobuf library.
*/

/** A span the receiver took, its IDs in lower-case hex. */
export interface ReceivedSpan {
  readonly traceId: string;
  readonly spanId: string;
  readonly parentSpanId: string;
  readonly name: string;
  /** OTLP's kind: 1 internal, 2 server, 3 client, 4 producer, 5 consumer. */
  readonly kind: number;
  /** OTLP's status code: 0 unset, 1 ok, 2 error. */
  readonly status: number;
  readonly attributes: Record<string, string>;
  readonly resource: Record<string, string>;
}

/** One data point of a received metric. */
export interface ReceivedMetricPoint {
  readonly attributes: Record<string, string>;
  readonly value: number;
  readonly count: number;
}

/** A metric the receiver took. */
export interface ReceivedMetric {
  readonly name: string;
  readonly unit: string;
  readonly kind: 'sum' | 'gauge' | 'histogram';
  readonly points: ReceivedMetricPoint[];
  readonly resource: Record<string, string>;
}

/** A log record the receiver took, its IDs in lower-case hex. */
export interface ReceivedLogRecord {
  readonly severityNumber: number;
  readonly severityText: string;
  readonly body: string;
  readonly traceId: string;
  readonly spanId: string;
  readonly attributes: Record<string, string>;
  readonly resource: Record<string, string>;
}

export interface Receiver {
  /** What OTEL_EXPORTER_OTLP_ENDPOINT names. */
  readonly url: string;
  readonly spans: ReceivedSpan[];
  readonly metrics: ReceivedMetric[];
  readonly logs: ReceivedLogRecord[];
  /** How many export requests arrived. */
  requests(): number;
  stop(): Promise<void>;
}

interface BunServer {
  readonly port: number;
  stop(closeActiveConnections?: boolean): Promise<void>;
}

export function startReceiver(): Receiver {
  const spans: ReceivedSpan[] = [];
  const metrics: ReceivedMetric[] = [];
  const logs: ReceivedLogRecord[] = [];
  let requests = 0;
  const bun = (globalThis as unknown as { Bun: { serve(o: { port: number; fetch(r: Request): Promise<Response> }): BunServer } }).Bun;
  const server = bun.serve({
    port: 0,
    fetch: async request => {
      requests++;
      const url = new URL(request.url);
      if (request.method !== 'POST' || request.headers.get('content-type') !== 'application/x-protobuf') {
        return new Response('no otlp export', { status: 400 });
      }
      const bytes = new Uint8Array(await request.arrayBuffer());
      if (url.pathname === '/v1/traces') {
        spans.push(...decodeExport(bytes));
      } else if (url.pathname === '/v1/metrics') {
        metrics.push(...decodeMetricsExport(bytes));
      } else if (url.pathname === '/v1/logs') {
        logs.push(...decodeLogsExport(bytes));
      } else {
        return new Response('unknown otlp signal', { status: 404 });
      }
      return new Response(new Uint8Array(), { headers: { 'content-type': 'application/x-protobuf' } });
    },
  });
  return {
    url: `http://127.0.0.1:${server.port}`,
    spans,
    metrics,
    logs,
    requests: () => requests,
    stop: () => server.stop(true),
  };
}

type Field = { readonly number: number; readonly wire: number; readonly value: bigint | Uint8Array };

/** The fields of one protobuf message, in order. */
function fields(bytes: Uint8Array): Field[] {
  const out: Field[] = [];
  let at = 0;
  const varint = (): bigint => {
    let result = 0n;
    let shift = 0n;
    for (;;) {
      const byte = bytes[at++];
      if (byte === undefined) throw new Error('truncated varint');
      result |= BigInt(byte & 0x7f) << shift;
      if ((byte & 0x80) === 0) return result;
      shift += 7n;
    }
  };
  while (at < bytes.length) {
    const key = Number(varint());
    const number = key >> 3;
    const wire = key & 7;
    if (wire === 0) out.push({ number, wire, value: varint() });
    else if (wire === 1) {
      out.push({ number, wire, value: bytes.slice(at, at + 8) });
      at += 8;
    } else if (wire === 2) {
      const length = Number(varint());
      out.push({ number, wire, value: bytes.slice(at, at + length) });
      at += length;
    } else if (wire === 5) {
      out.push({ number, wire, value: bytes.slice(at, at + 4) });
      at += 4;
    } else throw new Error(`wire type ${wire}`);
  }
  return out;
}

const text = (value: bigint | Uint8Array): string => new TextDecoder().decode(value as Uint8Array);
const hex = (value: bigint | Uint8Array): string => Array.from(value as Uint8Array, byte => byte.toString(16).padStart(2, '0')).join('');
const each = (bytes: Uint8Array, number: number): Uint8Array[] =>
  fields(bytes)
    .filter(f => f.number === number && f.wire === 2)
    .map(f => f.value as Uint8Array);

function anyValueText(bytes: Uint8Array): string {
  for (const v of fields(bytes)) {
    if (v.number === 1) return text(v.value);
    if (v.number === 2) return String(v.value !== 0n);
    if (v.number === 3) return String(BigInt.asIntN(64, v.value as bigint));
    if (v.number === 4) {
      const buf = v.value as Uint8Array;
      return String(new DataView(buf.buffer, buf.byteOffset, buf.byteLength).getFloat64(0, true));
    }
  }
  return '';
}

function fixed64Float(bytes: Uint8Array): number {
  return new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getFloat64(0, true);
}

function fixed64Uint(bytes: Uint8Array): number {
  return Number(new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getBigUint64(0, true));
}

function fixed64Int(bytes: Uint8Array): number {
  return Number(new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getBigInt64(0, true));
}

/** KeyValue attributes, each value as text. */
function attributes(messages: Uint8Array[]): Record<string, string> {
  const out: Record<string, string> = {};
  for (const kv of messages) {
    let key = '';
    let value = '';
    for (const f of fields(kv)) {
      if (f.number === 1) key = text(f.value);
      if (f.number === 2) value = anyValueText(f.value as Uint8Array);
    }
    out[key] = value;
  }
  return out;
}

/** The spans of an ExportTraceServiceRequest, which a receiver under workerd decodes too. */
export function decodeExport(bytes: Uint8Array): ReceivedSpan[] {
  const spans: ReceivedSpan[] = [];
  for (const resourceSpans of each(bytes, 1)) {
    const resource = attributes(each(resourceSpans, 1).flatMap(r => each(r, 1)));
    for (const scopeSpans of each(resourceSpans, 2)) {
      for (const span of each(scopeSpans, 2)) {
        let traceId = '';
        let spanId = '';
        let parentSpanId = '';
        let name = '';
        let kind = 0;
        let status = 0;
        const attrs: Uint8Array[] = [];
        for (const f of fields(span)) {
          if (f.number === 1) traceId = hex(f.value);
          else if (f.number === 2) spanId = hex(f.value);
          else if (f.number === 4) parentSpanId = hex(f.value);
          else if (f.number === 5) name = text(f.value);
          else if (f.number === 6) kind = Number(f.value);
          else if (f.number === 9) attrs.push(f.value as Uint8Array);
          else if (f.number === 15) {
            for (const s of fields(f.value as Uint8Array)) if (s.number === 3) status = Number(s.value);
          }
        }
        spans.push({ traceId, spanId, parentSpanId, name, kind, status, attributes: attributes(attrs), resource });
      }
    }
  }
  return spans;
}

function decodeNumberPoints(container: Uint8Array): ReceivedMetricPoint[] {
  const points: ReceivedMetricPoint[] = [];
  for (const dp of each(container, 1)) {
    const attrs: Uint8Array[] = [];
    let value = 0;
    for (const f of fields(dp)) {
      if (f.number === 7 && f.wire === 2) attrs.push(f.value as Uint8Array);
      else if (f.number === 4 && f.wire === 1) value = fixed64Float(f.value as Uint8Array);
      else if (f.number === 6 && f.wire === 1) value = fixed64Int(f.value as Uint8Array);
    }
    points.push({ attributes: attributes(attrs), value, count: 1 });
  }
  return points;
}

function decodeHistogramPoints(container: Uint8Array): ReceivedMetricPoint[] {
  const points: ReceivedMetricPoint[] = [];
  for (const dp of each(container, 1)) {
    const attrs: Uint8Array[] = [];
    let count = 0;
    let sum = 0;
    for (const f of fields(dp)) {
      if (f.number === 9 && f.wire === 2) attrs.push(f.value as Uint8Array);
      else if (f.number === 4 && f.wire === 1) count = fixed64Uint(f.value as Uint8Array);
      else if (f.number === 5 && f.wire === 1) sum = fixed64Float(f.value as Uint8Array);
    }
    points.push({ attributes: attributes(attrs), value: sum, count });
  }
  return points;
}

/** The metrics of an ExportMetricsServiceRequest. */
export function decodeMetricsExport(bytes: Uint8Array): ReceivedMetric[] {
  const out: ReceivedMetric[] = [];
  for (const resourceMetrics of each(bytes, 1)) {
    const resource = attributes(each(resourceMetrics, 1).flatMap(r => each(r, 1)));
    for (const scopeMetrics of each(resourceMetrics, 2)) {
      for (const metric of each(scopeMetrics, 2)) {
        let name = '';
        let unit = '';
        let kind: ReceivedMetric['kind'] = 'sum';
        let points: ReceivedMetricPoint[] = [];
        for (const f of fields(metric)) {
          if (f.number === 1 && f.wire === 2) name = text(f.value);
          else if (f.number === 3 && f.wire === 2) unit = text(f.value);
          else if (f.number === 5 && f.wire === 2) {
            kind = 'gauge';
            points = decodeNumberPoints(f.value as Uint8Array);
          } else if (f.number === 7 && f.wire === 2) {
            kind = 'sum';
            points = decodeNumberPoints(f.value as Uint8Array);
          } else if (f.number === 9 && f.wire === 2) {
            kind = 'histogram';
            points = decodeHistogramPoints(f.value as Uint8Array);
          }
        }
        out.push({ name, unit, kind, points, resource });
      }
    }
  }
  return out;
}

/** The log records of an ExportLogsServiceRequest. */
export function decodeLogsExport(bytes: Uint8Array): ReceivedLogRecord[] {
  const out: ReceivedLogRecord[] = [];
  for (const resourceLogs of each(bytes, 1)) {
    const resource = attributes(each(resourceLogs, 1).flatMap(r => each(r, 1)));
    for (const scopeLogs of each(resourceLogs, 2)) {
      for (const record of each(scopeLogs, 2)) {
        let severityNumber = 0;
        let severityText = '';
        let body = '';
        let traceId = '';
        let spanId = '';
        const attrs: Uint8Array[] = [];
        for (const f of fields(record)) {
          if (f.number === 2 && f.wire === 0) severityNumber = Number(f.value);
          else if (f.number === 3 && f.wire === 2) severityText = text(f.value);
          else if (f.number === 5 && f.wire === 2) body = anyValueText(f.value as Uint8Array);
          else if (f.number === 6 && f.wire === 2) attrs.push(f.value as Uint8Array);
          else if (f.number === 9 && f.wire === 2) traceId = hex(f.value);
          else if (f.number === 10 && f.wire === 2) spanId = hex(f.value);
        }
        out.push({ severityNumber, severityText, body, traceId, spanId, attributes: attributes(attrs), resource });
      }
    }
  }
  return out;
}
