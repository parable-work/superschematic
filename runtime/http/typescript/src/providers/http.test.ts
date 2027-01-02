import { expect, test } from 'bun:test';

import {
  checkHTTPStatus,
  httpHealth,
  parseRFC3339,
  providerHTTP,
  ProviderHTTPStatusError,
  recordingHTTP,
  verifyHmacSha256Hex,
} from './http.js';

test('provider requests carry cancellation, a deadline and the redirect policy', async () => {
  const transport = recordingHTTP(async request => {
    expect(request.redirect).toBe('manual');
    expect(await request.text()).toBe('payload');
    return new Response(null, { status: 202 });
  });
  const send = providerHTTP(transport);
  const res = await send('https://relay.test/example', { method: 'POST', body: 'payload' });
  checkHTTPStatus('relay', res);
  expect(await transport.requests[0]!.text()).toBe('payload');

  const controller = new AbortController();
  controller.abort();
  await expect(send(new Request('https://relay.test', { signal: controller.signal }))).rejects.toThrow();
  expect(transport.requests).toHaveLength(1);
  const slow = providerHTTP({
    timeoutMs: 10,
    fetch: (_url, init) => new Promise((_resolve, reject) => {
      init!.signal!.addEventListener('abort', () => reject(init!.signal!.reason), { once: true });
    }),
  });
  await expect(slow('https://relay.test')).rejects.toHaveProperty('name', 'TimeoutError');
});

test('HTTP errors name the service and status only', () => {
  const failure = new Response('private report', { status: 429 });
  expect(() => checkHTTPStatus('relay', failure)).toThrow(ProviderHTTPStatusError);
  expect(httpHealth('relay', new Response(null, { status: 503 }))).toEqual({ ok: false, detail: 'relay answered 503' });
  expect(httpHealth('relay', new Response(null, { status: 204 }))).toEqual({ ok: true });
});

test('verify lowercase SHA-256 HMAC over the exact input', async () => {
  const body = 'The quick brown fox jumps over the lazy dog';
  const signature = 'f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8';
  expect(await verifyHmacSha256Hex('key', body, signature)).toBe(true);
  expect(await verifyHmacSha256Hex('key', body + ' ', signature)).toBe(false);
  for (const bad of ['', signature.slice(2), signature.toUpperCase(), signature.slice(0, -1) + 'g', signature.slice(0, -1) + '0']) {
    expect(await verifyHmacSha256Hex('key', body, bad)).toBe(false);
  }
});

test('provider timestamps require an actual RFC 3339 instant', () => {
  expect(parseRFC3339('2026-11-25T13:00:00.123456+01:00').toISOString()).toBe('2026-11-25T12:00:00.123Z');
  for (const bad of ['2026-11-25', '2026-02-30T12:00:00Z', '1720000000', '2026-11-25T12:00:00']) {
    expect(() => parseRFC3339(bad)).toThrow(RangeError);
  }
});
