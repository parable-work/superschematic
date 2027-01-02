import { expect, test } from 'bun:test';
import { base64url } from './encoding.js';
import { keySet, usableKey } from './jws.js';
import { FederatedVoucherVerifier } from './keysig.js';
import { OidcTokenVerifier } from './oidc.js';
import { serviceAuthenticator } from './serviceauth.js';

const issuer = 'https://issuer.example';
const audience = 'example-api';
const jwksUrl = 'https://keys.example/set';
const pubkey = 'ab'.repeat(32);
const encoder = new TextEncoder();
const segment = (value: unknown) => base64url(encoder.encode(JSON.stringify(value)));

async function signer() {
  const pair = await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, true, ['sign', 'verify']);
  const { x, y } = await crypto.subtle.exportKey('jwk', pair.publicKey);
  const jwk = { kid: 'shared', kty: 'EC', crv: 'P-256', x, y, alg: 'ES256' };
  return {
    jwk,
    async sign(claims: Record<string, unknown> = {}, kid = jwk.kid) {
      const payload = { iss: issuer, sub: 'client', aud: audience, iat: 0, exp: 7200, actor_kind: 'person', pubkey, ...claims };
      const input = `${segment({ alg: jwk.alg, kid, typ: 'JWT' })}.${segment(payload)}`;
      const sig = await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, pair.privateKey, encoder.encode(input));
      return `${input}.${base64url(new Uint8Array(sig))}`;
    },
  };
}

function pendingFetch() {
  let resolve!: (value: unknown) => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<unknown>((yes, no) => {
    resolve = yes;
    reject = no;
  });
  return { promise, resolve, reject };
}

test('OIDC shares cold and stale refreshes across kids and cools down failures, even when the clock starts at zero', async () => {
  const key = await signer();
  const token = await key.sign();
  const other = await key.sign({}, 'other');
  let now = 0;
  let next = pendingFetch();
  const attempts: number[] = [];
  const verifier = new OidcTokenVerifier({
    issuerUrl: issuer,
    clientId: audience,
    now: () => now,
    fetchKeys: async () => {
      attempts.push(now);
      return next.promise;
    },
  });
  const burst = () => Promise.all([token, token, other].map(value =>
    verifier.verifyIdToken(value).then(() => 200, error => error.status)
  ));

  const cold = burst();
  next.reject(new Error('offline'));
  expect(await cold).toEqual([503, 503, 503]);
  now = 59_999;
  expect(await burst()).toEqual([503, 503, 503]);
  expect(attempts).toEqual([0]);

  now = 60_000;
  next = pendingFetch();
  const recovered = burst();
  next.resolve({ keys: [key.jwk] });
  expect(await recovered).toEqual([200, 200, 401]);
  expect(attempts).toEqual([0, 60_000]);

  now += 3_600_000;
  next = pendingFetch();
  const stale = burst();
  next.reject(new Error('offline'));
  expect(await stale).toEqual([200, 200, 401]);
  now += 59_999;
  expect(await burst()).toEqual([200, 200, 401]);
  expect(attempts).toEqual([0, 60_000, 3_660_000]);

  // All concurrent stale lookups must see the successful removal.
  now++;
  next = pendingFetch();
  const removed = burst();
  next.resolve({ keys: [] });
  expect(await removed).toEqual([401, 401, 401]);
  expect(attempts).toEqual([0, 60_000, 3_660_000, 3_720_000]);
});

test('OIDC pending and imported keys stay with their issuer even at the same URL and kid', async () => {
  const a = await signer();
  const b = await signer();
  const other = 'https://other.example';
  const wait = pendingFetch();
  const config = { clientId: audience, jwksUrl, now: () => 0 };
  const left = new OidcTokenVerifier({ ...config, issuerUrl: issuer, fetchKeys: () => wait.promise });
  const right = new OidcTokenVerifier({ ...config, issuerUrl: other, fetchKeys: async () => ({ keys: [b.jwk] }) });
  const first = left.verifyIdToken(await a.sign());
  const second = right.verifyIdToken(await b.sign({ iss: other }));
  wait.resolve({ keys: [a.jwk] });
  expect((await first).iss).toBe(issuer);
  expect((await second).iss).toBe(other);
  await expect(right.verifyIdToken(await a.sign({ iss: other }))).rejects.toMatchObject({ status: 401 });
});

test('service auth isolates keys fetched from the same URL with distinct credentials', async () => {
  const a = await signer();
  const b = await signer();
  const callers = { client: { deployable: 'app' } };
  const issuers = ['a', 'b'].map(id => ({
    issuer: id, audience, jwksUrl, jwksBearerTokenFile: id, algorithms: ['ES256'] as const, callers,
  }));
  const auth = serviceAuthenticator({ issuers }, {
    now: () => 0,
    readFile: async path => path,
    fetchKeys: async (_, bearer) => ({ keys: [bearer === 'a' ? a.jwk : b.jwk] }),
  });
  const check = (token: string) => auth({ requestId: 'test', headers: new Headers({ 'service-authorization': `Bearer ${token}` }) });
  expect((await check(await a.sign({ iss: 'a' })))?.deployable).toBe('app');
  await expect(check(await a.sign({ iss: 'b' }))).rejects.toMatchObject({ status: 401 });
  expect((await check(await b.sign({ iss: 'b' })))?.deployable).toBe('app');
});

test('KeySig preserves custom text fetch, refresh floor and exclusive end of stale window', async () => {
  const key = await signer();
  const token = await key.sign({ exp: 1200 });
  let now = 0;
  const attempts: string[] = [];
  const verifier = new FederatedVoucherVerifier({
    enabled: true, issuer, audience, jwksUrl,
    jwksMaxAgeMs: 1000, staleWhileRevalidateMs: 500, refreshMinIntervalMs: 500,
    fetchJwks: async url => {
      attempts.push(url);
      if (now) throw new Error('offline');
      return JSON.stringify({ keys: [key.jwk] });
    },
  }, () => now);
  const verify = () => verifier.verify(token, pubkey);
  expect((await verify()).sub).toBe('client');
  now = 1000;
  expect((await verify()).sub).toBe('client');
  now = 1499;
  expect((await verify()).sub).toBe('client');
  expect(attempts).toEqual([jwksUrl, jwksUrl]);
  now = 1500;
  await expect(verify()).rejects.toMatchObject({ unavailable: true });
  await expect(verify()).rejects.toMatchObject({ unavailable: false });
  expect(attempts).toEqual([jwksUrl, jwksUrl, jwksUrl]);
});

test('OIDC accepts the last leeway second, KeySig has no expiration leeway and service auth excludes that instant', async () => {
  const key = await signer();
  const token = await key.sign({ exp: 100 });
  const oidc = new OidcTokenVerifier({ issuerUrl: issuer, clientId: audience, now: () => 160_000, staticKeys: [key.jwk] });
  expect((await oidc.verifyIdToken(token)).sub).toBe('client');
  const auth = serviceAuthenticator({ issuers: [{
    issuer, audience, algorithms: ['ES256'], keys: [key.jwk], callers: { client: { deployable: 'app' } },
  }] }, { now: () => 160_000 });
  const headers = new Headers({ 'service-authorization': `Bearer ${token}` });
  await expect(auth({ headers, requestId: 'test' })).rejects.toMatchObject({ status: 401 });
  const voucher = new FederatedVoucherVerifier({
    enabled: true, issuer, audience, jwksUrl, fetchJwks: async () => JSON.stringify({ keys: [key.jwk] }),
  }, () => 100_000);
  await expect(voucher.verify(token, pubkey)).rejects.toThrow('keysig: voucher expired');
});

test('only usable public verification keys enter a JWKS, with the first usable duplicate winning', async () => {
  const key = await signer();
  const replacement = await signer();
  const invalid = [{ d: 'private' }, { d: '' }, { use: 'enc' }, { alg: 'RS256' }, { x: 'AQAB' }, { crv: 'P-384' }];
  const bad = invalid.map(fields => ({ ...key.jwk, ...fields }));
  expect(keySet({ keys: bad }).size).toBe(0);
  expect(usableKey(key.jwk, { algorithms: ['RS256'] })).toBeUndefined();
  const voucher = new FederatedVoucherVerifier({
    enabled: true, issuer, audience, jwksUrl,
    fetchJwks: async () => JSON.stringify({ keys: [...bad, key.jwk, replacement.jwk] }),
  }, () => 0);
  expect((await voucher.verify(await key.sign({ exp: 600 }), pubkey)).sub).toBe('client');

  const modulus = (length: number) => base64url(new Uint8Array(length).fill(255));
  const rsa = { kty: 'RSA', n: modulus(256), e: 'AQAB' };
  expect(usableKey(rsa)?.algorithm).toBe('RS256');
  expect(usableKey({ ...rsa, n: modulus(1024) })?.algorithm).toBe('RS256');
  for (const fields of [{ n: modulus(255) }, { n: modulus(1025) }, { e: 'AQ' }, { e: 'BA' }, { e: 'gAAAAQ' }]) {
    expect(usableKey({ ...rsa, ...fields })).toBeUndefined();
  }
});
