import { describe, expect, jest, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Hono } from 'hono';
import { jwtBodyHashVerifier, mountManualOperation, mountOperation, type JwtBodyHashVerifierOptions, type JwtWebhookAlgorithm, type WebhookJwk, type WebhookVerifier } from './hono';
import type { OperationSpec } from './operation';
import { MAX_KEY_SET_BYTES, base64urlEncode } from './serviceauth';

/*
The JWT body-hash webhook verifier (D81). The parity vectors are
runtime/http/testdata/webhook_jwt_parity.json, which the Go runtime writes
(`go test ./webhook -run TestWriteParityVectors -update` in runtime/http/go)
and the Go, TypeScript and Rust runtimes each run; its comment states the
harness. Every key is a P-256 key generated for the run: none is committed.
*/

const CORPUS = fileURLToPath(new URL('../../testdata/webhook_jwt_parity.json', import.meta.url));

interface ParityToken {
  readonly raw?: string;
  readonly header?: unknown;
  readonly claims?: unknown;
  readonly signingInput?: string;
  readonly signed?: string;
  readonly signer?: 'trusted' | 'stranger' | 'none';
  readonly tamper?: 'flip' | 'truncate';
}

interface ParityVector {
  readonly name: string;
  readonly alg?: JwtWebhookAlgorithm;
  readonly keyAlg?: JwtWebhookAlgorithm;
  readonly now: number;
  readonly keys: readonly string[];
  readonly lookupFails: boolean;
  readonly token: ParityToken | null;
  readonly body: string;
  readonly want: { readonly status: number; readonly code: string | null };
}

interface ParityFile {
  readonly comment: string;
  readonly verifier: {
    readonly header: string;
    readonly alg: JwtWebhookAlgorithm;
    readonly maxAgeSeconds: number;
    readonly clockSkewSeconds: number;
    readonly bodyHashClaim: string;
    readonly maxBodyBytes: number;
  };
  readonly vectors: readonly ParityVector[];
}

const corpus = JSON.parse(readFileSync(CORPUS, 'utf8')) as ParityFile;

/** A key generated for this run. */
interface TestKey {
  readonly jwk: (kid: string) => WebhookJwk;
  readonly sign: (input: string) => Promise<Uint8Array>;
}

async function newKey(): Promise<TestKey> {
  const pair = await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, true, ['sign', 'verify']);
  const exported = await crypto.subtle.exportKey('jwk', pair.publicKey);
  return {
    jwk: kid => ({ kty: 'EC', crv: 'P-256', kid, use: 'sig', alg: 'ES256', x: exported.x!, y: exported.y! }),
    // WebCrypto's ECDSA signature is r||s, a JWS's ES256 form.
    sign: async input => new Uint8Array(await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, pair.privateKey, new TextEncoder().encode(input))),
  };
}

async function newRsaKey(modulusLength = 2048): Promise<TestKey> {
  const pair = await crypto.subtle.generateKey(
    { name: 'RSASSA-PKCS1-v1_5', modulusLength, publicExponent: new Uint8Array([1, 0, 1]), hash: 'SHA-256' },
    true,
    ['sign', 'verify']
  );
  const exported = await crypto.subtle.exportKey('jwk', pair.publicKey);
  return {
    jwk: kid => ({ kty: 'RSA', kid, use: 'sig', alg: 'RS256', n: exported.n!, e: exported.e! }),
    sign: async input => new Uint8Array(await crypto.subtle.sign({ name: 'RSASSA-PKCS1-v1_5' }, pair.privateKey, new TextEncoder().encode(input))),
  };
}

async function newEd25519Key(): Promise<TestKey> {
  const pair = (await crypto.subtle.generateKey({ name: 'Ed25519' }, true, ['sign', 'verify'])) as CryptoKeyPair;
  const exported = await crypto.subtle.exportKey('jwk', pair.publicKey);
  return {
    jwk: kid => ({ kty: 'OKP', crv: 'Ed25519', kid, use: 'sig', alg: 'EdDSA', x: exported.x! }),
    sign: async input => new Uint8Array(await crypto.subtle.sign({ name: 'Ed25519' }, pair.privateKey, new TextEncoder().encode(input))),
  };
}

const trusted = await newKey();
const stranger = await newKey();
const keyPairs: Record<JwtWebhookAlgorithm, { readonly trusted: TestKey; readonly stranger: TestKey }> = {
  ES256: { trusted, stranger },
  RS256: { trusted: await newRsaKey(2048), stranger: await newRsaKey(2048) },
  EdDSA: { trusted: await newEd25519Key(), stranger: await newEd25519Key() },
};

async function tokenOf(token: ParityToken, alg: JwtWebhookAlgorithm): Promise<string> {
  if (token.raw !== undefined) return token.raw;
  const pair = keyPairs[alg];
  const input = token.signed || token.signingInput!;
  let signature: Uint8Array = new Uint8Array(0);
  if (token.signer === 'trusted') signature = await pair.trusted.sign(input);
  else if (token.signer === 'stranger') signature = await pair.stranger.sign(input);
  else if (token.signer !== 'none') throw new Error(`unknown signer ${token.signer}`);
  if (token.tamper === 'flip') signature[signature.length - 1] ^= 1;
  else if (token.tamper === 'truncate') signature = signature.slice(0, -1);
  return `${token.signingInput}.${base64urlEncode(signature)}`;
}

const webhookSpec: OperationSpec = {
  name: 'receivePlaidEvent',
  namespace: 'plaid',
  method: 'POST',
  path: '/api/webhooks/plaid',
  pathParams: [],
  queryParams: [],
  bodyParams: [],
  auth: { public: true, required: false, permissions: [] },
  webhookProvider: 'plaid',
  manual: true,
};

/** A manual webhook route behind verifier that answers the body it reads. */
function echoApp(verifier: WebhookVerifier): Hono {
  const app = new Hono();
  mountManualOperation(app, webhookSpec, async c => c.text(await c.req.text()), {}, { webhookVerifier: verifier });
  return app;
}

function post(app: Hono, body: string, headers: Record<string, string> = {}): Promise<Response> {
  return Promise.resolve(app.request('/api/webhooks/plaid', { method: 'POST', headers: { 'content-type': 'application/json', ...headers }, body }));
}

describe('webhook JWT parity vectors', () => {
  test('the corpus has vectors with distinct names', () => {
    expect(corpus.vectors.length).toBeGreaterThan(0);
    expect(new Set(corpus.vectors.map(vector => vector.name)).size).toBe(corpus.vectors.length);
  });

  for (const vector of corpus.vectors) {
    test(vector.name, async () => {
      const { verifier } = corpus;
      const alg = vector.alg ?? verifier.alg;
      const keyAlg = vector.keyAlg ?? alg;
      const lookupKey = keyPairs[keyAlg].trusted;
      const app = echoApp(
        jwtBodyHashVerifier({
          header: verifier.header,
          alg,
          maxAge: verifier.maxAgeSeconds,
          clockSkew: verifier.clockSkewSeconds,
          bodyHashClaim: verifier.bodyHashClaim,
          maxBodyBytes: verifier.maxBodyBytes,
          now: () => vector.now * 1000,
          jwks: async kid => {
            if (vector.lookupFails) throw new Error('the key endpoint is down');
            if (!vector.keys.includes(kid)) return undefined;
            const jwk = lookupKey.jwk(kid);
            if (keyAlg !== alg) {
              const { alg: _omitted, ...rest } = jwk;
              return rest;
            }
            return jwk;
          },
        })
      );
      const headers: Record<string, string> = vector.token === null ? {} : { [verifier.header]: await tokenOf(vector.token, alg) };
      const response = await post(app, vector.body, headers);
      const text = await response.text();
      expect({ status: response.status, text: response.status === 200 ? text : undefined }).toEqual({
        status: vector.want.status,
        text: vector.want.status === 200 ? vector.body : undefined,
      });
      if (vector.want.code !== null) expect(JSON.parse(text).code).toBe(vector.want.code);
    });
  }
});

const NOW = 1_767_225_600_000;
const PLAID_BODY = '{\n  "webhook_type": "TRANSACTIONS",\n  "webhook_code": "SYNC_UPDATES_AVAILABLE",\n  "item_id": "item-sandbox-1"\n}';

async function sha256Hex(text: string): Promise<string> {
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(text)));
  return [...digest].map(byte => byte.toString(16).padStart(2, '0')).join('');
}

/** A Plaid-style token for body under kid, signed by key at nowMs. */
async function plaidToken(key: TestKey, kid: string, nowMs: number, body = PLAID_BODY): Promise<string> {
  const segment = (value: unknown) => base64urlEncode(new TextEncoder().encode(JSON.stringify(value)));
  const input = `${segment({ alg: 'ES256', kid, typ: 'JWT' })}.${segment({ iat: Math.floor(nowMs / 1000), request_body_sha256: await sha256Hex(body) })}`;
  return `${input}.${base64urlEncode(await key.sign(input))}`;
}

function plaidOptions(overrides: Partial<JwtBodyHashVerifierOptions>): JwtBodyHashVerifierOptions {
  return {
    header: 'plaid-verification',
    alg: 'ES256',
    maxAge: '5m',
    bodyHashClaim: 'request_body_sha256',
    jwks: async kid => trusted.jwk(kid),
    now: () => NOW,
    ...overrides,
  };
}

async function status(app: Hono, token: string, body = PLAID_BODY): Promise<number> {
  return (await post(app, body, { 'plaid-verification': token })).status;
}

describe('jwtBodyHashVerifier', () => {
  test('a config it cannot run throws at startup', () => {
    const bad: Array<[Partial<JwtBodyHashVerifierOptions>, string]> = [
      [{ header: '' }, 'header is required'],
      [{ alg: 'HS256' as 'ES256' }, 'alg "HS256" is not supported; use ES256, RS256 or EdDSA'],
      [{ alg: 'none' as 'ES256' }, 'alg "none" is not supported'],
      [{ bodyHashClaim: '' }, 'bodyHashClaim is required'],
      [{ maxAge: 0 }, 'maxAge must be positive'],
      [{ maxAge: '5 minutes' }, 'maxAge "5 minutes" is no duration'],
      [{ clockSkew: -1 }, 'clockSkew must be a duration or a number of seconds'],
      [{ maxBodyBytes: 0 }, 'maxBodyBytes must be a positive integer'],
      [{ jwks: undefined as unknown as string }, 'jwks must be a key lookup by kid or the URL of a JWKS'],
    ];
    for (const [overrides, message] of bad) {
      expect(() => jwtBodyHashVerifier(plaidOptions(overrides))).toThrow(message);
    }
  });

  test("maxAge and clockSkew take a duration's text or seconds", async () => {
    const token = await plaidToken(trusted, 'k1', NOW - 120_000);
    for (const [maxAge, want] of [['5m', 200], [300, 200], ['1m30s', 401], [90, 401]] as const) {
      expect(await status(echoApp(jwtBodyHashVerifier(plaidOptions({ maxAge }))), token)).toBe(want);
    }
    const ahead = await plaidToken(trusted, 'k1', NOW + 90_000);
    expect(await status(echoApp(jwtBodyHashVerifier(plaidOptions({}))), ahead)).toBe(401);
    expect(await status(echoApp(jwtBodyHashVerifier(plaidOptions({ clockSkew: '2m' }))), ahead)).toBe(200);
  });

  test('the route reads the input the verifier read, through mountOperation', async () => {
    const app = new Hono();
    const spec: OperationSpec = {
      ...webhookSpec,
      manual: false,
      input: { parse: value => value, required: true },
    };
    mountOperation(app, spec, async (_ctx, request) => ({ received: request.input }), {}, { webhookVerifier: jwtBodyHashVerifier(plaidOptions({})) });
    const response = await post(app, PLAID_BODY, { 'plaid-verification': await plaidToken(trusted, 'k1', NOW) });
    expect(response.status).toBe(200);
    expect((await response.json()).data).toEqual({ received: JSON.parse(PLAID_BODY) });
  });

  test('a held key serves without a lookup', async () => {
    const asked: string[] = [];
    const app = echoApp(jwtBodyHashVerifier(plaidOptions({ jwks: async kid => (asked.push(kid), trusted.jwk(kid)) })));
    for (let i = 0; i < 3; i++) expect(await status(app, await plaidToken(trusted, 'k1', NOW))).toBe(200);
    expect(asked).toEqual(['k1']);
  });

  test('the provider is asked about a kid not held at most once a minute', async () => {
    let now = NOW;
    const asked: string[] = [];
    const app = echoApp(
      jwtBodyHashVerifier(
        plaidOptions({
          now: () => now,
          jwks: async kid => (asked.push(kid), kid === 'k1' ? trusted.jwk(kid) : null),
        })
      )
    );
    expect(await status(app, await plaidToken(trusted, 'k1', now))).toBe(200);
    now += 60_000;
    for (const kid of ['r1', 'r2', 'r3', 'r4']) expect(await status(app, await plaidToken(trusted, kid, now))).toBe(401);
    // The held kid verifies through the flood.
    expect(await status(app, await plaidToken(trusted, 'k1', now))).toBe(200);
    expect(asked).toEqual(['k1', 'r1']);
    now += 60_000;
    await status(app, await plaidToken(trusted, 'r5', now));
    expect(asked).toEqual(['k1', 'r1', 'r5']);
  });

  test('a held key an hour old is looked up again; a failed lookup keeps it, no key drops it', async () => {
    let now = NOW;
    let answer: 'key' | 'down' | 'gone' = 'key';
    let lookups = 0;
    const app = echoApp(
      jwtBodyHashVerifier(
        plaidOptions({
          now: () => now,
          jwks: async kid => {
            lookups++;
            if (answer === 'down') throw new Error('down');
            return answer === 'gone' ? undefined : trusted.jwk(kid);
          },
        })
      )
    );
    expect(await status(app, await plaidToken(trusted, 'k1', now))).toBe(200);
    now += 60 * 60_000;
    answer = 'down';
    expect([await status(app, await plaidToken(trusted, 'k1', now)), lookups]).toEqual([200, 2]);
    now += 60_000;
    answer = 'gone';
    expect([await status(app, await plaidToken(trusted, 'k1', now)), lookups]).toEqual([401, 3]);
  });

  test('requests for a kid not held share the running lookup', async () => {
    let lookups = 0;
    let release: () => void = () => {};
    const released = new Promise<void>(resolve => (release = resolve));
    const app = echoApp(
      jwtBodyHashVerifier(
        plaidOptions({
          jwks: async kid => {
            lookups++;
            await released;
            return trusted.jwk(kid);
          },
        })
      )
    );
    const token = await plaidToken(trusted, 'k1', NOW);
    const pending = Promise.all([0, 1, 2, 3].map(() => status(app, token)));
    await new Promise(resolve => setTimeout(resolve, 10));
    release();
    expect(await pending).toEqual([200, 200, 200, 200]);
    expect(lookups).toBe(1);
  });

  test('a JWKS URL is fetched whole, and again at most once a minute', async () => {
    let now = NOW;
    const other = await newKey();
    const fetched: string[] = [];
    const app = echoApp(
      jwtBodyHashVerifier(
        plaidOptions({
          now: () => now,
          jwks: new URL('https://keys.example/jwks.json'),
          fetchKeys: async url => {
            fetched.push(url);
            return { keys: [trusted.jwk('k1'), other.jwk('k2'), { kty: 'RSA', kid: 'rsa', n: 'AQAB', e: 'AQAB' }] };
          },
        })
      )
    );
    expect(await status(app, await plaidToken(trusted, 'k1', now))).toBe(200);
    expect(await status(app, await plaidToken(other, 'k2', now))).toBe(200);
    expect(await status(app, await plaidToken(trusted, 'k3', now))).toBe(401);
    expect(await status(app, await plaidToken(trusted, 'rsa', now))).toBe(401);
    expect(fetched).toEqual(['https://keys.example/jwks.json']);
    now += 60_000;
    await status(app, await plaidToken(trusted, 'k3', now));
    expect(fetched.length).toBe(2);
  });

  test('a token whose header names another alg is refused before any key is looked up or fetched', async () => {
    let lookups = 0;
    let fetches = 0;
    const byKid = echoApp(jwtBodyHashVerifier(plaidOptions({ jwks: async kid => (lookups++, trusted.jwk(kid)) })));
    const bySet = echoApp(
      jwtBodyHashVerifier(plaidOptions({ jwks: 'https://keys.example/jwks.json', fetchKeys: async () => (fetches++, { keys: [trusted.jwk('k1')] }) }))
    );
    const segment = (value: unknown) => base64urlEncode(new TextEncoder().encode(JSON.stringify(value)));
    const claims = segment({ iat: Math.floor(NOW / 1000), request_body_sha256: await sha256Hex(PLAID_BODY) });
    for (const alg of ['none', 'HS256', 'RS256', 'es256', undefined]) {
      const input = `${segment({ alg, kid: 'k1', typ: 'JWT' })}.${claims}`;
      // An ES256 signature by the trusted key, which would verify; none carries no signature.
      const signature = alg === 'none' ? '' : base64urlEncode(await trusted.sign(input));
      for (const app of [byKid, bySet]) expect([alg, await status(app, `${input}.${signature}`)]).toEqual([alg, 401]);
    }
    expect([lookups, fetches]).toEqual([0, 0]);
  });

  test('a lookup that takes longer than 10 seconds has failed, as in Go and Rust: 503 with no key held', async () => {
    let asked: () => void = () => {};
    const lookedUp = new Promise<void>(resolve => (asked = resolve));
    const app = echoApp(jwtBodyHashVerifier(plaidOptions({ jwks: () => (asked(), new Promise<never>(() => {})) })));
    const token = await plaidToken(trusted, 'k1', NOW);
    jest.useFakeTimers();
    try {
      const answer = post(app, PLAID_BODY, { 'plaid-verification': token });
      await lookedUp;
      jest.advanceTimersByTime(9_999);
      expect(await Promise.race([answer.then(response => response.status), Promise.resolve('waiting')])).toBe('waiting');
      jest.advanceTimersByTime(1);
      const response = await answer;
      expect([response.status, (await response.json()).code]).toEqual([503, 'service_unavailable']);
    } finally {
      jest.useRealTimers();
    }
  });

  test('a JWKS larger than 1 MiB is no key set, as in Go and Rust: 503 with no key held', async () => {
    const set = JSON.stringify({ keys: [trusted.jwk('k1')] });
    const large = JSON.stringify({ keys: [trusted.jwk('k1')], pad: 'x'.repeat(MAX_KEY_SET_BYTES) });
    const server = Bun.serve({
      port: 0,
      fetch(request) {
        const path = new URL(request.url).pathname;
        // Streamed, the body has no Content-Length, so its size is counted as it is read.
        if (path === '/streamed') return new Response(new ReadableStream({ start: controller => (controller.enqueue(new TextEncoder().encode(large)), controller.close()) }));
        return new Response(path === '/large' ? large : set, { headers: { 'content-type': 'application/json' } });
      },
    });
    try {
      for (const [path, want] of [['/set', 200], ['/large', 503], ['/streamed', 503]] as const) {
        const app = echoApp(jwtBodyHashVerifier(plaidOptions({ jwks: new URL(path, server.url) })));
        expect([path, await status(app, await plaidToken(trusted, 'k1', NOW))]).toEqual([path, want]);
      }
    } finally {
      await server.stop(true);
    }
  });

  test('a key it cannot use is no key', async () => {
    const changes: Array<Partial<WebhookJwk>> = [{ crv: 'P-384' }, { d: 'AAAA' }, { use: 'enc' }, { alg: 'RS256' }, { x: 'AAAA' }];
    for (const change of changes) {
      const app = echoApp(jwtBodyHashVerifier(plaidOptions({ jwks: async kid => ({ ...trusted.jwk(kid), ...change }) })));
      expect(await status(app, await plaidToken(trusted, 'k1', NOW))).toBe(401);
    }
  });

  test('two of the header, which Headers joins, are refused as Go and Rust refuse them', async () => {
    const token = await plaidToken(trusted, 'k1', NOW);
    const headers = new Headers({ 'content-type': 'application/json' });
    headers.append('plaid-verification', token);
    headers.append('plaid-verification', token);
    const app = echoApp(jwtBodyHashVerifier(plaidOptions({})));
    expect((await app.request('/api/webhooks/plaid', { method: 'POST', headers, body: PLAID_BODY })).status).toBe(401);
  });

  test('a refusal is the 401 problem, whose detail names no reason', async () => {
    const response = await post(echoApp(jwtBodyHashVerifier(plaidOptions({}))), PLAID_BODY, { 'plaid-verification': 'forged' });
    expect(response.status).toBe(401);
    expect(response.headers.get('content-type')).toBe('application/problem+json');
    expect(await response.json()).toMatchObject({ status: 401, code: 'invalid_signature', detail: 'The webhook signature does not match' });
  });

  test('RS256 rejects 1024-bit keys, bad exponents, private d, and non-RSA keys', async () => {
    const rsa2048 = keyPairs.RS256.trusted;
    const rsa1024 = await newRsaKey(1024);
    const signToken = async (key: TestKey, headerAlg = 'RS256', kid = 'k1') => {
      const segment = (value: unknown) => base64urlEncode(new TextEncoder().encode(JSON.stringify(value)));
      const input = `${segment({ alg: headerAlg, kid, typ: 'JWT' })}.${segment({ iat: Math.floor(NOW / 1000), request_body_sha256: await sha256Hex(PLAID_BODY) })}`;
      return `${input}.${base64urlEncode(await key.sign(input))}`;
    };
    const { alg: _ecAlg, ...ecNoAlg } = trusted.jwk('k1');
    const { alg: _edAlg, ...edNoAlg } = keyPairs.EdDSA.trusted.jwk('k1');
    const badKeys: Array<[TestKey, WebhookJwk]> = [
      [rsa1024, rsa1024.jwk('k1')],
      [rsa2048, { ...rsa2048.jwk('k1'), e: base64urlEncode(new Uint8Array([2])) }],
      [rsa2048, { ...rsa2048.jwk('k1'), d: 'AAAA' }],
      [rsa2048, ecNoAlg],
      [rsa2048, edNoAlg],
    ];
    for (const [signer, jwk] of badKeys) {
      const app = echoApp(jwtBodyHashVerifier(plaidOptions({ alg: 'RS256', jwks: async () => jwk })));
      expect(await status(app, await signToken(signer))).toBe(401);
    }
  });

  test('EdDSA accepts Ed25519 header and JWK alg, rejects private d and other curves, and filters JWKS by alg', async () => {
    const edKey = keyPairs.EdDSA.trusted;
    const rsaKey = keyPairs.RS256.trusted;
    const signToken = async (key: TestKey, headerAlg: string, kid = 'k1') => {
      const segment = (value: unknown) => base64urlEncode(new TextEncoder().encode(JSON.stringify(value)));
      const input = `${segment({ alg: headerAlg, kid, typ: 'JWT' })}.${segment({ iat: Math.floor(NOW / 1000), request_body_sha256: await sha256Hex(PLAID_BODY) })}`;
      return `${input}.${base64urlEncode(await key.sign(input))}`;
    };
    const edApp = echoApp(
      jwtBodyHashVerifier(plaidOptions({ alg: 'EdDSA', jwks: async kid => ({ ...edKey.jwk(kid), alg: 'Ed25519' }) }))
    );
    expect(await status(edApp, await signToken(edKey, 'EdDSA'))).toBe(200);
    expect(await status(edApp, await signToken(edKey, 'Ed25519'))).toBe(200);

    for (const change of [{ d: 'AAAA' }, { crv: 'X25519' }, { x: 'AAAA' }, { use: 'enc' }] as Array<Partial<WebhookJwk>>) {
      const app = echoApp(jwtBodyHashVerifier(plaidOptions({ alg: 'EdDSA', jwks: async kid => ({ ...edKey.jwk(kid), ...change }) })));
      expect(await status(app, await signToken(edKey, 'EdDSA'))).toBe(401);
    }

    const { alg: _a1, ...ecNoAlg } = trusted.jwk('ec');
    const { alg: _a2, ...rsaNoAlg } = rsaKey.jwk('rsa');
    const { alg: _a3, ...edNoAlg } = edKey.jwk('ed');
    const mixedSet = { keys: [ecNoAlg, rsaNoAlg, edNoAlg] };
    const rsJwksApp = echoApp(
      jwtBodyHashVerifier(plaidOptions({ alg: 'RS256', jwks: 'https://keys.example/jwks.json', fetchKeys: async () => mixedSet }))
    );
    expect(await status(rsJwksApp, await signToken(rsaKey, 'RS256', 'rsa'))).toBe(200);
    expect(await status(rsJwksApp, await signToken(rsaKey, 'RS256', 'ec'))).toBe(401);
    expect(await status(rsJwksApp, await signToken(rsaKey, 'RS256', 'ed'))).toBe(401);

    const edJwksApp = echoApp(
      jwtBodyHashVerifier(plaidOptions({ alg: 'EdDSA', jwks: 'https://keys.example/jwks.json', fetchKeys: async () => mixedSet }))
    );
    expect(await status(edJwksApp, await signToken(edKey, 'EdDSA', 'ed'))).toBe(200);
    expect(await status(edJwksApp, await signToken(edKey, 'EdDSA', 'ec'))).toBe(401);
    expect(await status(edJwksApp, await signToken(edKey, 'EdDSA', 'rsa'))).toBe(401);
  });
});
