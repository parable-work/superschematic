import type { ChannelHealth } from './channel.js';

/** The fetch surface shared by provider packages and test transports. */
export type ProviderFetch = (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;

export interface ProviderHTTPOptions {
  readonly fetch?: ProviderFetch;
  readonly timeoutMs?: number;
}

/** Apply a request deadline without losing the caller's cancellation signal.
 * Return redirects to the adapter so it decides where credentials can go. */
export function providerHTTP(options: ProviderHTTPOptions = {}): ProviderFetch {
  const timeout = options.timeoutMs ?? 30_000;
  if (!Number.isSafeInteger(timeout) || timeout <= 0) throw new RangeError('expected a positive provider HTTP timeout in milliseconds');
  const send: ProviderFetch = options.fetch ?? ((input, init) => globalThis.fetch(input, init));
  return (input, init) => {
    const deadline = AbortSignal.timeout(timeout);
    const caller = init?.signal ?? (input instanceof Request ? input.signal : undefined);
    const signal = caller ? AbortSignal.any([caller, deadline]) : deadline;
    return send(input, { ...init, redirect: init?.redirect ?? 'manual', signal });
  };
}

/** A package-level test override takes precedence over the registry transport. */
export function providerClient(context: { readonly http?: ProviderFetch }, override?: ProviderFetch): ProviderFetch {
  return override ? providerHTTP({ fetch: override }) : context.http ?? providerHTTP();
}

/** A status-only error keeps headers, URLs and response content out of logs. */
export class ProviderHTTPStatusError extends Error {
  readonly status: number;
  constructor(service: string, status: number) {
    super(`${service} answered ${status}`);
    this.name = 'ProviderHTTPStatusError';
    this.status = status;
  }
}

/** Check after handling any status that carries provider-specific meaning. */
export function checkHTTPStatus(service: string, response: Response): void {
  if (!response.ok) {
    void response.body?.cancel().catch(() => {});
    throw new ProviderHTTPStatusError(service, response.status);
  }
}

export function httpHealth(service: string, response: Response): ChannelHealth {
  void response.body?.cancel().catch(() => {});
  return response.ok ? { ok: true } : { ok: false, detail: new ProviderHTTPStatusError(service, response.status).message };
}

/** A network-free transport for tests. Recorded requests include fixture credentials. */
export function recordingHTTP(reply: (request: Request) => Response | Promise<Response>): { fetch: ProviderFetch; requests: readonly Request[] } {
  const requests: Request[] = [];
  return {
    requests,
    async fetch(input, init) {
      const request = new Request(input, init);
      request.signal.throwIfAborted();
      requests.push(request.clone());
      return reply(request);
    },
  };
}

/** Verify the exact callback body before decoding any payload fields. */
export async function verifyHmacSha256Hex(secret: string, body: string, signature: string): Promise<boolean> {
  if (!secret || !/^[0-9a-f]{64}$/u.test(signature)) return false;
  const bytes = new Uint8Array(32);
  for (let i = 0; i < bytes.length; i++) bytes[i] = Number.parseInt(signature.slice(i * 2, i * 2 + 2), 16);
  const encoder = new TextEncoder();
  const key = await crypto.subtle.importKey('raw', encoder.encode(secret), { name: 'HMAC', hash: 'SHA-256' }, false, ['verify']);
  return crypto.subtle.verify('HMAC', key, bytes, encoder.encode(body));
}

/** Require an RFC 3339 instant. Date alone accepts epochs and normalizes bad calendar dates. */
export function parseRFC3339(value: string): Date {
  const match = /^(\d{4}-\d\d-\d\d)T(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d+)?(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)$/u.exec(value);
  if (match) {
    const day = new Date(match[1] + 'T00:00:00Z');
    const instant = new Date(value);
    if (Number.isFinite(day.valueOf()) && day.toISOString().slice(0, 10) === match[1] && Number.isFinite(instant.valueOf())) return instant;
  }
  throw new RangeError('expected an RFC 3339 provider timestamp');
}
